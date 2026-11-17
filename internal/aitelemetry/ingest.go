package aitelemetry

import (
	"context"
	"log"
	"time"

	"github.com/WangYulong666/astra-agent/internal/store"
)

// LLMCall 是网关侧上报的一次模型调用。
//
// 为什么这些字段只能实时采：耗时、TTFT、上游状态码都在调用当场才有，
// 事后从 usage 表里读不出来（那张表只有 token 和金额）。
type LLMCall struct {
	TraceID  string // run id；没有就用 session id
	Tenant   string
	User     string
	Session  string
	Provider string
	Model    string
	Start    time.Time
	Duration time.Duration
	// TTFT 是首个 token 的耗时；非流式或不可测时传 0。
	TTFT      time.Duration
	InTokens  int64
	OutTokens int64
	CostMicro int64
	// StatusCode 是上游返回的 HTTP 状态码；0 表示不是 HTTP 失败（如本地超时）。
	StatusCode int
	Err        error
}

// RunMeta 是一条 run 的归属。事件流里**没有**租户信息（store.Event 只有
// RunID/Seq/Type/Payload），必须回查 store 才能归到租户；不归租户的 span
// 在按租户过滤的查询里等于不存在（本仓实测踩过：落了盘但概览是 0）。
type RunMeta struct {
	Tenant  string
	User    string
	Session string
}

// MetaResolver 把 runID 解析成归属。
//
// 实现必须容忍「查不到」（run 已被清理）——返回空结构 + nil，不要报错，
// 因为观测数据不该因为一条老 run 消失而阻断。
type MetaResolver interface {
	ResolveRun(ctx context.Context, runID string) (RunMeta, error)
}

// Ingester 把「事件流」和「网关上报」折叠成 Span 写进 Store。
type Ingester interface {
	// OnEvent 注册到 eventbus.Hub.OnGlobal；看到的都是已落库事件，带真实时间戳。
	OnEvent(ev store.Event)
	// RecordLLM 由 LLM 网关在调用结束时调用（含失败）。
	RecordLLM(c LLMCall)
}

// NewIngester 构造采集器。实现见 ingest_impl.go。
//
// meta 可以为 nil（测试/单进程场景）：此时 span 不带租户，按租户过滤查不到，
// 但按时间/类型查仍然可用。
func NewIngester(st Store, meta MetaResolver, lg *log.Logger) Ingester {
	return newIngesterImpl(st, meta, lg)
}
