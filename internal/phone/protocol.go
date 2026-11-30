// Package phone 是「把一台 Android 手机当成 agent 宿主」的宿主侧协议。
//
// 为什么单独一层：手机不能像服务器那样随便起进程、绑端口、读文件。所以手机侧跑一个
// 常驻的 harness（在 App 进程里），只**绑一个端口**，把四类能力收在同一个 HTTP 服务上：
//
//	GET    /v1/probe                 能力探测（Android 版本、ABI、root、AVF、可执行目录）
//	POST   /v1/machines              建一个 machine（一个 workspace + 一个 agent 进程）
//	GET    /v1/machines              列出
//	GET    /v1/machines/{id}         查一个
//	POST   /v1/machines/{id}/pause   停 agent，保留 workspace
//	POST   /v1/machines/{id}/resume  重启 agent
//	DELETE /v1/machines/{id}         销毁
//	POST   /v1/machines/{id}/exec    同步执行一条命令（agent 的工具调用走这里）
//	GET    /v1/machines/{id}/acp     WebSocket，反向代理到本机 acp-proxy
//
// 最后一条是关键：控制面只认一个地址（harness），不必知道手机内部到底开了哪个端口。
// acp-proxy 仍然只监听 127.0.0.1，对外由 harness 用 httputil.ReverseProxy 转发
// （WS 升级由 ReverseProxy 原生处理，这点在 relay 那轮已经验证过）。
//
// 认证：除 /v1/probe 外都要 `Authorization: Bearer <token>`。token 为空表示调试模式，
// 此时只允许回环地址访问——手机上绝不允许无鉴权对局域网开放。
package phone

import "time"

// 协议路径。
const (
	PathProbe      = "/v1/probe"
	PathMachines   = "/v1/machines"
	PathMachineFmt = "/v1/machines/" // 拼接 id
	PathExecSuffix = "/exec"
	PathACP        = "/acp"
	PathPorts      = "/ports"
	// PathRootfs 是 rootfs 管理入口（安装 / 列表），不挂在 machine 下：
	// 一个 rootfs 可以被多个 machine 复用，生命周期本来就更长。
	PathRootfs      = "/v1/rootfs"
	PathPauseSuffix = "/pause"
	PathResume      = "/resume"
)

// Runtime 取值。native 直接跑 Android 内核；proot 跑发行版 rootfs。
const (
	RuntimeNative = "native"
	RuntimeProot  = "proot"
)

// Machine 状态。
const (
	StateRunning = "running"
	StatePaused  = "paused"
	StateStopped = "stopped"
)

// Probe 是能力探测结果。字段全部是「手机能如实回答的」，不做推测。
type Probe struct {
	OS     string `json:"os"`
	Arch   string `json:"arch"`
	Kernel string `json:"kernel"`
	ABI    string `json:"abi,omitempty"`
	// AndroidAPI 是 ro.build.version.sdk；0 表示不是 Android（桌面端调试）。
	AndroidAPI int `json:"androidApi"`
	// Root 表示当前进程是否有 uid 0。几乎总是 false，留着是为了如实上报。
	Root bool `json:"root"`
	// AVF 表示系统声明支持 android.software.virtualization_framework。
	// 注意：即使为 true，第三方 App 也拿不到 MANAGE_VIRTUAL_MACHINE（见设计文档）。
	AVF bool `json:"avf"`
	// Proot 是 proot 是否可用（存在 + 能跑）。手机端是可选档，不是必需。
	Proot    ProotInfo   `json:"proot"`
	CPUs     int         `json:"cpus"`
	MemMB    int64       `json:"memMb"`
	ExecDirs []ExecProbe `json:"execDirs"`
	// WorkspaceRoot 是本 harness 存放 machine 的根目录。
	WorkspaceRoot string `json:"workspaceRoot"`
	// Warnings 是「能让用户少踩一次坑」的提示，例如共享存储 noexec。
	Warnings []string `json:"warnings,omitempty"`
	Version  string   `json:"version"`
}

// ProotInfo 描述 proot 档位。
type ProotInfo struct {
	Available bool   `json:"available"`
	Path      string `json:"path,omitempty"`
	// Rootfs 已安装的发行版（如 alpine/debian）；空表示没装。
	Distros []string `json:"distros,omitempty"`
	Reason  string   `json:"reason,omitempty"`
}

// ExecProbe 是一个目录的可执行性探测结果。
// 手机上有两类坑：共享存储 noexec、app 私有目录可以 exec。
type ExecProbe struct {
	Dir string `json:"dir"`
	OK  bool   `json:"ok"`
	Err string `json:"err,omitempty"`
}

// Machine 是一台「装在手机里的 agent 宿主」。
type Machine struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	Workspace string `json:"workspace"`
	AgentPID  int    `json:"agentPid,omitempty"`
	// ProxyPort 是 acp-proxy 在手机回环上的端口，仅用于排障；控制面不直接用它。
	ProxyPort int `json:"proxyPort,omitempty"`
	// Token 是 acp-proxy 的 Bearer token。
	Token     string    `json:"token,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	Detail    string    `json:"detail,omitempty"`
	LastError string    `json:"lastError,omitempty"`
	// Runtime / Rootfs 回显实际生效的运行时，排障时不用猜。
	Runtime string `json:"runtime,omitempty"`
	Rootfs  string `json:"rootfs,omitempty"`
}

// CreateMachineRequest 建 machine。Agent 为空则用 harness 的默认命令。
type CreateMachineRequest struct {
	ID        string            `json:"id"`
	Agent     []string          `json:"agent,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Workspace string            `json:"workspace,omitempty"`
	Token     string            `json:"token,omitempty"`
	// Runtime 空 = native。proot 时必须同时给 Rootfs。
	Runtime string `json:"runtime,omitempty"`
	// Rootfs 是 /v1/rootfs 里已安装的发行版名（如 alpine）。
	Rootfs string `json:"rootfs,omitempty"`
}

// ExecRequest 同步执行一条命令。
type ExecRequest struct {
	Cmd       []string          `json:"cmd"`
	Dir       string            `json:"dir,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	TimeoutMS int64             `json:"timeoutMs,omitempty"`
	Stdin     []byte            `json:"stdin,omitempty"`
}

// ExecResult 执行结果。输出按 maxOutputBytes 截断，Truncated 置位说明被截过。
type ExecResult struct {
	ExitCode   int    `json:"exitCode"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	DurationMS int64  `json:"durationMs"`
	Truncated  bool   `json:"truncated,omitempty"`
}

// MachineList 是列表响应。
type MachineList struct {
	Machines []Machine `json:"machines"`
}

// ErrorResponse 是统一错误体。
type ErrorResponse struct {
	Error string `json:"error"`
}

// ── rootfs（proot 档）─────────────────────────────────────────

// RootfsInfo 是一个已安装的发行版。
type RootfsInfo struct {
	Name        string    `json:"name"`
	Path        string    `json:"path"`
	Bytes       int64     `json:"bytes"`
	InstalledAt time.Time `json:"installedAt"`
	// SHA256 是安装时校验过的包摘要；空表示安装时没给（老数据）。
	SHA256 string `json:"sha256,omitempty"`
}

// RootfsList 是 /v1/rootfs 的响应。
type RootfsList struct {
	Rootfs []RootfsInfo `json:"rootfs"`
	// ProotAvailable 为 false 时下面两个字段说明原因，前端据此告诉用户"这一档现在用不了"。
	ProotAvailable bool   `json:"prootAvailable"`
	ProotVersion   string `json:"prootVersion,omitempty"`
	Reason         string `json:"reason,omitempty"`
	RootfsDir      string `json:"rootfsDir,omitempty"`
}

// InstallRootfsRequest 安装一个发行版。
//
// 两种来源二选一：Tarball 是本机路径（App 自己下载后传入），URL 由 harness 下载。
// 两种都必须给 SHA256——rootfs 是会被当成根目录用的东西，不校验等于把手机交给网络。
type InstallRootfsRequest struct {
	Name    string `json:"name"`
	Tarball string `json:"tarball,omitempty"`
	URL     string `json:"url,omitempty"`
	SHA256  string `json:"sha256"`
	// Force 覆盖同名已安装版本（默认拒绝，避免把正在用的根换掉）。
	Force bool `json:"force,omitempty"`
}

// ── 端口发布 ──────────────────────────────────────────────────

// Listen 是 guest 进程树里实际在监听的端口。
type Listen struct {
	Port int    `json:"port"`
	PID  int    `json:"pid,omitempty"`
	Proc string `json:"proc,omitempty"`
}

// PortMapping 是一条已发布的映射：手机回环 HostPort → guest 的 GuestPort。
type PortMapping struct {
	MachineID string `json:"machineId"`
	HostPort  int    `json:"hostPort"`
	GuestPort int    `json:"guestPort"`
	Protocol  string `json:"protocol"`
}

// PortList 是 GET /v1/machines/{id}/ports 的响应。
type PortList struct {
	// Listens 是这个 machine 的进程树里真实在听的端口（从 /proc 读，不是猜）。
	Listens  []Listen      `json:"listens"`
	Mappings []PortMapping `json:"mappings"`
}

// PublishPortRequest 发布一个端口。HostPort 为 0 时自动分配。
type PublishPortRequest struct {
	GuestPort int `json:"guestPort"`
	HostPort  int `json:"hostPort,omitempty"`
}
