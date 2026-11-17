package llm

// Gateway 把 provider 注册表、价格表与转发器组装成「一次请求进来，转发 + 记账出去」。
//
// 为什么再多一层而不是让调用方直接用 Proxy：调用方（api 层）关心的是
// 「转发完了给我一个 (model, in, out) 的回调，我去落库和审计」，不应该关心
// 路径前缀、provider 解析、浅拷贝防竞态这些细节。

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync"
)

// Observer 是网关的可选观测钩子，由调用方（api 层）注入；nil 时零开销。
//
// 为什么钩子在这里而不是让调用方包一层 ResponseWriter：TTFT 只有「看着字节
// 流经转发器」的这一刻才知道，而请求归属（租户/run/session）只有调用方知道。
// 两边各出一半，接口就落在这里。
type Observer interface {
	// FirstToken 在流式响应首个内容 token 到达时调用，保证只调一次。
	FirstToken()
	// Done 在调用结束（含失败）时调用。statusCode 是上游 HTTP 状态码，
	// 0 表示没走到上游（本地参数错误/超时/取消）。
	Done(model string, in, out int64, statusCode int, err error)
}

// Gateway 一个进程一个：它持有真 key，多实例没有意义（也起不到隔离作用）。
type Gateway struct {
	// Proxy 转发器。Handler 内会浅拷贝一份挂 per-request 回调。
	Proxy *Proxy
	// Pricing 价格表。Cost 用它算钱，落库时的 CostMicroUSD 就该来自这里。
	Pricing *Pricing
	// OnUsage 进程级默认回调。api 层通常改为传 HandleWith 的 per-request 回调，
	// 因为审计需要请求身份与来源 IP。可以为 nil（只转发不记账，仅用于自测）。
	OnUsage func(meta Meta, model string, in, out int64)
}

// NewGateway 组装。pricing 为 nil 时用内置占位价（保证调用永远能算出钱，
// 而不是因为漏配就记 0 元）。
func NewGateway(reg *Registry, pricing *Pricing) *Gateway {
	if reg == nil {
		reg = NewRegistry(Config{})
	}
	if pricing == nil {
		pricing = NewPricing(nil)
	}
	return &Gateway{
		Proxy:   &Proxy{Registry: reg, Pricing: pricing},
		Pricing: pricing,
	}
}

// Handle 转发 + 用 Gateway.OnUsage 记账。
//
// 按设计不带返回值：它面向「记账回调已经装在网关上」的用法。
// api 层需要区分 400/502，所以那边用 ServeWith 拿 error——两条入口共用
// 同一份转发实现，不存在行为差异。
func (g *Gateway) Handle(ctx context.Context, w http.ResponseWriter, r *http.Request, meta Meta) {
	var cb func(model string, in, out int64)
	if g.OnUsage != nil {
		fn := g.OnUsage
		cb = func(model string, in, out int64) { fn(meta, model, in, out) }
	}
	_ = g.ServeWith(ctx, w, r, meta, cb)
}

// ServeWith 转发 + 用调用方给的 onUsage 记账，并把错误交回调用方。
//
// onUsage 里做的事（落库、审计）需要请求级上下文，所以它必须是 per-request 的。
// 为什么用浅拷贝而不是给共享 Proxy 赋回调：Proxy 被所有并发请求共用，
// 改它的字段就是数据竞争；拷贝一份再挂回调，字段本身仍然只读。
//
// 不带观察者时就是一条薄包装（老签名不变，老调用方不受影响）。
func (g *Gateway) ServeWith(ctx context.Context, w http.ResponseWriter, r *http.Request, meta Meta, onUsage func(model string, in, out int64)) error {
	return g.ServeObserved(ctx, w, r, meta, onUsage, nil)
}

// ServeObserved 是 ServeWith 的完整版本：多一个可选的 Observer。
//
// 观测绝不能影响转发：所有观察都是「旁路」（记录 usage 回调的副本、包一层
// ResponseWriter 只为看首个 content token），没有一条分支会因为 Observer
// 而改变发给客户端或上游的字节。
func (g *Gateway) ServeObserved(ctx context.Context, w http.ResponseWriter, r *http.Request, meta Meta, onUsage func(model string, in, out int64), o Observer) error {
	if g == nil || g.Proxy == nil {
		if o != nil {
			o.Done(meta.Model, 0, 0, 0, ErrUnknownProvider)
		}
		return ErrUnknownProvider
	}

	p := *g.Proxy
	// 截留一份 usage：Done 需要 (model,in,out)，而 onUsage 的原语义是
	// 「记账方拿到数就走」，不能要求它把数再交回来。
	var (
		gotModel      string
		gotIn, gotOut int64
	)
	p.OnUsage = func(model string, in, out int64) {
		gotModel, gotIn, gotOut = model, in, out
		if onUsage != nil {
			onUsage(model, in, out)
		}
	}

	var ow *observedWriter
	if o != nil {
		ow = &observedWriter{
			ResponseWriter: w,
			first:          o.FirstToken,
		}
		w = ow
	}

	err := p.Serve(ctx, w, r, meta)

	if o != nil {
		status := 0
		if ow.wroteHeader {
			status = ow.status
		}
		model := gotModel
		if strings.TrimSpace(model) == "" {
			model = meta.Model
		}
		o.Done(model, gotIn, gotOut, status, err)
	}
	return err
}

// observedWriter 旁路观察响应。
//
// 只做两件事：记下状态码、在 SSE 流里发现「首个内容 token」。其它方法
// （尤其 Flush/Unwrap）必须原样转发——少实现一个 Flush，逐字输出就变成
// 「攒完再发」，是最难查的那种回归（obs.statusRecorder 有同样的注释）。
type observedWriter struct {
	http.ResponseWriter

	// first 是 FirstToken 回调；发现首 token 后置空，后续字节完全不做解析。
	first func()
	once  sync.Once

	wroteHeader bool
	status      int
	sse         bool
	carry       []byte
}

// maxCarry 是单行未结束数据的缓冲上限。正常 SSE 一行远小于它；
// 超了说明上游在发一条巨大的非 SSE 数据，直接放弃识别而不是把内存吃光。
const maxCarry = 64 << 10

func (w *observedWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.status = code
		w.sse = strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "text/event-stream")
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *observedWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if !w.wroteHeader {
		// 没显式 WriteHeader 时 net/http 隐式回 200，这里补齐观测侧的状态。
		w.wroteHeader = true
		w.status = http.StatusOK
		w.sse = strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "text/event-stream")
	}
	if w.first != nil && w.sse {
		w.scan(p[:n])
	}
	return n, err
}

func (w *observedWriter) scan(p []byte) {
	w.carry = append(w.carry, p...)
	for {
		i := bytes.IndexByte(w.carry, '\n')
		if i < 0 {
			break
		}
		line := w.carry[:i]
		w.carry = w.carry[i+1:]
		if sseFirstContent(line) {
			w.once.Do(w.first)
			w.first = nil // 只关心第一个：之后连解析都不做，热路径恢复零成本
			w.carry = nil
			return
		}
	}
	if len(w.carry) > maxCarry {
		w.carry = nil
	}
}

func (w *observedWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *observedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Cost 算一次调用的钱（微美元）。未知型号走兜底价，见 Pricing.Price。
func (g *Gateway) Cost(model string, in, out int64) int64 {
	if g == nil || g.Pricing == nil {
		return Cost(Price{}, in, out)
	}
	pr, _ := g.Pricing.Price(model)
	return Cost(pr, in, out)
}

// ProviderFor 按模型名给出 provider 名，用于落库的 Usage.Provider。
func (g *Gateway) ProviderFor(model string) string {
	if g == nil || g.Proxy == nil || g.Proxy.Registry == nil {
		return ""
	}
	return g.Proxy.Registry.ProviderFor(model)
}

// BasePath 给 agent 的 base_url（相对路径）。
//
// 用相对路径而不是绝对地址：沙箱里 agent 看到的 host 由平台注入，
// 写死地址会在反代、端口变化、多副本时全部失效。
func (g *Gateway) BasePath() string {
	if g == nil || g.Proxy == nil {
		return DefaultPathPrefix
	}
	if v := strings.TrimSpace(g.Proxy.PathPrefix); v != "" {
		return strings.TrimRight(v, "/")
	}
	return DefaultPathPrefix
}
