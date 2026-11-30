package phone

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// ── 公共构造 ────────────────────────────────────────────────

// fakeProxy 写一个「什么也不做、只活着」的 acp-proxy 替身。
// 测试机器生命周期不需要真 acp-proxy；就绪判定由 Config.proxyReady 接管。
func fakeProxy(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "fake-acp-proxy")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil {
		t.Fatalf("写假 proxy: %v", err)
	}
	return p
}

func newTestServer(t *testing.T, mutate func(*Config)) *Server {
	t.Helper()
	cfg := Config{
		Addr:           "127.0.0.1:0",
		Root:           t.TempDir(),
		Token:          "test-token",
		ProxyBin:       fakeProxy(t),
		Agent:          []string{"fake-agent"},
		Version:        "test",
		MaxOutputBytes: defaultMaxOutputBytes,
		proxyReady:     func(int) error { return nil },
	}
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

type client struct {
	t     *testing.T
	base  string
	token string
}

func newClient(t *testing.T, s *Server) *client {
	return &client{t: t, base: s.URL(), token: "test-token"}
}

func (c *client) do(method, path string, body any) (*http.Response, []byte) {
	c.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatalf("marshal: %v", err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, r)
	if err != nil {
		c.t.Fatalf("new request: %v", err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, data
}

func (c *client) create(id string) Machine {
	c.t.Helper()
	resp, body := c.do(http.MethodPost, "/v1/machines", CreateMachineRequest{ID: id})
	if resp.StatusCode != http.StatusCreated {
		c.t.Fatalf("create %s = %d body=%s", id, resp.StatusCode, body)
	}
	var m Machine
	if err := json.Unmarshal(body, &m); err != nil {
		c.t.Fatalf("解析 Machine: %v", err)
	}
	return m
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("解析 %T: %v (body=%s)", v, err, b)
	}
	return v
}

// ── probe ───────────────────────────────────────────────────

func TestProbeOnDarwin(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)

	resp, body := c.do(http.MethodGet, "/v1/probe", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("probe = %d body=%s", resp.StatusCode, body)
	}
	p := decode[Probe](t, body)

	if p.OS == "" || p.Arch == "" {
		t.Fatalf("OS/Arch 不应为空: %+v", p)
	}
	if p.CPUs <= 0 {
		t.Fatalf("CPUs 应为正数，实际 %d", p.CPUs)
	}
	if p.WorkspaceRoot != s.cfg.Root {
		t.Fatalf("workspaceRoot = %q, 期望 %q", p.WorkspaceRoot, s.cfg.Root)
	}
	if p.Version != "test" {
		t.Fatalf("version = %q", p.Version)
	}
	if len(p.ExecDirs) == 0 {
		t.Fatal("ExecDirs 不应为空")
	}
	anyOK := false
	for _, e := range p.ExecDirs {
		if e.OK {
			anyOK = true
		}
		if e.Dir == "/sdcard" && !e.OK {
			// 桌面端一般没有 /sdcard；有的话也应带 Err 作为证据。
			if e.Err == "" {
				t.Fatalf("/sdcard 不可执行时应带 Err: %+v", e)
			}
		}
	}
	if !anyOK {
		t.Fatalf("至少应有一个目录可执行: %+v", p.ExecDirs)
	}
	// /sdcard 不存在时不应出现在结果里（不制造噪声）。
	if _, err := os.Stat("/sdcard"); os.IsNotExist(err) {
		for _, e := range p.ExecDirs {
			if e.Dir == "/sdcard" {
				t.Fatalf("/sdcard 不存在却出现在 ExecDirs: %+v", p.ExecDirs)
			}
		}
	}
	// 探测结束后不应留下临时文件。
	for _, e := range p.ExecDirs {
		if _, err := os.Stat(filepath.Join(e.Dir, ".astra-execprobe")); err == nil {
			t.Fatalf("探测文件没清理: %s", e.Dir)
		}
	}
}

// ── 鉴权 ────────────────────────────────────────────────────

func TestAuth(t *testing.T) {
	// 调试模式（Token 为空）：非回环来源必须 403。
	debugSrv := newTestServer(t, func(c *Config) { c.Token = "" })
	h := debugSrv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/v1/machines", nil)
	req.RemoteAddr = "192.168.1.20:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("非回环 + 无 token 应 403，实际 %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/machines", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("回环 + 无 token 应放行，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/probe", nil)
	req.RemoteAddr = "10.0.0.7:1111"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("probe 不需要鉴权，实际 %d", rec.Code)
	}

	// 有 Token：错误 token 401，正确 Bearer / ?token= 都认。
	srv := newTestServer(t, nil)
	h = srv.Handler()

	req = httptest.NewRequest(http.MethodGet, "/v1/machines", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	req.Header.Set("Authorization", "Bearer wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误 token 应 401，实际 %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/machines", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("缺 token 应 401，实际 %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/machines?token=test-token", nil)
	req.RemoteAddr = "10.0.0.7:1111"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("?token= 应放行（WS 场景），实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

// ── machine 生命周期 ────────────────────────────────────────

func TestMachineLifecycle(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)

	m := c.create("m1")
	if m.ID != "m1" || m.State != StateRunning {
		t.Fatalf("初始状态异常: %+v", m)
	}
	wantWS := filepath.Join(s.cfg.Root, "m1", "workspace")
	if m.Workspace != wantWS {
		t.Fatalf("workspace = %q, 期望 %q", m.Workspace, wantWS)
	}
	if st, err := os.Stat(wantWS); err != nil || !st.IsDir() {
		t.Fatalf("workspace 目录未创建: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.cfg.Root, "m1", "logs", "proxy.log")); err != nil {
		t.Fatalf("proxy.log 未创建: %v", err)
	}
	if m.ProxyPort == 0 || m.AgentPID == 0 {
		t.Fatalf("端口/pid 未记录: %+v", m)
	}
	if len(m.Token) != 32 {
		t.Fatalf("token 应是 32 hex，实际 %q", m.Token)
	}

	// 幂等：同 ID 再 Create → 200 + 同一 workspace，且不换端口。
	resp, body := c.do(http.MethodPost, "/v1/machines", CreateMachineRequest{ID: "m1"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("重复 Create 应 200，实际 %d body=%s", resp.StatusCode, body)
	}
	again := decode[Machine](t, body)
	if again.Workspace != m.Workspace || again.ProxyPort != m.ProxyPort {
		t.Fatalf("重复 Create 不应换 workspace/端口: %+v vs %+v", again, m)
	}

	// List / Get
	resp, body = c.do(http.MethodGet, "/v1/machines", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d", resp.StatusCode)
	}
	list := decode[MachineList](t, body)
	if len(list.Machines) != 1 || list.Machines[0].ID != "m1" {
		t.Fatalf("list = %+v", list)
	}
	resp, body = c.do(http.MethodGet, "/v1/machines/m1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get = %d", resp.StatusCode)
	}

	// pause / resume：端口必须变
	resp, body = c.do(http.MethodPost, "/v1/machines/m1/pause", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pause = %d body=%s", resp.StatusCode, body)
	}
	paused := decode[Machine](t, body)
	if paused.State != StatePaused || paused.AgentPID != 0 {
		t.Fatalf("pause 后状态异常: %+v", paused)
	}
	if st, err := os.Stat(paused.Workspace); err != nil || !st.IsDir() {
		t.Fatalf("pause 不应删 workspace: %v", err)
	}

	resp, body = c.do(http.MethodPost, "/v1/machines/m1/resume", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resume = %d body=%s", resp.StatusCode, body)
	}
	resumed := decode[Machine](t, body)
	if resumed.State != StateRunning || resumed.AgentPID == 0 {
		t.Fatalf("resume 后状态异常: %+v", resumed)
	}
	if resumed.ProxyPort == paused.ProxyPort || resumed.ProxyPort == m.ProxyPort {
		t.Fatalf("resume 必须换端口: 之前 %d, 之后 %d", m.ProxyPort, resumed.ProxyPort)
	}

	// 404
	resp, _ = c.do(http.MethodGet, "/v1/machines/nope", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未知 id 应 404，实际 %d", resp.StatusCode)
	}

	// DELETE + purge：workspace 一起删
	resp, _ = c.do(http.MethodDelete, "/v1/machines/m1?purge=1", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	resp, _ = c.do(http.MethodGet, "/v1/machines/m1", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("删除后 get 应 404，实际 %d", resp.StatusCode)
	}
	if _, err := os.Stat(wantWS); !os.IsNotExist(err) {
		t.Fatalf("purge=1 应删 workspace，stat err=%v", err)
	}
}

func TestCreateConcurrentSameID(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)

	const n = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		created int
		oks     int
		wss     []string
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, body := c.do(http.MethodPost, "/v1/machines", CreateMachineRequest{ID: "same"})
			mu.Lock()
			defer mu.Unlock()
			switch resp.StatusCode {
			case http.StatusCreated:
				created++
			case http.StatusOK:
				oks++
			default:
				t.Errorf("意外状态 %d body=%s", resp.StatusCode, body)
				return
			}
			var m Machine
			if err := json.Unmarshal(body, &m); err == nil {
				wss = append(wss, m.Workspace)
			}
		}()
	}
	wg.Wait()
	if created != 1 {
		t.Fatalf("并发同 ID 应只成功 1 次，实际 %d（200×%d）", created, oks)
	}
	for _, ws := range wss {
		if ws != wss[0] {
			t.Fatalf("workspace 不一致: %v", wss)
		}
	}
}

// ── exec ────────────────────────────────────────────────────

func TestExec(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	c.create("ex")

	// 正常退出 + stdout
	resp, body := c.do(http.MethodPost, "/v1/machines/ex/exec", ExecRequest{
		Cmd: []string{"echo", "hello"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exec echo = %d body=%s", resp.StatusCode, body)
	}
	r := decode[ExecResult](t, body)
	if r.ExitCode != 0 || !strings.Contains(r.Stdout, "hello") {
		t.Fatalf("echo 结果异常: %+v", r)
	}
	if r.Truncated {
		t.Fatalf("不应截断: %+v", r)
	}

	// 非零退出如实返回
	resp, body = c.do(http.MethodPost, "/v1/machines/ex/exec", ExecRequest{
		Cmd: []string{"sh", "-c", "exit 3"},
	})
	r = decode[ExecResult](t, body)
	if resp.StatusCode != http.StatusOK || r.ExitCode != 3 {
		t.Fatalf("exit 3 结果异常: code=%d %+v", resp.StatusCode, r)
	}

	// stdin / env / dir
	resp, body = c.do(http.MethodPost, "/v1/machines/ex/exec", ExecRequest{
		Cmd:   []string{"sh", "-c", "cat; printf %s \"$FOO\""},
		Stdin: []byte("piped\n"),
		Env:   map[string]string{"FOO": "bar"},
	})
	r = decode[ExecResult](t, body)
	if resp.StatusCode != http.StatusOK || r.Stdout != "piped\nbar" {
		t.Fatalf("stdin/env 异常: code=%d stdout=%q", resp.StatusCode, r.Stdout)
	}

	// 空命令 → 400
	resp, _ = c.do(http.MethodPost, "/v1/machines/ex/exec", ExecRequest{})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("空 cmd 应 400，实际 %d", resp.StatusCode)
	}

	// 未知 machine → 404
	resp, _ = c.do(http.MethodPost, "/v1/machines/nope/exec", ExecRequest{Cmd: []string{"true"}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未知 machine exec 应 404，实际 %d", resp.StatusCode)
	}
}

func TestExecTruncation(t *testing.T) {
	s := newTestServer(t, func(c *Config) { c.MaxOutputBytes = 16 })
	c := newClient(t, s)
	c.create("trunc")

	resp, body := c.do(http.MethodPost, "/v1/machines/trunc/exec", ExecRequest{
		Cmd: []string{"sh", "-c", "i=0; while [ $i -lt 100 ]; do printf x; i=$((i+1)); done"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exec = %d body=%s", resp.StatusCode, body)
	}
	r := decode[ExecResult](t, body)
	if len(r.Stdout) != 16 {
		t.Fatalf("stdout 应截断到 16 字节，实际 %d", len(r.Stdout))
	}
	if !r.Truncated {
		t.Fatalf("Truncated 应置位: %+v", r)
	}

	// stderr 独立截断
	_, body = c.do(http.MethodPost, "/v1/machines/trunc/exec", ExecRequest{
		Cmd: []string{"sh", "-c", "printf '%0.sE' $(seq 1 40) 1>&2"},
	})
	r = decode[ExecResult](t, body)
	if len(r.Stderr) != 16 || !r.Truncated {
		t.Fatalf("stderr 截断异常: len=%d %+v", len(r.Stderr), r)
	}
}

func TestExecTimeoutKillsGroup(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	m := c.create("slow")

	// 命令先在后台留一个「若活着就会 touch 文件」的孙进程，再前台 sleep。
	// 只杀父进程时，孙进程会继续活到 800ms 后留下 marker——这就是孤儿证据。
	start := time.Now()
	resp, body := c.do(http.MethodPost, "/v1/machines/slow/exec", ExecRequest{
		Cmd:       []string{"sh", "-c", "sleep 0.8; touch marker"},
		TimeoutMS: 200,
	})
	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("超时 exec = %d body=%s", resp.StatusCode, body)
	}
	if elapsed > time.Second {
		t.Fatalf("超时应在 1s 内返回，实际 %v", elapsed)
	}
	r := decode[ExecResult](t, body)
	if r.ExitCode != -1 {
		t.Fatalf("被信号终止应返回 -1，实际 %d", r.ExitCode)
	}

	time.Sleep(900 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(m.Workspace, "marker")); err == nil {
		t.Fatal("超时后孙进程仍存活（marker 被创建），进程组没杀干净")
	}
}

// ── ACP 反向代理 ─────────────────────────────────────────────

type wsOrigin struct {
	path  string
	query string
	token string
	mu    sync.Mutex
}

func (o *wsOrigin) record(r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.path = r.URL.Path
	o.query = r.URL.RawQuery
	o.token = r.Header.Get("X-Astra-Token")
}

func TestACPProxy(t *testing.T) {
	origin := &wsOrigin{}
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin.record(r)
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			typ, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if err := conn.Write(r.Context(), typ, []byte("echo:"+string(data))); err != nil {
				return
			}
		}
	}))
	defer echo.Close()

	// 把替身服务当成这台 machine 的 acp-proxy。
	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(echo.URL, "http://"))
	if err != nil {
		t.Fatalf("解析 echo 地址: %v", err)
	}
	var port int
	if _, err := fmt.Sscanf(portStr, "%d", &port); err != nil {
		t.Fatalf("解析端口: %v", err)
	}

	s := newTestServer(t, nil)
	c := newClient(t, s)
	m := c.create("acp1")

	s.mu.Lock()
	s.machines["acp1"].info.ProxyPort = port
	s.mu.Unlock()

	wsURL := "ws" + strings.TrimPrefix(s.URL(), "http") + "/v1/machines/acp1/acp?token=test-token&x=1"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("经 harness 建立 WS 失败: %v", err)
	}
	defer conn.CloseNow()

	if err := conn.Write(ctx, websocket.MessageText, []byte("ping")); err != nil {
		t.Fatalf("WS 写: %v", err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("WS 读: %v", err)
	}
	if string(data) != "echo:ping" {
		t.Fatalf("回显不符: %q", data)
	}

	origin.mu.Lock()
	gotPath, gotQuery, gotToken := origin.path, origin.query, origin.token
	origin.mu.Unlock()
	if gotPath != "/acp" {
		t.Fatalf("上游路径应为 /acp（acp-proxy 的入口），实际 %q", gotPath)
	}
	if gotQuery != "x=1" {
		t.Fatalf("query 应透传但去掉 harness 的 token，实际 %q", gotQuery)
	}
	if gotToken != m.Token {
		t.Fatalf("上游应收到 machine token，实际 %q 期望 %q", gotToken, m.Token)
	}
}

// ── 关闭 ────────────────────────────────────────────────────

func TestCloseIdempotent(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	c.create("c1")

	if err := s.Close(); err != nil {
		t.Fatalf("第一次 Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("第二次 Close 应返回 nil: %v", err)
	}
}
