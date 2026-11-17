// Package aitelemetry 是**自托管**的 AI 可观测：每一次模型调用、工具调用、
// 一次 run、一次审批，都落成一条 Span，可查、可聚合、可追一条链路。
//
// 为什么不直接接 Langfuse：那要用户再部署一套 SaaS（且是外部依赖），
// 与「全套源码可控自部署」的红线冲突。Langfuse 仍然保留（trace 包），
// 作为外部导出选项；本包是**不配任何外部服务也必须有**的那一层。
//
// 三条设计约束（改动前先读）：
//
//  1. **永不记录内容**。prompt / completion / 工具参数原文一律不进 Span，
//     只记模型名、token 数、耗时、状态、错误分类。Attrs 是白名单键值。
//     原因很直接：这是要跟着日志落盘、进浏览器的东西。
//  2. **记录不能拖慢主链路**。Record 必须是非阻塞的（有界队列，满了丢弃并计数），
//     宁可丢一条 span，也不能让一次模型调用卡在写盘上。
//  3. **两条来源**：LLM span 只能实时采（耗时/TTFT 只有调用当时有）；
//     工具/run/审批 span 由 hub 的全局事件流折叠而来（天然带时间戳，重启可用）。
package aitelemetry

import (
	"errors"
	"log"
	"time"
)

// Kind 是 span 类型。
type Kind string

const (
	KindLLM      Kind = "llm"
	KindTool     Kind = "tool"
	KindRun      Kind = "run"
	KindApproval Kind = "approval"
)

// 状态取值。故意只有三个：ok / error / cancelled。更细的态由 ErrorReason 表达。
const (
	StatusOK        = "ok"
	StatusError     = "error"
	StatusCancelled = "cancelled"
)

// 错误分类。归一化成固定枚举是为了能按原因聚合、画错误分布，
// 而不是把上游的原话堆成几百个不同的 key。
const (
	ReasonRateLimit  = "rate_limit"
	ReasonTimeout    = "timeout"
	ReasonAuth       = "auth"
	ReasonBadRequest = "bad_request"
	ReasonUpstream   = "upstream"
	ReasonCancelled  = "cancelled"
	ReasonUnknown    = "unknown"
)

var ErrNotRecorded = errors.New("aitelemetry: 未接入")

// Span 是一条可观测记录。字段全部是聚合友好的标量。
type Span struct {
	ID         string    `json:"id"`
	TraceID    string    `json:"traceId"` // run id；没有 run 时用 session id
	Kind       Kind      `json:"kind"`
	Name       string    `json:"name"` // 模型名 / 工具名 / 终态
	Start      time.Time `json:"start"`
	DurationMS int64     `json:"durationMs"`
	Status     string    `json:"status"`
	Reason     string    `json:"reason,omitempty"`   // 见 Reason* 枚举
	ErrorMsg   string    `json:"errorMsg,omitempty"` // 已截断，最长 200 字符
	Tenant     string    `json:"tenant,omitempty"`
	User       string    `json:"user,omitempty"`
	Session    string    `json:"sessionId,omitempty"`
	Provider   string    `json:"provider,omitempty"`
	Model      string    `json:"model,omitempty"`
	// 用量：只有 llm 有意义。
	InTokens  int64 `json:"inTokens,omitempty"`
	OutTokens int64 `json:"outTokens,omitempty"`
	CostMicro int64 `json:"costMicro,omitempty"` // 微美元，整数避免浮点累积误差
	// TTFTMS 是首个 token 的耗时；非流式或不可测时为 0。
	TTFTMS int64 `json:"ttftMs,omitempty"`
	// Attrs 是**白名单**键值（toolCallId / 退出码 / 文件数这类），不放内容。
	Attrs map[string]string `json:"attrs,omitempty"`
}

// Filter 是查询条件，零值表示不限。
type Filter struct {
	Kind   Kind
	Status string
	Model  string
	Tool   string
	Tenant string
	// User 用于 member 只能看自己的场景：由 handler 用 Principal 覆盖，
	// 绝不从 query 里取（信任 query = 一行 ?user=x 就能翻别人的账）。
	User    string
	TraceID string
	From    time.Time
	To      time.Time
	Limit   int // 0 用默认（500），上限 5000
}

// Group 是分组聚合结果。
type Group struct {
	Key       string `json:"key"`
	Calls     int64  `json:"calls"`
	Errors    int64  `json:"errors"`
	InTokens  int64  `json:"inTokens"`
	OutTokens int64  `json:"outTokens"`
	CostMicro int64  `json:"costMicro"`
	P50MS     int64  `json:"p50Ms"`
	P95MS     int64  `json:"p95Ms"`
}

// Bucket 是时间序列的一个桶（默认按小时），给折线/柱状图用。
type Bucket struct {
	Start     time.Time `json:"start"`
	Calls     int64     `json:"calls"`
	Errors    int64     `json:"errors"`
	InTokens  int64     `json:"inTokens"`
	OutTokens int64     `json:"outTokens"`
	CostMicro int64     `json:"costMicro"`
	P50MS     int64     `json:"p50Ms"`
	P95MS     int64     `json:"p95Ms"`
}

// Summary 是一段时间的概览。
type Summary struct {
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Calls     int64     `json:"calls"`
	Errors    int64     `json:"errors"`
	ErrorRate float64   `json:"errorRate"`
	InTokens  int64     `json:"inTokens"`
	OutTokens int64     `json:"outTokens"`
	CostMicro int64     `json:"costMicro"`
	P50MS     int64     `json:"p50Ms"`
	P95MS     int64     `json:"p95Ms"`
	P99MS     int64     `json:"p99Ms"`
	TTFT50MS  int64     `json:"ttft50Ms"`
	TTFT95MS  int64     `json:"ttft95Ms"`
	ByKind    []Group   `json:"byKind"`
	ByModel   []Group   `json:"byModel"`
	ByTool    []Group   `json:"byTool"`
	ByTenant  []Group   `json:"byTenant"`
	ByReason  []Group   `json:"byReason"`
	Buckets   []Bucket  `json:"buckets"`
}

// Stats 是采集器自身的状态（判断「是不是在丢数据」）。
type Stats struct {
	Recorded  int64     `json:"recorded"`
	Dropped   int64     `json:"dropped"`
	Files     int       `json:"files"`
	Bytes     int64     `json:"bytes"`
	Oldest    time.Time `json:"oldest,omitempty"`
	LastError string    `json:"lastError,omitempty"`
}

// Store 是采集与查询的门面。
type Store interface {
	// Record 非阻塞入队；队列满时丢弃并累加 Dropped。
	Record(Span)
	// Recent 从内存环里取最近的 span（最快，给「实时」视图）。
	Recent(limit int) []Span
	// Query 先查内存环，不足再回落到按天的 JSONL 文件。
	Query(Filter) ([]Span, error)
	// Summary 在 Query 的结果上聚合。
	Summary(Filter) (Summary, error)
	Stats() Stats
	Close() error
}

// Config 是采集器配置。
type Config struct {
	// Dir 存 JSONL（默认 <dataDir>/telemetry）。
	Dir string
	// MaxSpans 是内存环容量，默认 2000。
	MaxSpans int
	// MaxFileBytes 单日文件超过就滚动，默认 64MB。
	MaxFileBytes int64
	// RetentionDays 超过就删旧文件，默认 14。
	RetentionDays int
	// QueueSize 是有界队列长度，默认 4096。
	QueueSize int
	Logger    *log.Logger
	// Clock 便于测试注入（分桶按它切）。
	Clock func() time.Time
}

// Open 打开采集器。实现见 store_impl.go（W1）。
func Open(cfg Config) (Store, error) { return openImpl(cfg) }
