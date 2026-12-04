package api

// 设备注册表（多机模式）的管理面。
//
// 三条硬规矩，改这个文件前先读一遍：
//  1. 归属只认 principal 的 TenantID。请求体/query 里的 tenant 一律不看——
//     允许它等于允许别人往你租户名下挂一台他能驱动的机器（token 能驱动宿主）。
//  2. 跨租户一律 404，不区分「不存在」与「不是你的」（与 remotedesk 同口径）：
//     403 等于告诉对方「这个 id 存在」，可以被拿来做枚举。
//  3. Token 绝不回显。device.Device.Token 是 json:"-"，这里直接写 Device 本身，
//     不再包一层结构体——多包一层就多一次「顺手把 Token 带出去」的机会。
//
// 与 remotedesk 的分工：那边是「人绑定一台电脑用来监看/接管」，按 tenant+user 归属；
// 这里是「算力宿主」，按 tenant 归属（同一租户共享），所以只用 TenantID 过滤。

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/WangYulong666/astra-agent/internal/auth"
	"github.com/WangYulong666/astra-agent/internal/device"
)

// deviceBodyLimit 请求体上限。登记/改设备最多就是一条 URL + 几个标签，
// 64KB 已经宽松到不合理，再大就是有人在喂垃圾。
const deviceBodyLimit = 64 << 10

// devicesReady 统一处理「注册表未启用」。每个 handler 第一句都调它：
// 少了这句，nil manager 会在 handler 深处空指针 panic，被 withRecover 接住后
// 变成 500，用户看到的是「服务器内部错误」而不是「没配」。
func (h *handler) devicesReady(w http.ResponseWriter) bool {
	if h.cfg.Devices == nil {
		fail(w, http.StatusServiceUnavailable,
			"设备注册表未启用（控制面没有装配 device.Manager，多机模式未开启）")
		return false
	}
	return true
}

// failDevice 把 device 的三类语义错误映射成 HTTP 状态码。
//
// ErrNoDevice 映射成 409 而不是 400：它表达的是「注册表当前状态满足不了这个请求」
// （全都离线/满载/能力不足），而不是「你请求写错了」——后者才是 400。
// 管理面本身不调 Pick，但映射必须先钉死，否则哪天接上调度接口就会变成 500。
func (h *handler) failDevice(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, device.ErrNotFound):
		// 跨租户也走这条：403 等于告诉对方「这个 id 存在」。
		fail(w, http.StatusNotFound, "设备不存在")
	case errors.Is(err, device.ErrDuplicate):
		fail(w, http.StatusConflict, err.Error())
	case errors.Is(err, device.ErrNoDevice):
		fail(w, http.StatusConflict, err.Error())
	default:
		h.log.Printf("设备接口失败: %v", err)
		fail(w, http.StatusInternalServerError, "设备操作失败: "+err.Error())
	}
}

// canSeeDevice 判断该身份能否看到这台设备。
//
// 与 canSee（会话）的差别：设备不按 user 隔离，同租户共享，所以只看 tenant。
// 单机兼容模式（ViaDev）下进程里没有租户概念，全量就是「自己的全部」。
// 有身份却没有 TenantID 时失败关闭（返回空）：否则 d.TenantID=="" 的老设备
// 会被一个没有租户的身份正好匹配上。
func canSeeDevice(p auth.Principal, d device.Device) bool {
	if p.Via == auth.ViaDev {
		return true
	}
	if p.TenantID == "" {
		return false
	}
	return d.TenantID == p.TenantID
}

// getOwnedDevice 取设备并校验归属。不属于自己时回 404。
func (h *handler) getOwnedDevice(w http.ResponseWriter, r *http.Request) (device.Device, bool) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		fail(w, http.StatusBadRequest, "缺少设备 id")
		return device.Device{}, false
	}
	d, err := h.cfg.Devices.Get(r.Context(), id)
	if err != nil {
		h.failDevice(w, err)
		return device.Device{}, false
	}
	if !canSeeDevice(h.principal(r), d) {
		fail(w, http.StatusNotFound, "设备不存在")
		return device.Device{}, false
	}
	return d, true
}

// decodeDeviceBody 限长解析 JSON 请求体；返回 false 表示已经写过响应。
func decodeDeviceBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Body == nil {
		return true
	}
	r.Body = http.MaxBytesReader(w, r.Body, deviceBodyLimit)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return true // 允许空 body
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(w, http.StatusRequestEntityTooLarge, "请求体过大（上限 64KB）")
			return false
		}
		fail(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return false
	}
	return true
}

// validateDeviceURL 在边界上挡掉明显的地址错误。
//
// 注册表自己也校验，但它的错误没有哨兵值，会被 failDevice 兜成 500——
// 用户把 http 打成 htt 看到「服务器内部错误」是纯粹的误导。
func validateDeviceURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("url 不是合法 URL: " + err.Error())
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("url 的 scheme 必须是 http 或 https")
	}
	if u.Host == "" {
		return errors.New("url 缺少主机名")
	}
	return nil
}

// ── 列表 ────────────────────────────────────────────────────────

func (h *handler) listDevices(w http.ResponseWriter, r *http.Request) {
	if !h.devicesReady(w) {
		return
	}
	all, err := h.cfg.Devices.List(r.Context())
	if err != nil {
		h.failDevice(w, err)
		return
	}
	p := h.principal(r)
	out := make([]device.Device, 0, len(all))
	for _, d := range all {
		if canSeeDevice(p, d) {
			out = append(out, d)
		}
	}
	// 显式排序而不是依赖实现：列表顺序是契约（CLI 的表格、前端的 diff 都靠它）。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// ── 登记 ────────────────────────────────────────────────────────

func (h *handler) addDevice(w http.ResponseWriter, r *http.Request) {
	if !h.devicesReady(w) {
		return
	}
	var req device.AddRequest
	if !decodeDeviceBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		fail(w, http.StatusBadRequest, "name 不能为空")
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		fail(w, http.StatusBadRequest, "url 不能为空")
		return
	}
	if err := validateDeviceURL(strings.TrimSpace(req.URL)); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.MaxMachines < 0 {
		fail(w, http.StatusBadRequest, "maxMachines 不能为负（0 表示不限）")
		return
	}
	// 归属只认 principal：AddRequest.TenantID 是 json:"-"，请求体本来也带不进来，
	// 这里再显式覆盖一次——万一哪天 tag 被人改掉，越权口子也不会跟着打开。
	req.TenantID = h.principal(r).TenantID
	// 登记完立刻探测一次：用户此刻最想知道的就是「这台到底通不通」，
	// 让用户再手动点一次刷新是在把我们的实现细节推给用户。
	req.ProbeNow = true

	d, err := h.cfg.Devices.Add(r.Context(), req)
	if err != nil {
		h.failDevice(w, err)
		return
	}
	// 审计 detail 不放 token 也不放 url（url 的 query 里常带一次性凭据）。
	h.audit(r, "device.add", "device", d.ID, map[string]any{"name": d.Name})
	writeJSON(w, http.StatusCreated, d)
}

// ── 单个 ────────────────────────────────────────────────────────

func (h *handler) getDevice(w http.ResponseWriter, r *http.Request) {
	if !h.devicesReady(w) {
		return
	}
	d, ok := h.getOwnedDevice(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// ── 改 ──────────────────────────────────────────────────────────

func (h *handler) patchDevice(w http.ResponseWriter, r *http.Request) {
	if !h.devicesReady(w) {
		return
	}
	// 先校验归属再改：Update 只按 id 生效，跨租户挡在它前面才拦得住。
	cur, ok := h.getOwnedDevice(w, r)
	if !ok {
		return
	}
	var req device.UpdateRequest
	if !decodeDeviceBody(w, r, &req) {
		return
	}
	if req.Name != nil && strings.TrimSpace(*req.Name) == "" {
		fail(w, http.StatusBadRequest, "name 不能为空")
		return
	}
	if req.URL != nil {
		if strings.TrimSpace(*req.URL) == "" {
			fail(w, http.StatusBadRequest, "url 不能为空")
			return
		}
		if err := validateDeviceURL(strings.TrimSpace(*req.URL)); err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.MaxMachines != nil && *req.MaxMachines < 0 {
		fail(w, http.StatusBadRequest, "maxMachines 不能为负（0 表示不限）")
		return
	}
	d, err := h.cfg.Devices.Update(r.Context(), cur.ID, req)
	if err != nil {
		h.failDevice(w, err)
		return
	}
	// 只记「改了什么字段」，不记值：值里可能有 token。
	detail := map[string]any{"name": d.Name}
	if req.Token != nil {
		detail["tokenChanged"] = true
	}
	if req.URL != nil {
		detail["urlChanged"] = true
	}
	if req.Enabled != nil {
		detail["enabled"] = d.Enabled
	}
	h.audit(r, "device.update", "device", d.ID, detail)
	writeJSON(w, http.StatusOK, d)
}

// ── 移除 ────────────────────────────────────────────────────────

func (h *handler) deleteDevice(w http.ResponseWriter, r *http.Request) {
	if !h.devicesReady(w) {
		return
	}
	cur, ok := h.getOwnedDevice(w, r)
	if !ok {
		return
	}
	if err := h.cfg.Devices.Remove(r.Context(), cur.ID); err != nil {
		h.failDevice(w, err)
		return
	}
	h.audit(r, "device.remove", "device", cur.ID, map[string]any{"name": cur.Name})
	w.WriteHeader(http.StatusNoContent)
}

// ── 立刻探测 ────────────────────────────────────────────────────

func (h *handler) refreshDevice(w http.ResponseWriter, r *http.Request) {
	if !h.devicesReady(w) {
		return
	}
	cur, ok := h.getOwnedDevice(w, r)
	if !ok {
		return
	}
	d, err := h.cfg.Devices.Refresh(r.Context(), cur.ID)
	if err != nil {
		h.failDevice(w, err)
		return
	}
	h.audit(r, "device.refresh", "device", d.ID, map[string]any{"online": d.Online})
	writeJSON(w, http.StatusOK, d)
}
