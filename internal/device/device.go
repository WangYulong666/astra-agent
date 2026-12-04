// Package device 是控制面的「手机/宿主设备注册表」。
//
// 存在的理由：`sandbox` 的 device provider 原本只能指向**一个** `-device-url`。
// 真到产品里，一台控制面要面对用户的多台手机（家里的、公司的、旧平板），
// 于是需要三件事：登记设备、持续探测健康与负载、按能力挑一台。
//
// 边界：
//   - 这里只管「有哪些设备、它们现在行不行」，**不管 machine 的生命周期**
//     （那是 sandbox/device provider 与手机侧 harness 的事）。
//   - 设备是「控制面可调度资源」，与 remotedesk 的「配对设备」是两回事：
//     后者是「人绑定一台电脑用来监看/接管」，归属到 tenant+user；
//     前者是「算力宿主」，归属到 tenant（同一租户共享），不按 user 隔离。
//   - 持久化用 <DataDir>/devices.json（0600，含 token）。**单节点语义**：
//     多副本控制面需要换成 store 里的表，本包不做。
package device

import (
	"context"
	"errors"
	"time"

	"github.com/WangYulong666/astra-agent/internal/phone"
)

// 统一错误。provider 靠这些分支决定「换一台」还是「整体不可用」。
var (
	// ErrNotFound 设备不存在或不属于该租户。
	ErrNotFound = errors.New("device: not found")
	// ErrNoDevice 没有任何设备满足要求（全都离线/满载/能力不足）。
	// 报错信息里必须说明**卡在哪一条**，否则用户只会看到「没有设备」。
	ErrNoDevice = errors.New("device: 没有可用设备")
	// ErrDuplicate 同名设备已存在。
	ErrDuplicate = errors.New("device: 同名设备已存在")
)

// Device 是一台注册到控制面的宿主（手机 / 平板 / 任何能跑 harness 的机器）。
type Device struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// URL 是 harness 的 base URL，如 http://127.0.0.1:40100。
	URL string `json:"url"`
	// Token 不回显（json:"-"）：它能驱动别人的机器，绝不能出现在任何列表接口里。
	Token       string            `json:"-"`
	TenantID    string            `json:"tenantId,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Enabled     bool              `json:"enabled"`
	MaxMachines int               `json:"maxMachines"` // 0 = 不限

	// —— 探测快照（由后台巡检刷新，不是调用方填的）——
	Online    bool         `json:"online"`
	Probe     *phone.Probe `json:"probe,omitempty"`
	Running   int          `json:"running"` // 当前 machine 数
	LastSeen  time.Time    `json:"lastSeen"`
	LastError string       `json:"lastError,omitempty"`
	// Fails 连续探测失败次数；对外可见是为了让用户区分「刚抖一下」和「已经掉线」。
	Fails int `json:"fails"`

	CreatedAt time.Time `json:"createdAt"`
}

// AddRequest 登记一台设备。
type AddRequest struct {
	Name        string            `json:"name"`
	URL         string            `json:"url"`
	Token       string            `json:"token"`
	Labels      map[string]string `json:"labels,omitempty"`
	MaxMachines int               `json:"maxMachines,omitempty"`
	// TenantID 由调用方（API 层）从 principal 填，不由请求体决定。
	TenantID string `json:"-"`
	// ProbeNow 为 true 时登记后立刻探测一次；失败也照样登记（Offline=true + LastError）。
	ProbeNow bool `json:"probeNow,omitempty"`
}

// UpdateRequest 改设备。指针字段为 nil 表示不改。
type UpdateRequest struct {
	Name        *string            `json:"name,omitempty"`
	URL         *string            `json:"url,omitempty"`
	Token       *string            `json:"token,omitempty"`
	Labels      *map[string]string `json:"labels,omitempty"`
	Enabled     *bool              `json:"enabled,omitempty"`
	MaxMachines *int               `json:"maxMachines,omitempty"`
}

// PickRequest 是调度请求：需要一个什么样的宿主。
type PickRequest struct {
	// Runtime 取 phone.RuntimeNative / RuntimeProot；空 = 不限。
	Runtime string
	// Rootfs 在 Runtime=proot 时必填：设备必须已安装这个发行版。
	Rootfs string
	// Labels 全部键值都要相等（AND 语义），空 = 不挑。
	Labels map[string]string
	// Exclude 排除这些设备 id（本次已经失败过的）。
	Exclude []string
	// LocalLoad 是调用方**已经确知**的每台设备 machine 数（id → 数量）。
	//
	// 为什么需要它：Device.Running 是巡检快照（30s 一刷，最终一致）。调用方刚建完
	// 一台 machine 紧接着又要建第二台时，快照还没刷新，两台设备都显示 0/1，
	// 调度会把两个会话堆到同一台（实测复现）。用 max(Running, LocalLoad) 判定容量
	// 与排序，原因文案仍然是「已满载」而不是「已排除」。
	LocalLoad map[string]int
	// TenantID 由调用方填；空表示不限租户（单租户部署/CLI）。
	TenantID string
}

// Manager 是注册表。
type Manager interface {
	Add(ctx context.Context, req AddRequest) (Device, error)
	Update(ctx context.Context, id string, req UpdateRequest) (Device, error)
	Remove(ctx context.Context, id string) error
	Get(ctx context.Context, id string) (Device, error)
	List(ctx context.Context) ([]Device, error)

	// Refresh 立刻探测一台并刷新快照；RefreshAll 探全部。
	Refresh(ctx context.Context, id string) (Device, error)
	RefreshAll(ctx context.Context) error

	// Pick 按能力与负载挑一台。挑不到时返回 ErrNoDevice，
	// 且 error 文本里要写清被哪一条挡住（离线 / 满载 / 没装这个 rootfs / 标签不匹配）。
	Pick(ctx context.Context, req PickRequest) (Device, error)

	// Close 停后台巡检。
	Close() error
}

// Config 构造参数。
type Config struct {
	// Path 是持久化文件；空表示纯内存（测试）。
	Path string
	// Interval 巡检周期，0 用 30s。
	Interval time.Duration
	// Timeout 单次探测超时，0 用 5s。
	Timeout time.Duration
	// OfflineAfter 连续失败多少次判离线，0 用 3。
	OfflineAfter int
	// Logger 可选。
	Logger interface{ Printf(format string, v ...any) }
}
