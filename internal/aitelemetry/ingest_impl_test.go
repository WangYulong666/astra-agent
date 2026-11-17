package aitelemetry

// 事件折叠的单元测试。用内存 store 记录 Span，时钟注入避免真的等一小时。
//
// 重点覆盖三件「错了不会报错、只会让看板慢慢失真」的事：
//   - 只有 start 没有 update 的半截记录会不会泄漏；
//   - 错误原因归一化是否稳定（这是按原因聚合的前提）；
//   - Attrs 里绝对不能出现用户内容。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WangYulong666/astra-agent/internal/store"
)

// memStore 只实现 Record，其余方法不会被 ingester 调用；
// 真被调用了就 nil panic——那本身就是有效的断言（说明 ingester 越界）。
type memStore struct {
	mu    sync.Mutex
	spans []Span
}

func (m *memStore) Record(s Span) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.spans = append(m.spans, s)
}

func (m *memStore) snapshot() []Span {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Span, len(m.spans))
	copy(out, m.spans)
	return out
}

func (m *memStore) Recent(int) []Span               { return nil }
func (m *memStore) Query(Filter) ([]Span, error)    { return nil, nil }
func (m *memStore) Summary(Filter) (Summary, error) { return Summary{}, nil }
func (m *memStore) Stats() Stats                    { return Stats{} }
func (m *memStore) Close() error                    { return nil }

func (m *memStore) all() []Span {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Span, len(m.spans))
	copy(out, m.spans)
	return out
}

func (m *memStore) last(t *testing.T) Span {
	t.Helper()
	all := m.all()
	if len(all) == 0 {
		t.Fatal("没有落任何 span")
	}
	return all[len(all)-1]
}

// testIngester 返回可注入时钟的 ingester。
func testIngester(t *testing.T) (*ingester, *memStore, *time.Time) {
	t.Helper()
	st := &memStore{}
	g := newIngesterImpl(st, nil, nil).(*ingester)
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	g.now = func() time.Time { return now }
	return g, st, &now
}

func ev(runID, typ string, at time.Time, payload any) store.Event {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return store.Event{RunID: runID, Type: typ, Payload: raw, CreatedAt: at}
}

func TestToolStartThenUpdate(t *testing.T) {
	g, st, now := testIngester(t)
	start := *now
	g.OnEvent(ev("r1", store.EventToolStart, start, map[string]any{
		"toolCallId": "tc1", "title": "读取文件", "kind": "read", "status": "in_progress",
		"rawInput":  `{"path":"/etc/passwd"}`,
		"rawOutput": "root:x:0:0",
		"content":   "SECRET-CONTENT",
	}))
	if len(st.all()) != 0 {
		t.Fatalf("start 不应立即落 span，实际 %d 条", len(st.all()))
	}

	*now = start.Add(1500 * time.Millisecond)
	g.OnEvent(ev("r1", store.EventToolUpdate, *now, map[string]any{
		"toolCallId": "tc1", "status": "completed",
		"rawOutput": "root:x:0:0", "content": "SECRET-CONTENT",
	}))

	s := st.last(t)
	if s.Kind != KindTool {
		t.Fatalf("Kind 应为 tool，实际 %q", s.Kind)
	}
	// 名字取 kind（枚举），**不取 title**：title 对 shell agent 是命令行原文、
	// 对 edit 是路径，属于用户内容，不能进观测数据。
	if s.Name != "read" {
		t.Fatalf("Name 应取 kind(read)，实际 %q", s.Name)
	}
	if strings.Contains(s.Name, "读取文件") {
		t.Fatal("Name 里出现了 title，会泄露用户内容")
	}
	if s.DurationMS != 1500 {
		t.Fatalf("Duration 应为 1500ms，实际 %d", s.DurationMS)
	}
	if s.Status != StatusOK || s.Reason != "" {
		t.Fatalf("completed 应为 ok 且无 reason，实际 %q/%q", s.Status, s.Reason)
	}
	if s.TraceID != "r1" {
		t.Fatalf("TraceID 应为 runID，实际 %q", s.TraceID)
	}

	// 白名单：不能出现用户内容字段，也不能出现它们的值。
	for k, v := range s.Attrs {
		switch k {
		case "toolCallId", "status", "kind", "decision", "by", "exitCode", "stopReason":
		default:
			t.Fatalf("Attrs 出现非白名单键 %q", k)
		}
		if strings.Contains(v, "passwd") || strings.Contains(v, "SECRET") || strings.Contains(v, "root:x") {
			t.Fatalf("Attrs[%s] 泄漏了内容：%q", k, v)
		}
	}
	if s.Attrs["toolCallId"] != "tc1" || s.Attrs["kind"] != "read" {
		t.Fatalf("Attrs 丢了白名单字段：%+v", s.Attrs)
	}

	// 结束后必须从 pending 表删除，否则下一次同名 toolCall 会拿到旧起点。
	g.mu.Lock()
	n := len(g.tools)
	g.mu.Unlock()
	if n != 0 {
		t.Fatalf("结束后 pending 表应为空，实际 %d 条", n)
	}
}

func TestToolNameFallback(t *testing.T) {
	g, st, now := testIngester(t)
	at := *now

	g.OnEvent(ev("r1", store.EventToolStart, at, map[string]any{"toolCallId": "a", "kind": "execute"}))
	g.OnEvent(ev("r1", store.EventToolUpdate, at, map[string]any{"toolCallId": "a", "status": "completed"}))
	if got := st.last(t).Name; got != "execute" {
		t.Fatalf("无 title 时应取 kind，实际 %q", got)
	}

	g.OnEvent(ev("r2", store.EventToolStart, at, map[string]any{"toolCallId": "b"}))
	g.OnEvent(ev("r2", store.EventToolUpdate, at, map[string]any{"toolCallId": "b", "status": "completed"}))
	if got := st.last(t).Name; got != "tool" {
		t.Fatalf("title/kind 都没有时应兜底 tool，实际 %q", got)
	}
}

func TestToolFailedAndCancelled(t *testing.T) {
	g, st, now := testIngester(t)
	at := *now

	g.OnEvent(ev("r1", store.EventToolStart, at, map[string]any{"toolCallId": "a", "title": "bash"}))
	*now = at.Add(time.Second)
	g.OnEvent(ev("r1", store.EventToolUpdate, *now, map[string]any{"toolCallId": "a", "status": "failed"}))
	s := st.last(t)
	if s.Status != StatusError || s.Reason != ReasonUnknown {
		t.Fatalf("failed 应为 error/unknown，实际 %q/%q", s.Status, s.Reason)
	}

	g.OnEvent(ev("r1", store.EventToolStart, *now, map[string]any{"toolCallId": "b", "title": "bash"}))
	*now = now.Add(time.Second)
	g.OnEvent(ev("r1", store.EventToolUpdate, *now, map[string]any{"toolCallId": "b", "status": "cancelled"}))
	s = st.last(t)
	if s.Status != StatusCancelled || s.Reason != ReasonCancelled {
		t.Fatalf("cancelled 应为 cancelled/cancelled，实际 %q/%q", s.Status, s.Reason)
	}
}

func TestToolUpdateWithoutStartIsDropped(t *testing.T) {
	g, st, now := testIngester(t)
	g.OnEvent(ev("r1", store.EventToolUpdate, *now, map[string]any{"toolCallId": "ghost", "status": "completed"}))
	if n := len(st.all()); n != 0 {
		t.Fatalf("没有 start 不应落 span（无起点），实际 %d 条", n)
	}
}

func TestPendingToolExpiresAfterTTL(t *testing.T) {
	g, st, now := testIngester(t)
	at := *now
	g.OnEvent(ev("r1", store.EventToolStart, at, map[string]any{"toolCallId": "stuck", "title": "bash"}))

	// 未到 TTL：不能被清掉。
	*now = at.Add(59 * time.Minute)
	g.OnEvent(ev("r1", store.EventAgentLog, *now, map[string]any{"kind": "plan"}))
	g.mu.Lock()
	n := len(g.tools)
	g.mu.Unlock()
	if n != 1 {
		t.Fatalf("59 分钟时不应清理，实际 %d 条", n)
	}

	// 过 TTL：下一次事件触发懒清理。
	*now = at.Add(61 * time.Minute)
	g.OnEvent(ev("r1", store.EventAgentLog, *now, map[string]any{"kind": "plan"}))
	g.mu.Lock()
	n = len(g.tools)
	g.mu.Unlock()
	if n != 0 {
		t.Fatalf("超过 TTL 应被清理，实际 %d 条", n)
	}
	if len(st.all()) != 0 {
		t.Fatalf("过期条目不应补一条 span，实际 %d 条", len(st.all()))
	}
}

func TestRunTerminalSpan(t *testing.T) {
	g, st, now := testIngester(t)
	at := *now
	g.OnEvent(ev("r1", store.EventState, at, map[string]any{"status": store.RunRunning}))
	*now = at.Add(30 * time.Second)
	g.OnEvent(ev("r1", store.EventState, *now, map[string]any{"status": store.RunCompleted, "stopReason": "end_turn"}))

	s := st.last(t)
	if s.Kind != KindRun || s.Name != store.RunCompleted {
		t.Fatalf("run span 不对：%+v", s)
	}
	if s.Status != StatusOK {
		t.Fatalf("completed 的 span status 应为 ok，实际 %q", s.Status)
	}
	if s.DurationMS != 30000 {
		t.Fatalf("run 耗时应为 30000ms，实际 %d", s.DurationMS)
	}

	// 非终态不落 span。
	before := len(st.all())
	g.OnEvent(ev("r2", store.EventState, *now, map[string]any{"status": store.RunWaitingApproval}))
	if got := len(st.all()); got != before {
		t.Fatalf("非终态不应落 span，新增 %d 条", got-before)
	}
}

func TestRunFailedAndCancelledStatus(t *testing.T) {
	g, st, now := testIngester(t)
	at := *now

	g.OnEvent(ev("r1", store.EventState, at, map[string]any{"status": store.RunFailed}))
	if s := st.last(t); s.Status != StatusError || s.Reason != ReasonUnknown {
		t.Fatalf("failed → error/unknown，实际 %q/%q", s.Status, s.Reason)
	}
	g.OnEvent(ev("r2", store.EventState, at, map[string]any{"status": store.RunCancelled}))
	if s := st.last(t); s.Status != StatusCancelled || s.Reason != ReasonCancelled {
		t.Fatalf("cancelled → cancelled/cancelled，实际 %q/%q", s.Status, s.Reason)
	}
}

func TestApprovalRoundTrip(t *testing.T) {
	g, st, now := testIngester(t)
	at := *now
	g.OnEvent(ev("r1", store.EventApprovalReq, at, map[string]any{
		"toolCallId": "tc9", "title": "删除文件", "kind": "delete", "decision": "pending", "pending": true,
	}))
	if len(st.all()) != 0 {
		t.Fatal("pending 审批不应立即落 span")
	}
	*now = at.Add(2 * time.Second)
	g.OnEvent(ev("r1", store.EventApprovalResult, *now, map[string]any{
		"toolCallId": "tc9", "decision": "allow", "by": "user",
	}))

	s := st.last(t)
	if s.Kind != KindApproval || s.Name != "allow" {
		t.Fatalf("审批 span 不对：%+v", s)
	}
	if s.DurationMS != 2000 {
		t.Fatalf("审批耗时应为 2000ms，实际 %d", s.DurationMS)
	}
	if s.Status != StatusOK {
		t.Fatalf("allow 应为 ok，实际 %q", s.Status)
	}
	if s.Attrs["decision"] != "allow" || s.Attrs["toolCallId"] != "tc9" {
		t.Fatalf("审批 Attrs 不对：%+v", s.Attrs)
	}
}

func TestApprovalDeniedIsError(t *testing.T) {
	g, st, now := testIngester(t)
	at := *now
	g.OnEvent(ev("r1", store.EventApprovalReq, at, map[string]any{"toolCallId": "tc1", "title": "x"}))
	g.OnEvent(ev("r1", store.EventApprovalResult, at, map[string]any{"toolCallId": "tc1", "decision": "deny"}))
	s := st.last(t)
	if s.Status != StatusError || s.Reason != ReasonUnknown {
		t.Fatalf("deny 应为 error/unknown，实际 %q/%q", s.Status, s.Reason)
	}
}

func TestApprovalNonPendingReqIgnored(t *testing.T) {
	g, st, now := testIngester(t)
	// 自动策略（非交互模式）发的是 pending=false，没有等待过程。
	g.OnEvent(ev("r1", store.EventApprovalReq, *now, map[string]any{
		"toolCallId": "tc1", "decision": "allow", "pending": false,
	}))
	if n := len(st.all()); n != 0 {
		t.Fatalf("非挂起的审批不应起 span，实际 %d 条", n)
	}
}

func TestRecordLLMReasonMapping(t *testing.T) {
	cases := []struct {
		name       string
		call       LLMCall
		wantStatus string
		wantReason string
	}{
		{"ok", LLMCall{StatusCode: 200, InTokens: 10, OutTokens: 5}, StatusOK, ""},
		{"rate_limit", LLMCall{StatusCode: 429, Err: errors.New("too many")}, StatusError, ReasonRateLimit},
		{"auth_401", LLMCall{StatusCode: 401, Err: errors.New("bad key")}, StatusError, ReasonAuth},
		{"auth_403", LLMCall{StatusCode: 403, Err: errors.New("forbidden")}, StatusError, ReasonAuth},
		{"bad_request", LLMCall{StatusCode: 400, Err: errors.New("bad")}, StatusError, ReasonBadRequest},
		{"bad_request_422", LLMCall{StatusCode: 422, Err: errors.New("bad")}, StatusError, ReasonBadRequest},
		{"upstream_500", LLMCall{StatusCode: 500, Err: errors.New("boom")}, StatusError, ReasonUpstream},
		{"upstream_503", LLMCall{StatusCode: 503, Err: errors.New("boom")}, StatusError, ReasonUpstream},
		{"timeout", LLMCall{Err: context.DeadlineExceeded}, StatusError, ReasonTimeout},
		{"cancel", LLMCall{Err: context.Canceled}, StatusCancelled, ReasonCancelled},
		{"transport", LLMCall{Err: errors.New("connection reset")}, StatusError, ReasonUnknown},
		{"weird_code", LLMCall{StatusCode: 404, Err: errors.New("nope")}, StatusError, ReasonUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// reason 是枚举值：任何输入都必须落在白名单里。
			g, st, now := testIngester(t)
			tc.call.Start = *now
			tc.call.Duration = 1200 * time.Millisecond
			tc.call.Model = "deepseek-chat"
			g.RecordLLM(tc.call)

			s := st.last(t)
			if s.Kind != KindLLM {
				t.Fatalf("Kind 应为 llm，实际 %q", s.Kind)
			}
			if s.Status != tc.wantStatus || s.Reason != tc.wantReason {
				t.Fatalf("status/reason 应为 %q/%q，实际 %q/%q",
					tc.wantStatus, tc.wantReason, s.Status, s.Reason)
			}
			if s.DurationMS != 1200 {
				t.Fatalf("Duration 应为 1200ms，实际 %d", s.DurationMS)
			}
			if s.TTFTMS != 0 {
				t.Fatalf("TTFT 为 0 时不应写，实际 %d", s.TTFTMS)
			}
		})
	}
}

func TestRecordLLMErrorMsgTruncated(t *testing.T) {
	g, st, now := testIngester(t)
	long := strings.Repeat("错", 500)
	g.RecordLLM(LLMCall{
		Start: *now, Model: "m", StatusCode: 500,
		Err: errors.New(long),
	})
	s := st.last(t)
	runes := []rune(s.ErrorMsg)
	if len(runes) != maxLLMErrorMsg+1 { // 200 个字符 + 省略号
		t.Fatalf("ErrorMsg 应截断到 %d 字符（含省略号），实际 %d", maxLLMErrorMsg+1, len(runes))
	}
	if !strings.HasSuffix(s.ErrorMsg, "…") {
		t.Fatalf("截断后应有省略号：%q", s.ErrorMsg)
	}
}

func TestRecordLLMTTFTAndTraceFallback(t *testing.T) {
	g, st, now := testIngester(t)
	g.RecordLLM(LLMCall{
		Session:  "sess-1",
		Model:    "deepseek-chat",
		Start:    *now,
		Duration: 3 * time.Second,
		TTFT:     250 * time.Millisecond,
	})

	s := st.last(t)
	if s.TTFTMS != 250 {
		t.Fatalf("TTFT 应为 250ms，实际 %d", s.TTFTMS)
	}
	if s.TraceID != "sess-1" {
		t.Fatalf("没有 run id 时 TraceID 应回落到 session，实际 %q", s.TraceID)
	}
}

func TestNilStoreDoesNotPanic(t *testing.T) {
	g := NewIngester(nil, nil, nil)
	g.OnEvent(ev("r1", store.EventToolStart, time.Now(), map[string]any{"toolCallId": "a", "title": "bash"}))
	g.OnEvent(ev("r1", store.EventState, time.Now(), map[string]any{"status": store.RunCompleted}))
	g.RecordLLM(LLMCall{Model: "m", Err: errors.New("boom")})

	// 直接构造的 nil 实现也不能崩（装配期可能还没接上 store）。
	var nilIng *ingester
	nilIng.OnEvent(store.Event{})
	nilIng.RecordLLM(LLMCall{})
}

func TestBadPayloadIsSkippedSilently(t *testing.T) {
	g, st, _ := testIngester(t)
	bad := store.Event{RunID: "r1", Type: store.EventToolStart, Payload: json.RawMessage(`{not json`), CreatedAt: time.Now()}
	g.OnEvent(bad) // 不 panic、不落 span
	if n := len(st.all()); n != 0 {
		t.Fatalf("坏 payload 不应落 span，实际 %d", n)
	}
}

// ── 归属补全（回归：事件里没有租户，必须后台查回来）─────────────

type fakeResolver struct {
	calls atomic.Int64
	block chan struct{} // 非 nil 时，Resolver 卡在这里（模拟慢查询）
	meta  RunMeta
}

func (f *fakeResolver) ResolveRun(_ context.Context, _ string) (RunMeta, error) {
	f.calls.Add(1)
	if f.block != nil {
		<-f.block
	}
	return f.meta, nil
}

// 事件流本身不带租户；span 必须先补上租户再落库，否则按租户过滤的
// 查询里根本看不到它（本仓实测踩过：落了盘但概览 0 条）。
func TestIngestAttributesTenantAsync(t *testing.T) {
	st := &memStore{}
	res := &fakeResolver{meta: RunMeta{Tenant: "t1", User: "u1", Session: "s1"}}
	g := newIngesterImpl(st, res, nil)

	now := time.Now()
	g.OnEvent(startEvent("run-1", "tc-1", now))
	g.OnEvent(updateEvent("run-1", "tc-1", now.Add(50*time.Millisecond), "completed"))

	// 归属是异步补的：轮询等到落库为止（上限 2s，正常 <10ms）。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if spans := st.snapshot(); len(spans) > 0 {
			sp := spans[0]
			if sp.Tenant != "t1" || sp.User != "u1" || sp.Session != "s1" {
				t.Fatalf("归属没补上: %+v", sp)
			}
			if res.calls.Load() != 1 {
				t.Fatalf("同一 run 应只解析一次（缓存），实际 %d 次", res.calls.Load())
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("2s 内没有落库的 span")
}

// 解析器卡住时，事件路径不能被拖住（hub.OnGlobal 是同步调用）。
func TestIngestResolveDoesNotBlockEvents(t *testing.T) {
	st := &memStore{}
	block := make(chan struct{})
	res := &fakeResolver{block: block, meta: RunMeta{Tenant: "t1"}}
	g := newIngesterImpl(st, res, nil)

	now := time.Now()
	g.OnEvent(startEvent("run-2", "tc-2", now))

	done := make(chan struct{})
	go func() {
		g.OnEvent(updateEvent("run-2", "tc-2", now.Add(10*time.Millisecond), "completed"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("解析器阻塞时 OnEvent 被拖住了：事件路径上不能查库")
	}
	close(block)
}

func startEvent(runID, toolCallID string, at time.Time) store.Event {
	p, _ := json.Marshal(map[string]any{
		"toolCallId": toolCallID, "title": "bash", "kind": "execute", "status": "in_progress",
	})
	return store.Event{RunID: runID, Type: store.EventToolStart, Payload: p, CreatedAt: at}
}

func updateEvent(runID, toolCallID string, at time.Time, status string) store.Event {
	p, _ := json.Marshal(map[string]any{"toolCallId": toolCallID, "status": status})
	return store.Event{RunID: runID, Type: store.EventToolUpdate, Payload: p, CreatedAt: at}
}
