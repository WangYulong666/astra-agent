package aitelemetry

import (
	"sort"
	"time"
)

// 聚合层是**纯函数**：只吃 []Span，不碰 Store。
//
// 为什么强调这一点：聚合出的数字要能逐条对上日志（Calls 之和、成本之和），
// 所以它不能受 I/O 偶发失败、环容量、Limit 截断的影响。单测可以直接构造
// 任意样本，不需要起文件系统。
//
// 两条硬约定：
//  1. 金额只走 int64 微美元。float64 累加上万条就会漂，账单对不上。
//  2. 所有列表（分组 / 桶）**永不返回 nil**：前端直接 .map 会崩。

const (
	// maxBuckets 是折线图的桶数上限：再细就是在画噪声了。
	maxBuckets = 500

	bucketFine   = 5 * time.Minute
	bucketHourly = time.Hour
	bucketDaily  = 24 * time.Hour
)

// Summarize 把一批已过滤的 span 聚成概览。
//
// f 只用来取时间窗（From/To）；过滤本身由调用方（Store.Query）做完。
// 时间窗外的 span 仍计入总数（调用方保证不会传进来），但不进桶——
// 桶的横轴必须严格铺满 from..to。
func Summarize(spans []Span, f Filter, now time.Time) Summary {
	from, to := aggWindow(f, now)
	sum := Summary{
		From: from, To: to,
		ByKind:   []Group{},
		ByModel:  []Group{},
		ByTool:   []Group{},
		ByTenant: []Group{},
		ByReason: []Group{},
		Buckets:  []Bucket{},
	}

	durs := make([]int64, 0, len(spans))
	ttfts := make([]int64, 0, len(spans)/4)
	byKind := map[string]*groupAcc{}
	byModel := map[string]*groupAcc{}
	byTool := map[string]*groupAcc{}
	byTenant := map[string]*groupAcc{}
	byReason := map[string]*groupAcc{}

	start, gran, n := bucketPlan(from, to)
	buckets := make([]Bucket, n)
	bucketDurs := make([][]int64, n)
	for i := range buckets {
		buckets[i].Start = start.Add(time.Duration(i) * gran)
	}

	for _, sp := range spans {
		sum.Calls++
		if isErrorSpan(sp) {
			sum.Errors++
		}
		sum.InTokens += sp.InTokens
		sum.OutTokens += sp.OutTokens
		sum.CostMicro += sp.CostMicro
		durs = append(durs, sp.DurationMS)
		// TTFT 只对 llm 有意义，且 0 表示「非流式 / 不可测」，不能当样本。
		if sp.Kind == KindLLM && sp.TTFTMS > 0 {
			ttfts = append(ttfts, sp.TTFTMS)
		}

		addGroup(byKind, string(sp.Kind), sp)
		if sp.Model != "" {
			addGroup(byModel, sp.Model, sp)
		}
		// 工具维度用 span 名字（工具名），只统计 tool 类，避免把同名模型混进来。
		if sp.Kind == KindTool && sp.Name != "" {
			addGroup(byTool, sp.Name, sp)
		}
		if sp.Tenant != "" {
			addGroup(byTenant, sp.Tenant, sp)
		}
		// 只有失败才带 Reason；成功 span 不参与原因分布。
		if sp.Reason != "" {
			addGroup(byReason, sp.Reason, sp)
		}

		if i := bucketIndex(sp.Start, start, gran, n, to); i >= 0 {
			b := &buckets[i]
			b.Calls++
			if isErrorSpan(sp) {
				b.Errors++
			}
			b.InTokens += sp.InTokens
			b.OutTokens += sp.OutTokens
			b.CostMicro += sp.CostMicro
			bucketDurs[i] = append(bucketDurs[i], sp.DurationMS)
		}
	}

	if sum.Calls > 0 {
		sum.ErrorRate = float64(sum.Errors) / float64(sum.Calls)
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	sum.P50MS = percentile(durs, 50)
	sum.P95MS = percentile(durs, 95)
	sum.P99MS = percentile(durs, 99)

	if len(ttfts) > 0 {
		sort.Slice(ttfts, func(i, j int) bool { return ttfts[i] < ttfts[j] })
		sum.TTFT50MS = percentile(ttfts, 50)
		sum.TTFT95MS = percentile(ttfts, 95)
	}

	sum.ByKind = finishGroups(byKind)
	sum.ByModel = finishGroups(byModel)
	sum.ByTool = finishGroups(byTool)
	sum.ByTenant = finishGroups(byTenant)
	sum.ByReason = finishGroups(byReason)

	for i := range buckets {
		d := bucketDurs[i]
		sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
		buckets[i].P50MS = percentile(d, 50)
		buckets[i].P95MS = percentile(d, 95)
	}
	sum.Buckets = buckets
	return sum
}

// percentile 用 nearest-rank，**不做线性插值**：
//
//	rank = ceil(p/100 * n)，取排序副本里第 rank 个（1-based）。
//
// 为什么不插值：延迟本来就是离散的观测值，插出来的 123.4ms 谁也没见过，
// 拿去 grep 日志对不上任何一条记录。样本很少时插值还会把 P99 压到中位数
// 附近（n=3 时线性插值的 P99 只是最大值的加权平均），掩盖真正的长尾。
// nearest-rank 的每个分位数都等于某一条真实 span 的耗时，可复核。
// 用整数算 rank（(p*n+99)/100）而不是浮点，避免 0.1 之类的二进制误差
// 在边界（如 p*n 恰为整数）上把 rank 抬高一格。
func percentile(sorted []int64, p int) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if p <= 0 {
		p = 1
	}
	if p > 100 {
		p = 100
	}
	rank := (p*n + 99) / 100
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	return sorted[rank-1]
}

// isErrorSpan：取消也算「没拿到结果」，计入 Errors；具体是取消还是超时
// 由 ByReason 区分（cancelled / timeout），不在这里糊成一团。
func isErrorSpan(sp Span) bool {
	return sp.Status == StatusError || sp.Status == StatusCancelled
}

type groupAcc struct {
	key    string
	calls  int64
	errors int64
	inTok  int64
	outTok int64
	cost   int64
	durs   []int64
}

func addGroup(m map[string]*groupAcc, key string, sp Span) {
	g, ok := m[key]
	if !ok {
		g = &groupAcc{key: key}
		m[key] = g
	}
	g.calls++
	if isErrorSpan(sp) {
		g.errors++
	}
	g.inTok += sp.InTokens
	g.outTok += sp.OutTokens
	g.cost += sp.CostMicro
	g.durs = append(g.durs, sp.DurationMS)
}

// finishGroups 输出稳定排序：Calls 降序，同数按 Key 升序。
// 稳定性不是洁癖——前端把「同一批数据」渲染两次时顺序不能跳，
// 否则图例颜色会随机换位置。
func finishGroups(m map[string]*groupAcc) []Group {
	out := make([]Group, 0, len(m))
	for _, g := range m {
		sort.Slice(g.durs, func(i, j int) bool { return g.durs[i] < g.durs[j] })
		out = append(out, Group{
			Key:       g.key,
			Calls:     g.calls,
			Errors:    g.errors,
			InTokens:  g.inTok,
			OutTokens: g.outTok,
			CostMicro: g.cost,
			P50MS:     percentile(g.durs, 50),
			P95MS:     percentile(g.durs, 95),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Calls != out[j].Calls {
			return out[i].Calls > out[j].Calls
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// aggWindow 归一化时间窗：缺 to 用 now，缺 from 用最近 24 小时，
// 反了就交换。返回的一定是 from < to。
func aggWindow(f Filter, now time.Time) (time.Time, time.Time) {
	to := f.To
	if to.IsZero() {
		to = now
	}
	from := f.From
	if from.IsZero() {
		from = to.Add(-24 * time.Hour)
	}
	if from.After(to) {
		from, to = to, from
	}
	if from.Equal(to) {
		from = to.Add(-bucketFine) // 零宽窗口也要能出一个桶
	}
	return from, to
}

// bucketPlan 选粒度并铺满 [from, to]：
//
//	<= 6h  → 5 分钟
//	<= 48h → 1 小时
//	否则   → 1 天
//
// 超 maxBuckets 就放大粒度（先翻倍，到天级后按天翻倍），保证桶数有上限。
func bucketPlan(from, to time.Time) (time.Time, time.Duration, int) {
	span := to.Sub(from)
	var gran time.Duration
	switch {
	case span <= 6*time.Hour:
		gran = bucketFine
	case span <= 48*time.Hour:
		gran = bucketHourly
	default:
		gran = bucketDaily
	}
	for {
		start := floorTime(from, gran)
		// 向上取整：正好 6h 就是 72 个 5 分钟桶，不额外补一个空的首尾格。
		n := int((to.Sub(start) + gran - 1) / gran)
		if n < 1 {
			n = 1
		}
		if n <= maxBuckets {
			return start, gran, n
		}
		if gran < bucketDaily {
			gran *= 2
		} else {
			gran += bucketDaily
		}
	}
}

// floorTime 把起点对齐到桶边界：日内按 epoch 截断（UTC），
// 天级（含多天）对齐到 UTC 零点再按天分组，避免出现「每天从 08:00 起」
// 这种只有机器看得懂的横轴。
func floorTime(t time.Time, step time.Duration) time.Time {
	u := t.UTC()
	if step >= bucketDaily {
		days := int64(step / bucketDaily)
		midnight := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
		dayIndex := midnight.Unix() / int64(bucketDaily/time.Second)
		return midnight.AddDate(0, 0, -int(dayIndex%days))
	}
	return u.Truncate(step)
}

// bucketIndex 把 span 的 Start 落到桶号；窗外返回 -1。
// 边界（正好等于 to）收进最后一桶：它仍然在这次查询范围内。
func bucketIndex(t, start time.Time, step time.Duration, n int, to time.Time) int {
	if n <= 0 || t.Before(start) || t.After(to) {
		return -1
	}
	idx := int(t.Sub(start) / step)
	if idx >= n {
		idx = n - 1
	}
	if idx < 0 {
		return -1
	}
	return idx
}
