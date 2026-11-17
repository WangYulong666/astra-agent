package llm

// 网关观测钩子的测试。
//
// 只测两件事：首 token 只报一次（多 block 流式），以及 Done 拿到的用量/状态码
// 与真实转发一致。协议行为本身由 proxy_test.go 覆盖，这里不动它。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type recObserver struct {
	mu        sync.Mutex
	firstN    int
	doneN     int
	model     string
	in, out   int64
	status    int
	err       error
	doneModel []string
}

func (o *recObserver) FirstToken() {
	o.mu.Lock()
	o.firstN++
	o.mu.Unlock()
}

func (o *recObserver) Done(model string, in, out int64, statusCode int, err error) {
	o.mu.Lock()
	o.doneN++
	o.doneModel = append(o.doneModel, model)
	o.model, o.in, o.out, o.status, o.err = model, in, out, statusCode, err
	o.mu.Unlock()
}

func newTestGateway(t *testing.T, upstream http.HandlerFunc) *Gateway {
	t.Helper()
	p, _ := newTestProxy(t, upstream)
	return &Gateway{Proxy: p, Pricing: NewPricing(nil)}
}

func TestObserverFirstTokenOnceOnStream(t *testing.T) {
	var g *Gateway
	upstream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		frames := []string{
			// 首帧只有 role、content 为 null：不能算首 token。
			`data: {"choices":[{"delta":{"role":"assistant","content":null}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"content":"你"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"content":"好"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{"content":"呀"}}]}` + "\n\n",
			`data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}` + "\n\n",
			"data: [DONE]\n\n",
		}
		for _, f := range frames {
			_, _ = fmt.Fprint(w, f)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}
	}
	g = newTestGateway(t, upstream)

	obs := &recObserver{}
	req := httptest.NewRequest(http.MethodPost, "/v1/llm/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	if err := g.ServeObserved(context.Background(), rec, req, Meta{SessionID: "s1"}, nil, obs); err != nil {
		t.Fatalf("ServeObserved: %v", err)
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("客户端状态码应为 200，实际 %d", rec.Code)
	}
	// 逐字输出不能被观察层吃掉。
	if !strings.Contains(rec.Body.String(), "你") || !strings.Contains(rec.Body.String(), "呀") {
		t.Fatalf("响应体丢了内容：%s", rec.Body.String())
	}

	obs.mu.Lock()
	defer obs.mu.Unlock()
	if obs.firstN != 1 {
		t.Fatalf("FirstToken 应只调一次，实际 %d 次（3 个 content block）", obs.firstN)
	}
	if obs.doneN != 1 {
		t.Fatalf("Done 应只调一次，实际 %d 次", obs.doneN)
	}
	if obs.model != "deepseek-chat" || obs.in != 10 || obs.out != 3 {
		t.Fatalf("Done 用量不对：model=%q in=%d out=%d", obs.model, obs.in, obs.out)
	}
	if obs.status != http.StatusOK || obs.err != nil {
		t.Fatalf("Done 状态不对：status=%d err=%v", obs.status, obs.err)
	}
}

func TestObserverNoFirstTokenOnNonStream(t *testing.T) {
	upstream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"model":"deepseek-chat","choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`)
	}
	g := newTestGateway(t, upstream)

	obs := &recObserver{}
	req := httptest.NewRequest(http.MethodPost, "/v1/llm/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	if err := g.ServeObserved(context.Background(), rec, req, Meta{}, nil, obs); err != nil {
		t.Fatalf("ServeObserved: %v", err)
	}

	if obs.firstN != 0 {
		t.Fatalf("非流式不应报首 token，实际 %d 次", obs.firstN)
	}
	if obs.doneN != 1 || obs.in != 7 || obs.out != 2 {
		t.Fatalf("Done 用量不对：n=%d in=%d out=%d", obs.doneN, obs.in, obs.out)
	}
}

func TestObserverReportsUpstreamStatus(t *testing.T) {
	upstream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error":"rate limited"}`)
	}
	g := newTestGateway(t, upstream)

	obs := &recObserver{}
	req := httptest.NewRequest(http.MethodPost, "/v1/llm/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`))
	rec := httptest.NewRecorder()
	_ = g.ServeObserved(context.Background(), rec, req, Meta{}, nil, obs)

	obs.mu.Lock()
	defer obs.mu.Unlock()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("状态码应原样透传 429，实际 %d", rec.Code)
	}
	if obs.doneN != 1 || obs.status != http.StatusTooManyRequests {
		t.Fatalf("Done 应带 429：n=%d status=%d", obs.doneN, obs.status)
	}
}

func TestObserverNilWithServeWith(t *testing.T) {
	upstream := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"model":"deepseek-chat","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}
	g := newTestGateway(t, upstream)
	req := httptest.NewRequest(http.MethodPost, "/v1/llm/v1/chat/completions",
		strings.NewReader(`{"model":"deepseek-chat","messages":[]}`))
	rec := httptest.NewRecorder()
	// 老入口必须还是一样能用（签名不变）。
	if err := g.ServeWith(context.Background(), rec, req, Meta{}, nil); err != nil {
		t.Fatalf("ServeWith: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d", rec.Code)
	}
}

func TestSSEFirstContent(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		// OpenAI：role 帧没有内容。
		{`data: {"choices":[{"delta":{"role":"assistant","content":null}}]}`, false},
		{`data: {"choices":[{"delta":{"content":""}}]}`, false},
		{`data: {"choices":[{"delta":{"content":"hi"}}]}`, true},
		// 工具调用增量不是「内容」。
		{`data: {"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{"}}]}}]}`, false},
		// Anthropic：thinking 不算内容。
		{`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"..."}}`, false},
		{`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"你"}}`, true},
		{`event: message_start`, false},
		{`data: [DONE]`, false},
		{`data: not-json`, false},
	}
	for _, tc := range cases {
		if got := sseFirstContent([]byte(tc.line)); got != tc.want {
			t.Errorf("sseFirstContent(%q)=%v，期望 %v", tc.line, got, tc.want)
		}
	}
}

func TestObserverSplitAcrossWrites(t *testing.T) {
	// 一帧被拆成两次 Write 时必须还能认出首 token（观察层自己攒行）。
	w := httptest.NewRecorder()
	var firstN int
	ow := &observedWriter{ResponseWriter: w, first: func() { firstN++ }}
	ow.Header().Set("Content-Type", "text/event-stream")
	ow.WriteHeader(http.StatusOK)
	_, _ = ow.Write([]byte(`data: {"choices":[{"delta":{"cont`))
	// 首帧还没结束，此时不能报首 token。
	if firstN != 0 {
		t.Fatalf("半帧就报了首 token")
	}
	_, _ = ow.Write([]byte("ent\":\"hi\"}}]}\n"))
	if firstN != 1 {
		t.Fatalf("拼成完整帧后应报一次首 token，实际 %d", firstN)
	}
	// 之后的帧不再重复触发（观察层已停止解析）。
	_, _ = ow.Write([]byte(`data: {"choices":[{"delta":{"content":"again"}}]}` + "\n"))
	if firstN != 1 {
		t.Fatalf("首 token 只应报一次，实际 %d", firstN)
	}
	if !strings.Contains(w.Body.String(), "ent") {
		t.Fatalf("字节被吞：%s", w.Body.String())
	}
}
