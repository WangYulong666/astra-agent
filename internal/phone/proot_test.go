package phone

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeProot 在 <root>/proot/bin/proot 放一个能跑 --version 的脚本。
// 测试绝不依赖真 proot：验证的是「包装出来的形态」，不是 proot 本体。
func fakeProot(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "proot", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建 proot 目录: %v", err)
	}
	p := filepath.Join(dir, "proot")
	if err := os.WriteFile(p, []byte("#!/bin/sh\necho 'proot 5.4.0'\n"), 0o755); err != nil {
		t.Fatalf("写假 proot: %v", err)
	}
	return p
}

func TestValidateRuntimeNative(t *testing.T) {
	s := newTestServer(t, nil)

	if err := s.validateRuntime("", ""); err != nil {
		t.Fatalf("空 runtime 应按 native 处理: %v", err)
	}
	if err := s.validateRuntime(RuntimeNative, ""); err != nil {
		t.Fatalf("native 应通过: %v", err)
	}
	// native 下给 rootfs 不报错，只是忽略。
	if err := s.validateRuntime(RuntimeNative, "alpine"); err != nil {
		t.Fatalf("native 应忽略 rootfs: %v", err)
	}
}

func TestValidateRuntimeProotErrors(t *testing.T) {
	s := newTestServer(t, nil)

	// 1) 没给 rootfs
	err := s.validateRuntime(RuntimeProot, "")
	if err == nil || !strings.Contains(err.Error(), "rootfs") {
		t.Fatalf("缺 rootfs 应报错并提到 rootfs: %v", err)
	}

	// 2) 名字合法但没安装
	err = s.validateRuntime(RuntimeProot, "alpine")
	if err == nil || !strings.Contains(err.Error(), "未安装") {
		t.Fatalf("未安装应报错: %v", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(s.cfg.Root, "rootfs", "alpine")) {
		t.Fatalf("错误信息应给出期望路径: %v", err)
	}

	// 3) 装了 rootfs 但没有 proot
	if err := os.MkdirAll(s.rootfsPath("alpine"), 0o755); err != nil {
		t.Fatal(err)
	}
	err = s.validateRuntime(RuntimeProot, "alpine")
	if err == nil || !strings.Contains(err.Error(), "proot") {
		t.Fatalf("缺 proot 应报错: %v", err)
	}
	if !strings.Contains(err.Error(), s.prootDir()) {
		t.Fatalf("错误信息应说明 proot 该放哪: %v", err)
	}

	// 4) 放好 proot 后通过
	fakeProot(t, s.cfg.Root)
	if err := s.validateRuntime(RuntimeProot, "alpine"); err != nil {
		t.Fatalf("装好后应通过: %v", err)
	}

	// 5) 非法名字（路径穿越）直接拒
	if err := s.validateRuntime(RuntimeProot, "../etc"); err == nil {
		t.Fatal("非法 rootfs 名应被拒")
	}

	// 6) 未知 runtime 列出可选值
	err = s.validateRuntime("qemu", "")
	if err == nil || !strings.Contains(err.Error(), RuntimeNative) || !strings.Contains(err.Error(), RuntimeProot) {
		t.Fatalf("未知 runtime 应列出可选值: %v", err)
	}
}

func TestWrapCommandNative(t *testing.T) {
	s := newTestServer(t, nil)
	in := &instance{id: "m1", workspace: filepath.Join(s.cfg.Root, "m1", "workspace"), runtime: RuntimeNative}

	argv := []string{"sh", "-c", "echo hi"}
	got, env, err := s.wrapCommand(in, argv)
	if err != nil {
		t.Fatalf("native 不应报错: %v", err)
	}
	if !reflect.DeepEqual(got, argv) {
		t.Fatalf("native 必须原样返回: %v", got)
	}
	if env != nil {
		t.Fatalf("native 不应加环境变量: %v", env)
	}

	// runtime 为空也按 native 处理（老请求）。
	in.runtime = ""
	if got, env, err = s.wrapCommand(in, argv); err != nil || !reflect.DeepEqual(got, argv) || env != nil {
		t.Fatalf("空 runtime 应按 native: %v %v %v", got, env, err)
	}
}

func TestWrapCommandProot(t *testing.T) {
	s := newTestServer(t, nil)
	pb := fakeProot(t, s.cfg.Root)
	ws := filepath.Join(s.cfg.Root, "m1", "workspace")
	in := &instance{id: "m1", workspace: ws, runtime: RuntimeProot, rootfs: "alpine"}

	got, env, err := s.wrapCommand(in, []string{"sh", "-c", "uname -a"})
	if err != nil {
		t.Fatalf("包装失败: %v", err)
	}

	want := []string{
		pb,
		"-r", s.rootfsPath("alpine"),
		"-0",
		"-w", "/workspace",
		"-b", "/dev",
		"-b", "/proc",
		"-b", "/sys",
		"-b", ws + ":/workspace",
		"sh", "-c", "uname -a",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv 不符:\n got=%q\nwant=%q", got, want)
	}

	if env["PATH"] != guestPath {
		t.Fatalf("PATH 必须是 guest 的 Linux 路径（否则 ls/cat 全 not found）: %q", env["PATH"])
	}
	if env["PROOT_LOADER"] != filepath.Join(s.cfg.Root, "proot", "libexec", "proot", "loader") {
		t.Fatalf("PROOT_LOADER 不对: %q", env["PROOT_LOADER"])
	}
	if env["LD_LIBRARY_PATH"] != filepath.Join(s.cfg.Root, "proot", "lib") {
		t.Fatalf("LD_LIBRARY_PATH 不对: %q", env["LD_LIBRARY_PATH"])
	}
	wantTmp := filepath.Join(s.cfg.Root, "tmp", "m1")
	if env["PROOT_TMP_DIR"] != wantTmp {
		t.Fatalf("PROOT_TMP_DIR = %q 期望 %q", env["PROOT_TMP_DIR"], wantTmp)
	}
	if st, err := os.Stat(wantTmp); err != nil || !st.IsDir() {
		t.Fatalf("PROOT_TMP_DIR 必须已被创建: %v", err)
	}
	if env["HOME"] != "/root" {
		t.Fatalf("HOME 应为 /root: %q", env["HOME"])
	}
}

func TestWrapAgentLineProot(t *testing.T) {
	s := newTestServer(t, nil)
	pb := fakeProot(t, s.cfg.Root)
	ws := filepath.Join(s.cfg.Root, "m1", "workspace")
	in := &instance{id: "m1", workspace: ws, runtime: RuntimeProot, rootfs: "alpine"}

	line, err := s.wrapAgentLine(in, []string{"acp-shell-agent", "--verbose"})
	if err != nil {
		t.Fatalf("包装失败: %v", err)
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		t.Fatal("空命令行")
	}
	if _, err := exec.LookPath("env"); err == nil {
		// 有 env 时必须用 env 前缀注入：acp-proxy 不会替 agent 传 wrapCommand 那份环境。
		if fields[0] != "env" {
			t.Fatalf("应以 env 注入变量（否则 agent 继承 Android 的 PATH）: %q", line)
		}
		if !strings.Contains(line, "PATH="+guestPath) {
			t.Fatalf("缺 PATH: %q", line)
		}
		if !strings.Contains(line, "PROOT_LOADER=") || !strings.Contains(line, "PROOT_TMP_DIR=") {
			t.Fatalf("缺 proot 变量: %q", line)
		}
	}
	if !strings.Contains(line, pb) {
		t.Fatalf("命令行应以 proot 开头: %q", line)
	}
	if fields[len(fields)-2] != "acp-shell-agent" || fields[len(fields)-1] != "--verbose" {
		t.Fatalf("agent 参数被改动: %q", line)
	}
	if !strings.Contains(line, "-r "+s.rootfsPath("alpine")) {
		t.Fatalf("缺 -r rootfs: %q", line)
	}
	if !strings.Contains(line, ws+":/workspace") {
		t.Fatalf("缺 workspace 绑定: %q", line)
	}
}

func TestWrapAgentLineRejectsSpaces(t *testing.T) {
	s := newTestServer(t, nil)
	fakeProot(t, s.cfg.Root)
	in := &instance{
		id:        "m1",
		workspace: filepath.Join(s.cfg.Root, "has space", "workspace"),
		runtime:   RuntimeProot,
		rootfs:    "alpine",
	}
	_, err := s.wrapAgentLine(in, []string{"acp-shell-agent"})
	if err == nil {
		t.Fatal("路径含空格必须报错（acp-proxy 会静默截断）")
	}
	if !strings.Contains(err.Error(), "空白") {
		t.Fatalf("错误信息应说明空白问题: %v", err)
	}

	// 参数里带空格也一样：同样会被切分。
	in.workspace = filepath.Join(s.cfg.Root, "m1", "workspace")
	if _, err := s.wrapAgentLine(in, []string{"acp-shell-agent", "--path=/a b"}); err == nil {
		t.Fatal("参数含空格也必须报错")
	}

	// native 保持原行为：不检查空格，也不包装。
	native := &instance{id: "m2", workspace: "/tmp/a b", runtime: RuntimeNative}
	line, err := s.wrapAgentLine(native, []string{"acp-shell-agent", "--path=/a b"})
	if err != nil {
		t.Fatalf("native 不应因空格报错: %v", err)
	}
	if line != "acp-shell-agent --path=/a b" {
		t.Fatalf("native 应原样 join: %q", line)
	}
}

func TestProotDirConventions(t *testing.T) {
	s := newTestServer(t, nil)
	if got, want := s.prootDir(), filepath.Join(s.cfg.Root, "proot"); got != want {
		t.Fatalf("prootDir = %q 期望 %q", got, want)
	}
	if got, want := s.rootfsDir(), filepath.Join(s.cfg.Root, "rootfs"); got != want {
		t.Fatalf("rootfsDir = %q 期望 %q", got, want)
	}
	if got, want := s.prootBin(), filepath.Join(s.cfg.Root, "proot", "bin", "proot"); got != want {
		t.Fatalf("prootBin = %q 期望 %q", got, want)
	}
	if got, want := s.prootTmpDir("m1"), filepath.Join(s.cfg.Root, "tmp", "m1"); got != want {
		t.Fatalf("prootTmpDir = %q 期望 %q", got, want)
	}
}

// GET /v1/rootfs 里 proot 可用性必须是「实测」，不是看目录是否存在。
func TestRootfsListReportsProot(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	fakeProot(t, s.cfg.Root)

	_, body := c.do(http.MethodGet, "/v1/rootfs", nil)
	list := decode[RootfsList](t, body)
	if !list.ProotAvailable {
		t.Fatalf("假 proot 能跑 --version，应报可用: %+v", list)
	}
	if !strings.Contains(list.ProotVersion, "5.4.0") {
		t.Fatalf("版本应来自实测输出: %q", list.ProotVersion)
	}

	// 换成不可执行的 proot：可用性必须翻转，并给出原因。
	p := filepath.Join(s.cfg.Root, "proot", "bin", "proot")
	if err := os.WriteFile(p, []byte("not exec"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, body = c.do(http.MethodGet, "/v1/rootfs", nil)
	list = decode[RootfsList](t, body)
	if list.ProotAvailable || list.Reason == "" {
		t.Fatalf("不可执行的 proot 应报不可用并给原因: %+v", list)
	}
}
