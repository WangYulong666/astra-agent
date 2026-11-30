package sandbox

// device provider 的契约测试：用 httptest 起一个「形状正确」的假 phone harness，
// 把 device.go 假设的 REST 面钉进测试。不依赖 internal/phone 的实现——那边是
// 另一路在做的事，这里只按冻结的 protocol.go 造服务端。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WangYulong666/astra-agent/internal/phone"
)

var fixedDeviceTime = time.Unix(1700000000, 0).UTC()

// deviceReq 是一次被假 harness 看到的请求。
type deviceReq struct {
	method string
	path   string
	query  url.Values
	header http.Header
	body   []byte
}

// fakeDevice 是一个最小的 phone harness。
type fakeDevice struct {
	url string

	mu       sync.Mutex
	machines map[string]phone.Machine
	reqs     []deviceReq
	created  int

	// 下面的状态码用于制造失败路径；0 表示按默认成功路径走。
	createStatus  int
	destroyStatus int
	execStatus    int
	listStatus    int
	listBody      string
}

func newFakeDevice(t *testing.T) *fakeDevice {
	t.Helper()
	f := &fakeDevice{machines: map[string]phone.Machine{}}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *fakeDevice) put(m phone.Machine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machines[m.ID] = m
}

func (f *fakeDevice) machineCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.machines)
}

// last 返回最后一次匹配 method+path 的请求。
func (f *fakeDevice) last(t *testing.T, method, path string) deviceReq {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.reqs) - 1; i >= 0; i-- {
		if f.reqs[i].method == method && f.reqs[i].path == path {
			return f.reqs[i]
		}
	}
	t.Fatalf("没有收到 %s %s；实际请求：%v", method, path, f.reqs)
	return deviceReq{}
}

func writeDeviceJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeDevice) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, deviceReq{
		method: r.Method,
		path:   r.URL.Path,
		query:  r.URL.Query(),
		header: r.Header.Clone(),
		body:   body,
	})
	f.mu.Unlock()

	switch {
	case r.URL.Path == phone.PathMachines:
		f.handleMachines(w, r, body)
	case strings.HasPrefix(r.URL.Path, phone.PathMachineFmt):
		f.handleMachine(w, r, strings.TrimPrefix(r.URL.Path, phone.PathMachineFmt))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeDevice) handleMachines(w http.ResponseWriter, r *http.Request, body []byte) {
	switch r.Method {
	case http.MethodPost:
		var req phone.CreateMachineRequest
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		if m, ok := f.machines[req.ID]; ok { // 幂等：已有则返回 200
			st := f.createStatus
			f.mu.Unlock()
			if st == 0 {
				st = http.StatusOK
			}
			writeDeviceJSON(w, st, m)
			return
		}
		token := req.Token
		if token == "" {
			token = "harness-generated"
		}
		m := phone.Machine{
			ID:        req.ID,
			State:     phone.StateRunning,
			Workspace: "/data/astra/" + req.ID,
			ProxyPort: 40123,
			Token:     token,
			CreatedAt: fixedDeviceTime,
			Detail:    "android 15",
		}
		f.machines[req.ID] = m
		f.created++
		st := f.createStatus
		f.mu.Unlock()
		if st == 0 {
			st = http.StatusCreated
		}
		writeDeviceJSON(w, st, m)

	case http.MethodGet:
		f.mu.Lock()
		st, lb := f.listStatus, f.listBody
		ms := make([]phone.Machine, 0, len(f.machines))
		for _, m := range f.machines {
			ms = append(ms, m)
		}
		f.mu.Unlock()
		if st != 0 {
			w.WriteHeader(st)
			_, _ = io.WriteString(w, lb)
			return
		}
		sort.Slice(ms, func(i, j int) bool { return ms[i].ID < ms[j].ID })
		writeDeviceJSON(w, http.StatusOK, phone.MachineList{Machines: ms})

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeDevice) handleMachine(w http.ResponseWriter, r *http.Request, rest string) {
	id, suffix, _ := strings.Cut(rest, "/")
	if suffix == "" {
		switch r.Method {
		case http.MethodGet:
			f.mu.Lock()
			m, ok := f.machines[id]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			writeDeviceJSON(w, http.StatusOK, m)
		case http.MethodDelete:
			f.mu.Lock()
			_, existed := f.machines[id]
			st := f.destroyStatus
			delete(f.machines, id)
			f.mu.Unlock()
			if st != 0 {
				w.WriteHeader(st)
				_, _ = io.WriteString(w, `{"error":"boom"}`)
				return
			}
			if !existed {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}

	switch suffix {
	case strings.TrimPrefix(phone.PathPauseSuffix, "/"):
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		f.mu.Lock()
		m, ok := f.machines[id]
		if ok {
			m.State = phone.StatePaused
			f.machines[id] = m
		}
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeDeviceJSON(w, http.StatusOK, m)

	case strings.TrimPrefix(phone.PathResume, "/"):
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		f.mu.Lock()
		m, ok := f.machines[id]
		if ok {
			m.State = phone.StateRunning
			f.machines[id] = m
		}
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeDeviceJSON(w, http.StatusOK, m)

	case strings.TrimPrefix(phone.PathExecSuffix, "/"):
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		f.mu.Lock()
		st := f.execStatus
		f.mu.Unlock()
		if st != 0 {
			w.WriteHeader(st)
			_, _ = io.WriteString(w, `{"error":"agent 没在跑"}`)
			return
		}
		writeDeviceJSON(w, http.StatusOK, phone.ExecResult{
			ExitCode: 3, Stdout: "out", Stderr: "err", DurationMS: 7,
		})

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newDeviceForTest(t *testing.T, raw string) *deviceProvider {
	t.Helper()
	p, ok := NewDevice(Options{DeviceURL: raw, DeviceToken: "dev-token"}).(*deviceProvider)
	if !ok {
		t.Fatal("NewDevice 未返回 *deviceProvider")
	}
	return p
}

func TestDeviceCreateContract(t *testing.T) {
	f := newFakeDevice(t)
	// 尾部 "/" 应被归一化掉
	p := newDeviceForTest(t, f.url+"/")

	const token = "tok+/= sp" // 含需要转义的字符
	sb, err := p.Create(context.Background(), CreateRequest{
		ID: "sess-abc",
		Agent: AgentSpec{
			Command: []string{"dsh", "--profile", "acp"},
			Env:     map[string]string{"FOO": "bar"},
		},
		// 宿主机上的路径：绝不能发到手机上去
		Workspace: "/Users/wangyulong/astra/ws",
		Token:     token,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 契约 1：POST /v1/machines，body 形状正确
	rec := f.last(t, http.MethodPost, phone.PathMachines)
	var payload phone.CreateMachineRequest
	if err := json.Unmarshal(rec.body, &payload); err != nil {
		t.Fatalf("请求体不是 CreateMachineRequest: %v", err)
	}
	if payload.ID != "sess-abc" {
		t.Fatalf("body.id = %q", payload.ID)
	}
	if !slices.Equal(payload.Agent, []string{"dsh", "--profile", "acp"}) {
		t.Fatalf("body.agent = %v", payload.Agent)
	}
	if payload.Env["FOO"] != "bar" {
		t.Fatalf("body.env = %v", payload.Env)
	}
	if payload.Token != token {
		t.Fatalf("body.token = %q", payload.Token)
	}
	// 契约 2：宿主路径不能出现在 body 里（连 key 都不该有）
	if payload.Workspace != "" {
		t.Fatalf("body.workspace 应为空，得到 %q", payload.Workspace)
	}
	if bytes.Contains(rec.body, []byte("workspace")) {
		t.Fatalf("body 不应包含 workspace 字段: %s", rec.body)
	}
	if bytes.Contains(rec.body, []byte("/Users/")) || bytes.Contains(rec.body, []byte("wangyulong")) {
		t.Fatalf("body 泄漏了宿主路径: %s", rec.body)
	}

	// 契约 3：鉴权头与 Content-Type
	if got := rec.header.Get("Authorization"); got != "Bearer dev-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got := rec.header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q", got)
	}

	// 契约 4：201 被接受，句柄与端点从 machine 推导
	if sb.ID() != "sess-abc" {
		t.Fatalf("ID = %q", sb.ID())
	}
	u, _ := url.Parse(f.url)
	wantURL := "ws://" + u.Host + "/v1/machines/sess-abc/acp?token=" + url.QueryEscape(token)
	ep := sb.Endpoint()
	if ep.URL != wantURL {
		t.Fatalf("Endpoint.URL =\n  %q\nwant\n  %q", ep.URL, wantURL)
	}
	if ep.Token != token {
		t.Fatalf("Endpoint.Token = %q", ep.Token)
	}

	// 契约 5：Info 形状
	info, err := sb.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Provider != "device" || info.State != StateRunning {
		t.Fatalf("Info = %+v", info)
	}
	if info.Workspace != "/data/astra/sess-abc" {
		t.Fatalf("Info.Workspace = %q", info.Workspace)
	}
	if !info.CreatedAt.Equal(fixedDeviceTime) {
		t.Fatalf("Info.CreatedAt = %v", info.CreatedAt)
	}
	if !strings.Contains(info.Detail, "android 15") || !strings.Contains(info.Detail, "proxyPort=40123") {
		t.Fatalf("Info.Detail = %q（应含 Detail 与 ProxyPort）", info.Detail)
	}
	if info.Endpoint.URL != wantURL {
		t.Fatalf("Info.Endpoint = %+v", info.Endpoint)
	}
}

func TestDeviceCreateIdempotent(t *testing.T) {
	f := newFakeDevice(t)
	f.put(phone.Machine{
		ID: "sess-old", State: phone.StateRunning, Token: "old-token",
		ProxyPort: 40123, Workspace: "/data/astra/sess-old", CreatedAt: fixedDeviceTime,
	})
	p := newDeviceForTest(t, f.url)

	sb, err := p.Create(context.Background(), CreateRequest{
		ID: "sess-old", Token: "new-token",
		Agent: AgentSpec{Command: []string{"dsh"}},
	})
	if err != nil {
		t.Fatalf("幂等 Create（服务端 200 + 已有 machine）: %v", err)
	}
	if f.created != 0 {
		t.Fatal("已存在的 machine 不应被重复创建")
	}
	if f.machineCount() != 1 {
		t.Fatalf("machine 数 = %d", f.machineCount())
	}
	// 端点取远端返回的 token，而不是请求里的 new-token
	if ep := sb.Endpoint(); ep.Token != "old-token" || !strings.Contains(ep.URL, "token=old-token") {
		t.Fatalf("Endpoint = %+v（应使用已有 machine 的 token）", ep)
	}
}

func TestDeviceAcquire(t *testing.T) {
	f := newFakeDevice(t)
	p := newDeviceForTest(t, f.url)

	t.Run("404 → ErrNotFound", func(t *testing.T) {
		_, err := p.Acquire(context.Background(), "nope")
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("得到 %v，应为 ErrNotFound", err)
		}
	})

	f.put(phone.Machine{ID: "sess-p", State: phone.StatePaused, Token: "tk-p"})
	t.Run("paused → ErrNotRunning", func(t *testing.T) {
		_, err := p.Acquire(context.Background(), "sess-p")
		if !errors.Is(err, ErrNotRunning) {
			t.Fatalf("得到 %v，应为 ErrNotRunning", err)
		}
		if !strings.Contains(err.Error(), "Resume") {
			t.Fatalf("错误应提示可 Resume: %v", err)
		}
	})

	f.put(phone.Machine{ID: "sess-r", State: phone.StateRunning, Token: "tk-r"})
	t.Run("running → 正常", func(t *testing.T) {
		sb, err := p.Acquire(context.Background(), "sess-r")
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if sb.ID() != "sess-r" || sb.Endpoint().Token != "tk-r" {
			t.Fatalf("句柄不对: id=%q ep=%+v", sb.ID(), sb.Endpoint())
		}
		if got := sb.(*deviceSandbox).State(); got != StateRunning {
			t.Fatalf("缓存状态 = %v", got)
		}
	})
}

func TestDeviceDestroy(t *testing.T) {
	f := newFakeDevice(t)
	p := newDeviceForTest(t, f.url)

	t.Run("404 视为成功", func(t *testing.T) {
		if err := p.Destroy(context.Background(), "ghost"); err != nil {
			t.Fatalf("404 应视为成功，得到 %v", err)
		}
	})

	t.Run("存在则删除", func(t *testing.T) {
		f.put(phone.Machine{ID: "sess-d", State: phone.StateRunning})
		if err := p.Destroy(context.Background(), "sess-d"); err != nil {
			t.Fatalf("Destroy: %v", err)
		}
		if f.machineCount() != 0 {
			t.Fatal("machine 应已删除")
		}
	})

	t.Run("500 返回带状态码的错误", func(t *testing.T) {
		f.put(phone.Machine{ID: "sess-e", State: phone.StateRunning})
		f.mu.Lock()
		f.destroyStatus = http.StatusInternalServerError
		f.mu.Unlock()
		t.Cleanup(func() {
			f.mu.Lock()
			f.destroyStatus = 0
			f.mu.Unlock()
		})
		err := p.Destroy(context.Background(), "sess-e")
		if err == nil {
			t.Fatal("500 应返回错误")
		}
		if !strings.Contains(err.Error(), "500") {
			t.Fatalf("错误应包含状态码: %v", err)
		}
		if errors.Is(err, ErrNotFound) {
			t.Fatalf("500 不该映射成 ErrNotFound: %v", err)
		}
	})
}

func TestDeviceList(t *testing.T) {
	f := newFakeDevice(t)
	f.put(phone.Machine{ID: "a", State: phone.StateRunning, Token: "ta", ProxyPort: 40123, CreatedAt: fixedDeviceTime, Detail: "android 15"})
	f.put(phone.Machine{ID: "b", State: phone.StatePaused, Token: "tb", CreatedAt: fixedDeviceTime})
	p := newDeviceForTest(t, f.url)

	infos, err := p.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(infos) != 2 {
		t.Fatalf("应返回 2 条，得到 %d", len(infos))
	}
	if infos[0].ID != "a" || infos[1].ID != "b" {
		t.Fatalf("顺序/ID 不对: %+v", infos)
	}
	if infos[0].Provider != "device" || infos[0].State != StateRunning {
		t.Fatalf("a 的 Info 不对: %+v", infos[0])
	}
	if infos[1].State != StatePaused {
		t.Fatalf("b 的 State = %v", infos[1].State)
	}
	if !strings.Contains(infos[0].Endpoint.URL, "/v1/machines/a/acp?token=ta") {
		t.Fatalf("a 的 Endpoint = %q", infos[0].Endpoint.URL)
	}
	if !strings.Contains(infos[0].Detail, "proxyPort=40123") {
		t.Fatalf("a 的 Detail = %q", infos[0].Detail)
	}
	if infos[1].Detail != "" {
		t.Fatalf("b 没端口时 Detail 应为空，得到 %q", infos[1].Detail)
	}
}

func TestDeviceExec(t *testing.T) {
	f := newFakeDevice(t)
	f.put(phone.Machine{ID: "sess-x", State: phone.StateRunning, Token: "tx"})
	p := newDeviceForTest(t, f.url)
	sb, err := p.Acquire(context.Background(), "sess-x")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	res, err := sb.Exec(context.Background(), []string{"echo", "hi"}, ExecOpts{
		Dir:     "/data/astra/sess-x/workspace",
		Env:     map[string]string{"A": "1"},
		Stdin:   []byte("in"),
		Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}

	rec := f.last(t, http.MethodPost, "/v1/machines/sess-x/exec")
	var payload phone.ExecRequest
	if err := json.Unmarshal(rec.body, &payload); err != nil {
		t.Fatalf("请求体不是 ExecRequest: %v", err)
	}
	if !slices.Equal(payload.Cmd, []string{"echo", "hi"}) {
		t.Fatalf("cmd = %v", payload.Cmd)
	}
	if payload.Dir != "/data/astra/sess-x/workspace" {
		t.Fatalf("dir = %q", payload.Dir)
	}
	if payload.Env["A"] != "1" {
		t.Fatalf("env = %v", payload.Env)
	}
	if payload.TimeoutMS != 5000 {
		t.Fatalf("timeoutMs = %d", payload.TimeoutMS)
	}
	if string(payload.Stdin) != "in" {
		t.Fatalf("stdin = %q", payload.Stdin)
	}

	// 结果映射
	if res.ExitCode != 3 || string(res.Stdout) != "out" || string(res.Stderr) != "err" {
		t.Fatalf("ExecResult = %+v", res)
	}

	// 服务端 503 → ErrNotRunning
	f.mu.Lock()
	f.execStatus = http.StatusServiceUnavailable
	f.mu.Unlock()
	_, err = sb.Exec(context.Background(), []string{"true"}, ExecOpts{})
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("503 应映射 ErrNotRunning，得到 %v", err)
	}
}

func TestDevicePauseResumeRefreshesCache(t *testing.T) {
	f := newFakeDevice(t)
	f.put(phone.Machine{ID: "sess-pr", State: phone.StateRunning, Token: "t"})
	p := newDeviceForTest(t, f.url)
	sb, err := p.Acquire(context.Background(), "sess-pr")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	ds := sb.(*deviceSandbox)

	if err := sb.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if got := ds.State(); got != StatePaused {
		t.Fatalf("Pause 后缓存状态 = %v", got)
	}
	f.last(t, http.MethodPost, "/v1/machines/sess-pr/pause")

	if err := sb.Resume(context.Background()); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got := ds.State(); got != StateRunning {
		t.Fatalf("Resume 后缓存状态 = %v", got)
	}
	f.last(t, http.MethodPost, "/v1/machines/sess-pr/resume")

	// 快照必须明确不支持，而不是假装成功
	if _, err := sb.Snapshot(context.Background(), "s1"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Snapshot 应为 ErrUnsupported，得到 %v", err)
	}
	// Close 不发请求
	if err := sb.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Kill 走 DELETE
	if err := sb.Kill(context.Background()); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	f.last(t, http.MethodDelete, "/v1/machines/sess-pr")
}

func TestDeviceGatewayErrorTruncated(t *testing.T) {
	f := newFakeDevice(t)
	p := newDeviceForTest(t, f.url)

	long := strings.Repeat("A", 4096)
	f.mu.Lock()
	f.listStatus = http.StatusInternalServerError
	f.listBody = long
	f.mu.Unlock()

	_, err := p.List(context.Background())
	if err == nil {
		t.Fatal("500 应返回错误")
	}
	msg := err.Error()
	if !strings.Contains(msg, "500") {
		t.Fatalf("错误应带状态码: %v", err)
	}
	if strings.Contains(msg, strings.Repeat("A", 300)) {
		t.Fatal("错误信息泄漏了完整响应体（未截断）")
	}
	if !strings.Contains(msg, "已截断") {
		t.Fatalf("应标注截断: %q", msg)
	}
	if len(msg) > 400 {
		t.Fatalf("错误信息过长（%d 字符），响应体没被截断: %q", len(msg), msg)
	}

	// 502/503 → ErrNotRunning
	for _, code := range []int{http.StatusBadGateway, http.StatusServiceUnavailable} {
		f.mu.Lock()
		f.listStatus = code
		f.listBody = "down"
		f.mu.Unlock()
		if _, err := p.List(context.Background()); !errors.Is(err, ErrNotRunning) {
			t.Fatalf("%d 应映射 ErrNotRunning，得到 %v", code, err)
		}
	}
}

func TestDeviceUnconfigured(t *testing.T) {
	cases := []struct{ name, raw string }{
		{"空", ""},
		{"缺 scheme", "127.0.0.1:40100"},
		{"scheme 非法", "ftp://phone.local"},
		{"缺主机", "http://"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newDeviceForTest(t, tc.raw)
			if p.Name() != "device" {
				t.Fatalf("Name = %q", p.Name())
			}
			if !strings.Contains(p.String(), "device(") {
				t.Fatalf("String = %q", p.String())
			}

			// 构造不返回 error，所以第一次调用必须给出明确错误（而不是 panic/空指针）
			if _, err := p.List(context.Background()); err == nil {
				t.Fatal("List 应返回配置错误")
			} else if !strings.Contains(err.Error(), "DeviceURL") {
				t.Fatalf("错误应指明 DeviceURL: %v", err)
			}
			if _, err := p.Create(context.Background(), CreateRequest{ID: "x"}); err == nil {
				t.Fatal("Create 应返回配置错误")
			}
			if err := p.Destroy(context.Background(), "x"); err == nil {
				t.Fatal("Destroy 应返回配置错误")
			}
		})
	}
}

func TestDeviceEndpointScheme(t *testing.T) {
	httpsDev := newDeviceForTest(t, "https://phone.local:8443/")
	if got, want := httpsDev.endpoint("m1", "a b").URL,
		"wss://phone.local:8443/v1/machines/m1/acp?token=a+b"; got != want {
		t.Fatalf("https 端点 = %q，want %q", got, want)
	}
	httpDev := newDeviceForTest(t, "http://127.0.0.1:40100")
	if got, want := httpDev.endpoint("m1", "a b").URL,
		"ws://127.0.0.1:40100/v1/machines/m1/acp?token=a+b"; got != want {
		t.Fatalf("http 端点 = %q，want %q", got, want)
	}
}

func TestDeviceContextCanceled(t *testing.T) {
	f := newFakeDevice(t)
	p := newDeviceForTest(t, f.url)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Acquire(ctx, "whatever"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 取消应返回 context.Canceled，得到 %v", err)
	}
}
