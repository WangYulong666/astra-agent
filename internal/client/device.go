package client

// 设备注册表（多机模式）的协议翻译层。
//
// 与 remote.go 同构但分开：这是「算力宿主」而不是「配对设备」，字段与语义都不同
// （那边有配对码/吊销，这边有探测快照/并发上限/标签）。
//
// 三条约定：
//   - 只认 JSON 形状，不 import 服务端内部包（client 是给外部程序用的）；
//   - 字段名与服务端一致（camelCase），不做本地重命名——脚本按 API 契约写；
//   - 归属由服务端从 principal 推导，**没有任何 tenant 参数**。
//
// Token 只进不出：AddDevice 的入参带 token，但 Device 结构体里刻意**没有** Token 字段
// ——服务端本来就不回显（json:"-"），客户端再声明一个只会被误当成「能读到」。

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// DeviceProot 是 proot 档位能力。
type DeviceProot struct {
	Available bool     `json:"available"`
	Path      string   `json:"path,omitempty"`
	Distros   []string `json:"distros,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

// DeviceProbe 是设备上报的能力快照（只取 CLI 要用的字段，不追求全量）。
type DeviceProbe struct {
	OS         string       `json:"os"`
	Arch       string       `json:"arch"`
	AndroidAPI int          `json:"androidApi"`
	Root       bool         `json:"root"`
	AVF        bool         `json:"avf"`
	Proot      DeviceProot  `json:"proot"`
	CPUs       int          `json:"cpus"`
	MemMB      int64        `json:"memMb"`
	Warnings   []string     `json:"warnings,omitempty"`
	Version    string       `json:"version"`
	ExecDirs   []DeviceExec `json:"execDirs,omitempty"`
}

// DeviceExec 是一个目录的可执行性探测结果。
type DeviceExec struct {
	Dir string `json:"dir"`
	OK  bool   `json:"ok"`
	Err string `json:"err,omitempty"`
}

// Device 是注册表里的一台宿主设备。
//
// 没有 Token 字段是刻意的：服务端 Device.Token 是 json:"-"，永远不会出现在响应里。
// 客户端声明一个永远为空的字段，只会让人误以为「这里能读到 token」。
type Device struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	URL         string            `json:"url"`
	TenantID    string            `json:"tenantId,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Enabled     bool              `json:"enabled"`
	MaxMachines int               `json:"maxMachines"`

	Online    bool         `json:"online"`
	Probe     *DeviceProbe `json:"probe,omitempty"`
	Running   int          `json:"running"`
	LastSeen  time.Time    `json:"lastSeen"`
	LastError string       `json:"lastError,omitempty"`
	Fails     int          `json:"fails"`

	CreatedAt time.Time `json:"createdAt"`
}

// AddDeviceRequest 登记设备。Token 为空时**不带这个字段**：
// 服务端按调试模式处理（只允许回环访问），发一个空 token 反而可能让 harness
// 以为「有凭据但不对」而拒绝。
type AddDeviceRequest struct {
	Name        string
	URL         string
	Token       string
	Labels      map[string]string
	MaxMachines int
}

// Devices 列出本租户的设备（服务端按 principal 过滤，顺序按名字）。
func (c *Client) Devices(ctx context.Context) ([]Device, error) {
	var out struct {
		Items []Device `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/admin/devices", nil, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []Device{}
	}
	return out.Items, nil
}

// AddDevice 登记一台设备。服务端登记后会立刻探测一次，所以返回的快照已经是新的。
func (c *Client) AddDevice(ctx context.Context, req AddDeviceRequest) (Device, error) {
	if req.Name == "" {
		return Device{}, &UseError{Msg: "缺少设备名（--name）"}
	}
	if req.URL == "" {
		return Device{}, &UseError{Msg: "缺少设备地址（--url），如 http://192.168.1.5:40100"}
	}
	body := map[string]any{"name": req.Name, "url": req.URL}
	if req.Token != "" {
		body["token"] = req.Token
	}
	if len(req.Labels) > 0 {
		body["labels"] = req.Labels
	}
	if req.MaxMachines > 0 {
		body["maxMachines"] = req.MaxMachines
	}
	var out Device
	err := c.do(ctx, http.MethodPost, "/v1/admin/devices", nil, body, &out)
	return out, err
}

// Device 取单台设备。
func (c *Client) Device(ctx context.Context, id string) (Device, error) {
	if id == "" {
		return Device{}, &UseError{Msg: "缺少设备 id（先 device list 看有哪些）"}
	}
	var out Device
	err := c.do(ctx, http.MethodGet, "/v1/admin/devices/"+url.PathEscape(id), nil, nil, &out)
	return out, err
}

// RemoveDevice 从注册表移除一台设备。
func (c *Client) RemoveDevice(ctx context.Context, id string) error {
	if id == "" {
		return &UseError{Msg: "缺少设备 id"}
	}
	return c.do(ctx, http.MethodDelete, "/v1/admin/devices/"+url.PathEscape(id), nil, nil, nil)
}

// RefreshDevice 立刻探测一次并刷新快照。
func (c *Client) RefreshDevice(ctx context.Context, id string) (Device, error) {
	if id == "" {
		return Device{}, &UseError{Msg: "缺少设备 id"}
	}
	var out Device
	path := fmt.Sprintf("/v1/admin/devices/%s/refresh", url.PathEscape(id))
	err := c.do(ctx, http.MethodPost, path, nil, nil, &out)
	return out, err
}
