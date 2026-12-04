package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/WangYulong666/astra-agent/internal/phone"
)

// ── 假 harness ──────────────────────────────────────────────────

// gate 统计同时在飞的请求数，用来验证 RefreshAll 的并发上限。
type gate struct {
	mu       sync.Mutex
	cur, max int
}

func (g *gate) enter() {
	g.mu.Lock()
	g.cur++
	if g.cur > g.max {
		g.max = g.cur
	}
	g.mu.Unlock()
}

func (g *gate) leave() {
	g.mu.Lock()
	g.cur--
	g.mu.Unlock()
}

func (g *gate) maxSeen() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.max
}

// fakeHarness 实现 phone 协议里注册表用到的两个接口。
type fakeHarness struct {
	mu          sync.Mutex
	probe       phone.Probe
	machines    []phone.Machine
	failProbe   int // >0：还剩几次失败；-1：一直失败；0：正常
	probeStatus int
	probeBody   string
	probeCalls  int
	listCalls   int
	wantToken   string

	gate  *gate
	delay time.Duration
}

func (f *fakeHarness) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.gate != nil {
		f.gate.enter()
		defer f.gate.leave()
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.wantToken != "" && r.Header.Get("Authorization") != "Bearer "+f.wantToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case phone.PathProbe:
		f.probeCalls++
		if f.failProbe != 0 {
			if f.failProbe > 0 {
				f.failProbe--
			}
			code := f.probeStatus
			if code == 0 {
				code = http.StatusInternalServerError
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(f.probeBody))
			return
		}
		_ = json.NewEncoder(w).Encode(f.probe)
	case phone.PathMachines:
		f.listCalls++
		_ = json.NewEncoder(w).Encode(phone.MachineList{Machines: f.machines})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeHarness) calls() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probeCalls, f.listCalls
}

func (f *fakeHarness) setFail(n int) {
	f.mu.Lock()
	f.failProbe = n
	f.mu.Unlock()
}

func newHarness(t *testing.T, probe phone.Probe, machines int) (*fakeHarness, *httptest.Server) {
	t.Helper()
	f := &fakeHarness{probe: probe, machines: make([]phone.Machine, machines)}
	for i := range f.machines {
		f.machines[i] = phone.Machine{ID: fmt.Sprintf("m%d", i), State: phone.StateRunning}
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func prootProbe(available bool, distros ...string) phone.Probe {
	return phone.Probe{
		OS:    "linux",
		Arch:  "arm64",
		Proot: phone.ProotInfo{Available: available, Distros: distros},
		CPUs:  4,
		MemMB: 2048,
	}
}

func newManager(t *testing.T, cfg Config) Manager {
	t.Helper()
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Second
	}
	if cfg.Interval == 0 {
		cfg.Interval = time.Hour // 默认别让后台巡检干扰断言
	}
	if cfg.OfflineAfter == 0 {
		cfg.OfflineAfter = 3
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func mustAdd(t *testing.T, m Manager, req AddRequest) Device {
	t.Helper()
	d, err := m.Add(context.Background(), req)
	if err != nil {
		t.Fatalf("Add(%q): %v", req.Name, err)
	}
	return d
}

// ── CRUD ───────────────────────────────────────────────────────

func TestAddGetListUpdateRemove(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})

	d := mustAdd(t, m, AddRequest{
		Name:        " phone-a ",
		URL:         "http://127.0.0.1:40100/",
		Token:       "secret",
		Labels:      map[string]string{"zone": "home"},
		MaxMachines: 2,
		TenantID:    "t1",
	})
	if len(d.ID) != 12 {
		t.Fatalf("id 应为 12 位 hex，得到 %q", d.ID)
	}
	for _, c := range d.ID {
		if !strings.ContainsRune("0123456789abcdef", c) {
			t.Fatalf("id 应为 hex，得到 %q", d.ID)
		}
	}
	if d.Name != "phone-a" {
		t.Fatalf("name 应去掉首尾空白，得到 %q", d.Name)
	}
	if d.URL != "http://127.0.0.1:40100" {
		t.Fatalf("url 应去掉尾部 /，得到 %q", d.URL)
	}
	if !d.Enabled || d.Online {
		t.Fatalf("新设备应 Enabled=true Online=false，得到 %v/%v", d.Enabled, d.Online)
	}

	got, err := m.Get(ctx, d.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Token != "secret" || got.TenantID != "t1" || got.MaxMachines != 2 {
		t.Fatalf("Get 丢字段: %+v", got)
	}

	list, err := m.List(ctx)
	if err != nil || len(list) != 1 || list[0].ID != d.ID {
		t.Fatalf("List = %v, %v", list, err)
	}

	// 重名
	if _, err := m.Add(ctx, AddRequest{Name: "phone-a", URL: "http://127.0.0.1:1"}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("重名应返回 ErrDuplicate，得到 %v", err)
	}

	// Update：指针 nil = 不改
	name := "phone-b"
	enabled := false
	maxMachines := 5
	labels := map[string]string{"zone": "office"}
	up, err := m.Update(ctx, d.ID, UpdateRequest{Name: &name, Enabled: &enabled, MaxMachines: &maxMachines, Labels: &labels})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if up.Name != "phone-b" || up.Enabled || up.MaxMachines != 5 || up.Labels["zone"] != "office" {
		t.Fatalf("Update 结果不对: %+v", up)
	}
	if up.URL != d.URL || up.Token != "secret" || up.TenantID != "t1" {
		t.Fatalf("nil 字段不该被改: %+v", up)
	}

	// 改名撞名
	other := mustAdd(t, m, AddRequest{Name: "phone-c", URL: "http://127.0.0.1:2"})
	if _, err := m.Update(ctx, d.ID, UpdateRequest{Name: &other.Name}); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("改成已有名字应返回 ErrDuplicate，得到 %v", err)
	}

	// 不存在
	if _, err := m.Get(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get 不存在应 ErrNotFound，得到 %v", err)
	}
	if _, err := m.Update(ctx, "nope", UpdateRequest{Name: &name}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Update 不存在应 ErrNotFound，得到 %v", err)
	}
	if err := m.Remove(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Remove 不存在应 ErrNotFound，得到 %v", err)
	}

	if err := m.Remove(ctx, d.ID); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := m.Get(ctx, d.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Remove 后 Get 应 ErrNotFound，得到 %v", err)
	}
	list, _ = m.List(ctx)
	if len(list) != 1 || list[0].ID != other.ID {
		t.Fatalf("Remove 后 List = %v", list)
	}
}

func TestAddRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})

	cases := []struct {
		name string
		req  AddRequest
	}{
		{"空 name", AddRequest{Name: "   ", URL: "http://127.0.0.1:1"}},
		{"空 url", AddRequest{Name: "a", URL: ""}},
		{"非法 url", AddRequest{Name: "a", URL: "http://[::1"}},
		{"scheme 不对", AddRequest{Name: "a", URL: "ftp://127.0.0.1:1"}},
		{"缺主机名", AddRequest{Name: "a", URL: "http://"}},
		{"负 maxMachines", AddRequest{Name: "a", URL: "http://127.0.0.1:1", MaxMachines: -1}},
	}
	for _, c := range cases {
		if _, err := m.Add(ctx, c.req); err == nil {
			t.Fatalf("%s: 应当被拒绝", c.name)
		}
	}
	list, _ := m.List(ctx)
	if len(list) != 0 {
		t.Fatalf("被拒绝的请求不该留下设备: %v", list)
	}

	// https 与带子路径都合法，且只去尾部 "/"
	d := mustAdd(t, m, AddRequest{Name: "ok", URL: "https://phone.example.com/harness//"})
	if d.URL != "https://phone.example.com/harness" {
		t.Fatalf("url 规范化不对: %q", d.URL)
	}
}

func TestUpdateRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})
	d := mustAdd(t, m, AddRequest{Name: "a", URL: "http://127.0.0.1:1", MaxMachines: 3})

	empty := ""
	bad := "ftp://x"
	neg := -2
	if _, err := m.Update(ctx, d.ID, UpdateRequest{Name: &empty}); err == nil {
		t.Fatal("空 name 应被拒绝")
	}
	if _, err := m.Update(ctx, d.ID, UpdateRequest{URL: &bad}); err == nil {
		t.Fatal("非法 url 应被拒绝")
	}
	if _, err := m.Update(ctx, d.ID, UpdateRequest{MaxMachines: &neg}); err == nil {
		t.Fatal("负 maxMachines 应被拒绝")
	}
	got, _ := m.Get(ctx, d.ID)
	if got.Name != "a" || got.URL != "http://127.0.0.1:1" || got.MaxMachines != 3 {
		t.Fatalf("被拒绝的 Update 不该改状态: %+v", got)
	}
}

// ── 副本语义 ───────────────────────────────────────────────────

func TestReturnedValuesAreCopies(t *testing.T) {
	ctx := context.Background()
	probe := prootProbe(true, "alpine")
	probe.ExecDirs = []phone.ExecProbe{{Dir: "/data/local/tmp", OK: true}}
	probe.Warnings = []string{"共享存储 noexec"}
	_, srv := newHarness(t, probe, 1)

	m := newManager(t, Config{})
	labels := map[string]string{"zone": "home"}
	d := mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL, Labels: labels, ProbeNow: true})

	// Add 的入参 map 与返回值都不能反向影响内部
	labels["zone"] = "mutated-input"
	d.Labels["zone"] = "mutated-return"
	d.Probe.Proot.Distros[0] = "hacked"
	d.Probe.OS = "hacked"
	d.Probe.ExecDirs[0].Dir = "hacked"
	d.Probe.Warnings[0] = "hacked"
	d.Running = 99

	got, err := m.Get(ctx, d.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Labels["zone"] != "home" {
		t.Fatalf("Labels 被外部改到了: %v", got.Labels)
	}
	if got.Probe.Proot.Distros[0] != "alpine" || got.Probe.OS != "linux" {
		t.Fatalf("Probe 被外部改到了: %+v", got.Probe)
	}
	if got.Probe.ExecDirs[0].Dir != "/data/local/tmp" || got.Probe.Warnings[0] != "共享存储 noexec" {
		t.Fatalf("Probe 切片被外部改到了: %+v", got.Probe)
	}
	if got.Running != 1 {
		t.Fatalf("Running 被外部改到了: %d", got.Running)
	}

	// List 同理
	list, _ := m.List(ctx)
	list[0].Labels["zone"] = "hacked-list"
	list[0].Probe.OS = "hacked-list"
	again, _ := m.List(ctx)
	if again[0].Labels["zone"] != "home" || again[0].Probe.OS != "linux" {
		t.Fatalf("List 返回的不是副本: %+v", again[0])
	}
}

// ── 探测 ───────────────────────────────────────────────────────

func TestProbeSuccess(t *testing.T) {
	ctx := context.Background()
	f, srv := newHarness(t, prootProbe(true, "alpine"), 2)
	f.wantToken = "devtoken"

	m := newManager(t, Config{})
	d := mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL, Token: "devtoken", ProbeNow: true})

	if !d.Online || d.Running != 2 || d.Fails != 0 || d.LastError != "" {
		t.Fatalf("探测结果不对: %+v", d)
	}
	if d.LastSeen.IsZero() {
		t.Fatal("LastSeen 应被刷新")
	}
	if d.Probe == nil || d.Probe.OS != "linux" || d.Probe.Proot.Distros[0] != "alpine" {
		t.Fatalf("Probe 快照不对: %+v", d.Probe)
	}
	if pc, lc := f.calls(); pc != 1 || lc != 1 {
		t.Fatalf("应各请求一次 probe/machines，得到 %d/%d", pc, lc)
	}

	// 换负载后再探
	f.mu.Lock()
	f.machines = append(f.machines, phone.Machine{ID: "m9", State: phone.StateRunning})
	f.mu.Unlock()
	got, err := m.Refresh(ctx, d.ID)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got.Running != 3 || !got.Online {
		t.Fatalf("Refresh 后负载不对: %+v", got)
	}
	if _, err := m.Refresh(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Refresh 不存在应 ErrNotFound，得到 %v", err)
	}
}

func TestSingleFailureDoesNotMarkOffline(t *testing.T) {
	ctx := context.Background()
	f, srv := newHarness(t, prootProbe(false), 0)
	m := newManager(t, Config{OfflineAfter: 3})

	d := mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL, ProbeNow: true})
	if !d.Online {
		t.Fatal("首次探测应在线")
	}

	// 抖一下：失败一次不判离线
	f.setFail(1)
	got, _ := m.Refresh(ctx, d.ID)
	if !got.Online || got.Fails != 1 || got.LastError == "" {
		t.Fatalf("单次失败不该判离线: %+v", got)
	}

	// 恢复：Fails 清零
	got, _ = m.Refresh(ctx, d.ID)
	if !got.Online || got.Fails != 0 || got.LastError != "" {
		t.Fatalf("恢复后应清零: %+v", got)
	}

	// 连续失败到阈值才离线
	f.setFail(-1)
	for i := 1; i <= 2; i++ {
		got, _ = m.Refresh(ctx, d.ID)
		if !got.Online || got.Fails != i {
			t.Fatalf("第 %d 次失败不该判离线: %+v", i, got)
		}
	}
	got, _ = m.Refresh(ctx, d.ID)
	if got.Online || got.Fails != 3 {
		t.Fatalf("第 3 次失败应判离线: %+v", got)
	}

	// 失败期间不该清掉旧的能力快照（排障还要看）
	if got.Probe == nil {
		t.Fatal("失败时不该丢掉上一次的 Probe 快照")
	}

	// 回来之后立刻恢复在线
	f.setFail(0)
	got, _ = m.Refresh(ctx, d.ID)
	if !got.Online || got.Fails != 0 || got.LastError != "" {
		t.Fatalf("恢复后应在线: %+v", got)
	}
}

func TestProbeFailureIsRecordedNotFatal(t *testing.T) {
	t.Run("http 500 长响应体被截断", func(t *testing.T) {
		f, srv := newHarness(t, prootProbe(false), 0)
		f.probeStatus = http.StatusInternalServerError
		f.probeBody = strings.Repeat("错", 1000)
		f.setFail(-1)
		m := newManager(t, Config{})

		// 探测失败也照样登记，不返回 error
		d := mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL, Token: "tok", ProbeNow: true})
		if d.Online {
			t.Fatal("探测失败不该在线")
		}
		if d.LastError == "" {
			t.Fatal("应记录 LastError")
		}
		if n := utf8.RuneCountInString(d.LastError); n > errTextLimit {
			t.Fatalf("LastError 应截断到 %d 字，得到 %d", errTextLimit, n)
		}
		if !utf8.ValidString(d.LastError) {
			t.Fatal("截断不该切坏 UTF-8")
		}
		if strings.Contains(d.LastError, "tok") {
			t.Fatalf("LastError 不该带 token: %q", d.LastError)
		}
		if !strings.Contains(d.LastError, "500") {
			t.Fatalf("LastError 应带状态码: %q", d.LastError)
		}
	})

	t.Run("响应不是 JSON", func(t *testing.T) {
		f, srv := newHarness(t, prootProbe(false), 0)
		f.probeStatus = http.StatusOK
		f.probeBody = "<html>不是 json</html>"
		f.setFail(-1)
		m := newManager(t, Config{})
		d := mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL, ProbeNow: true})
		if d.Online || !strings.Contains(d.LastError, "解析") {
			t.Fatalf("非 JSON 响应应记为失败: %+v", d)
		}
	})

	t.Run("machines 失败也算失败", func(t *testing.T) {
		// probe 正常、machines 404：整体算一次失败（负载数不可信就不能算在线）。
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == phone.PathMachines {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(prootProbe(false))
		}))
		t.Cleanup(srv.Close)

		m := newManager(t, Config{OfflineAfter: 1})
		d := mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL, ProbeNow: true})
		if d.Online || d.Fails != 1 {
			t.Fatalf("machines 失败应记一次失败并判离线: %+v", d)
		}
		if !strings.Contains(d.LastError, phone.PathMachines) {
			t.Fatalf("LastError 应指出是 machines 出的问题: %q", d.LastError)
		}
	})

	t.Run("连不上", func(t *testing.T) {
		m := newManager(t, Config{Timeout: 500 * time.Millisecond})
		d := mustAdd(t, m, AddRequest{Name: "a", URL: "http://127.0.0.1:1", ProbeNow: true})
		if d.Online || d.LastError == "" {
			t.Fatalf("连不上应记失败: %+v", d)
		}
	})
}

func TestUpdateURLOrTokenTriggersReprobe(t *testing.T) {
	ctx := context.Background()
	_, srvA := newHarness(t, prootProbe(false), 1)
	_, srvB := newHarness(t, prootProbe(true, "alpine"), 4)

	m := newManager(t, Config{})
	d := mustAdd(t, m, AddRequest{Name: "a", URL: srvA.URL, Token: "old", ProbeNow: true})
	if d.Running != 1 || d.Probe.Proot.Available {
		t.Fatalf("A 快照不对: %+v", d)
	}

	newURL := srvB.URL
	got, err := m.Update(ctx, d.ID, UpdateRequest{URL: &newURL})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got.Running != 4 || !got.Online || got.Probe == nil || !got.Probe.Proot.Available {
		t.Fatalf("改 URL 后应重新探测: %+v", got)
	}

	// 改 token 也要重探（凭据错了旧状态不可信）
	f, srvC := newHarness(t, prootProbe(false), 0)
	f.wantToken = "new-token"
	newURL2 := srvC.URL
	tok := "new-token"
	got, err = m.Update(ctx, d.ID, UpdateRequest{URL: &newURL2, Token: &tok})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !got.Online || got.Token != "new-token" {
		t.Fatalf("改 token 后应重新探测并成功: %+v", got)
	}

	// 只改名字不重探
	pc, _ := f.calls()
	name := "a2"
	if _, err := m.Update(ctx, d.ID, UpdateRequest{Name: &name}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if pc2, _ := f.calls(); pc2 != pc {
		t.Fatalf("只改名字不该重新探测: %d → %d", pc, pc2)
	}
}

// ── Pick ───────────────────────────────────────────────────────

// fixtureSpec 描述 pickFixture 里的一台设备。
type fixtureSpec struct {
	name     string
	machines int
	max      int
	labels   map[string]string
	tenant   string
	probe    phone.Probe
}

// pickFixture 造一批在线设备：每个设备一个独立 harness，machines 数可控。
func pickFixture(t *testing.T, m Manager, specs []fixtureSpec) map[string]Device {
	t.Helper()
	out := make(map[string]Device, len(specs))
	for _, s := range specs {
		_, srv := newHarness(t, s.probe, s.machines)
		d := mustAdd(t, m, AddRequest{
			Name:        s.name,
			URL:         srv.URL,
			Labels:      s.labels,
			MaxMachines: s.max,
			TenantID:    s.tenant,
			ProbeNow:    true,
		})
		if !d.Online {
			t.Fatalf("fixture %s 应在线: %+v", s.name, d)
		}
		out[s.name] = d
	}
	return out
}

func TestPickCapacity(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})
	ds := pickFixture(t, m, []fixtureSpec{
		{"full", 2, 2, nil, "", prootProbe(false)},
		{"roomy", 1, 5, nil, "", prootProbe(false)},
	})

	got, err := m.Pick(ctx, PickRequest{})
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if got.ID != ds["roomy"].ID {
		t.Fatalf("应挑有余量的设备，得到 %s", got.Name)
	}

	// 排除 roomy 后只剩满载的 full：error 要把两台各自卡在哪一条都写出来
	roomy := ds["roomy"].ID
	_, err = m.Pick(ctx, PickRequest{Exclude: []string{roomy}})
	if !errors.Is(err, ErrNoDevice) {
		t.Fatalf("应 ErrNoDevice，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "已满载（2/2）") || !strings.Contains(err.Error(), "本轮已排除") {
		t.Fatalf("error 应写清每台的原因: %v", err)
	}

	// 把 roomy 也打满（换成一个跑着 5 台的 harness）
	_, srv := newHarness(t, prootProbe(false), 5)
	if _, err := m.Update(ctx, roomy, UpdateRequest{URL: strPtr(srv.URL)}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	_, err = m.Pick(ctx, PickRequest{})
	if !errors.Is(err, ErrNoDevice) {
		t.Fatalf("全满应 ErrNoDevice，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "已满载（2/2）") || !strings.Contains(err.Error(), "已满载（5/5）") {
		t.Fatalf("error 应写清每台的满载情况: %v", err)
	}
}

func TestPickLabels(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})
	ds := pickFixture(t, m, []fixtureSpec{
		{"home", 0, 0, map[string]string{"zone": "home", "gpu": "no"}, "", prootProbe(false)},
		{"office", 0, 0, map[string]string{"zone": "office"}, "", prootProbe(false)},
	})

	got, err := m.Pick(ctx, PickRequest{Labels: map[string]string{"zone": "home"}})
	if err != nil || got.ID != ds["home"].ID {
		t.Fatalf("标签过滤不对: %v, %v", got.Name, err)
	}
	// AND 语义：两个都要相等
	got, err = m.Pick(ctx, PickRequest{Labels: map[string]string{"zone": "home", "gpu": "no"}})
	if err != nil || got.ID != ds["home"].ID {
		t.Fatalf("AND 语义不对: %v, %v", got.Name, err)
	}
	_, err = m.Pick(ctx, PickRequest{Labels: map[string]string{"zone": "home", "gpu": "yes"}})
	if !errors.Is(err, ErrNoDevice) || !strings.Contains(err.Error(), "标签不匹配（缺 gpu=yes）") {
		t.Fatalf("应报标签不匹配: %v", err)
	}
	// 缺标签的设备也要说清缺哪个
	_, err = m.Pick(ctx, PickRequest{Labels: map[string]string{"zone": "office", "gpu": "no"}})
	if !errors.Is(err, ErrNoDevice) || !strings.Contains(err.Error(), "标签不匹配（缺 gpu=no）") {
		t.Fatalf("应报缺 gpu: %v", err)
	}
}

func TestPickProot(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})
	ds := pickFixture(t, m, []fixtureSpec{
		{"no-proot", 0, 0, nil, "", prootProbe(false)},
		{"debian-only", 0, 0, nil, "", prootProbe(true, "debian")},
		{"alpine", 0, 0, nil, "", prootProbe(true, "alpine", "debian")},
	})

	// native 不要求 proot
	got, err := m.Pick(ctx, PickRequest{Runtime: phone.RuntimeNative})
	if err != nil {
		t.Fatalf("native 不该要求 proot: %v", err)
	}
	if got.ID != ds["no-proot"].ID && got.ID != ds["debian-only"].ID && got.ID != ds["alpine"].ID {
		t.Fatalf("native 应能挑到设备: %v", got.Name)
	}

	// proot + alpine：只有装了 alpine 的可选
	got, err = m.Pick(ctx, PickRequest{Runtime: phone.RuntimeProot, Rootfs: "alpine"})
	if err != nil || got.ID != ds["alpine"].ID {
		t.Fatalf("proot 过滤不对: %v, %v", got.Name, err)
	}

	// 排除 alpine 后：剩下的要么不支持 proot，要么没装 alpine
	_, err = m.Pick(ctx, PickRequest{Runtime: phone.RuntimeProot, Rootfs: "alpine", Exclude: []string{ds["alpine"].ID}})
	if !errors.Is(err, ErrNoDevice) {
		t.Fatalf("应 ErrNoDevice，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "不支持 proot") {
		t.Fatalf("error 应含「不支持 proot」: %v", err)
	}
	if !strings.Contains(err.Error(), "未安装 rootfs alpine（已装：debian）") {
		t.Fatalf("error 应含「未安装 rootfs alpine（已装：debian）」: %v", err)
	}

	// 没有任何设备装某个发行版
	_, err = m.Pick(ctx, PickRequest{Runtime: phone.RuntimeProot, Rootfs: "arch"})
	if !errors.Is(err, ErrNoDevice) || !strings.Contains(err.Error(), "未安装 rootfs arch") {
		t.Fatalf("应报未安装 arch: %v", err)
	}
}

func TestPickProotUnavailableReason(t *testing.T) {
	ctx := context.Background()
	p := prootProbe(false)
	p.Proot.Reason = "PATH 里没有 proot"
	_, srv := newHarness(t, p, 0)
	m := newManager(t, Config{})
	mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL, ProbeNow: true})

	_, err := m.Pick(ctx, PickRequest{Runtime: phone.RuntimeProot, Rootfs: "alpine"})
	if !errors.Is(err, ErrNoDevice) || !strings.Contains(err.Error(), "不支持 proot（PATH 里没有 proot）") {
		t.Fatalf("应带上 harness 给的原因: %v", err)
	}
}

func TestPickExcludeTenantDisabledOffline(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})
	ds := pickFixture(t, m, []fixtureSpec{
		{"mine", 0, 0, nil, "t1", prootProbe(false)},
		{"theirs", 0, 0, nil, "t2", prootProbe(false)},
	})

	got, err := m.Pick(ctx, PickRequest{TenantID: "t1"})
	if err != nil || got.ID != ds["mine"].ID {
		t.Fatalf("租户过滤不对: %v, %v", got.Name, err)
	}
	// 空租户 = 不限
	if _, err := m.Pick(ctx, PickRequest{}); err != nil {
		t.Fatalf("空租户应不限: %v", err)
	}
	// 租户不匹配
	_, err = m.Pick(ctx, PickRequest{TenantID: "t3"})
	if !errors.Is(err, ErrNoDevice) || !strings.Contains(err.Error(), "不属于该租户") {
		t.Fatalf("应报不属于该租户: %v", err)
	}

	// 排除列表
	_, err = m.Pick(ctx, PickRequest{TenantID: "t1", Exclude: []string{ds["mine"].ID}})
	if !errors.Is(err, ErrNoDevice) || !strings.Contains(err.Error(), "本轮已排除") {
		t.Fatalf("应报本轮已排除: %v", err)
	}

	// 停用
	off := false
	if _, err := m.Update(ctx, ds["mine"].ID, UpdateRequest{Enabled: &off}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	_, err = m.Pick(ctx, PickRequest{TenantID: "t1"})
	if !errors.Is(err, ErrNoDevice) || !strings.Contains(err.Error(), "已停用") {
		t.Fatalf("应报已停用: %v", err)
	}

	// 离线
	f, srv := newHarness(t, prootProbe(false), 0)
	f.setFail(-1)
	f.probeBody = "harness 崩了"
	m2 := newManager(t, Config{OfflineAfter: 1})
	mustAdd(t, m2, AddRequest{Name: "b", URL: srv.URL, ProbeNow: true})
	_, err = m2.Pick(ctx, PickRequest{})
	if !errors.Is(err, ErrNoDevice) || !strings.Contains(err.Error(), "离线（lastError=") {
		t.Fatalf("应报离线并带 lastError: %v", err)
	}
	if !strings.Contains(err.Error(), "harness 崩了") {
		t.Fatalf("离线原因应带 lastError 文本: %v", err)
	}
}

func TestPickNoDeviceSummary(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})
	for i := 0; i < 7; i++ {
		_, srv := newHarness(t, prootProbe(false), 0)
		d := mustAdd(t, m, AddRequest{Name: fmt.Sprintf("d%d", i), URL: srv.URL})
		off := false
		if _, err := m.Update(ctx, d.ID, UpdateRequest{Enabled: &off}); err != nil {
			t.Fatalf("Update: %v", err)
		}
	}
	_, err := m.Pick(ctx, PickRequest{})
	if !errors.Is(err, ErrNoDevice) {
		t.Fatalf("应 ErrNoDevice，得到 %v", err)
	}
	msg := err.Error()
	if strings.Count(msg, "已停用") != pickReasonLimit {
		t.Fatalf("应只列 %d 台的原因: %s", pickReasonLimit, msg)
	}
	if !strings.Contains(msg, "…等 7 台") {
		t.Fatalf("应写「…等 7 台」: %s", msg)
	}
}

func TestPickEmptyRegistry(t *testing.T) {
	m := newManager(t, Config{})
	_, err := m.Pick(context.Background(), PickRequest{})
	if !errors.Is(err, ErrNoDevice) || !strings.Contains(err.Error(), "没有任何设备") {
		t.Fatalf("空表应说明没有任何设备: %v", err)
	}
}

func TestPickOrder(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})

	type spec struct {
		name     string
		machines int
		max      int
	}
	specs := []spec{
		{"busy", 3, 10},
		{"idle", 0, 2},
		{"idle-big", 0, 8},
		{"unlimited", 0, 0},
	}
	ds := pickFixture(t, m, []fixtureSpec{
		{specs[0].name, specs[0].machines, specs[0].max, nil, "", prootProbe(false)},
		{specs[1].name, specs[1].machines, specs[1].max, nil, "", prootProbe(false)},
		{specs[2].name, specs[2].machines, specs[2].max, nil, "", prootProbe(false)},
		{specs[3].name, specs[3].machines, specs[3].max, nil, "", prootProbe(false)},
	})

	// Running 少的优先
	got, err := m.Pick(ctx, PickRequest{})
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if got.Running != 0 {
		t.Fatalf("应挑 Running 最少的，得到 %s(running=%d)", got.Name, got.Running)
	}
	// Running 相同 → MaxMachines 大的（不限视为最大余量）优先
	if got.ID != ds["unlimited"].ID {
		t.Fatalf("不限的设备余量最大，应排第一，得到 %s", got.Name)
	}

	// 排除后依次落到 idle-big → idle
	ex := []string{ds["unlimited"].ID}
	got, _ = m.Pick(ctx, PickRequest{Exclude: ex})
	if got.ID != ds["idle-big"].ID {
		t.Fatalf("应挑 idle-big，得到 %s", got.Name)
	}
	ex = append(ex, ds["idle-big"].ID)
	got, _ = m.Pick(ctx, PickRequest{Exclude: ex})
	if got.ID != ds["idle"].ID {
		t.Fatalf("应挑 idle，得到 %s", got.Name)
	}
}

func TestPickPrefersFreshLastSeen(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})
	_, srvA := newHarness(t, prootProbe(false), 0)
	_, srvB := newHarness(t, prootProbe(false), 0)
	a := mustAdd(t, m, AddRequest{Name: "a", URL: srvA.URL})
	b := mustAdd(t, m, AddRequest{Name: "b", URL: srvB.URL})

	if _, err := m.Refresh(ctx, a.ID); err != nil {
		t.Fatalf("Refresh a: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if _, err := m.Refresh(ctx, b.ID); err != nil {
		t.Fatalf("Refresh b: %v", err)
	}
	got, err := m.Pick(ctx, PickRequest{})
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if got.ID != b.ID {
		t.Fatalf("LastSeen 新的应优先，得到 %s", got.Name)
	}
}

func TestPickIsStable(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})
	for i := 0; i < 6; i++ {
		_, srv := newHarness(t, prootProbe(false), i%2)
		mustAdd(t, m, AddRequest{Name: fmt.Sprintf("d%d", i), URL: srv.URL, MaxMachines: 4, ProbeNow: true})
	}
	first, err := m.Pick(ctx, PickRequest{})
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	for i := 0; i < 50; i++ {
		got, err := m.Pick(ctx, PickRequest{})
		if err != nil {
			t.Fatalf("Pick: %v", err)
		}
		if got.ID != first.ID {
			t.Fatalf("同样输入应得到同样结果: %s → %s", first.ID, got.ID)
		}
	}
	// 排除列表顺序不影响结果
	all, _ := m.List(ctx)
	ex := []string{all[1].ID, all[0].ID}
	g1, err := m.Pick(ctx, PickRequest{Exclude: ex})
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	g2, err := m.Pick(ctx, PickRequest{Exclude: []string{all[0].ID, all[1].ID}})
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if g1.ID != g2.ID {
		t.Fatalf("Exclude 顺序不该影响结果: %s vs %s", g1.ID, g2.ID)
	}
}

// pickLess / rejectReason 的纯函数单测：不需要网络，结果完全确定。
func TestPickLessTotalOrder(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		a, b Device
		want bool
	}{
		{"running 少者优先", Device{ID: "b", Running: 1}, Device{ID: "a", Running: 2}, true},
		{"running 多的靠后", Device{ID: "a", Running: 2}, Device{ID: "b", Running: 1}, false},
		{"余量大者优先", Device{ID: "a", Running: 0, MaxMachines: 8}, Device{ID: "b", Running: 0, MaxMachines: 2}, true},
		{"不限余量最大", Device{ID: "a", Running: 0, MaxMachines: 0}, Device{ID: "b", Running: 0, MaxMachines: 9}, true},
		{"LastSeen 新者优先", Device{ID: "a", LastSeen: now}, Device{ID: "b", LastSeen: now.Add(-time.Second)}, true},
		{"全平按 ID", Device{ID: "a"}, Device{ID: "b"}, true},
		{"全平按 ID 反向", Device{ID: "b"}, Device{ID: "a"}, false},
		{"自身不小于自身", Device{ID: "a"}, Device{ID: "a"}, false},
	}
	for _, c := range cases {
		if got := pickLess(&c.a, &c.b, PickRequest{}); got != c.want {
			t.Fatalf("%s: pickLess = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestRejectReasonOrder(t *testing.T) {
	online := Device{ID: "x", Enabled: true, Online: true}
	cases := []struct {
		name   string
		d      Device
		req    PickRequest
		reason string
	}{
		{"可选", online, PickRequest{}, ""},
		{"停用优先于离线", Device{Enabled: false, Online: false}, PickRequest{}, "已停用"},
		{"离线", Device{Enabled: true, Online: false, LastError: "boom"}, PickRequest{}, "离线（lastError=boom）"},
		{"离线无错误文本", Device{Enabled: true, Online: false}, PickRequest{}, "离线（lastError=无）"},
		{"排除", online, PickRequest{Exclude: []string{"x"}}, "本轮已排除"},
		{"租户", Device{ID: "x", Enabled: true, Online: true, TenantID: "t1"}, PickRequest{TenantID: "t2"}, "不属于该租户"},
		{"满载", Device{Enabled: true, Online: true, Running: 2, MaxMachines: 2}, PickRequest{}, "已满载（2/2）"},
		{"不限不算满载", Device{Enabled: true, Online: true, Running: 99, MaxMachines: 0}, PickRequest{}, ""},
		{"标签", Device{Enabled: true, Online: true, Labels: map[string]string{"a": "1"}}, PickRequest{Labels: map[string]string{"b": "2"}}, "标签不匹配（缺 b=2）"},
		{"proot 不可用", online, PickRequest{Runtime: phone.RuntimeProot, Rootfs: "alpine"}, "不支持 proot（尚未探测到能力）"},
		{"proot 没装", Device{Enabled: true, Online: true, Probe: &phone.Probe{Proot: phone.ProotInfo{Available: true, Distros: []string{"debian"}}}},
			PickRequest{Runtime: phone.RuntimeProot, Rootfs: "alpine"}, "未安装 rootfs alpine（已装：debian）"},
		{"proot 没装任何", Device{Enabled: true, Online: true, Probe: &phone.Probe{Proot: phone.ProotInfo{Available: true}}},
			PickRequest{Runtime: phone.RuntimeProot, Rootfs: "alpine"}, "未安装 rootfs alpine（已装：无）"},
		{"proot 不指定 rootfs", Device{Enabled: true, Online: true, Probe: &phone.Probe{Proot: phone.ProotInfo{Available: true}}},
			PickRequest{Runtime: phone.RuntimeProot}, ""},
		{"native 不查 proot", online, PickRequest{Runtime: phone.RuntimeNative, Rootfs: "alpine"}, ""},
	}
	for _, c := range cases {
		ex := map[string]struct{}{}
		for _, id := range c.req.Exclude {
			ex[id] = struct{}{}
		}
		if got := rejectReason(&c.d, c.req, ex); got != c.reason {
			t.Fatalf("%s: rejectReason = %q, want %q", c.name, got, c.reason)
		}
	}
}

// ── 持久化 ─────────────────────────────────────────────────────

func TestPersistRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sub", "devices.json")

	m1, err := New(Config{Path: path, Interval: time.Hour, Timeout: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a := mustAdd(t, m1, AddRequest{
		Name: "a", URL: "http://127.0.0.1:40100/", Token: "token-a",
		Labels: map[string]string{"zone": "home"}, MaxMachines: 3, TenantID: "t1",
	})
	b := mustAdd(t, m1, AddRequest{Name: "b", URL: "https://phone.example.com", Token: "token-b"})
	off := false
	if _, err := m1.Update(ctx, a.ID, UpdateRequest{Enabled: &off}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if err := m1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("文件权限应为 0600，得到 %o", perm)
	}

	m2, err := New(Config{Path: path, Interval: time.Hour, Timeout: time.Second})
	if err != nil {
		t.Fatalf("New(重读): %v", err)
	}
	defer m2.Close()

	got, err := m2.Get(ctx, a.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Token != "token-a" || got.Name != "a" || got.TenantID != "t1" || got.MaxMachines != 3 {
		t.Fatalf("重读丢字段: %+v", got)
	}
	if got.URL != "http://127.0.0.1:40100" || got.Labels["zone"] != "home" || got.Enabled {
		t.Fatalf("重读丢字段: %+v", got)
	}
	if !got.CreatedAt.Equal(a.CreatedAt) {
		t.Fatalf("CreatedAt 应保留: %v vs %v", got.CreatedAt, a.CreatedAt)
	}
	gotB, err := m2.Get(ctx, b.ID)
	if err != nil || gotB.Token != "token-b" {
		t.Fatalf("b 重读不对: %+v, %v", gotB, err)
	}

	// 新 Manager 里改的东西也能落盘
	if err := m2.Remove(ctx, b.ID); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	m3, err := New(Config{Path: path, Interval: time.Hour})
	if err != nil {
		t.Fatalf("New(第三次): %v", err)
	}
	defer m3.Close()
	if _, err := m3.Get(ctx, b.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Remove 应已落盘: %v", err)
	}
}

func TestPersistCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.json")
	raw := []byte(`{"version":1,"devices":[{"id":"a","name":`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var logged []string
	m, err := New(Config{
		Path:     path,
		Interval: time.Hour,
		Logger:   &collectLogger{lines: &logged},
	})
	if err != nil {
		t.Fatalf("损坏文件不该让 New 失败: %v", err)
	}
	defer m.Close()

	list, err := m.List(context.Background())
	if err != nil || len(list) != 0 {
		t.Fatalf("损坏文件应当成空表: %v, %v", list, err)
	}

	// 原文件不能被覆盖
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(after) != string(raw) {
		t.Fatalf("原文件被改动了: %q", after)
	}
	// 备份要存在且内容一致
	backup, err := os.ReadFile(path + ".corrupt")
	if err != nil {
		t.Fatalf("应备份成 .corrupt: %v", err)
	}
	if string(backup) != string(raw) {
		t.Fatalf("备份内容不一致: %q", backup)
	}
	if len(logged) == 0 {
		t.Fatal("应记日志")
	}
}

func TestPersistEmptyAndMissingFile(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.json")
	m, err := New(Config{Path: missing, Interval: time.Hour})
	if err != nil {
		t.Fatalf("文件不存在不该失败: %v", err)
	}
	m.Close()

	empty := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(empty, []byte("  \n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	m2, err := New(Config{Path: empty, Interval: time.Hour})
	if err != nil {
		t.Fatalf("空文件不该失败: %v", err)
	}
	defer m2.Close()
	list, _ := m2.List(context.Background())
	if len(list) != 0 {
		t.Fatalf("空文件应为空表: %v", list)
	}
}

func TestPersistSkipsInvalidEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.json")
	body := `{"version":1,"devices":[
	  {"id":"","name":"no-id","url":"http://x"},
	  {"id":"aa","name":"  ","url":"http://x"},
	  {"id":"bb","name":"ok","url":"http://x","token":"tk"},
	  {"id":"cc","name":"ok","url":"http://y"},
	  {"id":"bb","name":"dup-id","url":"http://z"}
	]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	m, err := New(Config{Path: path, Interval: time.Hour})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer m.Close()
	list, _ := m.List(context.Background())
	if len(list) != 1 || list[0].ID != "bb" || list[0].Token != "tk" {
		t.Fatalf("无效条目应被跳过: %+v", list)
	}
}

// ── 并发 ───────────────────────────────────────────────────────

func TestConcurrentAddAndList(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})

	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n*2)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := m.Add(ctx, AddRequest{
				Name: fmt.Sprintf("dev-%02d", i),
				URL:  fmt.Sprintf("http://127.0.0.1:%d", 40000+i),
			}); err != nil {
				errs <- err
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := m.List(ctx); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发出错: %v", err)
	}

	list, err := m.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != n {
		t.Fatalf("应登记 %d 台，得到 %d", n, len(list))
	}
	seen := map[string]bool{}
	for _, d := range list {
		if seen[d.Name] {
			t.Fatalf("重名: %s", d.Name)
		}
		seen[d.Name] = true
	}
	for i := 0; i < n; i++ {
		if !seen[fmt.Sprintf("dev-%02d", i)] {
			t.Fatalf("丢了设备 dev-%02d", i)
		}
	}
}

func TestConcurrentRefreshAndPick(t *testing.T) {
	ctx := context.Background()
	_, srv := newHarness(t, prootProbe(true, "alpine"), 1)
	m := newManager(t, Config{OfflineAfter: 2})
	d := mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL, MaxMachines: 100, ProbeNow: true})

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = m.RefreshAll(ctx)
			}
		}
	}()
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				if _, err := m.Pick(ctx, PickRequest{Runtime: phone.RuntimeProot, Rootfs: "alpine"}); err != nil {
					t.Errorf("Pick: %v", err)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 40; j++ {
			if _, err := m.Get(ctx, d.ID); err != nil {
				t.Errorf("Get: %v", err)
				return
			}
		}
	}()
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
}

func TestRefreshAllConcurrencyLimit(t *testing.T) {
	ctx := context.Background()
	m := newManager(t, Config{})

	g := &gate{}
	const n = 20
	for i := 0; i < n; i++ {
		f, srv := newHarness(t, prootProbe(false), 0)
		f.gate = g
		f.delay = 20 * time.Millisecond
		mustAdd(t, m, AddRequest{Name: fmt.Sprintf("d%02d", i), URL: srv.URL})
	}
	if err := m.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	if max := g.maxSeen(); max > probeConcurrency {
		t.Fatalf("并发超过上限 %d: %d", probeConcurrency, max)
	} else if max < 2 {
		t.Fatalf("应当真的并发（观察到 %d）", max)
	}
	list, _ := m.List(ctx)
	for _, d := range list {
		if !d.Online {
			t.Fatalf("%s 应被探测为在线", d.Name)
		}
	}
}

func TestProbeDoesNotHoldLock(t *testing.T) {
	ctx := context.Background()
	f, srv := newHarness(t, prootProbe(false), 0)
	f.delay = 200 * time.Millisecond
	m := newManager(t, Config{Timeout: 2 * time.Second})
	d := mustAdd(t, m, AddRequest{Name: "slow", URL: srv.URL})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = m.Refresh(ctx, d.ID)
	}()
	// 探测在锁外做：它飞着的时候注册表照样能写。
	mustAdd(t, m, AddRequest{Name: "fast", URL: "http://127.0.0.1:1"})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Refresh 卡住了")
	}
	got, err := m.Get(ctx, d.ID)
	if err != nil || !got.Online {
		t.Fatalf("探测结果应写回: %+v, %v", got, err)
	}
}

func TestProbeWritebackSkipsRemovedDevice(t *testing.T) {
	ctx := context.Background()
	f, srv := newHarness(t, prootProbe(false), 0)
	f.delay = 100 * time.Millisecond
	m := newManager(t, Config{Timeout: 2 * time.Second})
	d := mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = m.Refresh(ctx, d.ID)
	}()
	time.Sleep(20 * time.Millisecond)
	if err := m.Remove(ctx, d.ID); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	<-done

	list, _ := m.List(ctx)
	if len(list) != 0 {
		t.Fatalf("探测期间被删的设备不该复活: %+v", list)
	}
}

// ── 后台巡检 / Close ───────────────────────────────────────────

func TestBackgroundLoopProbes(t *testing.T) {
	ctx := context.Background()
	f, srv := newHarness(t, prootProbe(false), 2)
	m, err := New(Config{Interval: 15 * time.Millisecond, Timeout: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d := mustAdd(t, m, AddRequest{Name: "a", URL: srv.URL})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := m.Get(ctx, d.ID)
		if got.Online {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := m.Get(ctx, d.ID)
	if !got.Online || got.Running != 2 {
		t.Fatalf("后台巡检应把设备探成在线: %+v", got)
	}

	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	pc, _ := f.calls()
	time.Sleep(120 * time.Millisecond)
	if pc2, _ := f.calls(); pc2 != pc {
		t.Fatalf("Close 后不该再探测: %d → %d", pc, pc2)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	m, err := New(Config{Interval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := m.Close(); err != nil {
			t.Fatalf("第 %d 次 Close: %v", i+1, err)
		}
	}
	// 关闭后仍可读
	if _, err := m.List(context.Background()); err != nil {
		t.Fatalf("Close 后 List: %v", err)
	}
}

func TestCloseConcurrent(t *testing.T) {
	m, err := New(Config{Interval: 5 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
	}
	wg.Wait()
}

// ── 小工具 ─────────────────────────────────────────────────────

type collectLogger struct {
	mu    sync.Mutex
	lines *[]string
}

func (l *collectLogger) Printf(format string, v ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	*l.lines = append(*l.lines, fmt.Sprintf(format, v...))
}

func strPtr(s string) *string { return &s }

func TestTruncateErrText(t *testing.T) {
	if got := truncateErrText("  a\n b  "); got != "a b" {
		t.Fatalf("应压成单行: %q", got)
	}
	short := strings.Repeat("错", errTextLimit)
	if got := truncateErrText(short); got != short {
		t.Fatal("刚好到上限不该截")
	}
	long := strings.Repeat("错", errTextLimit*2)
	got := truncateErrText(long)
	if n := utf8.RuneCountInString(got); n != errTextLimit {
		t.Fatalf("应截到 %d 字，得到 %d", errTextLimit, n)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("截断应留标记: %q", got[len(got)-6:])
	}
	if !utf8.ValidString(got) {
		t.Fatal("不该切坏 UTF-8")
	}
}

func TestNormalizeURL(t *testing.T) {
	ok := map[string]string{
		"http://127.0.0.1:40100":  "http://127.0.0.1:40100",
		"http://127.0.0.1:40100/": "http://127.0.0.1:40100",
		" https://a.b/c/ ":        "https://a.b/c",
	}
	for in, want := range ok {
		got, err := normalizeURL(in)
		if err != nil || got != want {
			t.Fatalf("normalizeURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "   ", "ftp://a", "http://", "://x", "http://[::1"} {
		if _, err := normalizeURL(in); err == nil {
			t.Fatalf("normalizeURL(%q) 应失败", in)
		}
	}
}

func TestCloneHelpers(t *testing.T) {
	if copyLabels(nil) != nil {
		t.Fatal("nil map 应保持 nil")
	}
	if cloneProbe(nil) != nil {
		t.Fatal("nil probe 应保持 nil")
	}
	in := map[string]string{"a": "1"}
	out := copyLabels(in)
	out["a"] = "2"
	if in["a"] != "1" {
		t.Fatal("copyLabels 不是深拷贝")
	}
}

// LocalLoad 必须参与容量判定与排序，否则「刚建完再建」会把两个会话堆到同一台。
func TestPickUsesLocalLoad(t *testing.T) {
	ctx := context.Background()
	_, srvA := newHarness(t, prootProbe(false), 0)
	_, srvB := newHarness(t, prootProbe(false), 0)
	m := newManager(t, Config{})
	a := mustAdd(t, m, AddRequest{Name: "a", URL: srvA.URL, MaxMachines: 1, ProbeNow: true})
	b := mustAdd(t, m, AddRequest{Name: "b", URL: srvB.URL, MaxMachines: 1, ProbeNow: true})
	if !a.Online || !b.Online {
		t.Fatalf("两台都应在线：a=%v b=%v", a.Online, b.Online)
	}

	// A 已满载（快照仍是 0）→ 必须选 B。
	got, err := m.Pick(ctx, PickRequest{LocalLoad: map[string]int{a.ID: 1}})
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if got.ID != b.ID {
		t.Fatalf("A 已满载时应选 B，实际选了 %s", got.Name)
	}

	// 两台都满 → 原因必须是「已满载」，不能是「本轮已排除」。
	_, err = m.Pick(ctx, PickRequest{LocalLoad: map[string]int{a.ID: 1, b.ID: 1}})
	if !errors.Is(err, ErrNoDevice) {
		t.Fatalf("应返回 ErrNoDevice，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "已满载") {
		t.Fatalf("原因应是「已满载」，实际：%v", err)
	}
}
