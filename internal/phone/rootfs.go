package phone

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// rootfs 管理（proot 档的安装与列表）。
//
// 一个 rootfs 会被当成 guest 的 `/`，所以安装过程的两条红线：
//  1. 必须校验 sha256——否则等于把自己手机的根目录交给网络；
//  2. 解压必须拒绝绝对路径、`..`、以及能穿出目标目录的符号链接。
const (
	rootfsMetaFile    = ".astra-rootfs.json"
	maxRootfsDownload = int64(1) << 30 // 1GiB，与设计文档的下载上限一致
	maxRootfsExtract  = int64(8) << 30 // 8GiB，解开后的上限（ext4 上 Alpine 才 ~10MB）
	rootfsMetaMaxRead = 64 << 10
)

// rootfs 名字只允许小写，且必须是单个路径分量：`../x`、`a/b`、`A` 都在这里被挡掉。
var rootfsNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

func validateRootfsName(name string) error {
	if name == "" {
		return fmt.Errorf("rootfs 名称不能为空（只允许 a-z、0-9、点、下划线、短横线，最长 32）")
	}
	if !rootfsNamePattern.MatchString(name) {
		return fmt.Errorf("rootfs 名称 %q 非法：只允许小写字母、数字、点、下划线、短横线，且以字母或数字开头，最长 32", name)
	}
	return nil
}

// rootfsMeta 是与 rootfs 一起落盘的安装记录，列表时读它拿 sha256。
type rootfsMeta struct {
	Name        string    `json:"name"`
	SHA256      string    `json:"sha256"`
	InstalledAt time.Time `json:"installedAt"`
	Source      string    `json:"source,omitempty"`
}

// ── 并发安装互斥 ─────────────────────────────────────────────
//
// Server 结构体在 server.go（本轮禁改），没法挂字段，所以锁放在包级。
// key 用最终目标目录（已含 Root），不同 harness 实例之间不会互相卡住。
var (
	installLocksMu sync.Mutex
	installLocks   = map[string]*sync.Mutex{}
)

// tryLockInstall 非阻塞抢锁：抢不到说明同名正在装，调用方直接 409，不必排队等。
func tryLockInstall(key string) (*sync.Mutex, bool) {
	installLocksMu.Lock()
	m := installLocks[key]
	if m == nil {
		m = &sync.Mutex{}
		installLocks[key] = m
	}
	installLocksMu.Unlock()
	return m, m.TryLock()
}

// ── 列表 ────────────────────────────────────────────────────

func (s *Server) handleRootfsList(w http.ResponseWriter, _ *http.Request) {
	list := RootfsList{
		Rootfs:    s.listRootfs(),
		RootfsDir: s.rootfsDir(),
	}
	ver, err := s.prootVersion()
	if err != nil {
		list.Reason = err.Error()
	} else {
		list.ProotAvailable = true
		list.ProotVersion = ver
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) listRootfs() []RootfsInfo {
	dir := s.rootfsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		// 没装任何东西时目录不存在是正常状态，不是错误。
		return []RootfsInfo{}
	}
	out := make([]RootfsInfo, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		// `.tmp-*` / `.old-*` 是安装中间态，绝不能出现在列表里。
		if strings.HasPrefix(name, ".") || !e.IsDir() {
			continue
		}
		p := filepath.Join(dir, name)
		info := RootfsInfo{Name: name, Path: p}
		if st, err := os.Stat(p); err == nil {
			info.InstalledAt = st.ModTime().UTC()
		}
		info.Bytes = dirSize(p)
		if meta, err := readRootfsMeta(p); err == nil {
			info.SHA256 = meta.SHA256
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Server) prootVersion() (string, error) {
	bin := s.prootBin()
	if err := executableFile(bin); err != nil {
		return "", fmt.Errorf("proot 不可用：%s %s。请把 proot 放到 %s（需要 bin/proot、libexec/proot/loader、lib/*.so）", bin, describeExecErr(err), s.prootDir())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	// Termux 版 proot 动态链接 libtalloc/libandroid-shmem，脱离 Termux 目录结构时
	// 不带 LD_LIBRARY_PATH 会直接 "library not found"，表现为「proot 存在但无法执行」。
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+filepath.Join(s.prootDir(), "lib"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("proot 存在但无法执行：%v（输出：%s）", err, strings.TrimSpace(string(out)))
	}
	// proot 的 --version 会先打一段 ASCII banner。取第一行会拿到 "_____ _____"，
	// 对用户毫无意义；优先挑含 "proot" 的那行，找不到再退化成第一行。
	// 优先取带版本号的（如 "proot v5.1.107"）；banner 和 issue 链接都不是版本。
	line := ""
	fallback := ""
	for _, l := range strings.Split(string(out), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if fallback == "" && strings.Contains(strings.ToLower(l), "proot") {
			fallback = l
		}
		if prootVersionRE.MatchString(l) {
			line = l
			break
		}
	}
	if line == "" {
		line = fallback
	}
	if line == "" {
		if i := strings.IndexByte(strings.TrimSpace(string(out)), '\n'); i >= 0 {
			line = strings.TrimSpace(string(out)[:i])
		} else {
			line = strings.TrimSpace(string(out))
		}
	}
	if line == "" {
		line = "unknown"
	}
	return line, nil
}

func readRootfsMeta(dir string) (rootfsMeta, error) {
	var m rootfsMeta
	f, err := os.Open(filepath.Join(dir, rootfsMetaFile))
	if err != nil {
		return m, err
	}
	defer f.Close()
	if err := json.NewDecoder(io.LimitReader(f, rootfsMetaMaxRead)).Decode(&m); err != nil {
		return m, err
	}
	return m, nil
}

func writeRootfsMeta(dir string, m rootfsMeta) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(dir, rootfsMetaFile), data, 0o644)
}

func dirSize(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// ── 安装 ────────────────────────────────────────────────────

func (s *Server) handleRootfsInstall(w http.ResponseWriter, r *http.Request) {
	var req InstallRootfsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if err := validateRootfsName(req.Name); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	sum := strings.ToLower(strings.TrimSpace(req.SHA256))
	if sum == "" {
		writeErr(w, http.StatusBadRequest, "必须提供 sha256：rootfs 会被当成 / 使用，不校验等于把手机交给网络")
		return
	}
	if !isHexSHA256(sum) {
		writeErr(w, http.StatusBadRequest, "sha256 格式不对：需要 64 个十六进制字符")
		return
	}
	hasTarball := strings.TrimSpace(req.Tarball) != ""
	hasURL := strings.TrimSpace(req.URL) != ""
	if hasTarball == hasURL {
		writeErr(w, http.StatusBadRequest, "tarball 与 url 必须二选一：本机包用 tarball，交给 harness 下载用 url")
		return
	}

	dest := s.rootfsPath(req.Name)
	lock, ok := tryLockInstall(dest)
	if !ok {
		writeErr(w, http.StatusConflict, fmt.Sprintf("rootfs %q 正在安装中，请等它结束；并发安装同一个名字会互相覆盖", req.Name))
		return
	}
	defer lock.Unlock()

	if st, err := os.Stat(dest); err == nil {
		if !st.IsDir() {
			writeErr(w, http.StatusConflict, fmt.Sprintf("%s 已存在且不是目录，无法安装到这里", dest))
			return
		}
		if !req.Force {
			writeErr(w, http.StatusConflict, fmt.Sprintf("rootfs %q 已安装；要覆盖请加 force=true", req.Name))
			return
		}
	}

	if err := os.MkdirAll(s.rootfsDir(), 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "创建 rootfs 目录失败: "+err.Error())
		return
	}

	archPath, source, got, err := s.fetchRootfsSource(r.Context(), req)
	if err != nil {
		var bad *badInstallError
		if errors.As(err, &bad) {
			writeErr(w, http.StatusBadRequest, bad.Error())
		} else {
			writeErr(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	defer os.Remove(archPath)

	// 先校验、后解压：绝不把未校验的包写进最终目录（解压本身有 I/O 代价，
	// 但更主要的是「错误数据不落地」比省一次扫描重要）。
	if got != sum {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("sha256 校验失败：期望 %s，实际 %s；未做任何安装", sum, got))
		return
	}

	tmp, err := os.MkdirTemp(s.rootfsDir(), ".tmp-"+req.Name+"-")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "创建临时目录失败: "+err.Error())
		return
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(tmp)
		}
	}()

	if _, err := extractRootfs(archPath, tmp); err != nil {
		writeErr(w, http.StatusBadRequest, "解压 rootfs 失败: "+err.Error())
		return
	}

	now := time.Now().UTC()
	meta := rootfsMeta{Name: req.Name, SHA256: got, InstalledAt: now, Source: source}
	if err := writeRootfsMeta(tmp, meta); err != nil {
		writeErr(w, http.StatusInternalServerError, "写安装记录失败: "+err.Error())
		return
	}

	if err := s.commitRootfs(tmp, dest); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	keep = true
	// 目录 mtime 被解压过程改过，落位后校正成安装完成时间——列表的 InstalledAt 才有意义。
	_ = os.Chtimes(dest, now, now)

	writeJSON(w, http.StatusCreated, RootfsInfo{
		Name:        req.Name,
		Path:        dest,
		Bytes:       dirSize(dest),
		InstalledAt: now,
		SHA256:      got,
	})
}

// commitRootfs 把装好的临时目录原子地放到最终位置。
// force 覆盖时 Unix 的 rename 不能盖住非空目录，所以先挪开旧的、再落新的，
// 失败则把旧的挪回来——任何时刻 <rootfs>/<name> 要么是完整旧版、要么是完整新版。
func (s *Server) commitRootfs(tmp, dest string) error {
	old := ""
	if _, err := os.Lstat(dest); err == nil {
		old = filepath.Join(s.rootfsDir(), fmt.Sprintf(".old-%s-%s", filepath.Base(dest), randomSuffix()))
		if err := os.Rename(dest, old); err != nil {
			return fmt.Errorf("挪开旧 rootfs 失败: %w", err)
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		if old != "" {
			_ = os.Rename(old, dest)
		}
		return fmt.Errorf("rootfs 落位失败: %w", err)
	}
	if old != "" {
		_ = os.RemoveAll(old)
	}
	return nil
}

// badInstallError 是「用户输入有问题」的安装错误（400），与网络/IO（502）区分开。
type badInstallError struct{ msg string }

func (e *badInstallError) Error() string { return e.msg }

func badInstall(format string, args ...any) error {
	return &badInstallError{msg: fmt.Sprintf(format, args...)}
}

// fetchRootfsSource 把包落到本地临时文件，同时算 sha256、执行 1GiB 上限。
func (s *Server) fetchRootfsSource(ctx context.Context, req InstallRootfsRequest) (path, source, sum string, err error) {
	var rc io.ReadCloser
	if strings.TrimSpace(req.Tarball) != "" {
		p := strings.TrimSpace(req.Tarball)
		f, err := os.Open(p)
		if err != nil {
			return "", "", "", badInstall("打开 tarball %s 失败: %v", p, err)
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return "", "", "", badInstall("读取 tarball %s 失败: %v", p, err)
		}
		if st.IsDir() {
			f.Close()
			return "", "", "", badInstall("tarball %s 是目录，需要 .tar.gz 文件", p)
		}
		if st.Size() > maxRootfsDownload {
			f.Close()
			return "", "", "", badInstall("rootfs 包 %.0f MiB 超过 %d MiB 上限", float64(st.Size())/(1<<20), maxRootfsDownload>>20)
		}
		rc = f
		source = "file:" + p
	} else {
		u, perr := url.Parse(strings.TrimSpace(req.URL))
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return "", "", "", badInstall("url 必须是 http 或 https 地址: %q", req.URL)
		}
		httpReq, perr := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
		if perr != nil {
			return "", "", "", badInstall("构造下载请求失败: %v", perr)
		}
		resp, derr := rootfsHTTPClient.Do(httpReq)
		if derr != nil {
			return "", "", "", fmt.Errorf("下载 %s 失败: %w", req.URL, derr)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return "", "", "", fmt.Errorf("下载 %s 失败: HTTP %d", req.URL, resp.StatusCode)
		}
		if resp.ContentLength > maxRootfsDownload {
			resp.Body.Close()
			return "", "", "", badInstall("rootfs 包 %.0f MiB 超过 %d MiB 上限", float64(resp.ContentLength)/(1<<20), maxRootfsDownload>>20)
		}
		rc = resp.Body
		source = req.URL
	}
	defer rc.Close()

	f, err := os.CreateTemp(s.rootfsDir(), ".src-")
	if err != nil {
		return "", "", "", fmt.Errorf("创建临时文件失败: %w", err)
	}
	name := f.Name()
	h := sha256.New()
	limited := &cappedReader{r: rc, remaining: maxRootfsDownload}
	n, copyErr := io.Copy(io.MultiWriter(f, h), limited)
	closeErr := f.Close()

	if limited.exceeded {
		_ = os.Remove(name)
		return "", "", "", badInstall("rootfs 包超过 %d MiB 上限，已中止", maxRootfsDownload>>20)
	}
	if copyErr != nil {
		_ = os.Remove(name)
		return "", "", "", fmt.Errorf("读取 rootfs 包失败: %w", copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(name)
		return "", "", "", fmt.Errorf("写临时文件失败: %w", closeErr)
	}
	if n == 0 {
		_ = os.Remove(name)
		return "", "", "", badInstall("rootfs 包是空的")
	}
	return name, source, hex.EncodeToString(h.Sum(nil)), nil
}

var rootfsHTTPClient = &http.Client{}

// cappedReader 读满 limit 后报错，而不是安静截断——截断的 tar 会被当成「解压失败」，
// 错误信息会指向 gzip 而不是「你下多了」。
type cappedReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (c *cappedReader) Read(p []byte) (int, error) {
	if c.remaining <= 0 {
		c.exceeded = true
		return 0, errors.New("超过大小上限")
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	return n, err
}

// ── 解压 ────────────────────────────────────────────────────

type extractStats struct {
	Files   int
	Devices int   // 跳过的字符/块设备条目数
	Bytes   int64 // 常规文件字节数，用于 8GiB 上限
}

// extractRootfs 把 tar(.gz) 解到 dest。只接受普通文件、目录、符号链接、硬链接；
// 设备节点跳过并计数，其他特殊文件（fifo / socket）直接拒绝。
func extractRootfs(archPath, dest string) (extractStats, error) {
	f, err := os.Open(archPath)
	if err != nil {
		return extractStats{}, err
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64<<10)
	var r io.Reader = br
	if magic, err := br.Peek(2); err == nil && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return extractStats{}, fmt.Errorf("不是合法的 gzip 文件: %w", err)
		}
		defer zr.Close()
		r = zr
	}

	tr := tar.NewReader(r)
	var stats extractStats
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, fmt.Errorf("读取 tar 失败: %w", err)
		}
		if hdr.Name == "" {
			continue
		}
		rel, err := safeTarPath(hdr.Name)
		if err != nil {
			// `./` 与 `.` 是「根目录本身」，alpine minirootfs 的第一个条目就是它。
			// 这不是攻击，跳过即可——否则一个合法发行版包会被整包拒绝（实测踩过）。
			if errors.Is(err, errEmptyTarPath) {
				continue
			}
			return stats, fmt.Errorf("拒绝条目 %q: %w", hdr.Name, err)
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		if !withinDir(dest, target) {
			return stats, fmt.Errorf("拒绝条目 %q: 解析后越出 rootfs 根目录", hdr.Name)
		}
		// 任何写入之前先确认父路径上没有已存在的符号链接——否则一个
		// `etc -> /data` 的链接就能让后续的 `etc/passwd` 写到宿主上。
		if err := ensureNoSymlinkParents(dest, rel); err != nil {
			return stats, fmt.Errorf("拒绝条目 %q: %w", hdr.Name, err)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, dirPerm(hdr.Mode)); err != nil {
				return stats, fmt.Errorf("创建目录 %q 失败: %w", hdr.Name, err)
			}

		case tar.TypeReg, tar.TypeRegA, tar.TypeGNUSparse:
			if stats.Bytes+hdr.Size > maxRootfsExtract {
				return stats, fmt.Errorf("解压后超过 %d GiB 上限，已中止", maxRootfsExtract>>30)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return stats, fmt.Errorf("创建 %q 的父目录失败: %w", hdr.Name, err)
			}
			_ = os.Remove(target) // 重复条目后写覆盖前写
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, filePerm(hdr.Mode))
			if err != nil {
				return stats, fmt.Errorf("创建 %q 失败: %w", hdr.Name, err)
			}
			n, err := io.Copy(out, tr)
			cerr := out.Close()
			if err != nil {
				return stats, fmt.Errorf("写入 %q 失败: %w", hdr.Name, err)
			}
			if cerr != nil {
				return stats, fmt.Errorf("收尾 %q 失败: %w", hdr.Name, cerr)
			}
			if n != hdr.Size {
				return stats, fmt.Errorf("条目 %q 内容不完整: 期望 %d 字节，实际 %d", hdr.Name, hdr.Size, n)
			}
			stats.Files++
			stats.Bytes += n

		case tar.TypeSymlink:
			if err := checkSymlink(rel, hdr.Linkname); err != nil {
				return stats, fmt.Errorf("拒绝符号链接 %q -> %q: %w", hdr.Name, hdr.Linkname, err)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return stats, fmt.Errorf("创建 %q 的父目录失败: %w", hdr.Name, err)
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return stats, fmt.Errorf("创建符号链接 %q 失败: %w", hdr.Name, err)
			}

		case tar.TypeLink:
			linkRel, err := safeTarPath(hdr.Linkname)
			if err != nil {
				return stats, fmt.Errorf("拒绝硬链接 %q -> %q: %w", hdr.Name, hdr.Linkname, err)
			}
			linkTarget := filepath.Join(dest, filepath.FromSlash(linkRel))
			if !withinDir(dest, linkTarget) {
				return stats, fmt.Errorf("拒绝硬链接 %q: 目标越出 rootfs 根目录", hdr.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return stats, fmt.Errorf("创建 %q 的父目录失败: %w", hdr.Name, err)
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return stats, fmt.Errorf("创建硬链接 %q 失败: %w", hdr.Name, err)
			}

		case tar.TypeChar, tar.TypeBlock:
			// 没有 root 建不了设备节点，建了也不该在这里。跳过并计数。
			stats.Devices++

		case tar.TypeFifo:
			return stats, fmt.Errorf("拒绝条目 %q: 不支持的特殊文件（fifo）", hdr.Name)

		default:
			// xattrs / 全局头等：对 rootfs 内容没有意义，跳过。
			continue
		}
	}
	return stats, nil
}

// safeTarPath 返回用 `/` 分隔的干净相对路径；绝对路径与含 `..` 的路径一律拒绝。
var prootVersionRE = regexp.MustCompile(`\d+\.\d+`)

// errEmptyTarPath 表示条目就是根目录本身（"./"），调用方应跳过而不是报错。
var errEmptyTarPath = errors.New("路径为空")

func safeTarPath(name string) (string, error) {
	if strings.ContainsRune(name, 0) {
		return "", errors.New("路径含 NUL")
	}
	if path.IsAbs(name) || filepath.IsAbs(name) {
		return "", errors.New("绝对路径")
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return "", errors.New("含 .. 路径分量")
		}
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", errEmptyTarPath
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("越出根目录")
	}
	return clean, nil
}

// checkSymlink 允许 guest 绝对路径（rootfs 里的 /bin/sh 本来就指向 /bin/busybox，
// proot 会把它翻译到 rootfs 内），但相对链接不能穿出 rootfs。
func checkSymlink(name, link string) error {
	if link == "" {
		return errors.New("目标为空")
	}
	if strings.ContainsRune(link, 0) {
		return errors.New("目标含 NUL")
	}
	if path.IsAbs(link) {
		return nil
	}
	resolved := path.Clean(path.Join(path.Dir(name), link))
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return errors.New("相对目标越出 rootfs 根目录")
	}
	return nil
}

// ensureNoSymlinkParents 检查 rel 的每一级父目录（不含自身）都不是符号链接。
func ensureNoSymlinkParents(dest, rel string) error {
	segs := strings.Split(rel, "/")
	if len(segs) <= 1 {
		return nil
	}
	cur := dest
	for _, seg := range segs[:len(segs)-1] {
		cur = filepath.Join(cur, seg)
		st, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return nil // 后面会 MkdirAll 建出来，不会跟随任何链接
			}
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("父路径 %q 是符号链接", strings.TrimPrefix(cur, dest+string(filepath.Separator)))
		}
		if !st.IsDir() {
			return fmt.Errorf("父路径 %q 不是目录", strings.TrimPrefix(cur, dest+string(filepath.Separator)))
		}
	}
	return nil
}

func withinDir(dest, target string) bool {
	rel, err := filepath.Rel(dest, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func dirPerm(mode int64) os.FileMode {
	perm := os.FileMode(mode).Perm()
	if perm&0o700 != 0o700 {
		perm |= 0o700 // 保证自己能进得去，否则后续条目全写失败
	}
	return perm
}

func filePerm(mode int64) os.FileMode {
	perm := os.FileMode(mode).Perm()
	if perm&0o600 != 0o600 {
		perm |= 0o600
	}
	return perm
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func randomSuffix() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
