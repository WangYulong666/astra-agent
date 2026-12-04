package api

// 设备注册表管理面的 HTTP 层测试。
//
// 用**真的** device.registry（内存模式）而不是手写 fake：这层要验的恰好是
// 「handler 怎么把 principal 变成归属」「探测结果怎么变成响应体」「token 有没有漏」，
// 而这几件事全在注册表的真实语义里（重名、探测写回、快照克隆）。fake 只会把它们
// 换成我们自己的假设——比如「重名返回 409」用 fake 测等于没测。
//
// 路由注册不复制 api.go 的那 6 行：契约测试（openapi_test.go）已经保证路由集合不漂，
// 这里只注册同名 handler 并手工注入 principal，跑得快也跑得稳。

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WangYulong666/astra-agent/internal/auth"
	"github.com/WangYulong666/astra-agent/internal/device"
	"github.com/WangYulong666/astra-agent/internal/phone"
	"github.com/WangYulong666/astra-agent/internal/store"
)

// A 租户 owner：所有正常路径都以它的身份进来。
var devicePrincipalA = auth.Principal{
	UserID:   "user-a",
	TenantID: "tenant-a",
	Email:    "a@astra.test",
	Role:     store.RoleOwner,
	Via:      auth.ViaJWT,
}

// B 租户 owner：专门用来验「别人的设备一律 404」。
var devicePrincipalB = auth.Principal{
	UserID:   "user-b",
	TenantID: "tenant-b",
	Email:    "b@astra.test",
	Role:     store.RoleOwner,
	Via:      auth.ViaJWT,
}

// ── 假 harness ─────────────────────────────────────────────────

// fakePhone 是手机侧 harness 的最小实现：注册表只打 /v1/probe 与 /v1/machines。
// fail 为 true 时两个都回 500，用来模拟「设备掉线」。
type fakePhone struct {
	srv    *httptest.Server
	fail   atomic.Bool
	probes atomic.Int32
}

func newFakePhone(t *testing.T) *fakePhone {
	t.Helper()
	f := &fakePhone{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = fmt.Fprint(w, `{"error":"harness 炸了"}`)
			return
		}
		switch r.URL.Path {
		case phone.PathProbe:
			f.probes.Add(1)
			_ = json.NewEncoder(w).Encode(phone.Probe{
				OS: "android", Arch: "arm64", AndroidAPI: 34, CPUs: 8, MemMB: 8192,
				Proot: phone.ProotInfo{Available: true, Distros: []string{"alpine"}},
			})
		case phone.PathMachines:
			_ = json.NewEncoder(w).Encode(phone.MachineList{Machines: []phone.Machine{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// ── 脚手架 ─────────────────────────────────────────────────────

// newDeviceRegistry 建一个纯内存注册表。Interval 拉到 1 小时：后台巡检不该在
// 测试里抢戏（要验「立刻探测」就得是 handler 触发的，不是定时器碰巧跑了）。
func newDeviceRegistry(t *testing.T) device.Manager {
	t.Helper()
	m, err := device.New(device.Config{
		Interval:     time.Hour,
		Timeout:      2 * time.Second,
		OfflineAfter: 1,
	})
	if err != nil {
		t.Fatalf("device.New: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// newDeviceTestServer 起一个只带 devices 路由的 server。m 传 nil 用来测「未启用」。
//
// principal 由请求头 X-Test-Tenant 决定（tenant-b → B 租户，否则 A 租户）：
// 租户隔离必须在**同一个注册表**上验，两个 server 各挂一个注册表就验不出来了。
func newDeviceTestServer(t *testing.T, m device.Manager) *httptest.Server {
	t.Helper()
	h := &handler{cfg: Config{Devices: m}, log: log.New(io.Discard, "", 0)}
	as := func(fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			p := devicePrincipalA
			if r.Header.Get("X-Test-Tenant") == "tenant-b" {
				p = devicePrincipalB
			}
			fn(w, r.WithContext(auth.WithPrincipal(r.Context(), p)))
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/admin/devices", as(h.listDevices))
	mux.HandleFunc("POST /v1/admin/devices", as(h.addDevice))
	mux.HandleFunc("GET /v1/admin/devices/{id}", as(h.getDevice))
	mux.HandleFunc("PATCH /v1/admin/devices/{id}", as(h.patchDevice))
	mux.HandleFunc("DELETE /v1/admin/devices/{id}", as(h.deleteDevice))
	mux.HandleFunc("POST /v1/admin/devices/{id}/refresh", as(h.refreshDevice))

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func deviceDo(t *testing.T, srv *httptest.Server, method, path string, body any, tenant string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体: %v", err)
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, srv.URL+path, rd)
	if err != nil {
		t.Fatalf("构造请求: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tenant != "" {
		req.Header.Set("X-Test-Tenant", tenant)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s 请求失败: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

// addDeviceAs 登记一台设备并返回它的 id。
func addDeviceAs(t *testing.T, srv *httptest.Server, tenant, name, url, token string) string {
	t.Helper()
	body := map[string]any{"name": name, "url": url}
	if token != "" {
		body["token"] = token
	}
	code, raw := deviceDo(t, srv, http.MethodPost, "/v1/admin/devices", body, tenant)
	if code != http.StatusCreated {
		t.Fatalf("登记 %s 返回 %d，期望 201：%s", name, code, raw)
	}
	var d struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &d); err != nil || d.ID == "" {
		t.Fatalf("登记响应没有 id：%s", raw)
	}
	return d.ID
}

const deviceTestToken = "harness-super-secret-token"

// ── 未启用 ─────────────────────────────────────────────────────

func TestDevicesDisabledReturns503(t *testing.T) {
	srv := newDeviceTestServer(t, nil)
	cases := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/admin/devices", nil},
		{http.MethodPost, "/v1/admin/devices", map[string]any{"name": "a", "url": "http://127.0.0.1:1"}},
		{http.MethodGet, "/v1/admin/devices/x", nil},
		{http.MethodPatch, "/v1/admin/devices/x", map[string]any{"name": "b"}},
		{http.MethodDelete, "/v1/admin/devices/x", nil},
		{http.MethodPost, "/v1/admin/devices/x/refresh", nil},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			code, body := deviceDo(t, srv, c.method, c.path, c.body, "")
			if code != http.StatusServiceUnavailable {
				t.Fatalf("返回 %d，期望 503：%s", code, body)
			}
			// 必须是 JSON 错误体：panic 被 withRecover 接住也是 500 JSON，
			// 但状态码不对就说明 devicesReady 没生效。
			var e map[string]any
			if err := json.Unmarshal(body, &e); err != nil {
				t.Fatalf("503 响应不是 JSON：%s", body)
			}
			if !strings.Contains(string(body), "未启用") {
				t.Fatalf("503 文案应说明没启用：%s", body)
			}
		})
	}
}

// ── happy path ─────────────────────────────────────────────────

// TestDevicesHappyPaths 把六条路由走一遍，顺带钉住「登记后立刻探测」
// 与「token 不出现在任何响应里」这两条硬规矩。
func TestDevicesHappyPaths(t *testing.T) {
	phoneSrv := newFakePhone(t)
	m := newDeviceRegistry(t)
	srv := newDeviceTestServer(t, m)

	// POST：201 + 立刻探测（probes 必须已经打过）。
	id := addDeviceAs(t, srv, "", "客厅手机", phoneSrv.srv.URL, deviceTestToken)
	if got := phoneSrv.probes.Load(); got == 0 {
		t.Fatal("登记后应立刻探测一次（ProbeNow 默认 true），但 harness 没收到 /v1/probe")
	}

	// GET 单个：在线状态来自刚才那次探测。
	code, body := deviceDo(t, srv, http.MethodGet, "/v1/admin/devices/"+id, nil, "")
	if code != http.StatusOK {
		t.Fatalf("GET 单个返回 %d：%s", code, body)
	}
	var got device.Device
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("GET 单个不是 JSON：%s", body)
	}
	if !got.Online || got.TenantID != devicePrincipalA.TenantID {
		t.Fatalf("设备状态不对（应在线且归属 tenant-a）：%+v", got)
	}
	if got.Probe == nil || !got.Probe.Proot.Available {
		t.Fatalf("探测快照没带回来：%+v", got.Probe)
	}

	// GET 列表：按名字排序，且空列表是 [] 而不是 null。
	code, body = deviceDo(t, srv, http.MethodGet, "/v1/admin/devices", nil, "")
	if code != http.StatusOK {
		t.Fatalf("GET 列表返回 %d：%s", code, body)
	}
	var list struct {
		Items []device.Device `json:"items"`
	}
	if err := json.Unmarshal(body, &list); err != nil || len(list.Items) != 1 {
		t.Fatalf("列表形状不对：%s", body)
	}
	// 再登记一台名字更小的，验证排序不是靠注册顺序碰运气。
	addDeviceAs(t, srv, "", "备用平板", phoneSrv.srv.URL, deviceTestToken)
	_, body = deviceDo(t, srv, http.MethodGet, "/v1/admin/devices", nil, "")
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("列表不是 JSON：%s", body)
	}
	if len(list.Items) != 2 || list.Items[0].Name != "备用平板" {
		t.Fatalf("列表没按名字排序：%+v", list.Items)
	}

	// PATCH：改并发上限与启用状态。
	code, body = deviceDo(t, srv, http.MethodPatch, "/v1/admin/devices/"+id,
		map[string]any{"maxMachines": 3, "enabled": false}, "")
	if code != http.StatusOK {
		t.Fatalf("PATCH 返回 %d：%s", code, body)
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("PATCH 响应不是 JSON：%s", body)
	}
	if got.MaxMachines != 3 || got.Enabled {
		t.Fatalf("PATCH 没生效：%+v", got)
	}

	// POST refresh：探测计数必须 +1，且仍在线。
	before := phoneSrv.probes.Load()
	code, body = deviceDo(t, srv, http.MethodPost, "/v1/admin/devices/"+id+"/refresh", nil, "")
	if code != http.StatusOK {
		t.Fatalf("refresh 返回 %d：%s", code, body)
	}
	if phoneSrv.probes.Load() <= before {
		t.Fatal("refresh 没有真的探测一次")
	}
	if err := json.Unmarshal(body, &got); err != nil || !got.Online {
		t.Fatalf("refresh 后应仍在线：%s", body)
	}

	// DELETE：204 且真的没了。
	code, body = deviceDo(t, srv, http.MethodDelete, "/v1/admin/devices/"+id, nil, "")
	if code != http.StatusNoContent {
		t.Fatalf("DELETE 返回 %d，期望 204：%s", code, body)
	}
	if code, body = deviceDo(t, srv, http.MethodGet, "/v1/admin/devices/"+id, nil, ""); code != http.StatusNotFound {
		t.Fatalf("删除后 GET 返回 %d，期望 404：%s", code, body)
	}
}

// ── token 不回显 ───────────────────────────────────────────────

// TestDevicesNeverLeakToken：登记时收下 token，但任何响应体里都不能出现它。
// token 能驱动别人的机器，泄露一次就等于把宿主交出去。
func TestDevicesNeverLeakToken(t *testing.T) {
	phoneSrv := newFakePhone(t)
	m := newDeviceRegistry(t)
	srv := newDeviceTestServer(t, m)

	id := addDeviceAs(t, srv, "", "带 token 的手机", phoneSrv.srv.URL, deviceTestToken)

	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/admin/devices", nil},
		{http.MethodGet, "/v1/admin/devices/" + id, nil},
		{http.MethodPost, "/v1/admin/devices/" + id + "/refresh", nil},
		{http.MethodPatch, "/v1/admin/devices/" + id, map[string]any{"name": "改名了"}},
	} {
		_, body := deviceDo(t, srv, c.method, c.path, c.body, "")
		if strings.Contains(string(body), deviceTestToken) {
			t.Fatalf("%s %s 的响应体里出现了 token：%s", c.method, c.path, body)
		}
	}

	// 反向：注册表内部必须真的存下了 token，否则重启后控制面就驱动不了这台机器。
	d, err := m.Get(t.Context(), id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if d.Token != deviceTestToken {
		t.Fatalf("注册表没存下 token（got %q）", d.Token)
	}
}

// ── 租户隔离 ───────────────────────────────────────────────────

// TestDevicesTenantIsolation：B 租户对 A 租户的设备一律 404，
// 不区分「不存在」与「不是你的」——403 会让对方拿去枚举 id。
func TestDevicesTenantIsolation(t *testing.T) {
	phoneSrv := newFakePhone(t)
	srv := newDeviceTestServer(t, newDeviceRegistry(t))
	id := addDeviceAs(t, srv, "", "A 的手机", phoneSrv.srv.URL, deviceTestToken)

	// 列表：B 只看得到自己的（这里一台都没有 → []）。
	code, body := deviceDo(t, srv, http.MethodGet, "/v1/admin/devices", nil, "tenant-b")
	if code != http.StatusOK {
		t.Fatalf("B 列表返回 %d：%s", code, body)
	}
	if !strings.Contains(string(body), `"items":[]`) {
		t.Fatalf("B 不该看到 A 的设备（空列表应是 []）：%s", body)
	}

	// 单个 / 改 / 移除 / 探测：全部 404。
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/admin/devices/" + id, nil},
		{http.MethodPatch, "/v1/admin/devices/" + id, map[string]any{"name": "被 B 改名"}},
		{http.MethodDelete, "/v1/admin/devices/" + id, nil},
		{http.MethodPost, "/v1/admin/devices/" + id + "/refresh", nil},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			code, body := deviceDo(t, srv, c.method, c.path, c.body, "tenant-b")
			if code != http.StatusNotFound {
				t.Fatalf("跨租户返回 %d，期望 404：%s", code, body)
			}
		})
	}

	// 确认 B 的越权尝试一件都没生效。
	code, body = deviceDo(t, srv, http.MethodGet, "/v1/admin/devices/"+id, nil, "")
	if code != http.StatusOK {
		t.Fatalf("A 自己再查返回 %d：%s", code, body)
	}
	var d device.Device
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("不是 JSON：%s", body)
	}
	if d.Name != "A 的手机" || d.TenantID != devicePrincipalA.TenantID {
		t.Fatalf("设备被跨租户改动了：%+v", d)
	}
}

// TestDeviceAddIgnoresBodyTenant：请求体里的 tenantId/query 必须被完全忽略，
// 归属只能来自 principal。
func TestDeviceAddIgnoresBodyTenant(t *testing.T) {
	phoneSrv := newFakePhone(t)
	srv := newDeviceTestServer(t, newDeviceRegistry(t))

	code, body := deviceDo(t, srv, http.MethodPost, "/v1/admin/devices?tenant=tenant-b",
		map[string]any{
			"name": "试图越权", "url": phoneSrv.srv.URL,
			"tenantId": "tenant-b", "tenant": "tenant-b",
		}, "")
	if code != http.StatusCreated {
		t.Fatalf("登记返回 %d：%s", code, body)
	}
	var d device.Device
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("不是 JSON：%s", body)
	}
	if d.TenantID != devicePrincipalA.TenantID {
		t.Fatalf("租户被请求体带偏了：%q（应恒为 %q）", d.TenantID, devicePrincipalA.TenantID)
	}
}

// ── 错误映射 ───────────────────────────────────────────────────

func TestDevicesDuplicateNameIs409(t *testing.T) {
	phoneSrv := newFakePhone(t)
	srv := newDeviceTestServer(t, newDeviceRegistry(t))
	addDeviceAs(t, srv, "", "重名手机", phoneSrv.srv.URL, deviceTestToken)

	code, body := deviceDo(t, srv, http.MethodPost, "/v1/admin/devices",
		map[string]any{"name": "重名手机", "url": phoneSrv.srv.URL}, "")
	if code != http.StatusConflict {
		t.Fatalf("重名返回 %d，期望 409：%s", code, body)
	}

	// PATCH 改成已占用的名字同样是 409。
	other := addDeviceAs(t, srv, "", "另一台", phoneSrv.srv.URL, deviceTestToken)
	code, body = deviceDo(t, srv, http.MethodPatch, "/v1/admin/devices/"+other,
		map[string]any{"name": "重名手机"}, "")
	if code != http.StatusConflict {
		t.Fatalf("PATCH 重名返回 %d，期望 409：%s", code, body)
	}
}

func TestDevicesNotFoundIs404(t *testing.T) {
	srv := newDeviceTestServer(t, newDeviceRegistry(t))
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/admin/devices/ghost", nil},
		{http.MethodPatch, "/v1/admin/devices/ghost", map[string]any{"name": "x"}},
		{http.MethodDelete, "/v1/admin/devices/ghost", nil},
		{http.MethodPost, "/v1/admin/devices/ghost/refresh", nil},
	} {
		code, body := deviceDo(t, srv, c.method, c.path, c.body, "")
		if code != http.StatusNotFound {
			t.Fatalf("%s %s 返回 %d，期望 404：%s", c.method, c.path, code, body)
		}
	}
}

func TestDevicesBadInputIs400(t *testing.T) {
	srv := newDeviceTestServer(t, newDeviceRegistry(t))
	cases := []struct {
		name string
		body any
	}{
		{"缺 name", map[string]any{"url": "http://127.0.0.1:1"}},
		{"缺 url", map[string]any{"name": "x"}},
		{"url scheme 不对", map[string]any{"name": "x", "url": "ftp://127.0.0.1"}},
		{"url 缺主机", map[string]any{"name": "x", "url": "http://"}},
		{"maxMachines 为负", map[string]any{"name": "x", "url": "http://127.0.0.1:1", "maxMachines": -1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, body := deviceDo(t, srv, http.MethodPost, "/v1/admin/devices", c.body, "")
			if code != http.StatusBadRequest {
				t.Fatalf("返回 %d，期望 400：%s", code, body)
			}
		})
	}

	// 非法 JSON 也是 400，不该是 500。
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/devices", strings.NewReader("{not json"))
	req = withPrincipal(req, devicePrincipalA)
	w := httptest.NewRecorder()
	h := &handler{cfg: Config{Devices: newDeviceRegistry(t)}, log: log.New(io.Discard, "", 0)}
	h.addDevice(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("非法 JSON 返回 %d，期望 400：%s", w.Code, w.Body.String())
	}
}

// ── refresh 刷新在线状态 ───────────────────────────────────────

// TestDeviceRefreshFlipsOnline：设备掉线后 refresh 必须把 Online 打掉，
// 且 LastError 带出原因——用户要能区分「刚抖一下」和「已经掉线」。
func TestDeviceRefreshFlipsOnline(t *testing.T) {
	phoneSrv := newFakePhone(t)
	srv := newDeviceTestServer(t, newDeviceRegistry(t))
	id := addDeviceAs(t, srv, "", "会掉线的手机", phoneSrv.srv.URL, deviceTestToken)

	code, body := deviceDo(t, srv, http.MethodGet, "/v1/admin/devices/"+id, nil, "")
	if code != http.StatusOK {
		t.Fatalf("GET 返回 %d：%s", code, body)
	}
	var d device.Device
	if err := json.Unmarshal(body, &d); err != nil || !d.Online {
		t.Fatalf("初始应在线：%s", body)
	}

	phoneSrv.fail.Store(true)
	code, body = deviceDo(t, srv, http.MethodPost, "/v1/admin/devices/"+id+"/refresh", nil, "")
	if code != http.StatusOK {
		t.Fatalf("refresh 返回 %d：%s", code, body)
	}
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("refresh 响应不是 JSON：%s", body)
	}
	if d.Online {
		t.Fatalf("探测失败后仍报在线：%+v", d)
	}
	if d.LastError == "" {
		t.Fatalf("掉线必须带出原因：%+v", d)
	}

	// 恢复后 refresh 必须把状态打回来。
	// d 必须重置：lastError 是 omitempty，响应里没有这个字段时 Unmarshal 不会清掉旧值。
	phoneSrv.fail.Store(false)
	_, body = deviceDo(t, srv, http.MethodPost, "/v1/admin/devices/"+id+"/refresh", nil, "")
	d = device.Device{}
	if err := json.Unmarshal(body, &d); err != nil || !d.Online || d.LastError != "" {
		t.Fatalf("恢复后应重新在线且清空错误：%s", body)
	}
}

// ── 审计 ───────────────────────────────────────────────────────

// TestDevicesAuditOmitsToken：审计表很多人看，token 写进去等于把宿主凭据公开。
func TestDevicesAuditOmitsToken(t *testing.T) {
	phoneSrv := newFakePhone(t)
	aud := &recordingAuditor{}
	m := newDeviceRegistry(t)
	h := &handler{cfg: Config{Devices: m, Auditor: aud}, log: log.New(io.Discard, "", 0)}
	as := func(fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			fn(w, r.WithContext(auth.WithPrincipal(r.Context(), devicePrincipalA)))
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/admin/devices", as(h.addDevice))
	mux.HandleFunc("PATCH /v1/admin/devices/{id}", as(h.patchDevice))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	code, body := deviceDo(t, srv, http.MethodPost, "/v1/admin/devices",
		map[string]any{"name": "审计机", "url": phoneSrv.srv.URL, "token": deviceTestToken}, "")
	if code != http.StatusCreated {
		t.Fatalf("登记返回 %d：%s", code, body)
	}
	var d device.Device
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("不是 JSON：%s", body)
	}
	if code, body = deviceDo(t, srv, http.MethodPatch, "/v1/admin/devices/"+d.ID,
		map[string]any{"token": "another-secret"}, ""); code != http.StatusOK {
		t.Fatalf("PATCH 返回 %d：%s", code, body)
	}

	aud.mu.Lock()
	defer aud.mu.Unlock()
	if len(aud.logs) != 2 {
		t.Fatalf("应有 add + update 两条审计，实际 %d 条", len(aud.logs))
	}
	for _, l := range aud.logs {
		if strings.Contains(string(l.Detail), deviceTestToken) ||
			strings.Contains(string(l.Detail), "another-secret") {
			t.Fatalf("审计 detail 里出现了 token：%s", l.Detail)
		}
	}
}
