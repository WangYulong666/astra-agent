package client

// aiobs 四个方法的协议翻译测试：method / path / query / 解析。
// 全部打 httptest，不需要真控制面。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type aiObsProbe struct {
	method  string
	path    string
	escaped string // 未解码的路径：验证 PathEscape 只能看它
	query   string
}

func newAIObsServer(t *testing.T, body string, code int, p *aiObsProbe) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.method, p.path, p.query = r.Method, r.URL.Path, r.URL.RawQuery
		p.escaped = r.URL.EscapedPath()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAIObsOverview(t *testing.T) {
	var p aiObsProbe
	body := `{
		"from":"2026-11-17T00:00:00Z","to":"2026-11-17T12:00:00Z",
		"calls":12,"errors":2,"errorRate":0.1667,
		"inTokens":1000,"outTokens":200,"costMicro":1234,
		"p50Ms":800,"p95Ms":3200,"p99Ms":5000,"ttft50Ms":200,"ttft95Ms":900,
		"byModel":[{"key":"deepseek-chat","calls":10,"errors":1,"inTokens":900,"outTokens":180,"costMicro":1000,"p50Ms":700,"p95Ms":3000}],
		"byTool":[{"key":"bash","calls":5,"errors":0,"p50Ms":120,"p95Ms":400}],
		"buckets":[{"start":"2026-11-17T00:00:00Z","calls":3}]
	}`
	srv := newAIObsServer(t, body, http.StatusOK, &p)
	c := New(srv.URL, "tok")

	sum, err := c.AIObsOverview(context.Background(), AIObsQuery{From: "2026-11-17", To: "2026-11-18", Kind: "llm"})
	if err != nil {
		t.Fatalf("AIObsOverview: %v", err)
	}
	if p.method != http.MethodGet || p.path != "/v1/admin/ai-obs/overview" {
		t.Fatalf("请求不对: %s %s", p.method, p.path)
	}
	for _, want := range []string{"from=2026-11-17", "to=2026-11-18", "kind=llm"} {
		if !strings.Contains(p.query, want) {
			t.Fatalf("query 缺 %q：%s", want, p.query)
		}
	}
	if sum.Calls != 12 || sum.Errors != 2 || sum.P95MS != 3200 {
		t.Fatalf("解析不对: %+v", sum)
	}
	if !sum.From.Equal(time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("From 解析不对: %v", sum.From)
	}
	if len(sum.ByModel) != 1 || sum.ByModel[0].Key != "deepseek-chat" {
		t.Fatalf("byModel 解析不对: %+v", sum.ByModel)
	}
	if len(sum.ByTool) != 1 || sum.ByTool[0].P95MS != 400 {
		t.Fatalf("byTool 解析不对: %+v", sum.ByTool)
	}
}

func TestAIObsSpans(t *testing.T) {
	var p aiObsProbe
	body := `{"items":[{
		"id":"sp_1","traceId":"run-1","kind":"tool","name":"bash",
		"start":"2026-11-17T10:00:00Z","durationMs":1500,"status":"error","reason":"unknown",
		"errorMsg":"exit 1","inTokens":0,"outTokens":0,"ttftMs":0,
		"attrs":{"toolCallId":"tc1","kind":"execute"}
	}],"count":1}`
	srv := newAIObsServer(t, body, http.StatusOK, &p)
	c := New(srv.URL, "tok")

	items, err := c.AIObsSpans(context.Background(), AIObsQuery{
		Kind: "tool", Status: "error", Model: "m1", Tool: "bash", Limit: 20,
	})
	if err != nil {
		t.Fatalf("AIObsSpans: %v", err)
	}
	if p.path != "/v1/admin/ai-obs/spans" {
		t.Fatalf("路径不对: %s", p.path)
	}
	for _, want := range []string{"kind=tool", "status=error", "model=m1", "tool=bash", "limit=20"} {
		if !strings.Contains(p.query, want) {
			t.Fatalf("query 缺 %q：%s", want, p.query)
		}
	}
	if len(items) != 1 {
		t.Fatalf("解析不对: %+v", items)
	}
	s := items[0]
	if s.Kind != "tool" || s.DurationMS != 1500 || s.Reason != "unknown" {
		t.Fatalf("span 解析不对: %+v", s)
	}
	if s.Attrs["toolCallId"] != "tc1" {
		t.Fatalf("attrs 解析不对: %+v", s.Attrs)
	}
	if !s.Start.Equal(time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("start 解析不对: %v", s.Start)
	}
}

func TestAIObsSpansEmptyIsSliceNotNil(t *testing.T) {
	var p aiObsProbe
	srv := newAIObsServer(t, `{"items":null,"count":0}`, http.StatusOK, &p)
	items, err := New(srv.URL, "tok").AIObsSpans(context.Background(), AIObsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if items == nil || len(items) != 0 {
		t.Fatalf("空结果应是空切片，实际 %#v", items)
	}
}

func TestAIObsTrace(t *testing.T) {
	var p aiObsProbe
	body := `{"traceId":"run/1","items":[
		{"id":"a","traceId":"run/1","kind":"run","name":"completed","start":"2026-11-17T10:00:00Z","durationMs":9000,"status":"ok"},
		{"id":"b","traceId":"run/1","kind":"llm","name":"deepseek-chat","start":"2026-11-17T10:00:01Z","durationMs":3000,"status":"ok","ttftMs":220}
	],"count":2}`
	srv := newAIObsServer(t, body, http.StatusOK, &p)
	c := New(srv.URL, "tok")

	tr, err := c.AIObsTrace(context.Background(), "run/1", AIObsQuery{From: "2026-11-17"})
	if err != nil {
		t.Fatalf("AIObsTrace: %v", err)
	}
	// traceID 必须被 PathEscape：run id 里出现 / 时不能变成两段路径。
	if p.escaped != "/v1/admin/ai-obs/traces/run%2F1" {
		t.Fatalf("路径不对（应做 PathEscape）: %s（解码后 %s）", p.escaped, p.path)
	}
	if !strings.Contains(p.query, "from=2026-11-17") {
		t.Fatalf("query 缺 from：%s", p.query)
	}
	if tr.Count != 2 || len(tr.Items) != 2 {
		t.Fatalf("解析不对: %+v", tr)
	}
	if tr.Items[1].TTFTMS != 220 {
		t.Fatalf("ttft 解析不对: %+v", tr.Items[1])
	}
}

func TestAIObsTraceRequiresID(t *testing.T) {
	c := New("http://127.0.0.1:1", "tok")
	_, err := c.AIObsTrace(context.Background(), "", AIObsQuery{})
	if !IsUseError(err) {
		t.Fatalf("空 traceID 应是用法错误，实际 %v", err)
	}
}

func TestAIObsStats(t *testing.T) {
	var p aiObsProbe
	body := `{"recorded":42,"dropped":3,"files":2,"bytes":1048576,"oldest":"2026-11-16T10:00:00Z"}`
	srv := newAIObsServer(t, body, http.StatusOK, &p)
	c := New(srv.URL, "tok")

	st, err := c.AIObsStats(context.Background())
	if err != nil {
		t.Fatalf("AIObsStats: %v", err)
	}
	if p.method != http.MethodGet || p.path != "/v1/admin/ai-obs/stats" {
		t.Fatalf("请求不对: %s %s", p.method, p.path)
	}
	if st.Recorded != 42 || st.Dropped != 3 || st.Files != 2 || st.Bytes != 1048576 {
		t.Fatalf("解析不对: %+v", st)
	}
}

func TestAIObsServiceUnavailableIsAPIError(t *testing.T) {
	var p aiObsProbe
	srv := newAIObsServer(t, `{"error":"AI 可观测未接入"}`, http.StatusServiceUnavailable, &p)
	_, err := New(srv.URL, "tok").AIObsStats(context.Background())
	if err == nil {
		t.Fatal("503 应返回错误")
	}
	if !IsStatus(err, http.StatusServiceUnavailable) {
		t.Fatalf("应能识别 503，实际 %v", err)
	}
}
