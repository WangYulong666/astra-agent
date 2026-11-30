package phone

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ── 造包工具 ────────────────────────────────────────────────

type tarEntry struct {
	name string
	typ  byte
	mode int64
	body string
	link string
}

// writeTarGz 现造一个 tar.gz 并返回 (路径, 十六进制 sha256)。
func writeTarGz(t *testing.T, entries []tarEntry) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typ,
			Mode:     e.mode,
			Linkname: e.link,
			ModTime:  time.Unix(1700000000, 0),
		}
		if e.typ == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("写 tar 头 %q: %v", e.name, err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("写 tar 内容 %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("关闭 tar: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("关闭 gzip: %v", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	p := filepath.Join(t.TempDir(), "rootfs.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("写 tar.gz: %v", err)
	}
	return p, hex.EncodeToString(sum[:])
}

func goodEntries(release string) []tarEntry {
	return []tarEntry{
		{name: "etc/", typ: tar.TypeDir, mode: 0o755},
		{name: "etc/alpine-release", typ: tar.TypeReg, mode: 0o644, body: release},
		// 相对符号链接：rootfs 里很常见（os-release -> alpine-release）。
		{name: "etc/os-release", typ: tar.TypeSymlink, mode: 0o777, link: "alpine-release"},
		{name: "bin/", typ: tar.TypeDir, mode: 0o755},
		// 绝对目标必须放行：guest 视角的 /bin/busybox 由 proot 翻译，不是宿主路径。
		{name: "bin/sh", typ: tar.TypeSymlink, mode: 0o777, link: "/bin/busybox"},
	}
}

func (c *client) install(name, tarball, sum string, force bool) (*http.Response, []byte) {
	c.t.Helper()
	return c.do(http.MethodPost, "/v1/rootfs", InstallRootfsRequest{
		Name:    name,
		Tarball: tarball,
		SHA256:  sum,
		Force:   force,
	})
}

// assertNoResidue 断言安装失败后没有留下任何目录或临时文件。
func assertNoResidue(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "rootfs")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatalf("读 rootfs 目录: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("失败安装留下了残留: %v", names)
	}
}

// ── 安装成功 ────────────────────────────────────────────────

func TestRootfsInstallListAndMeta(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)

	tarball, sum := writeTarGz(t, goodEntries("3.20.3\n"))
	resp, body := c.install("alpine", tarball, sum, false)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("安装 = %d body=%s", resp.StatusCode, body)
	}
	info := decode[RootfsInfo](t, body)
	dir := filepath.Join(s.cfg.Root, "rootfs", "alpine")
	if info.Name != "alpine" || info.Path != dir {
		t.Fatalf("返回信息异常: %+v", info)
	}
	if info.SHA256 != sum {
		t.Fatalf("sha256 = %q 期望 %q", info.SHA256, sum)
	}
	if info.Bytes <= 0 {
		t.Fatalf("Bytes 应大于 0: %+v", info)
	}

	got, err := os.ReadFile(filepath.Join(dir, "etc", "alpine-release"))
	if err != nil || string(got) != "3.20.3\n" {
		t.Fatalf("解压内容不对: %q err=%v", got, err)
	}
	link, err := os.Readlink(filepath.Join(dir, "etc", "os-release"))
	if err != nil || link != "alpine-release" {
		t.Fatalf("符号链接不对: %q err=%v", link, err)
	}
	if link, err := os.Readlink(filepath.Join(dir, "bin", "sh")); err != nil || link != "/bin/busybox" {
		t.Fatalf("绝对符号链接应保留: %q err=%v", link, err)
	}

	meta, err := readRootfsMeta(dir)
	if err != nil {
		t.Fatalf("读安装记录: %v", err)
	}
	if meta.Name != "alpine" || meta.SHA256 != sum || meta.InstalledAt.IsZero() {
		t.Fatalf("安装记录异常: %+v", meta)
	}
	if !strings.HasPrefix(meta.Source, "file:") {
		t.Fatalf("Source 应记录来源: %q", meta.Source)
	}

	// GET /v1/rootfs：能列出、能带上 sha，且如实说明 proot 不可用（本测试没装 proot）。
	resp, body = c.do(http.MethodGet, "/v1/rootfs", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("列表 = %d body=%s", resp.StatusCode, body)
	}
	list := decode[RootfsList](t, body)
	if list.RootfsDir != filepath.Join(s.cfg.Root, "rootfs") {
		t.Fatalf("rootfsDir = %q", list.RootfsDir)
	}
	if list.ProotAvailable {
		t.Fatalf("没装 proot 时不应报可用: %+v", list)
	}
	if list.Reason == "" {
		t.Fatal("proot 不可用时应给出 Reason")
	}
	if len(list.Rootfs) != 1 {
		t.Fatalf("应列出 1 个 rootfs: %+v", list.Rootfs)
	}
	if list.Rootfs[0].Name != "alpine" || list.Rootfs[0].SHA256 != sum || list.Rootfs[0].Bytes != info.Bytes {
		t.Fatalf("列表项异常: %+v", list.Rootfs[0])
	}
}

// ── 路径穿越 / 特殊文件 ─────────────────────────────────────

func TestRootfsRejectsUnsafeEntries(t *testing.T) {
	cases := []struct {
		name  string
		entry tarEntry
	}{
		{"parent-escape", tarEntry{name: "../../evil", typ: tar.TypeReg, mode: 0o644, body: "x"}},
		{"absolute", tarEntry{name: "/etc/passwd", typ: tar.TypeReg, mode: 0o644, body: "x"}},
		{"inner-dotdot", tarEntry{name: "etc/../../evil", typ: tar.TypeReg, mode: 0o644, body: "x"}},
		{"symlink-escape", tarEntry{name: "etc/passwd", typ: tar.TypeSymlink, mode: 0o777, link: "../../etc/passwd"}},
		{"fifo", tarEntry{name: "tmp/fifo", typ: tar.TypeFifo, mode: 0o644}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, nil)
			c := newClient(t, s)
			entries := append(goodEntries("3.20.3\n"), tc.entry)
			tarball, sum := writeTarGz(t, entries)

			resp, body := c.install("alpine", tarball, sum, false)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("不安全条目应 400，实际 %d body=%s", resp.StatusCode, body)
			}
			if _, err := os.Stat(filepath.Join(s.cfg.Root, "rootfs", "alpine")); !os.IsNotExist(err) {
				t.Fatalf("失败后不应出现目标目录，stat err=%v", err)
			}
			assertNoResidue(t, s.cfg.Root)
		})
	}
}

// 符号链接先落地、后续条目再借它穿出去，必须被父路径检查挡住。
func TestRootfsRejectsWriteThroughSymlink(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	tarball, sum := writeTarGz(t, []tarEntry{
		{name: "etc", typ: tar.TypeSymlink, mode: 0o777, link: "../../etc"},
		{name: "etc/passwd", typ: tar.TypeReg, mode: 0o644, body: "x"},
	})
	resp, body := c.install("alpine", tarball, sum, false)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("借符号链接写入应 400，实际 %d body=%s", resp.StatusCode, body)
	}
	assertNoResidue(t, s.cfg.Root)
}

// ── sha256 ──────────────────────────────────────────────────

func TestRootfsSHA256(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	tarball, _ := writeTarGz(t, goodEntries("3.20.3\n"))

	// 缺失 → 400，且不落地任何东西。
	resp, body := c.install("alpine", tarball, "", false)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "sha256") {
		t.Fatalf("缺 sha256 应 400，实际 %d body=%s", resp.StatusCode, body)
	}
	assertNoResidue(t, s.cfg.Root)

	// 格式不对 → 400。
	resp, body = c.install("alpine", tarball, "abc", false)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("sha256 格式错误应 400，实际 %d body=%s", resp.StatusCode, body)
	}

	// 不匹配 → 400，且不留残目录。
	wrong := strings.Repeat("0", 64)
	resp, body = c.install("alpine", tarball, wrong, false)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "校验失败") {
		t.Fatalf("sha256 不匹配应 400，实际 %d body=%s", resp.StatusCode, body)
	}
	assertNoResidue(t, s.cfg.Root)
}

// ── 覆盖与并发 ──────────────────────────────────────────────

func TestRootfsConflictAndForce(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	dir := filepath.Join(s.cfg.Root, "rootfs", "alpine")

	tar1, sum1 := writeTarGz(t, goodEntries("3.20.3\n"))
	if resp, body := c.install("alpine", tar1, sum1, false); resp.StatusCode != http.StatusCreated {
		t.Fatalf("首次安装 = %d body=%s", resp.StatusCode, body)
	}

	// 无 force → 409，内容不变。
	resp, body := c.install("alpine", tar1, sum1, false)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "force") {
		t.Fatalf("重复安装应 409，实际 %d body=%s", resp.StatusCode, body)
	}

	// 有 force → 覆盖成功，内容换成新的。
	tar2, sum2 := writeTarGz(t, goodEntries("3.21.0\n"))
	resp, body = c.install("alpine", tar2, sum2, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("force 安装 = %d body=%s", resp.StatusCode, body)
	}
	got, err := os.ReadFile(filepath.Join(dir, "etc", "alpine-release"))
	if err != nil || string(got) != "3.21.0\n" {
		t.Fatalf("覆盖后内容不对: %q err=%v", got, err)
	}
	meta, err := readRootfsMeta(dir)
	if err != nil || meta.SHA256 != sum2 {
		t.Fatalf("覆盖后 meta 不对: %+v err=%v", meta, err)
	}
	// 旧目录搬走后不能留 `.old-*`。
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		t.Fatalf("读 rootfs 目录: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("残留中间目录: %s", e.Name())
		}
	}
}

func TestRootfsConcurrentInstall(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)

	// 先手动占住名字，模拟「第一个装到一半」。
	lock, ok := tryLockInstall(filepath.Join(s.cfg.Root, "rootfs", "alpine"))
	if !ok {
		t.Fatal("抢锁失败")
	}
	defer lock.Unlock()

	tarball, sum := writeTarGz(t, goodEntries("3.20.3\n"))
	resp, body := c.install("alpine", tarball, sum, false)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "正在安装") {
		t.Fatalf("并发同名安装应 409，实际 %d body=%s", resp.StatusCode, body)
	}
}

// ── 名称与来源校验 ──────────────────────────────────────────

func TestRootfsInvalidName(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	tarball, sum := writeTarGz(t, goodEntries("3.20.3\n"))

	for _, name := range []string{"", "../x", "a/b", "Alpine", "-abc", ".hidden", strings.Repeat("a", 33)} {
		resp, body := c.install(name, tarball, sum, false)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("name=%q 应 400，实际 %d body=%s", name, resp.StatusCode, body)
		}
	}
	assertNoResidue(t, s.cfg.Root)
}

func TestRootfsSourceValidation(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)

	// 两个来源都不给 / 都给 → 400。
	resp, _ := c.do(http.MethodPost, "/v1/rootfs", InstallRootfsRequest{Name: "alpine", SHA256: strings.Repeat("a", 64)})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("缺来源应 400，实际 %d", resp.StatusCode)
	}
	resp, _ = c.do(http.MethodPost, "/v1/rootfs", InstallRootfsRequest{
		Name: "alpine", Tarball: "/tmp/x.tgz", URL: "http://example.com/x.tgz", SHA256: strings.Repeat("a", 64),
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("来源冲突应 400，实际 %d", resp.StatusCode)
	}

	// 非 http(s) URL → 400。
	resp, body := c.do(http.MethodPost, "/v1/rootfs", InstallRootfsRequest{
		Name: "alpine", URL: "file:///etc/passwd", SHA256: strings.Repeat("a", 64),
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("file:// 应 400，实际 %d body=%s", resp.StatusCode, body)
	}

	// 不存在的 tarball → 400（不是 500）。
	resp, _ = c.do(http.MethodPost, "/v1/rootfs", InstallRootfsRequest{
		Name: "alpine", Tarball: filepath.Join(t.TempDir(), "nope.tgz"), SHA256: strings.Repeat("a", 64),
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("不存在的 tarball 应 400，实际 %d", resp.StatusCode)
	}
	assertNoResidue(t, s.cfg.Root)
}

// 列表必须跳过安装中间态目录。
func TestRootfsListSkipsHidden(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	rf := filepath.Join(s.cfg.Root, "rootfs")
	if err := os.MkdirAll(filepath.Join(rf, ".tmp-alpine-abc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rf, "debian"), 0o755); err != nil {
		t.Fatal(err)
	}
	resp, body := c.do(http.MethodGet, "/v1/rootfs", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d", resp.StatusCode)
	}
	list := decode[RootfsList](t, body)
	if len(list.Rootfs) != 1 || list.Rootfs[0].Name != "debian" {
		t.Fatalf("应只列出 debian: %+v", list.Rootfs)
	}
}

// 安装记录是 JSON，字段名必须稳定（前端/运维都按它读）。
func TestRootfsMetaJSONFields(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	tarball, sum := writeTarGz(t, goodEntries("3.20.3\n"))
	if resp, body := c.install("alpine", tarball, sum, false); resp.StatusCode != http.StatusCreated {
		t.Fatalf("安装 = %d body=%s", resp.StatusCode, body)
	}
	raw, err := os.ReadFile(filepath.Join(s.cfg.Root, "rootfs", "alpine", ".astra-rootfs.json"))
	if err != nil {
		t.Fatalf("读 meta: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("meta 不是 JSON: %v", err)
	}
	for _, k := range []string{"name", "sha256", "installedAt", "source"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("meta 缺字段 %q: %s", k, raw)
		}
	}
}
