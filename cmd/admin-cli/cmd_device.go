package main

// 设备注册表（多机模式）的 CLI。
//
// 这一组命令是给**运维**用的：登记手机/宿主设备、看在线与负载、立刻探测一次。
// 与 `remote` 的分工必须说清楚：remote 是「人绑定一台电脑用来监看/接管」，
// 这里是「控制面可调度的算力宿主」——两者的归属口径不同（那边 tenant+user，这边 tenant）。
//
// 参数解析沿用三段式：splitCommand（锚点）→ clikit.SplitFlags（值型 flag
// 必须逐个声明，漏一个就会把值当成位置参数）→ flag.FlagSet。
//
// 退出码：0 成功 · 1 找不到（404）· 2 其它错误（含用法错误）。
// 与其它命令的差别：别处「执行失败」是 1，这里只有「找不到」是 1——
// 脚本最常见的分支就是「这台设备还在不在」，把它单独分出来才有意义。

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/WangYulong666/astra-agent/internal/client"
	"github.com/WangYulong666/astra-agent/internal/client/clikit"
)

const deviceHelp = `用法：
  admin-cli device list                                             设备列表（在线/负载/proot/最后探测/最近错误）
  admin-cli device add --name NAME --url URL [--token TOKEN]        登记设备（登记后立刻探测一次）
                        [--label k=v ...] [--max-machines N]
  admin-cli device show <id>                                        单台详情（含能力快照与标签）
  admin-cli device rm <id> [--yes]                                  从注册表移除
  admin-cli device refresh <id>                                     立刻探测一次

--token 在 device add 里是**设备 harness 的 token**，不是控制面访问凭据。
不给 --token 时请求里不会带 token 字段：服务端按调试模式处理，
harness 侧只允许回环地址访问——手机上绝不要对局域网无鉴权开放。
控制面凭据在 device add 里用 ASTRA_TOKEN 环境变量或 ~/.astra/admin-cli.json
（全局 --token 在这条子命令上被设备 token 占用了）。
--label 可重复，给设备打标签（调度时按标签挑机器）；--max-machines 0 表示不限。
所有命令都支持 --json 输出原始响应。
退出码：0 成功 · 1 找不到 · 2 其它错误。
`

// 所有带值的 flag 都必须列进来（含全局 server/token），否则值会被
// SplitFlags 当成位置参数。bool 型（--json / --yes / -v）不用列。
var deviceValueFlags = clikit.BoolFlags(
	"server", "token", "name", "url", "label", "max-machines",
)

// device 的子命令名。与 logs/remote 同理：只在「命令后紧跟一个非 flag 词」时
// splitCommand 才认子命令，`device --json list` 里 list 会落进位置参数，
// 由 cmdDevice 的兜底补上。
func isDeviceSub(s string) bool {
	switch s {
	case "list", "ls", "add", "create", "show", "get", "rm", "remove", "delete", "refresh":
		return true
	}
	return false
}

func (a *app) cmdDevice(sub string, args []string) int {
	if sub == "" {
		_, pos := clikit.SplitFlags(args, deviceValueFlags)
		if len(pos) > 0 && isDeviceSub(pos[0]) {
			sub = pos[0]
			for i, v := range args {
				if v == sub {
					args = append(append([]string{}, args[:i]...), args[i+1:]...)
					break
				}
			}
		}
	}
	switch sub {
	case "list", "ls":
		return a.deviceList(args)
	case "add", "create":
		return a.deviceAdd(args)
	case "show", "get":
		return a.deviceShow(args)
	case "rm", "remove", "delete":
		return a.deviceRm(args)
	case "refresh":
		return a.deviceRefresh(args)
	default:
		if wantsHelp(args) || sub == "" {
			fmt.Fprint(a.out, deviceHelp)
			if sub == "" && !wantsHelp(args) {
				return 2
			}
			return 0
		}
		fmt.Fprintf(a.err, "device 没有子命令 %q\n\n%s", sub, deviceHelp)
		return 2
	}
}

// deviceFail 统一退出码：404 → 1（找不到），其余 → 2。
//
// 不用 a.fail：那个把「服务端拒绝」一律映射成 1，而这里 1 有明确含义
// （设备不在了或不属于你），混在一起脚本就分不出「再试一次」和「这台没了」。
func (a *app) deviceFail(err error) int {
	fmt.Fprintf(a.err, "错误：%v\n", err)
	if client.IsStatus(err, http.StatusNotFound) {
		return 1
	}
	return 2
}

// ── list ────────────────────────────────────────────────────────

func (a *app) deviceList(args []string) int {
	fs := a.newFlagSet("device list")
	if _, code, done := a.parse(fs, args, deviceValueFlags); done {
		return code
	}
	c, err := a.api()
	if err != nil {
		return a.deviceFail(err)
	}
	items, err := c.Devices(context.Background())
	if err != nil {
		return a.deviceFail(err)
	}
	return a.jsonOut(items, func() error {
		t := &clikit.Table{
			Header: []string{"ID", "名称", "在线", "运行/上限", "PROOT", "最后探测 (UTC)", "最近错误"},
			Right:  map[int]bool{3: true},
		}
		online := 0
		for _, d := range items {
			if d.Online {
				online++
			}
			t.Rows = append(t.Rows, []string{
				dash(d.ID), dash(d.Name), deviceOnline(d), deviceLoad(d),
				deviceProot(d), formatTime(d.LastSeen),
				clikit.Trunc(dash(d.LastError), 40),
			})
		}
		t.Render(a.out)
		fmt.Fprintf(a.out, "共 %d 台设备 · 在线 %d 台\n", len(items), online)
		return nil
	})
}

// deviceOnline 把「启用 + 在线」压成一个词。停用优先：一台被显式关掉的设备
// 即使探测还通，也不该显示成「在线」——那会让人以为它可以被调度。
func deviceOnline(d client.Device) string {
	switch {
	case !d.Enabled:
		return "已停用"
	case d.Online:
		return "在线"
	default:
		return "离线"
	}
}

// deviceLoad 打「当前 machine 数 / 并发上限」。上限 0 表示不限。
func deviceLoad(d client.Device) string {
	if d.MaxMachines <= 0 {
		return strconv.Itoa(d.Running) + "/∞"
	}
	return strconv.Itoa(d.Running) + "/" + strconv.Itoa(d.MaxMachines)
}

// deviceProot 报 proot 档位。没探测过（Probe==nil）与探测失败都要如实说，
// 不能因为没数据就显示成「不可用」——那会把「还没连上」误报成「能力缺失」。
func deviceProot(d client.Device) string {
	if d.Probe == nil {
		return "-"
	}
	if d.Probe.Proot.Available {
		if len(d.Probe.Proot.Distros) > 0 {
			return "可用(" + strings.Join(d.Probe.Proot.Distros, ",") + ")"
		}
		return "可用"
	}
	return "不可用"
}

// ── add ─────────────────────────────────────────────────────────

// labelFlag 让 --label 可以重复（flag 包原生不支持重复）。
type labelFlag struct{ m map[string]string }

func (l *labelFlag) String() string { return "" }

func (l *labelFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok || strings.TrimSpace(k) == "" {
		return fmt.Errorf("标签要写成 k=v，收到 %q", v)
	}
	if l.m == nil {
		l.m = map[string]string{}
	}
	l.m[strings.TrimSpace(k)] = val
	return nil
}

// newDeviceAddFlagSet 与 a.newFlagSet 同构，但**不注册全局 --token**：
// device add 的 --token 语义是设备 harness 的 token，与控制面凭据同名，
// 在同一个 FlagSet 上重复注册会 panic。这里保留其余全局 flag，
// 控制面凭据退回 ASTRA_TOKEN / 配置文件（见 deviceHelp）。
func (a *app) newDeviceAddFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.err)
	fs.BoolVar(&a.g.json, "json", a.g.json, "输出原始 JSON")
	fs.StringVar(&a.g.server, "server", a.g.server, "控制面地址，默认取配置")
	fs.BoolVar(&a.g.verbose, "v", a.g.verbose, "打印请求明细到 stderr")
	fs.BoolVar(&a.g.verbose, "verbose", a.g.verbose, "同 -v")
	fs.BoolVar(&a.yes, "yes", false, "危险操作跳过二次确认")
	fs.Usage = func() {
		fmt.Fprintf(a.err, "用法：admin-cli %s [flags]\n\nflags：\n", name)
		fs.PrintDefaults()
	}
	return fs
}

func (a *app) deviceAdd(args []string) int {
	fs := a.newDeviceAddFlagSet("device add")
	name := fs.String("name", "", "设备名（同一租户内唯一）")
	url := fs.String("url", "", "harness 地址，如 http://192.168.1.5:40100")
	token := fs.String("token", "", "设备 harness 的 token；留空则不带（服务端按调试模式处理）")
	maxMachines := fs.Int("max-machines", 0, "并发 machine 上限，0=不限")
	labels := &labelFlag{}
	fs.Var(labels, "label", "标签 k=v，可重复")
	if _, code, done := a.parse(fs, args, deviceValueFlags); done {
		return code
	}
	const addUsage = "admin-cli device add --name NAME --url URL [--token T] [--label k=v] [--max-machines N]"
	if strings.TrimSpace(*name) == "" {
		return a.deviceFail(&client.UseError{Msg: "缺少 --name\n用法：" + addUsage})
	}
	if strings.TrimSpace(*url) == "" {
		return a.deviceFail(&client.UseError{Msg: "缺少 --url\n用法：" + addUsage})
	}
	if *maxMachines < 0 {
		return a.deviceFail(&client.UseError{Msg: "--max-machines 不能为负（0 表示不限）"})
	}
	c, err := a.api()
	if err != nil {
		return a.deviceFail(err)
	}
	d, err := c.AddDevice(context.Background(), client.AddDeviceRequest{
		Name: *name, URL: *url, Token: *token,
		Labels: labels.m, MaxMachines: *maxMachines,
	})
	if err != nil {
		return a.deviceFail(err)
	}
	return a.jsonOut(d, func() error {
		fmt.Fprintf(a.out, "已登记设备 %s（%s）\n", dash(d.Name), dash(d.ID))
		fmt.Fprintf(a.out, "地址      %s\n", dash(d.URL))
		fmt.Fprintf(a.out, "状态      %s\n", deviceOnline(d))
		if !d.Online {
			fmt.Fprintf(a.out, "最近错误  %s\n", dash(d.LastError))
			fmt.Fprintln(a.out, "\n已登记但探测失败：设备记录保留，补好网络/凭据后 device refresh <id> 再试。")
			return nil
		}
		fmt.Fprintf(a.out, "负载      %s\n", deviceLoad(d))
		fmt.Fprintf(a.out, "proot     %s\n", deviceProot(d))
		return nil
	})
}

// ── show ────────────────────────────────────────────────────────

func (a *app) deviceShow(args []string) int {
	fs := a.newFlagSet("device show")
	pos, code, done := a.parse(fs, args, deviceValueFlags)
	if done {
		return code
	}
	if err := a.needArgs(pos, 1, "admin-cli device show <id>"); err != nil {
		return a.deviceFail(err)
	}
	c, err := a.api()
	if err != nil {
		return a.deviceFail(err)
	}
	d, err := c.Device(context.Background(), pos[0])
	if err != nil {
		return a.deviceFail(err)
	}
	return a.jsonOut(d, func() error {
		fmt.Fprintf(a.out, "ID        %s\n", dash(d.ID))
		fmt.Fprintf(a.out, "名称      %s\n", dash(d.Name))
		fmt.Fprintf(a.out, "地址      %s\n", dash(d.URL))
		fmt.Fprintf(a.out, "状态      %s\n", deviceOnline(d))
		fmt.Fprintf(a.out, "负载      %s\n", deviceLoad(d))
		fmt.Fprintf(a.out, "标签      %s\n", deviceLabels(d.Labels))
		fmt.Fprintf(a.out, "最后探测  %s\n", formatTime(d.LastSeen))
		fmt.Fprintf(a.out, "连续失败  %d 次\n", d.Fails)
		if d.LastError != "" {
			fmt.Fprintf(a.out, "最近错误  %s\n", d.LastError)
		}
		if d.Probe != nil {
			fmt.Fprintln(a.out, "")
			fmt.Fprintf(a.out, "系统      %s/%s · Android API %d · root=%v · avf=%v\n",
				dash(d.Probe.OS), dash(d.Probe.Arch), d.Probe.AndroidAPI, d.Probe.Root, d.Probe.AVF)
			fmt.Fprintf(a.out, "资源      %d 核 · %d MB\n", d.Probe.CPUs, d.Probe.MemMB)
			fmt.Fprintf(a.out, "proot     %s\n", deviceProot(d))
			for _, w := range d.Probe.Warnings {
				fmt.Fprintf(a.out, "提示      %s\n", w)
			}
		}
		return nil
	})
}

// deviceLabels 把标签按 key 排序后拼成一行。排序是必须的：map 迭代顺序随机，
// 不排的话同一个设备每次 show 的输出都不一样，diff 会很难看。
func deviceLabels(m map[string]string) string {
	if len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return strings.Join(out, " ")
}

// ── rm ──────────────────────────────────────────────────────────

func (a *app) deviceRm(args []string) int {
	fs := a.newFlagSet("device rm")
	pos, code, done := a.parse(fs, args, deviceValueFlags)
	if done {
		return code
	}
	if err := a.needArgs(pos, 1, "admin-cli device rm <id> [--yes]"); err != nil {
		return a.deviceFail(err)
	}
	c, err := a.api()
	if err != nil {
		return a.deviceFail(err)
	}
	if !a.confirm(fmt.Sprintf("从注册表移除设备 %s？其上的 machine 记录不会被清理。", pos[0])) {
		fmt.Fprintln(a.out, "已取消")
		return 2
	}
	if err := c.RemoveDevice(context.Background(), pos[0]); err != nil {
		return a.deviceFail(err)
	}
	return a.jsonOut(map[string]any{"id": pos[0], "removed": true}, func() error {
		fmt.Fprintf(a.out, "已移除设备 %s\n", pos[0])
		return nil
	})
}

// ── refresh ─────────────────────────────────────────────────────

func (a *app) deviceRefresh(args []string) int {
	fs := a.newFlagSet("device refresh")
	pos, code, done := a.parse(fs, args, deviceValueFlags)
	if done {
		return code
	}
	if err := a.needArgs(pos, 1, "admin-cli device refresh <id>"); err != nil {
		return a.deviceFail(err)
	}
	c, err := a.api()
	if err != nil {
		return a.deviceFail(err)
	}
	d, err := c.RefreshDevice(context.Background(), pos[0])
	if err != nil {
		return a.deviceFail(err)
	}
	return a.jsonOut(d, func() error {
		fmt.Fprintf(a.out, "设备 %s（%s）· %s\n", dash(d.Name), dash(d.ID), deviceOnline(d))
		fmt.Fprintf(a.out, "负载      %s\n", deviceLoad(d))
		fmt.Fprintf(a.out, "最后探测  %s\n", formatTime(d.LastSeen))
		if d.LastError != "" {
			fmt.Fprintf(a.out, "最近错误  %s\n", d.LastError)
			fmt.Fprintf(a.out, "连续失败  %d 次\n", d.Fails)
		}
		return nil
	})
}
