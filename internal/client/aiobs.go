package client

// 自托管 AI 可观测（/v1/admin/ai-obs/*）的协议翻译。
//
// 与 logs.go 同一分层：这里只把 HTTP 形状翻成结构体，表格/瀑布图交给 CLI。
// 字段与 internal/aitelemetry.Span 的 JSON 一一对应，但**不 import 那个包**——
// client 是给外部程序用的，不该把服务端内部类型拖进依赖图。

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// AIObsQuery 是四个接口共用的过滤条件（零值表示不限，由服务端补默认值）。
type AIObsQuery struct {
	From   string // RFC3339 或 YYYY-MM-DD，服务端按 UTC 解析
	To     string
	Kind   string // llm / tool / run / approval
	Status string // ok / error / cancelled
	Model  string
	Tool   string
	Limit  int
}

func (q AIObsQuery) values() url.Values {
	v := url.Values{}
	if q.From != "" {
		v.Set("from", q.From)
	}
	if q.To != "" {
		v.Set("to", q.To)
	}
	if q.Kind != "" {
		v.Set("kind", q.Kind)
	}
	if q.Status != "" {
		v.Set("status", q.Status)
	}
	if q.Model != "" {
		v.Set("model", q.Model)
	}
	if q.Tool != "" {
		v.Set("tool", q.Tool)
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	return v
}

// AIObsSpan 是一条可观测记录。
type AIObsSpan struct {
	ID         string            `json:"id"`
	TraceID    string            `json:"traceId"`
	Kind       string            `json:"kind"`
	Name       string            `json:"name"`
	Start      time.Time         `json:"start"`
	DurationMS int64             `json:"durationMs"`
	Status     string            `json:"status"`
	Reason     string            `json:"reason,omitempty"`
	ErrorMsg   string            `json:"errorMsg,omitempty"`
	Tenant     string            `json:"tenant,omitempty"`
	User       string            `json:"user,omitempty"`
	Session    string            `json:"sessionId,omitempty"`
	Provider   string            `json:"provider,omitempty"`
	Model      string            `json:"model,omitempty"`
	InTokens   int64             `json:"inTokens,omitempty"`
	OutTokens  int64             `json:"outTokens,omitempty"`
	CostMicro  int64             `json:"costMicro,omitempty"`
	TTFTMS     int64             `json:"ttftMs,omitempty"`
	Attrs      map[string]string `json:"attrs,omitempty"`
}

// AIObsGroup 是分组聚合结果。
type AIObsGroup struct {
	Key       string `json:"key"`
	Calls     int64  `json:"calls"`
	Errors    int64  `json:"errors"`
	InTokens  int64  `json:"inTokens"`
	OutTokens int64  `json:"outTokens"`
	CostMicro int64  `json:"costMicro"`
	P50MS     int64  `json:"p50Ms"`
	P95MS     int64  `json:"p95Ms"`
}

// AIObsBucket 是时间序列的一个桶。
type AIObsBucket struct {
	Start     time.Time `json:"start"`
	Calls     int64     `json:"calls"`
	Errors    int64     `json:"errors"`
	InTokens  int64     `json:"inTokens"`
	OutTokens int64     `json:"outTokens"`
	CostMicro int64     `json:"costMicro"`
	P50MS     int64     `json:"p50Ms"`
	P95MS     int64     `json:"p95Ms"`
}

// AIObsSummary 是一段时间的概览。
type AIObsSummary struct {
	From      time.Time     `json:"from"`
	To        time.Time     `json:"to"`
	Calls     int64         `json:"calls"`
	Errors    int64         `json:"errors"`
	ErrorRate float64       `json:"errorRate"`
	InTokens  int64         `json:"inTokens"`
	OutTokens int64         `json:"outTokens"`
	CostMicro int64         `json:"costMicro"`
	P50MS     int64         `json:"p50Ms"`
	P95MS     int64         `json:"p95Ms"`
	P99MS     int64         `json:"p99Ms"`
	TTFT50MS  int64         `json:"ttft50Ms"`
	TTFT95MS  int64         `json:"ttft95Ms"`
	ByKind    []AIObsGroup  `json:"byKind"`
	ByModel   []AIObsGroup  `json:"byModel"`
	ByTool    []AIObsGroup  `json:"byTool"`
	ByTenant  []AIObsGroup  `json:"byTenant"`
	ByReason  []AIObsGroup  `json:"byReason"`
	Buckets   []AIObsBucket `json:"buckets"`
}

// AIObsStats 是采集器自身状态。
type AIObsStats struct {
	Recorded  int64     `json:"recorded"`
	Dropped   int64     `json:"dropped"`
	Files     int       `json:"files"`
	Bytes     int64     `json:"bytes"`
	Oldest    time.Time `json:"oldest,omitempty"`
	LastError string    `json:"lastError,omitempty"`
}

// AIObsTrace 是一条链路的全部 span（服务端已按时间正序）。
type AIObsTrace struct {
	TraceID string      `json:"traceId"`
	Items   []AIObsSpan `json:"items"`
	Count   int         `json:"count"`
}

// AIObsOverview 查概览。
func (c *Client) AIObsOverview(ctx context.Context, q AIObsQuery) (AIObsSummary, error) {
	var out AIObsSummary
	err := c.do(ctx, http.MethodGet, "/v1/admin/ai-obs/overview", q.values(), nil, &out)
	return out, err
}

// AIObsSpans 查明细（服务端按时间倒序）。
func (c *Client) AIObsSpans(ctx context.Context, q AIObsQuery) ([]AIObsSpan, error) {
	var out struct {
		Items []AIObsSpan `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/v1/admin/ai-obs/spans", q.values(), nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []AIObsSpan{}
	}
	return out.Items, nil
}

// AIObsTrace 查一条链路。traceID 就是 run id（没有 run 时是 session id）。
func (c *Client) AIObsTrace(ctx context.Context, traceID string, q AIObsQuery) (AIObsTrace, error) {
	if traceID == "" {
		return AIObsTrace{}, &UseError{Msg: "缺少 traceID（run id）"}
	}
	var out AIObsTrace
	path := "/v1/admin/ai-obs/traces/" + url.PathEscape(traceID)
	if err := c.do(ctx, http.MethodGet, path, q.values(), nil, &out); err != nil {
		return AIObsTrace{}, err
	}
	if out.Items == nil {
		out.Items = []AIObsSpan{}
	}
	out.Count = len(out.Items)
	return out, nil
}

// AIObsStats 查采集器状态（是否在丢数据）。
func (c *Client) AIObsStats(ctx context.Context) (AIObsStats, error) {
	var out AIObsStats
	err := c.do(ctx, http.MethodGet, "/v1/admin/ai-obs/stats", nil, nil, &out)
	return out, err
}

// AIObsKindLegend 给 CLI 做参数校验：kind 只有四种，写错不该发一次注定 400 的请求。
func AIObsKindLegend() []string { return []string{"llm", "tool", "run", "approval"} }

// AIObsStatusLegend 同上。
func AIObsStatusLegend() []string { return []string{"ok", "error", "cancelled"} }

// AIObsLegend 把取值范围拼成 "a / b / c"，给用法错误用。
func AIObsLegend(vs []string) string {
	out := ""
	for i, v := range vs {
		if i > 0 {
			out += " / "
		}
		out += v
	}
	return out
}
