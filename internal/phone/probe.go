package phone

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// probeExecTimeout 是单条探测命令的窗口。getprop / uname / pm 都是毫秒级，
// 3s 足够，卡住时也不能把 /v1/probe 拖死。
const probeExecTimeout = 3 * time.Second

// probe 是探测入口。不能叫 Probe() —— 那是协议里的类型名，包内不允许同名函数。
func (s *Server) probe() Probe { return detect(s.cfg.Root, s.cfg.Version) }

// detect 是唯一的事实来源。原则：报得出的才报，报不出就留零值 + Reason。
func detect(root, version string) Probe {
	p := Probe{
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		CPUs:          runtime.NumCPU(),
		WorkspaceRoot: root,
		Version:       version,
	}
	p.Kernel = strings.TrimSpace(runProbe("uname", "-r"))
	p.AndroidAPI = atoiSafe(runProbe("getprop", "ro.build.version.sdk"))
	p.ABI = strings.TrimSpace(runProbe("getprop", "ro.product.cpu.abi"))
	p.Root = os.Geteuid() == 0
	p.MemMB = memTotalMB()

	// AVF 只认「系统声明 + pm 真的列出来」两件事同时成立。
	// pm 不可用（桌面端）时如实留 false，不做「API>=34 应该就有」的推断。
	if p.AndroidAPI >= 34 {
		if out, err := runProbeErr("pm", "list", "features"); err == nil {
			p.AVF = strings.Contains(out, "android.software.virtualization_framework")
		}
	}

	p.ExecDirs = probeExecDirs(root)
	p.Proot = probeProot(root)
	p.Warnings = buildWarnings(p)
	return p
}

// probeExecDirs 对每个候选目录做真实 exec 测试，而不是查挂载参数。
// noexec、SELinux 拦截、目录不可写这些失败方式各不相同，只有真跑才作数。
func probeExecDirs(root string) []ExecProbe {
	type cand struct {
		dir  string
		make bool // 需要时可创建（App 私有目录 / tmp）
	}
	cands := []cand{{dir: root, make: true}, {dir: os.TempDir(), make: true}}
	for _, d := range []string{"/data/local/tmp", "/sdcard"} {
		// 只有存在才测：不存在的目录报 OK=false 是噪声，不是证据。
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			cands = append(cands, cand{dir: d})
		}
	}

	src := execProbeSources()
	out := make([]ExecProbe, 0, len(cands))
	for _, c := range cands {
		ep := ExecProbe{Dir: c.dir}
		if c.make {
			if err := os.MkdirAll(c.dir, 0o755); err != nil {
				ep.Err = "目录不可创建: " + err.Error()
				out = append(out, ep)
				continue
			}
		}
		if len(src) == 0 {
			ep.Err = "找不到可复制的可执行文件"
			out = append(out, ep)
			continue
		}
		var lastErr error
		ok := false
		for _, s := range src {
			dst := filepath.Join(c.dir, ".astra-execprobe")
			if err := copyExecutable(s, dst); err != nil {
				lastErr = fmt.Errorf("复制 %s 失败: %w", s, err)
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), probeExecTimeout)
			lastErr = exec.CommandContext(ctx, dst, "-c", "true").Run()
			cancel()
			_ = os.Remove(dst)
			if lastErr == nil {
				ok = true
				break
			}
		}
		ep.OK = ok
		if !ok && lastErr != nil {
			ep.Err = lastErr.Error()
		}
		out = append(out, ep)
	}
	return out
}

// probeProot 查 proot 是否存在且真的能跑。先看 harness 约定目录
// <root>/proot/bin/proot（proot 档唯一认可的位置），再退回 PATH。
// Distros 从 <root>/rootfs/* 目录名推断，跳过安装中间态。
func probeProot(root string) ProotInfo {
	info := ProotInfo{}
	bin := filepath.Join(root, "proot", "bin", "proot")
	if st, err := os.Stat(bin); err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		bin = ""
		if p, err := exec.LookPath("proot"); err == nil {
			bin = p
		}
	}
	if bin != "" {
		info.Path = bin
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, bin, "--version")
		if _, err := c.CombinedOutput(); err == nil {
			info.Available = true
		} else {
			info.Reason = "proot 存在但无法执行: " + err.Error()
		}
	} else {
		info.Reason = "找不到 proot：既没有 " + filepath.Join(root, "proot", "bin", "proot") + "，PATH 里也没有"
	}

	rf := filepath.Join(root, "rootfs")
	if entries, err := os.ReadDir(rf); err == nil {
		for _, e := range entries {
			// `.tmp-*` / `.old-*` 是安装中间态，不是可用的发行版。
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				info.Distros = append(info.Distros, e.Name())
			}
		}
	}
	return info
}

func buildWarnings(p Probe) []string {
	var ws []string
	sdcard := false
	anyOK := false
	for _, e := range p.ExecDirs {
		if e.OK {
			anyOK = true
		}
		if e.Dir == "/sdcard" && !e.OK {
			sdcard = true
		}
	}
	if sdcard {
		ws = append(ws, "共享存储不可执行，rootfs 必须放在 App 私有目录")
	}
	if len(p.ExecDirs) > 0 && !anyOK {
		ws = append(ws, "没有任何候选目录可以执行文件，agent 无法在手机上启动")
	}
	return ws
}

// execProbeSources 返回一串可复制的候选可执行文件，按优先级排列。
//
// 首选 sh，但 macOS 上 /bin/sh 是 arm64e 平台签名，复制到别处执行会被内核
// 直接 SIGKILL（实测 exit=137），所以必须留一个「肯定能跑」的兜底。
// /usr/bin/true 是纯 Mach-O，复制后能跑，且忽略多余的 "-c true" 参数。
func execProbeSources() []string {
	cands := []string{
		"/system/bin/sh",
		"/bin/sh",
		"/usr/bin/sh",
		"/usr/bin/true",
		"/bin/true",
	}
	if self, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(self), "sh"), filepath.Join(filepath.Dir(self), "true"))
	}
	seen := make(map[string]bool, len(cands))
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		if seen[c] {
			continue
		}
		seen[c] = true
		if st, err := os.Stat(c); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			out = append(out, c)
		}
	}
	return out
}

func copyExecutable(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	// 直接 0700 落地：先写后 chmod 会有一个「同目录可读」的窗口。
	if err := os.WriteFile(dst, data, 0o700); err != nil {
		return err
	}
	return os.Chmod(dst, 0o700)
}

func memTotalMB() int64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return kb / 1024
	}
	return 0
}

func runProbe(name string, args ...string) string {
	out, _ := runProbeErr(name, args...)
	return strings.TrimSpace(out)
}

func runProbeErr(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), probeExecTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return string(out), err
	}
	return string(out), nil
}

func atoiSafe(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		// getprop 有时带后缀（如 "34\n"），Fields 已处理换行，这里再兜一层。
		fmt.Sscan(s, &n)
	}
	return n
}
