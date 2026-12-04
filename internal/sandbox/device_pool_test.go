package sandbox

// device 池模式（多机）的契约测试。
//
// 假 harness 直接复用 device_test.go 的 fakeDevice（同包），这里只补一个假注册表：
// 池模式真正要钉住的是「挑了哪台、Exclude 有没有传、句柄打到哪台、映射表并发安全」。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/WangYulong666/astra-agent/internal/device"
	"github.com/WangYulong666/astra-agent/internal/phone"
)

// ── 假注册表 ────────────────────────────────────────────────────

// fakeRegistry 是 device.Manager 的最小实现：只实现池模式真正用到的那几个方法，
// 其余按契约返回零值（测试不会走到）。
type fakeRegistry struct {
	mu      sync.Mutex
	devices []device.Device
	picks   []device.PickRequest
	pickFn  func(req device.PickRequest, devs []device.Device) (device.Device, error)
}

func (r *fakeRegistry) Add(ctx context.Context, req device.AddRequest) (device.Device, error) {
	return device.Device{}, errors.New("fakeRegistry: 未实现 Add")
}

func (r *fakeRegistry) Update(ctx context.Context, id string, req device.UpdateRequest) (device.Device, error) {
	return device.Device{}, errors.New("fakeRegistry: 未实现 Update")
}

func (r *fakeRegistry) Remove(ctx context.Context, id string) error {
	return errors.New("fakeRegistry: 未实现 Remove")
}

func (r *fakeRegistry) Get(ctx context.Context, id string) (device.Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range r.devices {
		if d.ID == id {
			return d, nil
		}
	}
	return device.Device{}, device.ErrNotFound
}

func (r *fakeRegistry) List(ctx context.Context) ([]device.Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.devices), nil
}

func (r *fakeRegistry) Refresh(ctx context.Context, id string) (device.Device, error) {
	return r.Get(ctx, id)
}

func (r *fakeRegistry) RefreshAll(ctx context.Context) error { return nil }

func (r *fakeRegistry) Close() error { return nil }

// Pick 默认按「启用 + 在线 + 未被排除 + 未满载」挑第一台；都不满足时返回
// ErrNoDevice 并写清卡在哪一条——这正是 provider 必须原样保留的原因文本。
func (r *fakeRegistry) Pick(ctx context.Context, req device.PickRequest) (device.Device, error) {
	r.mu.Lock()
	r.picks = append(r.picks, req)
	fn := r.pickFn
	devs := slices.Clone(r.devices)
	r.mu.Unlock()

	if fn != nil {
		return fn(req, devs)
	}
	var reasons []string
	for _, d := range devs {
		switch {
		case !d.Enabled:
			reasons = append(reasons, d.Name+" 已停用")
		case !d.Online:
			reasons = append(reasons, d.Name+" 离线")
		case slices.Contains(req.Exclude, d.ID):
			// 已被本次 Create 排除，不算「没有可用设备」的原因
		case d.MaxMachines > 0 && d.Running >= d.MaxMachines:
			reasons = append(reasons, fmt.Sprintf("%s 已满载（%d/%d）", d.Name, d.Running, d.MaxMachines))
		default:
			return d, nil
		}
	}
	return device.Device{}, fmt.Errorf("%w: %s", device.ErrNoDevice, strings.Join(reasons, "；"))
}

func (r *fakeRegistry) pickCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.picks)
}

func (r *fakeRegistry) lastPick(t *testing.T) device.PickRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.picks) == 0 {
		t.Fatal("Pick 从未被调用")
	}
	return r.picks[len(r.picks)-1]
}

func (r *fakeRegistry) pickAt(t *testing.T, i int) device.PickRequest {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if i >= len(r.picks) {
		t.Fatalf("Pick 只被调用了 %d 次，取不到第 %d 次", len(r.picks), i)
	}
	return r.picks[i]
}

// poolDevice 造一台指向假 harness 的注册表设备。
func poolDevice(id, name string, f *fakeDevice, maxMachines, running int) device.Device {
	return device.Device{
		ID:          id,
		Name:        name,
		URL:         f.url,
		Token:       "tok-" + id,
		Enabled:     true,
		Online:      true,
		MaxMachines: maxMachines,
		Running:     running,
	}
}

func newPoolForTest(t *testing.T, r *fakeRegistry) *devicePoolProvider {
	t.Helper()
	p, ok := NewDevicePool(Options{DeviceRegistry: r}).(*devicePoolProvider)
	if !ok {
		t.Fatal("NewDevicePool 未返回 *devicePoolProvider")
	}
	return p
}

// reqCount 数假 harness 收到的、匹配 method+path 的请求数（用于断言「没打到这台」）。
func reqCount(f *fakeDevice, method, path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.reqs {
		if r.method == method && r.path == path {
			n++
		}
	}
	return n
}

// ── 单设备模式回归 ──────────────────────────────────────────────

func TestDevicePoolSingleDeviceUnchanged(t *testing.T) {
	f := newFakeDevice(t)
	// DeviceURL 非空 → 必须原样拿到 device.go 的单设备 provider
	p := NewDevicePool(Options{DeviceURL: f.url, DeviceToken: "dev-token"})
	dp, ok := p.(*deviceProvider)
	if !ok {
		t.Fatalf("DeviceURL 非空时应返回 *deviceProvider，得到 %T", p)
	}
	if dp.cfgErr != nil {
		t.Fatalf("不应有配置错误: %v", dp.cfgErr)
	}
	if dp.Name() != "device" {
		t.Fatalf("Name = %q", dp.Name())
	}

	sb, err := p.Create(context.Background(), CreateRequest{
		ID:    "single-1",
		Token: "tk",
		Agent: AgentSpec{Command: []string{"dsh"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sb.ID() != "single-1" {
		t.Fatalf("ID = %q", sb.ID())
	}
	rec := f.last(t, http.MethodPost, phone.PathMachines)
	if got := rec.header.Get("Authorization"); got != "Bearer dev-token" {
		t.Fatalf("单设备模式鉴权头变了: %q", got)
	}
	// 池 provider 不该被构造出来：注册表即使给了也不该被碰
	r := &fakeRegistry{devices: []device.Device{poolDevice("d1", "phone-a", f, 0, 0)}}
	if _, ok := NewDevicePool(Options{DeviceURL: f.url, DeviceRegistry: r}).(*deviceProvider); !ok {
		t.Fatal("DeviceURL 非空时必须优先单设备模式")
	}
	if r.pickCount() != 0 {
		t.Fatal("单设备模式不应调用 Pick")
	}
}

// ── 池模式 Create ───────────────────────────────────────────────

func TestDevicePoolCreatePicksAndBuilds(t *testing.T) {
	a := newFakeDevice(t)
	b := newFakeDevice(t)
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		poolDevice("d-b", "phone-b", b, 4, 0),
	}}
	p := newPoolForTest(t, r)

	sb, err := p.Create(context.Background(), CreateRequest{
		ID:       "sess-pool-1",
		Template: "proot:alpine",
		Token:    "tk",
		Agent:    AgentSpec{Command: []string{"dsh"}},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 1) Pick 收到的能力参数必须来自 parseTemplate
	pick := r.lastPick(t)
	if pick.Runtime != phone.RuntimeProot || pick.Rootfs != "alpine" {
		t.Fatalf("Pick 收到的 Runtime/Rootfs = %q/%q，期望 proot/alpine", pick.Runtime, pick.Rootfs)
	}
	if pick.TenantID != "" {
		t.Fatalf("TenantID 必须留空（租户过滤由 API 层在注册时保证），得到 %q", pick.TenantID)
	}

	// 2) machine 建在挑中的那台设备上，且用那台设备的 token 鉴权
	if reqCount(a, http.MethodPost, phone.PathMachines) != 1 {
		t.Fatal("machine 应建在第一台设备上")
	}
	if reqCount(b, http.MethodPost, phone.PathMachines) != 0 {
		t.Fatal("不该碰第二台设备")
	}
	rec := a.last(t, http.MethodPost, phone.PathMachines)
	if got := rec.header.Get("Authorization"); got != "Bearer tok-d-a" {
		t.Fatalf("应使用设备自己的 token，得到 %q", got)
	}
	var payload phone.CreateMachineRequest
	if err := json.Unmarshal(rec.body, &payload); err != nil {
		t.Fatalf("请求体: %v", err)
	}
	if payload.Runtime != phone.RuntimeProot || payload.Rootfs != "alpine" {
		t.Fatalf("建 machine 的 runtime/rootfs = %q/%q", payload.Runtime, payload.Rootfs)
	}
	if payload.Workspace != "" {
		t.Fatalf("宿主 workspace 不该发到手机上: %q", payload.Workspace)
	}

	// 3) 映射建立
	if got, ok := p.lookup("sess-pool-1"); !ok || got != "d-a" {
		t.Fatalf("映射 = %q/%v，期望 d-a", got, ok)
	}

	// 4) 句柄的端点指向那台设备
	if !strings.Contains(sb.Endpoint().URL, "sess-pool-1") {
		t.Fatalf("Endpoint = %q", sb.Endpoint().URL)
	}
	if ep := sb.Endpoint().URL; !strings.HasPrefix(ep, "ws://") {
		t.Fatalf("Endpoint scheme = %q", ep)
	}
	// 端点 host 必须是被挑中那台设备的 host
	if !strings.Contains(sb.Endpoint().URL, strings.TrimPrefix(a.url, "http://")) {
		t.Fatalf("Endpoint 应指向设备 a（%s），得到 %q", a.url, sb.Endpoint().URL)
	}
}

func TestDevicePoolCreateNativeTemplate(t *testing.T) {
	f := newFakeDevice(t)
	r := &fakeRegistry{devices: []device.Device{poolDevice("d1", "phone-a", f, 0, 0)}}
	p := newPoolForTest(t, r)

	if _, err := p.Create(context.Background(), CreateRequest{ID: "s1", Template: ""}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	pick := r.lastPick(t)
	if pick.Runtime != phone.RuntimeNative || pick.Rootfs != "" {
		t.Fatalf("空模板应请求 native，得到 %q/%q", pick.Runtime, pick.Rootfs)
	}
}

// ── 容量：满载 ──────────────────────────────────────────────────

func TestDevicePoolCreateNoDeviceKeepsReason(t *testing.T) {
	f := newFakeDevice(t)
	// 只有一台且已满载
	r := &fakeRegistry{devices: []device.Device{poolDevice("d1", "phone-a", f, 2, 2)}}
	p := newPoolForTest(t, r)

	_, err := p.Create(context.Background(), CreateRequest{ID: "sess-full"})
	if err == nil {
		t.Fatal("满载时应报错")
	}
	if !errors.Is(err, device.ErrNoDevice) {
		t.Fatalf("应保留 ErrNoDevice，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "已满载") {
		t.Fatalf("错误必须保留 Pick 的原因（已满载），得到 %v", err)
	}
	// 不该在满载设备上硬建 machine
	if reqCount(f, http.MethodPost, phone.PathMachines) != 0 {
		t.Fatal("满载设备上不应发建 machine 请求")
	}
	if r.pickCount() != 1 {
		t.Fatalf("Pick 次数 = %d，期望 1（挑不到就直接失败，不重试）", r.pickCount())
	}
}

// ── 重试：换下一台 ──────────────────────────────────────────────

func TestDevicePoolCreateRetriesNextDevice(t *testing.T) {
	a := newFakeDevice(t)
	a.mu.Lock()
	a.createStatus = http.StatusInternalServerError // 第一台建 machine 失败
	a.mu.Unlock()
	b := newFakeDevice(t)

	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		poolDevice("d-b", "phone-b", b, 4, 0),
	}}
	p := newPoolForTest(t, r)

	sb, err := p.Create(context.Background(), CreateRequest{ID: "sess-retry", Token: "tk"})
	if err != nil {
		t.Fatalf("换设备后应成功: %v", err)
	}
	if sb.ID() != "sess-retry" {
		t.Fatalf("ID = %q", sb.ID())
	}
	if r.pickCount() != 2 {
		t.Fatalf("Pick 次数 = %d，期望 2", r.pickCount())
	}
	// 第二次 Pick 必须带上失败设备的 Exclude
	second := r.pickAt(t, 1)
	if !slices.Equal(second.Exclude, []string{"d-a"}) {
		t.Fatalf("第二次 Pick 的 Exclude = %v，期望 [d-a]", second.Exclude)
	}
	// machine 建在第二台
	if reqCount(a, http.MethodPost, phone.PathMachines) != 1 {
		t.Fatal("第一台应被尝试过一次")
	}
	if reqCount(b, http.MethodPost, phone.PathMachines) != 1 {
		t.Fatal("machine 应建在第二台")
	}
	if got, _ := p.lookup("sess-retry"); got != "d-b" {
		t.Fatalf("映射应指向 d-b，得到 %q", got)
	}
	// 句柄属于第二台：Exec 必须打到 b
	if _, err := sb.Exec(context.Background(), []string{"true"}, ExecOpts{}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if reqCount(b, http.MethodPost, "/v1/machines/sess-retry/exec") != 1 {
		t.Fatal("Exec 应打到第二台设备")
	}
	if reqCount(a, http.MethodPost, "/v1/machines/sess-retry/exec") != 0 {
		t.Fatal("Exec 不应打到第一台设备")
	}
}

func TestDevicePoolCreateGivesUpAfterMaxAttempts(t *testing.T) {
	f := newFakeDevice(t)
	f.mu.Lock()
	f.createStatus = http.StatusInternalServerError
	f.mu.Unlock()
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d1", "p1", f, 0, 0),
		poolDevice("d2", "p2", f, 0, 0),
		poolDevice("d3", "p3", f, 0, 0),
		poolDevice("d4", "p4", f, 0, 0),
	}}
	p := newPoolForTest(t, r)

	_, err := p.Create(context.Background(), CreateRequest{ID: "sess-fail"})
	if err == nil {
		t.Fatal("全部失败时应报错")
	}
	if r.pickCount() != devicePoolAttempts {
		t.Fatalf("Pick 次数 = %d，期望 %d", r.pickCount(), devicePoolAttempts)
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("错误应保留最后一次失败原因: %v", err)
	}
	if _, ok := p.lookup("sess-fail"); ok {
		t.Fatal("失败的 machine 不应留下映射")
	}
}

func TestDevicePoolCreateCtxCanceledStopsRetry(t *testing.T) {
	f := newFakeDevice(t)
	f.mu.Lock()
	f.createStatus = http.StatusInternalServerError
	f.mu.Unlock()
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d1", "p1", f, 0, 0),
		poolDevice("d2", "p2", f, 0, 0),
	}}
	p := newPoolForTest(t, r)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Create(ctx, CreateRequest{ID: "sess-ctx"}); err == nil {
		t.Fatal("ctx 已取消应报错")
	}
	if r.pickCount() != 1 {
		t.Fatalf("ctx 取消后不该继续重试，Pick 次数 = %d", r.pickCount())
	}
}

// ── Acquire：映射丢失时遍历找回 ─────────────────────────────────

func TestDevicePoolAcquireLocatesAcrossDevices(t *testing.T) {
	a := newFakeDevice(t)
	b := newFakeDevice(t)
	// machine 只存在于第二台设备上，且池 provider 的映射表是空的
	b.put(phone.Machine{
		ID: "sess-orphan", State: phone.StateRunning, Token: "tk-b",
		Workspace: "/data/astra/sess-orphan", CreatedAt: fixedDeviceTime,
	})
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		poolDevice("d-b", "phone-b", b, 4, 0),
	}}
	p := newPoolForTest(t, r)
	if p.mapped() != 0 {
		t.Fatal("映射表应为空")
	}

	sb, err := p.Acquire(context.Background(), "sess-orphan")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if sb.ID() != "sess-orphan" || sb.Endpoint().Token != "tk-b" {
		t.Fatalf("句柄不对: id=%q ep=%+v", sb.ID(), sb.Endpoint())
	}
	if got, ok := p.lookup("sess-orphan"); !ok || got != "d-b" {
		t.Fatalf("应补上映射 d-b，得到 %q/%v", got, ok)
	}
	// 句柄绑定在设备 b 上
	if _, err := sb.Exec(context.Background(), []string{"true"}, ExecOpts{}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if reqCount(b, http.MethodPost, "/v1/machines/sess-orphan/exec") != 1 {
		t.Fatal("Exec 应打到设备 b")
	}
	if reqCount(a, http.MethodPost, "/v1/machines/sess-orphan/exec") != 0 {
		t.Fatal("Exec 不应打到设备 a")
	}
}

func TestDevicePoolAcquireUsesMappingFastPath(t *testing.T) {
	a := newFakeDevice(t)
	b := newFakeDevice(t)
	a.put(phone.Machine{ID: "sess-m", State: phone.StateRunning, Token: "tk-a"})
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		poolDevice("d-b", "phone-b", b, 4, 0),
	}}
	p := newPoolForTest(t, r)
	p.bind("sess-m", "d-a")

	if _, err := p.Acquire(context.Background(), "sess-m"); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	// 命中映射时不该去扫其它设备
	if reqCount(b, http.MethodGet, phone.PathMachines) != 0 {
		t.Fatal("映射命中时不应扫描其它设备")
	}
}

func TestDevicePoolAcquireNotFound(t *testing.T) {
	a := newFakeDevice(t)
	b := newFakeDevice(t)
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		poolDevice("d-b", "phone-b", b, 4, 0),
	}}
	p := newPoolForTest(t, r)

	if _, err := p.Acquire(context.Background(), "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("应返回 ErrNotFound，得到 %v", err)
	}
}

func TestDevicePoolAcquireNotRunning(t *testing.T) {
	a := newFakeDevice(t)
	a.put(phone.Machine{ID: "sess-paused", State: phone.StatePaused, Token: "tk"})
	r := &fakeRegistry{devices: []device.Device{poolDevice("d-a", "phone-a", a, 4, 0)}}
	p := newPoolForTest(t, r)

	_, err := p.Acquire(context.Background(), "sess-paused")
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("应返回 ErrNotRunning，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "Resume") {
		t.Fatalf("错误应提示可 Resume: %v", err)
	}
	if !strings.Contains(err.Error(), "phone-a") {
		t.Fatalf("错误应指出是哪台设备: %v", err)
	}
}

func TestDevicePoolAcquireStaleMappingFallsBackToScan(t *testing.T) {
	a := newFakeDevice(t)
	b := newFakeDevice(t)
	b.put(phone.Machine{ID: "sess-moved", State: phone.StateRunning, Token: "tk-b"})
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		poolDevice("d-b", "phone-b", b, 4, 0),
	}}
	p := newPoolForTest(t, r)
	p.bind("sess-moved", "d-a") // 映射指向一台没有该 machine 的设备

	sb, err := p.Acquire(context.Background(), "sess-moved")
	if err != nil {
		t.Fatalf("映射过期时应靠遍历找回: %v", err)
	}
	if sb.Endpoint().Token != "tk-b" {
		t.Fatalf("应拿到设备 b 上的 machine: %+v", sb.Endpoint())
	}
	if got, _ := p.lookup("sess-moved"); got != "d-b" {
		t.Fatalf("映射应被修正为 d-b，得到 %q", got)
	}
}

// ── Destroy ────────────────────────────────────────────────────

func TestDevicePoolDestroy(t *testing.T) {
	a := newFakeDevice(t)
	b := newFakeDevice(t)
	b.put(phone.Machine{ID: "sess-del", State: phone.StateRunning})
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		poolDevice("d-b", "phone-b", b, 4, 0),
	}}
	p := newPoolForTest(t, r)

	if err := p.Destroy(context.Background(), "sess-del"); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if b.machineCount() != 0 {
		t.Fatal("machine 应已从设备 b 删除")
	}
	if _, ok := p.lookup("sess-del"); ok {
		t.Fatal("Destroy 后应清掉映射")
	}

	// 不存在 → 幂等成功
	if err := p.Destroy(context.Background(), "ghost"); err != nil {
		t.Fatalf("不存在的 machine 应视为成功，得到 %v", err)
	}
}

func TestDevicePoolDestroyOfflineDeviceDoesNotBreak(t *testing.T) {
	a := newFakeDevice(t)
	// 设备 a 已下线：列表请求会失败
	r := &fakeRegistry{devices: []device.Device{
		{ID: "d-a", Name: "phone-a", URL: "http://127.0.0.1:1", Token: "t", Enabled: true, Online: false},
	}}
	_ = a
	p := newPoolForTest(t, r)

	if err := p.Destroy(context.Background(), "whatever"); err != nil {
		t.Fatalf("设备全离线时 Destroy 应幂等成功，得到 %v", err)
	}
}

// ── List ───────────────────────────────────────────────────────

func TestDevicePoolListMergesDevices(t *testing.T) {
	a := newFakeDevice(t)
	b := newFakeDevice(t)
	a.put(phone.Machine{
		ID: "m-a", State: phone.StateRunning, Token: "ta", ProxyPort: 40123,
		CreatedAt: fixedDeviceTime, Detail: "android 15",
	})
	b.put(phone.Machine{ID: "m-b", State: phone.StatePaused, Token: "tb", CreatedAt: fixedDeviceTime})
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		poolDevice("d-b", "phone-b", b, 4, 0),
	}}
	p := newPoolForTest(t, r)

	infos, err := p.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(infos) != 2 {
		t.Fatalf("应合并出 2 条，得到 %d: %+v", len(infos), infos)
	}
	byID := map[string]Info{}
	for _, in := range infos {
		byID[in.ID] = in
	}
	ia, ok := byID["m-a"]
	if !ok {
		t.Fatalf("缺少 m-a: %+v", infos)
	}
	ib := byID["m-b"]
	if ia.Provider != "device" || ib.Provider != "device" {
		t.Fatalf("Provider 应仍为 device: %+v / %+v", ia, ib)
	}
	if ia.State != StateRunning || ib.State != StatePaused {
		t.Fatalf("状态不对: %v / %v", ia.State, ib.State)
	}
	// Detail 必须能看出是哪台机器
	if !strings.Contains(ia.Detail, "device=phone-a/d-a") {
		t.Fatalf("m-a 的 Detail 应带设备名: %q", ia.Detail)
	}
	if !strings.Contains(ib.Detail, "device=phone-b/d-b") {
		t.Fatalf("m-b 的 Detail 应带设备名: %q", ib.Detail)
	}
	// 原有 Detail 不能被吞
	if !strings.Contains(ia.Detail, "android 15") || !strings.Contains(ia.Detail, "proxyPort=40123") {
		t.Fatalf("m-a 的 Detail 丢了原有信息: %q", ia.Detail)
	}
	// 端点各自指向自己的设备
	if !strings.Contains(ia.Endpoint.URL, strings.TrimPrefix(a.url, "http://")) {
		t.Fatalf("m-a 端点应指向设备 a: %q", ia.Endpoint.URL)
	}
	if !strings.Contains(ib.Endpoint.URL, strings.TrimPrefix(b.url, "http://")) {
		t.Fatalf("m-b 端点应指向设备 b: %q", ib.Endpoint.URL)
	}
	// List 顺带补全映射
	if got, _ := p.lookup("m-a"); got != "d-a" {
		t.Fatalf("m-a 映射 = %q", got)
	}
	if got, _ := p.lookup("m-b"); got != "d-b" {
		t.Fatalf("m-b 映射 = %q", got)
	}
}

func TestDevicePoolListSkipsOfflineDevice(t *testing.T) {
	a := newFakeDevice(t)
	a.put(phone.Machine{ID: "m-a", State: phone.StateRunning, Token: "ta"})
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		{ID: "d-dead", Name: "phone-dead", URL: "http://127.0.0.1:1", Token: "t", Enabled: true, Online: false},
	}}
	p := newPoolForTest(t, r)

	infos, err := p.List(context.Background())
	if err != nil {
		t.Fatalf("单台掉线不该让 List 失败: %v", err)
	}
	if len(infos) != 1 || infos[0].ID != "m-a" {
		t.Fatalf("应只返回存活设备的 machine: %+v", infos)
	}
}

func TestDevicePoolListAllDevicesDown(t *testing.T) {
	r := &fakeRegistry{devices: []device.Device{
		{ID: "d-dead", Name: "phone-dead", URL: "http://127.0.0.1:1", Token: "t", Enabled: true, Online: false},
	}}
	p := newPoolForTest(t, r)

	if _, err := p.List(context.Background()); err == nil {
		t.Fatal("所有设备都连不上时不能返回空列表（那是「连不上」不是「没有沙箱」）")
	}
}

func TestDevicePoolListEmptyRegistry(t *testing.T) {
	p := newPoolForTest(t, &fakeRegistry{})
	infos, err := p.List(context.Background())
	if err != nil {
		t.Fatalf("空注册表应返回空列表: %v", err)
	}
	if len(infos) != 0 {
		t.Fatalf("应为空，得到 %+v", infos)
	}
}

// ── 句柄打到正确设备 ────────────────────────────────────────────

func TestDevicePoolHandleStaysOnItsDevice(t *testing.T) {
	a := newFakeDevice(t)
	b := newFakeDevice(t)
	r := &fakeRegistry{devices: []device.Device{
		poolDevice("d-a", "phone-a", a, 4, 0),
		poolDevice("d-b", "phone-b", b, 4, 0),
	}}
	p := newPoolForTest(t, r)

	// 强制挑第二台
	r.mu.Lock()
	r.pickFn = func(req device.PickRequest, devs []device.Device) (device.Device, error) {
		return devs[1], nil
	}
	r.mu.Unlock()

	sb, err := p.Create(context.Background(), CreateRequest{ID: "sess-h", Token: "tk"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	ctx := context.Background()
	if _, err := sb.Exec(ctx, []string{"echo"}, ExecOpts{}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if _, err := sb.Info(ctx); err != nil {
		t.Fatalf("Info: %v", err)
	}
	if err := sb.Pause(ctx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := sb.Resume(ctx); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := sb.Kill(ctx); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	for _, c := range []struct{ method, path string }{
		{http.MethodPost, "/v1/machines/sess-h/exec"},
		{http.MethodGet, "/v1/machines/sess-h"},
		{http.MethodPost, "/v1/machines/sess-h/pause"},
		{http.MethodPost, "/v1/machines/sess-h/resume"},
		{http.MethodDelete, "/v1/machines/sess-h"},
	} {
		if reqCount(b, c.method, c.path) == 0 {
			t.Fatalf("设备 b 应收到 %s %s", c.method, c.path)
		}
		if reqCount(a, c.method, c.path) != 0 {
			t.Fatalf("设备 a 不应收到 %s %s", c.method, c.path)
		}
	}
	// 快照仍明确不支持
	if _, err := sb.Snapshot(ctx, "s"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Snapshot 应为 ErrUnsupported，得到 %v", err)
	}
}

// ── 并发 ───────────────────────────────────────────────────────

func TestDevicePoolConcurrentCreate(t *testing.T) {
	f := newFakeDevice(t)
	r := &fakeRegistry{devices: []device.Device{poolDevice("d1", "phone-a", f, 0, 0)}}
	p := newPoolForTest(t, r)

	const n = 10
	var wg sync.WaitGroup
	errs := make([]error, n)
	sbs := make([]Sandbox, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sbs[i], errs[i] = p.Create(context.Background(), CreateRequest{
				ID:    fmt.Sprintf("sess-c%02d", i),
				Token: fmt.Sprintf("tk-%02d", i),
			})
		}(i)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("第 %d 个 Create 失败: %v", i, errs[i])
		}
		if sbs[i] == nil || sbs[i].ID() != fmt.Sprintf("sess-c%02d", i) {
			t.Fatalf("第 %d 个句柄不对: %+v", i, sbs[i])
		}
	}
	if p.mapped() != n {
		t.Fatalf("映射表应有 %d 条，得到 %d", n, p.mapped())
	}
	for i := 0; i < n; i++ {
		if got, ok := p.lookup(fmt.Sprintf("sess-c%02d", i)); !ok || got != "d1" {
			t.Fatalf("sess-c%02d 映射 = %q/%v", i, got, ok)
		}
	}
	if f.machineCount() != n {
		t.Fatalf("设备上应有 %d 个 machine，得到 %d", n, f.machineCount())
	}
	// 并发读写映射表（-race 会抓）
	var wg2 sync.WaitGroup
	for i := 0; i < n; i++ {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			id := fmt.Sprintf("sess-c%02d", i)
			_, _ = p.lookup(id)
			_ = p.mapped()
			p.unbind(id)
			p.bind(id, "d1")
		}(i)
	}
	wg2.Wait()
}

// ── 边界 ───────────────────────────────────────────────────────

func TestDevicePoolInvalidID(t *testing.T) {
	f := newFakeDevice(t)
	r := &fakeRegistry{devices: []device.Device{poolDevice("d1", "phone-a", f, 0, 0)}}
	p := newPoolForTest(t, r)

	if _, err := p.Create(context.Background(), CreateRequest{ID: "../bad"}); err == nil {
		t.Fatal("非法 ID 应被拒绝")
	}
	if _, err := p.Acquire(context.Background(), "../bad"); err == nil {
		t.Fatal("非法 ID 应被拒绝")
	}
	if err := p.Destroy(context.Background(), "../bad"); err == nil {
		t.Fatal("非法 ID 应被拒绝")
	}
	if r.pickCount() != 0 {
		t.Fatal("非法 ID 不该走到 Pick")
	}
}

func TestDevicePoolUnconfigured(t *testing.T) {
	// DeviceURL 与 Registry 都为空 → 仍由 NewDevice 给出明确错误
	p := NewDevicePool(Options{})
	if _, ok := p.(*deviceProvider); !ok {
		t.Fatalf("两者都为空时应返回 *deviceProvider，得到 %T", p)
	}
	if _, err := p.Create(context.Background(), CreateRequest{ID: "x"}); err == nil {
		t.Fatal("应返回配置错误")
	} else if !strings.Contains(err.Error(), "DeviceURL") {
		t.Fatalf("错误应指明 DeviceURL: %v", err)
	}
}

func TestDevicePoolName(t *testing.T) {
	p := newPoolForTest(t, &fakeRegistry{})
	if p.Name() != "device" {
		t.Fatalf("Name = %q，池模式仍应叫 device", p.Name())
	}
	if !strings.Contains(p.String(), "device(pool") {
		t.Fatalf("String = %q", p.String())
	}
}
