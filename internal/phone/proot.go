package phone

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// proot 运行时档。
//
// 路径全部由 Root 推导，不新增 Config 字段：proot 与 machine 的 workspace 在同一个
// App 私有目录里（必须 ext4、必须可执行），多开三个开关只会让「配了一个、忘了另一个」
// 变成新的故障源。
//
//	<Root>/proot/bin/proot                 可执行
//	<Root>/proot/libexec/proot/loader      proot 的 loader（PROOT_LOADER）
//	<Root>/proot/lib/*.so                  依赖库（LD_LIBRARY_PATH）
//	<Root>/rootfs/<name>/                  伪装成 / 的发行版根
const guestPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

func (s *Server) prootDir() string {
	if d := strings.TrimSpace(s.cfg.ProotDir); d != "" {
		return d
	}
	return filepath.Join(s.cfg.Root, "proot")
}

func (s *Server) prootBin() string { return filepath.Join(s.prootDir(), "bin", "proot") }

func (s *Server) prootLoader() string {
	return filepath.Join(s.prootDir(), "libexec", "proot", "loader")
}

func (s *Server) rootfsDir() string { return filepath.Join(s.cfg.Root, "rootfs") }

func (s *Server) rootfsPath(name string) string {
	return filepath.Join(s.rootfsDir(), name)
}

// prootTmpDir 是 proot 解压 loader / 临时链接的目录。按 machine 分，
// 避免两台 machine 同时启动时互相清对方的临时文件。
func (s *Server) prootTmpDir(id string) string {
	return filepath.Join(s.cfg.Root, "tmp", id)
}

// validateRuntime 在 Create 时校验 runtime/rootfs 组合。
// 错误信息是直接给用户看的：说清缺什么、该放哪，而不是抛一个 stat 的 errno。
func (s *Server) validateRuntime(runtime, rootfs string) error {
	switch runtime {
	case "", RuntimeNative:
		// native 忽略 rootfs：历史请求带上了也不该因此失败。
		return nil

	case RuntimeProot:
		if rootfs == "" {
			return fmt.Errorf("proot 档必须指定 rootfs：请先在 %s 下安装发行版（POST %s），再在请求里带上 rootfs 名称", s.rootfsDir(), PathRootfs)
		}
		if err := validateRootfsName(rootfs); err != nil {
			return err
		}
		dir := s.rootfsPath(rootfs)
		st, err := os.Stat(dir)
		if err != nil || !st.IsDir() {
			installed := s.installedRootfsNames()
			hint := "还没有安装任何发行版"
			if len(installed) > 0 {
				hint = "已安装：" + strings.Join(installed, "、")
			}
			return fmt.Errorf("rootfs %q 未安装：找不到目录 %s（%s；用 POST %s 安装）", rootfs, dir, hint, PathRootfs)
		}
		if err := executableFile(s.prootBin()); err != nil {
			return fmt.Errorf("proot 不可用：%s %s。请把 proot 放到 %s，目录结构为 bin/proot、libexec/proot/loader、lib/*.so", s.prootBin(), describeExecErr(err), s.prootDir())
		}
		return nil

	default:
		return fmt.Errorf("不支持的 runtime %q：可选 %s（直接跑 Android 内核上的二进制）或 %s（跑发行版 rootfs）", runtime, RuntimeNative, RuntimeProot)
	}
}

// wrapCommand 把一条 guest 命令包装成宿主可执行的形式，并给出额外环境变量。
func (s *Server) wrapCommand(in *instance, argv []string) ([]string, map[string]string, error) {
	s.mu.Lock()
	runtime, rootfs, workspace, id := in.runtime, in.rootfs, in.workspace, in.id
	s.mu.Unlock()

	if runtime == "" || runtime == RuntimeNative {
		return argv, nil, nil
	}
	if runtime != RuntimeProot {
		return nil, nil, fmt.Errorf("不支持的 runtime %q", runtime)
	}
	if len(argv) == 0 {
		return nil, nil, fmt.Errorf("命令不能为空")
	}
	if err := s.ensureProotTmp(id); err != nil {
		return nil, nil, err
	}
	return s.prootArgv(rootfs, workspace, argv), s.prootEnv(id), nil
}

// wrapAgentLine 给 acp-proxy 的 -agent 参数（按空白切分，不认引号）。
//
// 环境变量必须显式带上：server.go 拉起 acp-proxy 时用的是宿主环境，不会走
// wrapCommand 那份 extraEnv，所以 agent 这一路只能在命令行里用 env 注入。
// 不设 PATH 的话 guest 会继承 Android 的 /product/bin:/system/bin，ls/cat 全 not found。
func (s *Server) wrapAgentLine(in *instance, argv []string) (string, error) {
	s.mu.Lock()
	runtime, rootfs, workspace, id := in.runtime, in.rootfs, in.workspace, in.id
	s.mu.Unlock()

	if runtime == "" || runtime == RuntimeNative {
		return strings.Join(argv, " "), nil
	}
	if runtime != RuntimeProot {
		return "", fmt.Errorf("不支持的 runtime %q", runtime)
	}
	if len(argv) == 0 {
		return "", fmt.Errorf("agent 命令不能为空")
	}
	if err := s.ensureProotTmp(id); err != nil {
		return "", err
	}

	// agent 二进制在**宿主**上（如 /data/local/tmp/phone/acp-shell-agent），
	// 切到 proot 的 rootfs 之后根本看不见——实测报 `not found (root=...)`。
	// 把它所在目录只读 bind 进 guest，并把 argv[0] 改写成 guest 路径。
	guestArgv := append([]string(nil), argv...)
	bindHost, bindGuest := "", ""
	if p := guestArgv[0]; filepath.IsAbs(p) {
		if _, err := os.Stat(p); err == nil {
			bindHost = filepath.Dir(p)
			bindGuest = "/.astra/bin"
			guestArgv[0] = bindGuest + "/" + filepath.Base(p)
		}
	}
	line := s.prootArgv(rootfs, workspace, guestArgv)
	if bindHost != "" {
		// **插到命令之前**：proot 的选项必须全部出现在 guest 命令前面，
		// 直接 append 会变成 `proot ... /.astra/bin/agent -b /host:/.astra/bin`，
		// 那个 -b 就被当成 agent 的参数了（实测踩过）。
		at := len(line) - len(guestArgv)
		opts := []string{"-b", bindHost + ":" + bindGuest}
		line = append(line[:at], append(opts, line[at:]...)...)
	}
	for _, a := range line {
		if strings.ContainsAny(a, " \t\n") {
			// 静默截断会表现成「agent 起不来」的玄学问题，宁可现在就拒绝。
			return "", fmt.Errorf("proot 档的命令行不能含空白（acp-proxy 按空白切分且不认引号）：%q", a)
		}
	}
	env := s.prootEnv(id)
	if _, err := exec.LookPath("env"); err != nil {
		// 没有 env 就直接返回包装后的命令：proot 默认按自身位置找 loader，
		// PATH 会不理想，但至少命令行语义正确，错误也更容易定位。
		return strings.Join(line, " "), nil
	}
	out := make([]string, 0, len(env)+len(line)+1)
	out = append(out, "env")
	out = append(out, envList(env)...)
	out = append(out, line...)
	return strings.Join(out, " "), nil
}

// prootArgv 是唯一一处拼 proot 参数的地方，exec 与 agent 两条路必须完全一致。
func (s *Server) prootArgv(rootfs, workspace string, argv []string) []string {
	head := []string{
		s.prootBin(),
		"-r", s.rootfsPath(rootfs),
		"-0",
		"-w", "/workspace",
		"-b", "/dev",
		"-b", "/proc",
		"-b", "/sys",
		"-b", workspace + ":/workspace",
	}
	return append(head, argv...)
}

func (s *Server) prootEnv(id string) map[string]string {
	return map[string]string{
		"LD_LIBRARY_PATH": filepath.Join(s.prootDir(), "lib"),
		"PROOT_LOADER":    s.prootLoader(),
		"PROOT_TMP_DIR":   s.prootTmpDir(id),
		"PATH":            guestPath,
		"HOME":            "/root",
	}
}

func (s *Server) ensureProotTmp(id string) error {
	dir := s.prootTmpDir(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建 proot 临时目录失败: %w", err)
	}
	return nil
}

// envList 固定顺序，测试与日志才不会因为 map 遍历顺序抖动。
func envList(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

// installedRootfsNames 供「未安装」错误里给出可选值。
func (s *Server) installedRootfsNames() []string {
	entries, err := os.ReadDir(s.rootfsDir())
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !e.IsDir() {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// executableFile 判断「存在 + 不是目录 + 有执行位」。
func executableFile(p string) error {
	st, err := os.Stat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return os.ErrNotExist
		}
		return err
	}
	if st.IsDir() {
		return errIsDir
	}
	if st.Mode()&0o111 == 0 {
		return errNotExecutable
	}
	return nil
}

var (
	errIsDir         = fmt.Errorf("是目录不是可执行文件")
	errNotExecutable = fmt.Errorf("没有执行权限")
)

func describeExecErr(err error) string {
	switch err {
	case os.ErrNotExist:
		return "不存在"
	case errIsDir:
		return "是目录不是可执行文件"
	case errNotExecutable:
		return "存在但没有执行权限"
	default:
		return "无法使用: " + err.Error()
	}
}
