package sandbox

// deviceProvider 把一台手机当作沙箱宿主。协议见 internal/phone。
//
// 与其他 provider 的关键差别：它**不启动任何本地进程**。手机侧常驻一个 harness，
// 由它去起 agent、开 acp-proxy、执行命令；控制面只跟一个 HTTP 地址说话。
// 这样手机上只绑一个端口，Android 的端口/前台服务限制都被收在 harness 里。
//
// 句柄设计：deviceSandbox 只记 id 与 token（都由远端给出），每次操作现拼 URL，
// 所以句柄可以被并发使用而无需加锁；状态缓存用 atomic，只作提示，准确状态以 Info 为准。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/WangYulong666/astra-agent/internal/phone"
)

const (
	// deviceTimeout 是每个请求的兜底超时。真实耗时以调用方 ctx 为准，这里只防
	// 「手机连着但 harness 不响应」把调用方永久挂住。
	deviceTimeout = 30 * time.Second
	// deviceExecSlack 是 exec 在 ExecOpts.Timeout 之上多给的余量：命令本身的超时
	// 由 harness 执行，控制面这边要留出网络往返和进程收尾的时间，否则会出现
	// 「手机侧还没到点、控制面先掐了连接」。
	deviceExecSlack = 10 * time.Second
	// deviceErrBodyLimit 是错误响应体进日志前的截断长度。harness 出错时可能返回
	// 整页 HTML，原样塞进 error 会污染日志、也会把一次排障变成翻屏。
	deviceErrBodyLimit = 200
	// deviceRespLimit 是正常响应体的读取上限（defensive）。协议响应都很小。
	deviceRespLimit = 1 << 20
)

// NewDevice 构造 device provider。
//
// 签名要求返回 Provider 而不是 (Provider, error)，所以 DeviceURL 的问题**不在这里
// 返回**：记进 cfgErr，第一次真正发请求时再以明确错误暴露。构造期仍会校验一次，
// 并通过 String() 把「配置坏了」写进日志，避免配置错误被静默带进运行时。
func NewDevice(opts Options) Provider {
	p := &deviceProvider{
		opts:   opts,
		client: &http.Client{}, // 不设全局 Timeout：每个请求用 ctx 控制，exec 需要单独放宽
	}
	p.parseConfig()
	return p
}

// deviceProvider 只读配置，创建后不再变化，可被多个 goroutine 共享。
type deviceProvider struct {
	opts   Options
	client *http.Client

	base   string // harness 根地址，已去掉尾部 "/"
	host   string // u.Host（含端口），用于拼 ws(s) 端点
	secure bool   // DeviceURL 是 https → 端点用 wss
	cfgErr error  // 配置问题，延迟到第一次调用时返回
}

func (p *deviceProvider) parseConfig() {
	raw := strings.TrimSpace(p.opts.DeviceURL)
	if raw == "" {
		p.cfgErr = errors.New("sandbox: device provider 未配置 DeviceURL（Options.DeviceURL / 环境变量 ASTRA_DEVICE_URL）")
		return
	}
	u, err := url.Parse(raw)
	if err != nil {
		p.cfgErr = fmt.Errorf("sandbox: DeviceURL %q 不是合法 URL: %w", raw, err)
		return
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		p.cfgErr = fmt.Errorf("sandbox: DeviceURL %q 的 scheme 必须是 http 或 https（得到 %q）", raw, u.Scheme)
		return
	}
	if u.Host == "" {
		p.cfgErr = fmt.Errorf("sandbox: DeviceURL %q 缺少主机名", raw)
		return
	}
	// 只去掉尾部 "/"，不重排路径：harness 可能挂在反向代理的子路径下。
	p.base = strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/")
	p.host = u.Host
	p.secure = u.Scheme == "https"
}

func (p *deviceProvider) Name() string { return "device" }

// String 让日志能直接打出「device(地址)」，配置坏时也能一眼看到原因。
func (p *deviceProvider) String() string {
	if p.cfgErr != nil {
		return fmt.Sprintf("device(%s, 未就绪: %v)", p.opts.DeviceURL, p.cfgErr)
	}
	return "device(" + p.base + ")"
}

// call 是带兜底超时的请求入口。timeout<=0 表示不额外设限（exec 无超时时用）。
func (p *deviceProvider) call(ctx context.Context, timeout time.Duration, method, path string, body, out any) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return p.do(ctx, method, path, body, out)
}

// do 发一个请求并做统一的错误映射。
func (p *deviceProvider) do(ctx context.Context, method, path string, body, out any) error {
	if p.cfgErr != nil {
		return p.cfgErr
	}

	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("sandbox: device 编码请求失败: %w", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.base+path, rdr)
	if err != nil {
		return fmt.Errorf("sandbox: device 构造请求 %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if p.opts.DeviceToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.opts.DeviceToken)
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return deviceNetError(ctx, method, path, err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, deviceRespLimit))
	if err != nil {
		return deviceNetError(ctx, method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return deviceStatusError(method, path, resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("sandbox: device %s %s 解析响应失败: %w", method, path, err)
		}
	}
	return nil
}

// deviceNetError 处理传输层失败：ctx 取消优先返回 ctx 错误（上层靠它区分
// 「超时/取消」与「手机掉线」），其余保留原始 error 以便用 net.Error 判断。
func deviceNetError(ctx context.Context, method, path string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		if errors.Is(cerr, context.DeadlineExceeded) {
			return fmt.Errorf("sandbox: device %s %s 超时: %w", method, path, cerr)
		}
		return cerr
	}
	return fmt.Errorf("sandbox: device %s %s 请求失败（harness 可能掉线）: %w", method, path, err)
}

// deviceStatusError 是 provider 的错误映射表：
//
//	404            → ErrNotFound      （machine 不存在）
//	502 / 503      → ErrNotRunning    （harness 在，但 agent 没在跑；可 Resume）
//	其它非 2xx      → 带状态码与截断响应体的普通 error
func deviceStatusError(method, path string, code int, body []byte) error {
	switch code {
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return fmt.Errorf("%w: device harness %s %s 返回 %d（machine 可能已暂停，可尝试 Resume）",
			ErrNotRunning, method, path, code)
	}
	msg := strings.Join(strings.Fields(string(body)), " ")
	if msg == "" {
		msg = http.StatusText(code)
	}
	return fmt.Errorf("sandbox: device %s %s 返回 %d: %s", method, path, code, truncateBody(msg))
}

// truncateBody 把错误体截到 deviceErrBodyLimit 字节，且不切断 UTF-8 字符。
func truncateBody(s string) string {
	if len(s) <= deviceErrBodyLimit {
		return s
	}
	cut := deviceErrBodyLimit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…（已截断）"
}

// Create 让 harness 起一台 machine。
//
// 幂等由 harness 保证：同一个 ID 会返回现有 machine（200），新建返回 201，两者都接受。
func (p *deviceProvider) Create(ctx context.Context, req CreateRequest) (Sandbox, error) {
	if err := validateID(req.ID); err != nil {
		return nil, err
	}
	// Template 用来选运行时："" 或 "default" = 原生；"proot:alpine" = proot 档 + alpine；
	// 单独一个词（如 "alpine"）按 rootfs 名理解，也走 proot。
	rt, rootfs := parseTemplate(req.Template)
	payload := phone.CreateMachineRequest{
		ID:      req.ID,
		Agent:   req.Agent.Command,
		Env:     req.Agent.Env,
		Token:   req.Token,
		Runtime: rt,
		Rootfs:  rootfs,
		// Workspace 故意留空：req.Workspace 是控制面宿主（Mac/服务器）上的路径，
		// 手机上并不存在。workspace 由手机侧 harness 按自己的根目录分配，
		// 传过去只会让 harness 试图在手机上创建一个不存在的绝对路径。
		Workspace: "",
	}
	var m phone.Machine
	if err := p.call(ctx, deviceTimeout, http.MethodPost, phone.PathMachines, payload, &m); err != nil {
		return nil, err
	}
	return p.wrap(req.ID, m), nil
}

// Acquire 接管已存在的 machine（worker 重启 / failover）。
func (p *deviceProvider) Acquire(ctx context.Context, id string) (Sandbox, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	var m phone.Machine
	if err := p.call(ctx, deviceTimeout, http.MethodGet, machinePath(id), nil, &m); err != nil {
		return nil, err
	}
	if m.State != phone.StateRunning {
		return nil, fmt.Errorf("%w: device machine %s 状态为 %q，可尝试 Resume", ErrNotRunning, id, m.State)
	}
	return p.wrap(id, m), nil
}

// Destroy 销毁 machine，不要求它活着。404 视为已不存在（幂等）。
func (p *deviceProvider) Destroy(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	err := p.call(ctx, deviceTimeout, http.MethodDelete, machinePath(id), nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// List 枚举手机上的全部 machine。
func (p *deviceProvider) List(ctx context.Context) ([]Info, error) {
	var list phone.MachineList
	if err := p.call(ctx, deviceTimeout, http.MethodGet, phone.PathMachines, nil, &list); err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(list.Machines))
	for _, m := range list.Machines {
		out = append(out, p.info(m))
	}
	return out, nil
}

// endpoint 拼数据面地址。
//
// 数据面走 harness 的同端口 WS 反代（见 internal/phone 的 /acp），所以：
//   - scheme 跟随控制面到 harness 的协议：https → wss，http → ws；
//   - host 复用 DeviceURL 的 host（含端口），不另配「对外地址」，避免两份配置漂移；
//   - token 放 query，因为浏览器/部分客户端不方便在 WS 握手时带自定义 header，
//     而 token 是 per-machine 的，放 query 只暴露在 harness 自己的访问日志里。
func (p *deviceProvider) endpoint(id, token string) Endpoint {
	scheme := "ws"
	if p.secure {
		scheme = "wss"
	}
	u := url.URL{
		Scheme:   scheme,
		Host:     p.host,
		Path:     phone.PathMachineFmt + id + phone.PathACP,
		RawQuery: "token=" + url.QueryEscape(token),
	}
	return Endpoint{URL: u.String(), Token: token}
}

// wrap 把一次 machine 响应变成句柄。machine.ID 不覆盖调用方给的 id：
// 契约里「provider 不得改写 ID」，以调用方为准，token 才取远端的。
func (p *deviceProvider) wrap(id string, m phone.Machine) *deviceSandbox {
	sb := &deviceSandbox{p: p, id: id, token: m.Token}
	sb.setState(stateOf(m.State))
	return sb
}

// info 把 machine 映射成统一的 Info。
func (p *deviceProvider) info(m phone.Machine) Info {
	return Info{
		ID:        m.ID,
		Provider:  "device",
		State:     stateOf(m.State),
		Endpoint:  p.endpoint(m.ID, m.Token),
		Workspace: m.Workspace,
		// PID 留 0：AgentPID 是手机上的进程号，不是宿主进程，拿去 pidAlive 没有意义。
		CreatedAt: m.CreatedAt,
		Detail:    detailOf(m),
	}
}

// stateOf 只做协议状态到统一状态的同名映射，未知状态不猜。
func stateOf(s string) State {
	switch s {
	case phone.StateRunning:
		return StateRunning
	case phone.StatePaused:
		return StatePaused
	case phone.StateStopped:
		return StateStopped
	default:
		return StateUnknown
	}
}

func detailOf(m phone.Machine) string {
	d := m.Detail
	if m.ProxyPort > 0 {
		if d != "" {
			d += " "
		}
		d += fmt.Sprintf("proxyPort=%d", m.ProxyPort)
	}
	return d
}

func machinePath(id string) string { return phone.PathMachineFmt + id }

// deviceSandbox 是一台手机上 machine 的句柄。
//
// id/token 在构造后不再变化，因此 Endpoint/ID 可以并发调用；state 只是
// 「最近一次观察到的状态」的缓存（Pause/Resume/Info 后刷新），用原子操作避免加锁。
type deviceSandbox struct {
	p     *deviceProvider
	id    string
	token string
	state atomic.Value // State
}

func (s *deviceSandbox) ID() string { return s.id }

func (s *deviceSandbox) Endpoint() Endpoint { return s.p.endpoint(s.id, s.token) }

// State 返回最近一次与服务端交互后缓存的状态，供不想要额外往返的调用方读取。
// 精确状态仍以 Info 的服务端返回为准。
func (s *deviceSandbox) State() State {
	if v, ok := s.state.Load().(State); ok {
		return v
	}
	return StateUnknown
}

func (s *deviceSandbox) setState(st State) { s.state.Store(st) }

func (s *deviceSandbox) Info(ctx context.Context) (Info, error) {
	var m phone.Machine
	if err := s.p.call(ctx, deviceTimeout, http.MethodGet, machinePath(s.id), nil, &m); err != nil {
		return Info{}, err
	}
	s.setState(stateOf(m.State))
	return s.p.info(m), nil
}

// Exec 同步执行一条命令。命令的截断、超时与进程管理都在 harness 侧完成；
// 控制面只负责传输，并在 ExecOpts.Timeout 之上留出网络余量。
func (s *deviceSandbox) Exec(ctx context.Context, cmdline []string, opts ExecOpts) (ExecResult, error) {
	if len(cmdline) == 0 {
		return ExecResult{}, errors.New("sandbox: 空命令")
	}
	payload := phone.ExecRequest{
		Cmd:   cmdline,
		Dir:   opts.Dir,
		Env:   opts.Env,
		Stdin: opts.Stdin,
	}
	timeout := time.Duration(0)
	if opts.Timeout > 0 {
		payload.TimeoutMS = opts.Timeout.Milliseconds()
		timeout = opts.Timeout + deviceExecSlack
	}
	// Timeout<=0 表示「不限时」：不额外加 30s 兜底，否则长命令会被静默掐断；
	// 此时仍然受调用方 ctx 约束。
	var res phone.ExecResult
	if err := s.p.call(ctx, timeout, http.MethodPost, machinePath(s.id)+phone.PathExecSuffix, payload, &res); err != nil {
		return ExecResult{}, err
	}
	return ExecResult{
		ExitCode: res.ExitCode,
		Stdout:   []byte(res.Stdout),
		Stderr:   []byte(res.Stderr),
	}, nil
}

// Snapshot 手机侧不做 workspace 冻结：没有 clonefile，也没有可复用的镜像层。
// 明确拒绝，不给「看起来成功、实际什么都没留」的假实现。
func (s *deviceSandbox) Snapshot(ctx context.Context, name string) (string, error) {
	return "", fmt.Errorf("%w: device provider 不支持快照（手机侧不冻结 workspace）", ErrUnsupported)
}

func (s *deviceSandbox) Pause(ctx context.Context) error {
	if err := s.p.call(ctx, deviceTimeout, http.MethodPost, machinePath(s.id)+phone.PathPauseSuffix, nil, nil); err != nil {
		return err
	}
	s.setState(StatePaused)
	return nil
}

func (s *deviceSandbox) Resume(ctx context.Context) error {
	if err := s.p.call(ctx, deviceTimeout, http.MethodPost, machinePath(s.id)+phone.PathResume, nil, nil); err != nil {
		return err
	}
	s.setState(StateRunning)
	return nil
}

// Close 只释放本地句柄，不发请求：worker 重启后还能 Acquire 回来。
func (s *deviceSandbox) Close() error { return nil }

// Kill 销毁 machine（不可恢复）。
func (s *deviceSandbox) Kill(ctx context.Context) error {
	return s.p.call(ctx, deviceTimeout, http.MethodDelete, machinePath(s.id), nil, nil)
}

// 让编译器提醒我们接口变更时同步实现。
var (
	_ Provider     = (*deviceProvider)(nil)
	_ Sandbox      = (*deviceSandbox)(nil)
	_ fmt.Stringer = (*deviceProvider)(nil)
)

// parseTemplate 把模板名翻成 runtime/rootfs。
//
// 为什么复用 Template 而不是新加字段：CreateRequest 已经有这个口子，上层（runner）
// 只需要透传一个字符串就能选档，不必让所有 provider 都长出一个 device 专用参数。
func parseTemplate(t string) (runtime, rootfs string) {
	t = strings.TrimSpace(t)
	if t == "" || t == "default" || t == "native" {
		return phone.RuntimeNative, ""
	}
	if rest, ok := strings.CutPrefix(t, "proot:"); ok {
		return phone.RuntimeProot, strings.TrimSpace(rest)
	}
	if strings.HasPrefix(t, "native:") {
		return phone.RuntimeNative, ""
	}
	return phone.RuntimeProot, t
}
