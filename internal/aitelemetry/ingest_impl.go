package aitelemetry

// 事件流折叠 + 网关上报折叠成 Span。
//
// 两条路径的可靠性要求不同：
//   - OnEvent 跑在 eventbus.Publish 的调用方 goroutine 里（见 hub.OnGlobal 的
//     注释：必须快、不许阻塞、不许 panic）。所以这里只做「查表 + 组一个结构体 +
//     Store.Record（非阻塞入队）」，任何解析失败都静默跳过——观测挂了不能把
//     事件流带下水。
//   - RecordLLM 跑在网关请求路径上，同样只写非阻塞队列。
//
// 内容安全是硬约束：payload 用只含白名单字段的结构体解析，rawInput / rawOutput /
// content 从类型层面就进不来；Attrs 再经过一层键白名单。这样即使以后有人往
// payload 里加字段，也不会顺着观测通道把用户内容落盘。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/WangYulong666/astra-agent/internal/obs"
	"github.com/WangYulong666/astra-agent/internal/store"
)

const (
	// pendingTTL 是「只有开始、没有结束」的条目存活上限。工具/审批/run 的
	// 结束事件如果因为进程重启、上游断流而永远不来，这些半截记录就是内存泄漏。
	defaultPendingTTL = time.Hour
	// sweepInterval 是清理频率。清理挂在事件入口上（懒清理），不起 goroutine：
	// Ingester 没有 Close 方法，起后台协程就没法停，反而制造泄漏。
	defaultSweepInterval = time.Minute
	// maxPending 是单类 pending 表的硬上限。正常并发远低于这个数；
	// 超过说明有大量 start 没等到 update，先清过期，仍超就丢最旧的。
	maxPending = 4096
	// maxAttrLen 是单个 Attrs 值的长度上限（如 toolCallId）。
	maxAttrLen = 64
	// maxLLMErrorMsg 是 Span.ErrorMsg 的字符上限（契约里写死 200）。
	maxLLMErrorMsg = 200
)

type ingester struct {
	st Store
	lg *log.Logger

	// now / ttl / sweepInterval 做成字段是为了测试能注入时钟，
	// 不必真的等一小时。
	now           func() time.Time
	ttl           time.Duration
	sweepInterval time.Duration
	lastSweep     time.Time

	mu        sync.Mutex
	tools     map[pendingKey]*toolPending
	approvals map[pendingKey]*approvalPending
	runs      map[string]time.Time // runID → 首次见到该 run 事件的时间

	// 归属解析：runID → RunMeta。事件回调是**同步**的（hub.Publish 直接调
	// OnEvent），里面绝不能查库，否则观测会把 runner 拖慢。所以未命中时
	// 把 span 丢进 attrCh 由后台协程补归属后再写。
	meta      MetaResolver
	attrCh    chan Span
	attrOnce  sync.Once
	metaMu    sync.RWMutex
	metaCache map[string]cachedMeta
}

type cachedMeta struct {
	m  RunMeta
	at time.Time
}

// pendingKey 是工具/审批的归属键。审批也按 (run, toolCallId) 索引：
// approval_result 里只带 toolCallId，没有独立 id。
type pendingKey struct {
	runID      string
	toolCallID string
}

type toolPending struct {
	start time.Time
	name  string // title / kind / "tool"，构造时就定好，结束时不再回查
	kind  string // start 里才有的分类，结束时只有 update 的 payload，必须留一份
}

type approvalPending struct {
	start time.Time
	name  string // 审批对象的标题；为空时用 toolCallId
	kind  string
}

// toolPayload 是 tool_call_start / tool_call_update 的白名单投影。
//
// **不要在这里加 rawInput / rawOutput / content**：这三个字段是用户内容，
// 设计约束第 1 条禁止它们进入 Span。用结构体（而不是 map）解析，是让
// 「漏删字段」变成编译期可见的问题。
type toolPayload struct {
	ToolCallID string `json:"toolCallId"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
}

type statePayload struct {
	Status     string `json:"status"`
	StopReason string `json:"stopReason"`
}

type approvalReqPayload struct {
	ToolCallID string `json:"toolCallId"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	Decision   string `json:"decision"`
	Pending    *bool  `json:"pending"`
}

type approvalResultPayload struct {
	ToolCallID string `json:"toolCallId"`
	Decision   string `json:"decision"`
	By         string `json:"by"`
}

func newIngesterImpl(st Store, meta MetaResolver, lg *log.Logger) Ingester {
	if lg == nil {
		lg = log.New(discardLogWriter{}, "", 0)
	}
	return &ingester{
		st:            st,
		lg:            lg,
		now:           time.Now,
		ttl:           defaultPendingTTL,
		sweepInterval: defaultSweepInterval,
		meta:          meta,
		metaCache:     map[string]cachedMeta{},
		attrCh:        make(chan Span, 1024),
		tools:         map[pendingKey]*toolPending{},
		approvals:     map[pendingKey]*approvalPending{},
		runs:          map[string]time.Time{},
	}
}

type discardLogWriter struct{}

func (discardLogWriter) Write(p []byte) (int, error) { return len(p), nil }

// ── OnEvent ──────────────────────────────────────────────────

func (g *ingester) OnEvent(ev store.Event) {
	if g == nil || g.st == nil || ev.RunID == "" {
		return
	}
	now := g.now()
	// 清理必须在锁外做判断、锁内做删除；这里先在最外层尽力清一次。
	g.maybeSweep(now)

	switch ev.Type {
	case store.EventToolStart:
		g.onToolStart(ev, now)
	case store.EventToolUpdate:
		g.onToolUpdate(ev, now)
	case store.EventState:
		g.onState(ev, now)
	case store.EventApprovalReq:
		g.onApprovalReq(ev, now)
	case store.EventApprovalResult:
		g.onApprovalResult(ev, now)
	}
}

func (g *ingester) onToolStart(ev store.Event, now time.Time) {
	var p toolPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		// 事件流不能因为观测解析失败而断：静默跳过。
		return
	}
	key, ok := keyOf(ev, p.ToolCallID)
	if !ok {
		return
	}
	// **不能用 p.Title**：ACP 的 title 对 shell agent 是命令行原文
	// （实测是 `echo hello-aiobs`），对 edit 是文件路径——那属于用户内容，
	// 与本包「永不记录内容」的契约冲突。用 kind（execute/edit/read…）
	// 做分组维度：粒度粗一点，但它是枚举值，不可能是用户数据。
	name := pickNonEmpty(p.Kind, "tool")

	g.mu.Lock()
	defer g.mu.Unlock()
	g.noteRunLocked(ev.RunID, now)
	g.evictToolIfFullLocked(now)
	g.tools[key] = &toolPending{start: ev.CreatedAt, name: name, kind: p.Kind}
}

func (g *ingester) onToolUpdate(ev store.Event, now time.Time) {
	var p toolPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return
	}
	status, reason, done := normalizeToolStatus(p.Status)
	if !done {
		return // in_progress / pending：还没有结束时间
	}
	key, ok := keyOf(ev, p.ToolCallID)
	if !ok {
		return
	}

	g.mu.Lock()
	start, found := now, false
	var name, kind string
	if tp := g.tools[key]; tp != nil {
		start, name, kind = tp.start, tp.name, tp.kind
		delete(g.tools, key)
		found = true
	}
	g.mu.Unlock()

	if !found {
		// 没有 start 就没有可信的起点（多半是控制面刚重启，start 在上一进程里）。
		// 宁可少一条 span，也不要造一条 0ms 的假数据把 P95 拉低。
		return
	}

	s := Span{
		ID:         mintSpanID(),
		TraceID:    ev.RunID,
		Kind:       KindTool,
		Name:       name,
		Start:      start,
		DurationMS: clampDuration(now.Sub(start)).Milliseconds(),
		Status:     status,
		Reason:     reason,
	}
	s.Attrs = toolAttrs(p, kind)
	g.record(s)
	obs.RecordToolDuration(name, status, clampDuration(now.Sub(start)))
}

func (g *ingester) onState(ev store.Event, now time.Time) {
	var p statePayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return
	}
	status := strings.TrimSpace(p.Status)
	if !store.IsTerminal(status) {
		// 过程态（running / waiting_approval）只用来记 run 起点，不落 span：
		// 一个 run 会有多条 run_state，全记下来等于把事件流抄了一遍。
		g.mu.Lock()
		g.noteRunLocked(ev.RunID, now)
		g.mu.Unlock()
		return
	}

	g.mu.Lock()
	start, ok := g.runs[ev.RunID]
	delete(g.runs, ev.RunID)
	g.mu.Unlock()
	if !ok {
		start = ev.CreatedAt
	}

	spanStatus, reason := normalizeRunStatus(status)
	s := Span{
		ID:         mintSpanID(),
		TraceID:    ev.RunID,
		Kind:       KindRun,
		Name:       status,
		Start:      start,
		DurationMS: clampDuration(now.Sub(start)).Milliseconds(),
		Status:     spanStatus,
		Reason:     reason,
	}
	g.record(s)
}

func (g *ingester) onApprovalReq(ev store.Event, now time.Time) {
	var p approvalReqPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return
	}
	// pending 缺省按挂起处理：decision=pending / allowed=false 的老形状也走这里。
	if p.Pending != nil && !*p.Pending {
		// 自动策略直接给出的结论（非交互模式）：没有等待过程，不记 span。
		// 它和「人工审批」不是一回事，混进来会让审批耗时统计失去意义。
		return
	}
	key, ok := keyOf(ev, p.ToolCallID)
	if !ok {
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	g.noteRunLocked(ev.RunID, now)
	g.evictApprovalIfFullLocked(now)
	g.approvals[key] = &approvalPending{
		start: ev.CreatedAt,
		name:  pickNonEmpty(p.Title, p.ToolCallID),
		kind:  p.Kind,
	}
}

func (g *ingester) onApprovalResult(ev store.Event, now time.Time) {
	var p approvalResultPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		return
	}
	key, ok := keyOf(ev, p.ToolCallID)
	if !ok {
		return
	}

	g.mu.Lock()
	start, found := now, false
	var title, kind string
	if ap := g.approvals[key]; ap != nil {
		start, title, kind = ap.start, ap.name, ap.kind
		delete(g.approvals, key)
		found = true
	}
	if found && title == "" {
		title = p.ToolCallID
	}
	g.mu.Unlock()

	if !found {
		// 没有 req 就没有等待起点。审批结果单独看没有耗时意义。
		return
	}

	decision := strings.TrimSpace(p.Decision)
	if decision == "" {
		decision = "unknown"
	}
	s := Span{
		ID:         mintSpanID(),
		TraceID:    ev.RunID,
		Kind:       KindApproval,
		Name:       decision,
		Start:      start,
		DurationMS: clampDuration(now.Sub(start)).Milliseconds(),
		Status:     StatusOK,
	}
	attrs := map[string]string{}
	putAttr(attrs, "decision", decision)
	putAttr(attrs, "toolCallId", p.ToolCallID)
	putAttr(attrs, "kind", kind)
	if p.By != "" {
		putAttr(attrs, "by", p.By)
	}
	if len(attrs) > 0 {
		s.Attrs = attrs
	}
	if decision == "deny" || decision == "timeout" {
		// 拒绝/超时不是「审批系统出错」，但看聚合的人关心比例，
		// 用 ok 会让「审批失败率」永远是 0。
		s.Status = StatusError
		s.Reason = ReasonUnknown
	}
	g.record(s)
}

// ── RecordLLM ────────────────────────────────────────────────

func (g *ingester) RecordLLM(c LLMCall) {
	if g == nil || g.st == nil {
		return
	}
	status, reason := llmOutcome(c)
	d := clampDuration(c.Duration)

	s := Span{
		ID:         mintSpanID(),
		TraceID:    pickNonEmpty(c.TraceID, c.Session),
		Kind:       KindLLM,
		Name:       c.Model,
		Start:      c.Start,
		DurationMS: d.Milliseconds(),
		Status:     status,
		Reason:     reason,
		Tenant:     c.Tenant,
		User:       c.User,
		Session:    c.Session,
		Provider:   c.Provider,
		Model:      c.Model,
		InTokens:   c.InTokens,
		OutTokens:  c.OutTokens,
		CostMicro:  c.CostMicro,
	}
	// TTFT 为 0 表示「非流式或没测到」，契约要求不写（omitempty 也依赖零值）。
	if c.TTFT > 0 {
		s.TTFTMS = c.TTFT.Milliseconds()
		if s.TTFTMS == 0 {
			s.TTFTMS = 1 // 亚毫秒的首 token 也保留「有过」这个事实
		}
	}
	if c.Err != nil {
		s.ErrorMsg = clipRunes(c.Err.Error(), maxLLMErrorMsg)
	}
	g.record(s)

	obs.RecordLLMLatency(c.Model, d, c.TTFT)
	if reason != "" {
		obs.RecordLLMError(reason)
	}
}

// llmOutcome 把「上游状态码 + error」归一化成 (status, reason)。
//
// 优先级：本地取消/超时优先于状态码——客户端断开时上游往往回一个无意义的 4xx/5xx，
// 那不是上游的错，记成 upstream 会把「用户按了停止」变成「模型服务故障」。
func llmOutcome(c LLMCall) (status, reason string) {
	switch {
	case errors.Is(c.Err, context.Canceled):
		return StatusCancelled, ReasonCancelled
	case errors.Is(c.Err, context.DeadlineExceeded):
		return StatusError, ReasonTimeout
	}
	if c.StatusCode > 0 && c.StatusCode < 400 && c.Err == nil {
		return StatusOK, ""
	}
	if c.StatusCode == 0 && c.Err == nil {
		return StatusOK, ""
	}
	return StatusError, reasonForStatus(c.StatusCode)
}

// reasonForStatus 是错误归一化映射表。
//
// 固定枚举的意义：按原因聚合画错误分布，而不是把上游原话堆成几百个 key。
func reasonForStatus(code int) string {
	switch {
	case code == 429:
		return ReasonRateLimit
	case code == 401, code == 403:
		return ReasonAuth
	case code == 400, code == 422:
		return ReasonBadRequest
	case code == 408:
		return ReasonTimeout
	case code >= 500 && code <= 599:
		return ReasonUpstream
	default:
		return ReasonUnknown
	}
}

// ── 清理 ─────────────────────────────────────────────────────

// maybeSweep 每 sweepInterval 清一次过期条目。
//
// 懒清理的代价是「最后一条事件之后残留的条目要等下一次事件才清」；可以接受：
// 那些条目本身已经不会再产生 span 了，留着的只是几十字节。
func (g *ingester) maybeSweep(now time.Time) {
	g.mu.Lock()
	if !g.lastSweep.IsZero() && now.Sub(g.lastSweep) < g.sweepInterval {
		g.mu.Unlock()
		return
	}
	g.lastSweep = now
	g.mu.Unlock()
	g.sweep(now)
}

func (g *ingester) sweep(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	expired := 0
	for k, tp := range g.tools {
		if now.Sub(tp.start) >= g.ttl {
			delete(g.tools, k)
			expired++
		}
	}
	for k, ap := range g.approvals {
		if now.Sub(ap.start) >= g.ttl {
			delete(g.approvals, k)
			expired++
		}
	}
	for id, start := range g.runs {
		if now.Sub(start) >= g.ttl {
			delete(g.runs, id)
			expired++
		}
	}
	if expired > 0 && g.lg != nil {
		g.lg.Printf("aitelemetry: 清理 %d 条超时未结束的 pending 记录（TTL %s）", expired, g.ttl)
	}
}

// evictToolIfFullLocked 是 TTL 之外的第二道闸：同一秒涌入上千个 start 时，
// TTL 一条都清不掉，表会一直涨。超过上限只丢最旧的一条：批量丢会突然出现
// 大量「只有 update 没有 span」，反而是静默数据缺口。
func (g *ingester) evictToolIfFullLocked(now time.Time) {
	if len(g.tools) < maxPending {
		return
	}
	var oldestKey pendingKey
	var oldest time.Time
	first := true
	for k, v := range g.tools {
		if first || v.start.Before(oldest) {
			oldestKey, oldest, first = k, v.start, false
		}
	}
	delete(g.tools, oldestKey)
	if g.lg != nil {
		g.lg.Printf("aitelemetry: 工具 pending 表已满（%d），丢弃最旧的一条 %s/%s（%s 前）",
			maxPending, oldestKey.runID, oldestKey.toolCallID, now.Sub(oldest).Truncate(time.Second))
	}
}

func (g *ingester) evictApprovalIfFullLocked(now time.Time) {
	if len(g.approvals) < maxPending {
		return
	}
	var oldestKey pendingKey
	var oldest time.Time
	first := true
	for k, v := range g.approvals {
		if first || v.start.Before(oldest) {
			oldestKey, oldest, first = k, v.start, false
		}
	}
	delete(g.approvals, oldestKey)
	if g.lg != nil {
		g.lg.Printf("aitelemetry: 审批 pending 表已满（%d），丢弃最旧的一条 %s/%s（%s 前）",
			maxPending, oldestKey.runID, oldestKey.toolCallID, now.Sub(oldest).Truncate(time.Second))
	}
}

// noteRunLocked 记 run 起点。只记第一次：后面的事件都在 run 中间。
func (g *ingester) noteRunLocked(runID string, now time.Time) {
	if _, ok := g.runs[runID]; !ok {
		g.runs[runID] = now
	}
}

// ── 小工具 ───────────────────────────────────────────────────

func (g *ingester) record(s Span) {
	if g == nil || g.st == nil {
		return
	}
	// 统一 UTC：事件流里的时间带本地时区（+08:00），而 LLM 路径给的是 UTC。
	// 混着存会让前端同一屏出现 04:10Z 与 12:10+08:00 两个"不同"的时间点。
	if !s.Start.IsZero() {
		s.Start = s.Start.UTC()
	}
	// 已带租户（LLM 路径）或无从解析 → 直接写。
	if s.Tenant != "" || s.TraceID == "" || g.meta == nil {
		g.st.Record(s)
		return
	}
	if m, ok := g.cachedMeta(s.TraceID); ok {
		applyMeta(&s, m)
		g.st.Record(s)
		return
	}
	// 未命中：交给后台补归属。队列满就裸记——宁缺归属，也不丢数据、不阻塞。
	g.startAttrWorker()
	select {
	case g.attrCh <- s:
	default:
		g.st.Record(s)
	}
}

func applyMeta(s *Span, m RunMeta) {
	if m.Tenant != "" {
		s.Tenant = m.Tenant
	}
	if m.User != "" {
		s.User = m.User
	}
	if m.Session != "" {
		s.Session = m.Session
	}
}

func (g *ingester) cachedMeta(runID string) (RunMeta, bool) {
	g.metaMu.RLock()
	defer g.metaMu.RUnlock()
	c, ok := g.metaCache[runID]
	if !ok || time.Since(c.at) > 10*time.Minute {
		return RunMeta{}, false
	}
	return c.m, true
}

func (g *ingester) putMeta(runID string, m RunMeta) {
	g.metaMu.Lock()
	defer g.metaMu.Unlock()
	// 硬上限，防长期运行的进程把缓存撑大；超了直接清空（很便宜）。
	if len(g.metaCache) > 5000 {
		g.metaCache = map[string]cachedMeta{}
	}
	g.metaCache[runID] = cachedMeta{m: m, at: time.Now()}
}

func (g *ingester) startAttrWorker() {
	g.attrOnce.Do(func() {
		go func() {
			for s := range g.attrCh {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				m, err := g.meta.ResolveRun(ctx, s.TraceID)
				cancel()
				if err != nil && g.lg != nil {
					g.lg.Printf("aiobs: 解析 run 归属失败 run=%s: %v", s.TraceID, err)
				}
				g.putMeta(s.TraceID, m)
				applyMeta(&s, m)
				g.st.Record(s)
			}
		}()
	})
}

func keyOf(ev store.Event, toolCallID string) (pendingKey, bool) {
	id := strings.TrimSpace(toolCallID)
	if ev.RunID == "" || id == "" {
		return pendingKey{}, false
	}
	return pendingKey{runID: ev.RunID, toolCallID: id}, true
}

func normalizeToolStatus(s string) (status, reason string, done bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "completed", "complete", "success", "done":
		return StatusOK, "", true
	case "failed", "failure", "error":
		// 工具失败没有更细的协议信息分级（退出码在 Attrs 里），
		// 统一 unknown：不要编一个原因去污染按原因聚合的图。
		return StatusError, ReasonUnknown, true
	case "cancelled", "canceled":
		return StatusCancelled, ReasonCancelled, true
	}
	return "", "", false
}

func normalizeRunStatus(status string) (spanStatus, reason string) {
	switch status {
	case store.RunCompleted:
		return StatusOK, ""
	case store.RunCancelled:
		return StatusCancelled, ReasonCancelled
	case store.RunFailed:
		return StatusError, ReasonUnknown
	}
	return StatusError, ReasonUnknown
}

// toolAttrs 是工具 span 的 Attrs 白名单投影。
// kind 从 start 里带过来：update 的 payload 里通常没有它。
func toolAttrs(p toolPayload, startKind string) map[string]string {
	attrs := map[string]string{}
	putAttr(attrs, "toolCallId", p.ToolCallID)
	putAttr(attrs, "status", p.Status)
	putAttr(attrs, "kind", pickNonEmpty(p.Kind, startKind))
	if len(attrs) == 0 {
		return nil
	}
	return attrs
}

// allowedAttrKeys 是 Attrs 的唯一白名单。
//
// 加键之前先问一句：这个值会不会随用户输入变化？会 → 不许加。
var allowedAttrKeys = map[string]bool{
	"toolCallId": true,
	"status":     true,
	"kind":       true,
	"decision":   true,
	"by":         true,
	"exitCode":   true,
}

func putAttr(m map[string]string, k, v string) {
	if !allowedAttrKeys[k] {
		return
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	m[k] = clipRunes(v, maxAttrLen)
}

// truncate 按**字符**截断（不是字节）：中文错误信息按字节截会把最后一个字切坏。
func clipRunes(s string, n int) string {
	s = strings.TrimSpace(s)
	if n <= 0 || s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func clampDuration(d time.Duration) time.Duration {
	if d < 0 {
		return 0
	}
	return d
}

func pickNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

var spanSeq atomic.Uint64

// mintSpanID 生成一个短 ID。用随机数而不是自增：多副本/多进程下自增会撞，
// 而 ID 是查询结果里唯一的稳定标识。
func mintSpanID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "sp_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("sp_%d_%d", time.Now().UnixNano(), spanSeq.Add(1))
}

// storeResolver 用控制面的 store 反查 run → session → 租户/用户。
// 两个 Get 都是按 id 直查（不带租户参数），所以这里能拿到归属。
type storeResolver struct{ st store.Store }

// NewStoreResolver 给 app 用：把 Store 适配成 MetaResolver。
func NewStoreResolver(st store.Store) MetaResolver { return storeResolver{st: st} }

func (r storeResolver) ResolveRun(ctx context.Context, runID string) (RunMeta, error) {
	if r.st == nil || runID == "" {
		return RunMeta{}, nil
	}
	run, err := r.st.GetRun(ctx, runID)
	if err != nil {
		return RunMeta{}, err
	}
	meta := RunMeta{Session: run.SessionID}
	if run.SessionID == "" {
		return meta, nil
	}
	sess, err := r.st.GetSession(ctx, run.SessionID)
	if err != nil {
		return meta, err
	}
	meta.Tenant = sess.TenantID
	meta.User = sess.UserID
	return meta, nil
}
