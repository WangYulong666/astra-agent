package phone

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 默认值。数字都有出处，不随手写：
//   - exec 默认 30s 是「agent 的单条命令」的经验上限，超过 10min 基本是卡死；
//   - 1MiB 与 acp-shell-agent 的 ASTRA_SHELL_MAX_BYTES 默认值保持一致；
//   - 25s 就绪窗口与 sandbox/local 对齐，慢机器上冷启动 dsh 也就几秒。
const (
	defaultAddr           = "127.0.0.1:0"
	defaultMaxOutputBytes = 1 << 20
	defaultExecTimeout    = 30 * time.Second
	maxExecTimeout        = 10 * time.Minute
	proxyReadyTimeout     = 25 * time.Second
	proxyHealthInterval   = 100 * time.Millisecond
)

// Config 是 harness 的启动参数。
type Config struct {
	Addr string // 监听地址，默认 127.0.0.1:0
	// Root 是 machine 根目录。默认 os.UserCacheDir()/astra-phone，取不到时退 ./astra-phone。
	Root  string
	Token string // 空 = 调试模式，只允许回环来源
	// ProxyBin 是 acp-proxy 路径；空则与 harness 可执行文件同目录查找。
	ProxyBin string
	// Agent 是默认 agent 命令，如 ["acp-shell-agent"]。
	Agent   []string
	Version string
	// ProotDir 是 proot 运行时的目录（含 bin/proot、libexec/proot/loader、lib/*.so）。
	//
	// 为什么需要单独配：Android 10+ 的真实 App 域（untrusted_app）**不能 execve
	// app_data_file**（avc denied execute_no_trans），只能执行 nativeLibraryDir 里的
	// `lib*.so`。所以 rootfs 放 filesDir（只读文件），proot 与 loader 必须放 lib 目录。
	// 空则退回 <Root>/proot（adb 调试场景够用）。
	ProotDir string
	// MaxOutputBytes 是 exec 单条流（stdout / stderr 各自）的输出上限。
	MaxOutputBytes int
	Logger         *log.Logger

	// proxyReady 仅供测试注入「怎么判定 acp-proxy 就绪」。
	// 生产路径永远是 HTTP 探测 /health；测试用假进程时把它换成直接返回 nil，
	// 避免为了跑通测试去伪造一个真 acp-proxy。未导出，不污染公开语义。
	proxyReady func(port int) error
}

// Server 是手机侧唯一对外监听的服务。
type Server struct {
	cfg    Config
	ln     net.Listener
	http   *http.Server
	handle http.Handler
	log    *log.Logger

	mu       sync.Mutex
	machines map[string]*instance
	closed   bool

	closeOnce sync.Once
}

// instance 是一台 machine 的运行时状态。info 是给协议层看的快照，cmd 不进快照。
type instance struct {
	id        string
	workspace string
	agent     []string
	env       map[string]string
	token     string
	runtime   string
	rootfs    string

	// ready 在首次启动尝试（成功或失败）后关闭，供并发 Create 等待。
	ready    chan struct{}
	startErr error

	// opMu 串行化 pause/resume：并发 resume 会各起一个 proxy，泄漏一个孤儿。
	opMu sync.Mutex

	cmd  *exec.Cmd
	info Machine
}

func (in *instance) snapshot() Machine {
	m := in.info
	m.AgentPID = in.info.AgentPID
	return m
}

// New 立刻开始监听。返回 error 时不会有 goroutine 泄漏。
func New(cfg Config) (*Server, error) {
	if cfg.Addr == "" {
		cfg.Addr = defaultAddr
	}
	if cfg.Root == "" {
		cfg.Root = defaultRoot()
	}
	abs, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("phone: 解析 root 失败: %w", err)
	}
	cfg.Root = abs
	if err := os.MkdirAll(cfg.Root, 0o755); err != nil {
		return nil, fmt.Errorf("phone: 创建 root 失败: %w", err)
	}
	if len(cfg.Agent) == 0 {
		cfg.Agent = []string{"acp-shell-agent"}
	}
	if cfg.MaxOutputBytes <= 0 {
		cfg.MaxOutputBytes = defaultMaxOutputBytes
	}
	if cfg.ProxyBin == "" {
		cfg.ProxyBin = findProxyBin()
	}
	// 一律转绝对路径：spawnProxy 会把 cwd 切到 workspace，相对路径在那之后就找不到了
	// （实测 `-proxy ./acp-proxy` 必报 fork/exec: no such file or directory）。
	// agent 同理——它由 acp-proxy 在 workspace 里拉起。
	cfg.ProxyBin = absIfExists(cfg.ProxyBin)
	if len(cfg.Agent) > 0 {
		if p := absIfExists(cfg.Agent[0]); p != "" {
			cfg.Agent[0] = p
		}
	}
	if cfg.Logger == nil {
		cfg.Logger = log.New(os.Stderr, "astra-phone: ", log.LstdFlags)
	}

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("phone: 监听 %s 失败: %w", cfg.Addr, err)
	}

	s := &Server{
		cfg:      cfg,
		ln:       ln,
		log:      cfg.Logger,
		machines: make(map[string]*instance),
	}
	s.handle = s.routes()
	s.http = &http.Server{
		Handler:           s.handle,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		if err := s.http.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Printf("HTTP 服务异常退出: %v", err)
		}
	}()
	return s, nil
}

// URL 是实际监听地址，例如 http://127.0.0.1:40123。
func (s *Server) URL() string { return "http://" + s.ln.Addr().String() }

// Handler 便于测试直接挂到 httptest.Server 上。
func (s *Server) Handler() http.Handler { return s.handle }

// Close 停掉所有 machine（杀进程组）并关闭监听。幂等。
func (s *Server) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		var cmds []*exec.Cmd
		for _, in := range s.machines {
			if in.cmd != nil && in.cmd.Process != nil {
				cmds = append(cmds, in.cmd)
			}
			in.info.State = StateStopped
			in.info.AgentPID = 0
		}
		s.mu.Unlock()

		// 先杀进程组再关监听：反过来的话 WS 长连接会拖住 Shutdown。
		for _, c := range cmds {
			killGroup(c.Process.Pid)
		}
		if e := s.http.Close(); e != nil && !errors.Is(e, http.ErrServerClosed) {
			err = e
		}
	})
	return err
}

// ── 路由与鉴权 ────────────────────────────────────────────────

func (s *Server) handleProbe(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.probe())
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+PathProbe, s.handleProbe)
	mux.HandleFunc("POST "+PathMachines, s.handleCreate)
	mux.HandleFunc("GET "+PathMachines, s.handleList)
	mux.HandleFunc("GET "+PathMachines+"/{id}", s.handleGet)
	mux.HandleFunc("POST "+PathMachines+"/{id}"+PathPauseSuffix, s.handlePause)
	mux.HandleFunc("POST "+PathMachines+"/{id}"+PathResume, s.handleResume)
	mux.HandleFunc("DELETE "+PathMachines+"/{id}", s.handleDelete)
	mux.HandleFunc("POST "+PathMachines+"/{id}"+PathExecSuffix, s.handleExec)
	mux.HandleFunc("GET "+PathMachines+"/{id}"+PathACP, s.handleACP)
	mux.HandleFunc("GET "+PathRootfs, s.handleRootfsList)
	mux.HandleFunc("POST "+PathRootfs, s.handleRootfsInstall)
	mux.HandleFunc("GET "+PathMachines+"/{id}"+PathPorts, s.handlePorts)
	mux.HandleFunc("POST "+PathMachines+"/{id}"+PathPorts, s.handlePublishPort)
	mux.HandleFunc("DELETE "+PathMachines+"/{id}"+PathPorts+"/{port}", s.handleUnpublishPort)
	return s.auth(mux)
}

// auth 是除 /v1/probe 外的统一鉴权。
//
//	Token != ""：只认 Bearer，或 ?token=（WS 握手带不了 header）；
//	Token == ""：调试模式，只允许回环来源——手机上绝不能无鉴权对局域网开放。
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == PathProbe {
			next.ServeHTTP(w, r)
			return
		}
		// ACP 通道**不走 harness 鉴权**：它的凭据是 machine token（存在 `?token=` 里），
		// 由 acp-proxy 自己校验；两套 token 同名不同值，中间件在这里拦必然 401。
		// 不校验不等于不设防：拿不到 machine token 就打不开这条 WS。
		if strings.HasSuffix(r.URL.Path, PathACP) {
			next.ServeHTTP(w, r)
			return
		}
		if s.cfg.Token == "" {
			if !isLoopback(r.RemoteAddr) {
				writeErr(w, http.StatusForbidden, "调试模式只允许回环地址访问；请在 harness 上设置 -token")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if !tokenMatches(r, s.cfg.Token) {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func tokenMatches(r *http.Request, want string) bool {
	got := ""
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		got = strings.TrimPrefix(h, "Bearer ")
	} else if q := r.URL.Query().Get("token"); q != "" {
		got = q
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func isLoopback(remote string) bool {
	host := remote
	if h, _, err := net.SplitHostPort(remote); err == nil {
		host = h
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// ── machine CRUD ─────────────────────────────────────────────

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req CreateMachineRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if err := validateID(req.ID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	s.mu.Lock()
	if in, ok := s.machines[req.ID]; ok {
		s.mu.Unlock()
		// 并发同 ID：等第一次启动出结果，再回答，避免把 "creating" 状态漏给调用方。
		<-in.ready
		s.mu.Lock()
		cur, still := s.machines[req.ID]
		s.mu.Unlock()
		if !still {
			msg := "machine 启动失败"
			if in.startErr != nil {
				msg = in.startErr.Error()
			}
			writeErr(w, http.StatusInternalServerError, msg)
			return
		}
		writeJSON(w, http.StatusOK, cur.snapshot())
		return
	}
	if s.closed {
		s.mu.Unlock()
		writeErr(w, http.StatusServiceUnavailable, "harness 正在关闭")
		return
	}
	// 先占位再启动：第二个同 ID 请求会落在上面的分支里等 ready。
	in := &instance{id: req.ID, ready: make(chan struct{})}
	in.info = Machine{
		ID:        req.ID,
		State:     StateRunning,
		CreatedAt: time.Now().UTC(),
	}
	s.machines[req.ID] = in
	s.mu.Unlock()

	err := s.startInstance(in, req)

	s.mu.Lock()
	in.startErr = err
	if err != nil {
		delete(s.machines, req.ID)
	}
	s.mu.Unlock()
	close(in.ready)

	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.mu.Lock()
	m := in.snapshot()
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, m)
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	out := make([]Machine, 0, len(s.machines))
	for _, in := range s.machines {
		out = append(out, in.snapshot())
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, MachineList{Machines: out})
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	in, ok := s.lookup(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "machine 不存在")
		return
	}
	s.mu.Lock()
	m := in.snapshot()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := validateID(id); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	in, ok := s.machines[id]
	if !ok {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "machine 不存在")
		return
	}
	delete(s.machines, id)
	cmd := in.cmd
	ws := in.workspace
	s.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		killGroup(cmd.Process.Pid)
	}
	purge := r.URL.Query().Get("purge")
	if purge == "1" || purge == "true" {
		// 整台 machine 的目录（workspace + logs）一起删；workspace 若在 Root 外则单独删。
		_ = os.RemoveAll(filepath.Join(s.cfg.Root, id))
		if ws != "" && !strings.HasPrefix(filepath.Clean(ws), filepath.Clean(s.cfg.Root)+string(os.PathSeparator)) {
			_ = os.RemoveAll(ws)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	in, ok := s.lookup(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "machine 不存在")
		return
	}
	in.opMu.Lock()
	defer in.opMu.Unlock()
	<-in.ready // 首次启动还没结束就先等它，避免 pause 撞上半初始化的状态
	s.mu.Lock()
	if in.cmd != nil && in.cmd.Process != nil {
		killGroup(in.cmd.Process.Pid)
	}
	in.cmd = nil
	in.info.AgentPID = 0
	in.info.ProxyPort = 0
	in.info.State = StatePaused
	m := in.snapshot()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	in, ok := s.lookup(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "machine 不存在")
		return
	}
	in.opMu.Lock()
	defer in.opMu.Unlock()
	<-in.ready
	s.mu.Lock()
	running := in.cmd != nil && in.cmd.Process != nil && in.info.State == StateRunning
	if running {
		m := in.snapshot()
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, m)
		return
	}
	// 旧端口即使空着也不复用：可能被别的进程抢了，重启必须换一个。
	oldPort := in.info.ProxyPort
	s.mu.Unlock()

	if err := s.restart(in, oldPort); err != nil {
		s.mu.Lock()
		in.info.LastError = err.Error()
		s.mu.Unlock()
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.mu.Lock()
	m := in.snapshot()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) lookup(id string) (*instance, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.machines[id]
	return in, ok
}

// ── machine 生命周期 ────────────────────────────────────────

func (s *Server) startInstance(in *instance, req CreateMachineRequest) error {
	dir := filepath.Join(s.cfg.Root, in.id)
	ws := req.Workspace
	if ws == "" {
		ws = filepath.Join(dir, "workspace")
	}
	if err := os.MkdirAll(ws, 0o755); err != nil {
		return fmt.Errorf("phone: 创建 workspace 失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o755); err != nil {
		return fmt.Errorf("phone: 创建 logs 失败: %w", err)
	}
	agent := req.Agent
	// 控制面传来的命令是**控制面宿主**上的路径（如 /Users/x/bin/acp-shell-agent），
	// 手机上不存在。这件事只能由设备自己判断：找不到可执行文件就退回本机默认命令，
	// 并把实际用的写进 Detail —— 否则报错会指向一个用户永远修不了的路径。
	if len(agent) == 0 || !executableOnDevice(agent[0]) {
		if len(agent) > 0 {
			s.cfg.Logger.Printf("phone: 请求里的 agent %q 在本机不存在，改用默认 %q", agent[0], strings.Join(s.cfg.Agent, " "))
		}
		agent = s.cfg.Agent
	}
	tok := req.Token
	if tok == "" {
		tok = randomToken()
	}
	env := make(map[string]string, len(req.Env)+1)
	for k, v := range req.Env {
		env[k] = v
	}

	rt := req.Runtime
	if rt == "" {
		rt = RuntimeNative
	}
	if err := s.validateRuntime(rt, req.Rootfs); err != nil {
		return err
	}

	s.mu.Lock()
	in.workspace = ws
	in.agent = agent
	in.runtime = rt
	in.rootfs = req.Rootfs
	in.env = env
	in.token = tok
	in.info.Workspace = ws
	in.info.Token = tok
	in.info.State = StateRunning
	in.info.LastError = ""
	// 回显实际生效的运行时：排障时「这台机器到底是 proot 还是原生」必须能直接看到，
	// 不能靠调用方自己记着传了什么。
	in.info.Runtime = rt
	in.info.Rootfs = req.Rootfs
	s.mu.Unlock()

	if err := s.spawnProxy(in, 0); err != nil {
		return err
	}
	return nil
}

func (s *Server) restart(in *instance, excludePort int) error {
	s.mu.Lock()
	in.info.State = StateRunning
	in.info.LastError = ""
	s.mu.Unlock()
	return s.spawnProxy(in, excludePort)
}

// spawnProxy 挑端口、拉起 acp-proxy、等它就绪。失败时确保不留孤儿。
func (s *Server) spawnProxy(in *instance, excludePort int) error {
	s.mu.Lock()
	ws, agent, tok, env := in.workspace, in.agent, in.token, in.env
	s.mu.Unlock()

	port, err := pickPort(excludePort)
	if err != nil {
		return err
	}
	args := []string{
		"-listen", fmt.Sprintf("127.0.0.1:%d", port),
		"-token", tok,
		"-cwd", ws,
	}
	// proot 机器上 agent 也要跑进 rootfs，命令行由 wrapAgentLine 拼（见 proot.go）。
	// acp-proxy 按空格切分这个参数，所以任何路径都不能带空格。
	line, err := s.wrapAgentLine(in, agent)
	if err != nil {
		return err
	}
	if line != "" {
		args = append(args, "-agent", line)
	}

	cmd := exec.Command(s.cfg.ProxyBin, args...)
	cmd.Dir = ws
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, "HOME="+ws)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// Setsid：acp-proxy 成为新会话首进程，harness 退出 / 被 kill 都不会带走它，
	// 也让我们能用 kill(-pid) 一次收掉它和它拉起的 agent。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	logPath := filepath.Join(s.cfg.Root, in.id, "logs", "proxy.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("phone: 打开 proxy 日志失败: %w", err)
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("phone: 启动 acp-proxy 失败: %w", err)
	}

	s.mu.Lock()
	in.cmd = cmd
	in.info.ProxyPort = port
	in.info.AgentPID = cmd.Process.Pid
	in.info.State = StateRunning
	in.info.Detail = fmt.Sprintf("proxy=127.0.0.1:%d log=%s", port, logPath)
	s.mu.Unlock()

	// 收尸：进程退出后清状态。没有这个 goroutine，Wait 不被调用会留僵尸。
	go func() {
		werr := cmd.Wait()
		logFile.Close()
		s.mu.Lock()
		if in.cmd == cmd {
			in.cmd = nil
			in.info.AgentPID = 0
			if in.info.State == StateRunning {
				in.info.State = StateStopped
			}
			if werr != nil {
				in.info.LastError = "acp-proxy 退出: " + werr.Error()
			}
		}
		s.mu.Unlock()
	}()

	probe := s.cfg.proxyReady
	if probe == nil {
		probe = waitProxyHealth
	}
	if err := probe(port); err != nil {
		killGroup(cmd.Process.Pid)
		s.mu.Lock()
		in.cmd = nil
		in.info.AgentPID = 0
		in.info.ProxyPort = 0
		s.mu.Unlock()
		_ = cmd.Wait()
		return fmt.Errorf("phone: acp-proxy 启动后不可用（端口 %d）：%w（看 %s）", port, err, logPath)
	}
	return nil
}

// waitProxyHealth 请求 acp-proxy 的 /health，200 视为就绪。
func waitProxyHealth(port int) error {
	client := &http.Client{Timeout: 1200 * time.Millisecond}
	url := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	deadline := time.Now().Add(proxyReadyTimeout)
	var last error
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			last = fmt.Errorf("health 返回 %d", resp.StatusCode)
		} else {
			last = err
		}
		time.Sleep(proxyHealthInterval)
	}
	if last == nil {
		last = errors.New("超时")
	}
	return last
}

// ── exec ────────────────────────────────────────────────────

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	in, ok := s.lookup(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "machine 不存在")
		return
	}
	var req ExecRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if len(req.Cmd) == 0 {
		writeErr(w, http.StatusBadRequest, "cmd 不能为空")
		return
	}

	res, err := s.runExec(r.Context(), in, req)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) runExec(parent context.Context, in *instance, req ExecRequest) (ExecResult, error) {
	workspace := in.workspace
	timeout := defaultExecTimeout
	if req.TimeoutMS > 0 {
		timeout = time.Duration(req.TimeoutMS) * time.Millisecond
		if timeout > maxExecTimeout {
			timeout = maxExecTimeout
		}
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	dir := workspace
	if req.Dir != "" {
		if filepath.IsAbs(req.Dir) {
			dir = req.Dir
		} else {
			dir = filepath.Join(workspace, req.Dir)
		}
	}

	start := time.Now()
	// 运行时包装（native 原样 / proot 套 rootfs）。实现在 proot.go，这里不关心细节。
	argv, extraEnv, err := s.wrapCommand(in, req.Cmd)
	if err != nil {
		return ExecResult{}, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+workspace)
	for k, v := range extraEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for k, v := range req.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if len(req.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	// Setpgid（不是 Setsid）：组 id = pid，超时后 kill(-pid) 能一次收掉
	// sh 和它拉起的 sleep/touch 之类的孙进程，不留孤儿。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		killGroup(cmd.Process.Pid)
		return nil
	}
	// 兜底：万一孙进程还攥着管道，不让 Wait 无限等。
	cmd.WaitDelay = 2 * time.Second

	out := newLimitedBuffer(s.cfg.MaxOutputBytes)
	errb := newLimitedBuffer(s.cfg.MaxOutputBytes)
	cmd.Stdout = out
	cmd.Stderr = errb

	res := ExecResult{}
	runErr := cmd.Run()
	res.DurationMS = time.Since(start).Milliseconds()
	res.Stdout = out.String()
	res.Stderr = errb.String()
	res.Truncated = out.truncated || errb.truncated

	switch {
	case runErr == nil:
		res.ExitCode = 0
	case errors.Is(runErr, exec.ErrWaitDelay):
		// 进程已退，只是管道没关；退出码仍按 ProcessState 报。
		res.ExitCode = -1
		if cmd.ProcessState != nil {
			res.ExitCode = cmd.ProcessState.ExitCode()
		}
	default:
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			// 被信号杀掉时 ExitCode() 就是 -1，如实返回，不要翻译成 128+n。
			res.ExitCode = ee.ExitCode()
		} else {
			// 起不来（二进制不存在、dir 不存在）：这是调用错误，不是命令退出。
			return res, fmt.Errorf("执行 %s 失败: %w", req.Cmd[0], runErr)
		}
	}
	return res, nil
}

// limitedBuffer 最多保留 limit 字节，超出部分丢弃并置 truncated。
type limitedBuffer struct {
	limit     int
	buf       bytes.Buffer
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	if limit <= 0 {
		limit = defaultMaxOutputBytes
	}
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) <= room {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:room])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	// 永远返回 len(p)：必须装作全收下，否则 exec 的 copy goroutine 会报错。
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }

// ── ACP 反向代理 ─────────────────────────────────────────────

func (s *Server) handleACP(w http.ResponseWriter, r *http.Request) {
	in, ok := s.lookup(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "machine 不存在")
		return
	}
	s.mu.Lock()
	port := in.info.ProxyPort
	tok := in.token
	state := in.info.State
	s.mu.Unlock()

	if state != StateRunning || port == 0 {
		writeErr(w, http.StatusServiceUnavailable, "machine 未运行（state="+state+"）")
		return
	}

	upstream := fmt.Sprintf("127.0.0.1:%d", port)
	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			// acp-proxy 的入口是 GET /acp（见 cmd/acp-proxy/newRouter）。
			req.URL.Scheme = "http"
			req.URL.Host = upstream
			req.Host = upstream
			req.URL.Path = "/acp"
			req.URL.RawPath = ""

			// ?token= 是客户端给 harness 的，不能透给上游；上游认 X-Astra-Token。
			q := req.URL.Query()
			q.Del("token")
			req.URL.RawQuery = q.Encode()

			// 上游的 authorized() 先看 Authorization，看到 harness 的 token 会直接 401，
			// 所以必须删掉再换成 machine 自己的 token。
			req.Header.Del("Authorization")
			req.Header.Del("X-Forwarded-For")
			if tok != "" {
				req.Header.Set("X-Astra-Token", tok)
			}
		},
		// WS / 长连接必须即时 flush，否则帧会被缓冲吃掉。
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeErr(w, http.StatusBadGateway, "acp 代理不可用: "+err.Error())
		},
	}
	proxy.ServeHTTP(w, r)
}

// ── 小工具 ──────────────────────────────────────────────────

func validateID(id string) error {
	if id == "" {
		return errors.New("id 不能为空")
	}
	if len(id) > 64 {
		return errors.New("id 过长（上限 64）")
	}
	if id == "." || id == ".." || strings.ContainsAny(id, `/\`+"\x00") {
		return errors.New("id 只能包含字母、数字、点、下划线和短横线")
	}
	return nil
}

// pickPort 在 41000-43000 里挑一个现在能 bind 的回环端口。exclude 用于 resume：
// 旧端口即使空着也不复用，避免和「刚被别的进程抢走」竞争。
func pickPort(exclude int) (int, error) {
	start := 41000 + randIntn(2000)
	for i := 0; i < 2000; i++ {
		p := 41000 + (start-41000+i)%2000
		if p == exclude {
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			continue
		}
		_ = ln.Close()
		return p, nil
	}
	return 0, errors.New("phone: 41000-43000 没有空闲端口")
}

func randIntn(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}

func randomToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

func findProxyBin() string {
	if self, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(self), "acp-proxy")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return "acp-proxy" // 交给 PATH
}

func defaultRoot() string {
	if d, err := os.UserCacheDir(); err == nil && d != "" {
		return filepath.Join(d, "astra-phone")
	}
	return "astra-phone"
}

// killGroup 负 PID 杀整个进程组。单杀父进程会把 agent 留成孤儿。
func killGroup(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, ErrorResponse{Error: msg})
}

// executableOnDevice 判断命令在本机是否可直接执行。
// 只看「绝对路径且能 stat 到」和「PATH 里能找得到」两种，不做任何猜测。
func executableOnDevice(name string) bool {
	if name == "" {
		return false
	}
	if strings.ContainsRune(name, os.PathSeparator) {
		st, err := os.Stat(name)
		return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
	}
	_, err := exec.LookPath(name)
	return err == nil
}

// absIfExists 把相对路径转成绝对路径；转不了就原样返回（交给后续报错）。
func absIfExists(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}
