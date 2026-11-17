package aitelemetry

import (
	"testing"
	"time"
)

var aggBase = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)

func spanAt(offset time.Duration, dur int64) Span {
	return Span{
		ID:         newSpanID(),
		Kind:       KindLLM,
		Status:     StatusOK,
		Start:      aggBase.Add(offset),
		DurationMS: dur,
	}
}

// TestSummarizePercentilesNearestRank 把 nearest-rank 的语义钉死：
// 100 个样本、耗时 1..100，P50/P95/P99 必须正好是 50/95/99。
// 若是线性插值，P50 会得到 50.5 这类「没人真正观测到」的值。
func TestSummarizePercentilesNearestRank(t *testing.T) {
	spans := make([]Span, 0, 100)
	for i := 1; i <= 100; i++ {
		spans = append(spans, spanAt(time.Duration(i)*time.Second, int64(i)))
	}
	got := Summarize(spans, Filter{From: aggBase, To: aggBase.Add(time.Hour)}, aggBase.Add(time.Hour))

	if got.Calls != 100 {
		t.Fatalf("Calls 应为 100，实际 %d", got.Calls)
	}
	// rank = ceil(p/100*n)，取第 rank 个（1-based）：P50→第 50 个→值 50。
	if got.P50MS != 50 {
		t.Fatalf("P50 应为 50（nearest-rank），实际 %d", got.P50MS)
	}
	if got.P95MS != 95 {
		t.Fatalf("P95 应为 95（nearest-rank），实际 %d", got.P95MS)
	}
	if got.P99MS != 99 {
		t.Fatalf("P99 应为 99（nearest-rank），实际 %d", got.P99MS)
	}
	if got.ErrorRate != 0 || got.Errors != 0 {
		t.Fatalf("全 ok 时错误率应为 0，实际 errors=%d rate=%v", got.Errors, got.ErrorRate)
	}

	// 小样本：n=3 时 P95 就是最大值本身，而不是插值压出来的中间值。
	small := []Span{spanAt(0, 10), spanAt(time.Second, 20), spanAt(2*time.Second, 30)}
	s := Summarize(small, Filter{From: aggBase, To: aggBase.Add(time.Minute)}, aggBase.Add(time.Minute))
	if s.P50MS != 20 || s.P99MS != 30 {
		t.Fatalf("n=3 时 P50/P99 应为 20/30，实际 %d/%d", s.P50MS, s.P99MS)
	}
}

// TestSummarizeGroupOrderStable：Calls 降序，同 Calls 按 Key 升序——
// 同一批数据渲染两次，图例顺序不能跳。
func TestSummarizeGroupOrderStable(t *testing.T) {
	var spans []Span
	add := func(model string, status string, dur int64) {
		sp := spanAt(0, dur)
		sp.Model = model
		sp.Status = status
		spans = append(spans, sp)
	}
	// b:2 / a:2 / c:3 / d:1
	add("b", StatusOK, 10)
	add("b", StatusError, 20)
	add("a", StatusOK, 30)
	add("a", StatusOK, 40)
	add("c", StatusOK, 50)
	add("c", StatusOK, 60)
	add("c", StatusError, 70)
	add("d", StatusOK, 80)

	got := Summarize(spans, Filter{From: aggBase, To: aggBase.Add(time.Hour)}, aggBase.Add(time.Hour))
	wantKeys := []string{"c", "a", "b", "d"}
	if len(got.ByModel) != len(wantKeys) {
		t.Fatalf("ByModel 应有 %d 组，实际 %d", len(wantKeys), len(got.ByModel))
	}
	for i, k := range wantKeys {
		if got.ByModel[i].Key != k {
			t.Fatalf("ByModel 排序错误：第 %d 组应为 %q，实际 %q（完整: %+v）", i, k, got.ByModel[i].Key, got.ByModel)
		}
	}
	// 分组内的计数与错误数要对得上。
	if g := got.ByModel[0]; g.Key != "c" || g.Calls != 3 || g.Errors != 1 || g.P50MS != 60 || g.P95MS != 70 {
		t.Fatalf("c 组聚合不对: %+v", g)
	}
	if g := got.ByModel[2]; g.Key != "b" || g.Calls != 2 || g.Errors != 1 || g.P50MS != 10 || g.P95MS != 20 {
		t.Fatalf("b 组聚合不对: %+v", g)
	}
}

// TestSummarizeBucketsFillGaps：中间没调用的时段也要有桶（值为 0），
// 否则前端折线会跨过空档直接连线，画出一条不存在的趋势。
func TestSummarizeBucketsFillGaps(t *testing.T) {
	from := aggBase
	to := aggBase.Add(6 * time.Hour) // 6h → 5 分钟粒度 → 72 个桶
	spans := []Span{
		spanAt(0, 10),                          // 第 0 桶
		spanAt(3*time.Hour, 20),                // 第 36 桶
		spanAt(5*time.Hour+59*time.Minute, 30), // 第 71 桶
	}
	got := Summarize(spans, Filter{From: from, To: to}, to)

	if len(got.Buckets) != 72 {
		t.Fatalf("6h / 5m 应有 72 个桶，实际 %d", len(got.Buckets))
	}
	nonEmpty := map[int]int64{}
	for i, b := range got.Buckets {
		if !b.Start.Equal(from.Add(time.Duration(i) * 5 * time.Minute)) {
			t.Fatalf("第 %d 个桶的起点应为 %v，实际 %v", i, from.Add(time.Duration(i)*5*time.Minute), b.Start)
		}
		if b.Calls > 0 {
			nonEmpty[i] = b.Calls
		}
	}
	if len(nonEmpty) != 3 || nonEmpty[0] != 1 || nonEmpty[36] != 1 || nonEmpty[71] != 1 {
		t.Fatalf("应恰好有 3 个非空桶（0/36/71），实际 %v", nonEmpty)
	}
	var total int64
	for _, b := range got.Buckets {
		total += b.Calls
	}
	if total != 3 {
		t.Fatalf("桶内 Calls 之和应为 3，实际 %d", total)
	}
}

// TestSummarizeBucketCap：粒度按范围自动选，并且桶数永远 <= 500。
func TestSummarizeBucketCap(t *testing.T) {
	from := aggBase
	to := from.Add(30 * 24 * time.Hour)
	got := Summarize([]Span{spanAt(time.Hour, 5)}, Filter{From: from, To: to}, to)
	if n := len(got.Buckets); n == 0 || n > maxBuckets {
		t.Fatalf("30 天应有 1..%d 个桶，实际 %d", maxBuckets, n)
	}
	if n := len(got.Buckets); n != 30 {
		t.Fatalf("30 天按天分桶应为 30 个，实际 %d", n)
	}

	// 极宽的范围（5 年）必须自动放大粒度，而不是产出上千个桶。
	long := from.Add(5 * 365 * 24 * time.Hour)
	got = Summarize([]Span{spanAt(time.Hour, 5)}, Filter{From: from, To: long}, long)
	if n := len(got.Buckets); n > maxBuckets {
		t.Fatalf("5 年范围桶数必须 <= %d，实际 %d", maxBuckets, n)
	}
	if n := len(got.Buckets); n < 2 {
		t.Fatalf("5 年范围不该只剩 %d 个桶", n)
	}
}

// TestSummarizeTTFTOnlyLLM：TTFT 只统计 llm 且 >0 的样本。
func TestSummarizeTTFTOnlyLLM(t *testing.T) {
	spans := []Span{
		{Kind: KindLLM, Status: StatusOK, Start: aggBase, DurationMS: 100, TTFTMS: 10},
		{Kind: KindLLM, Status: StatusOK, Start: aggBase, DurationMS: 100, TTFTMS: 20},
		{Kind: KindLLM, Status: StatusOK, Start: aggBase, DurationMS: 100, TTFTMS: 30},
		{Kind: KindLLM, Status: StatusOK, Start: aggBase, DurationMS: 100, TTFTMS: 0},    // 非流式：不算
		{Kind: KindTool, Status: StatusOK, Start: aggBase, DurationMS: 100, TTFTMS: 999}, // 非 llm：不算
	}
	got := Summarize(spans, Filter{From: aggBase, To: aggBase.Add(time.Hour)}, aggBase.Add(time.Hour))

	if got.Calls != 5 {
		t.Fatalf("Calls 应为 5，实际 %d", got.Calls)
	}
	// 只有 {10,20,30} 三个样本：P50=第 2 个=20，P95=第 3 个=30。
	if got.TTFT50MS != 20 {
		t.Fatalf("TTFT50 应为 20，实际 %d（0 值与非 llm 样本不该计入）", got.TTFT50MS)
	}
	if got.TTFT95MS != 30 {
		t.Fatalf("TTFT95 应为 30，实际 %d（999 不该被计入）", got.TTFT95MS)
	}

	// 没有可测 TTFT 时保持 0，不能因为空样本 panic。
	onlyTool := Summarize(spans[4:], Filter{From: aggBase, To: aggBase.Add(time.Hour)}, aggBase.Add(time.Hour))
	if onlyTool.TTFT50MS != 0 || onlyTool.TTFT95MS != 0 {
		t.Fatalf("无 llm 样本时 TTFT 应为 0，实际 %d/%d", onlyTool.TTFT50MS, onlyTool.TTFT95MS)
	}
}

// TestSummarizeEmptyNotNil：空输入也要返回零值结构 + 补齐的空桶，
// 所有切片都不能是 nil（前端直接 .map 会崩）。
func TestSummarizeEmptyNotNil(t *testing.T) {
	from := aggBase
	to := from.Add(time.Hour)
	got := Summarize(nil, Filter{From: from, To: to}, to)

	if got.Buckets == nil {
		t.Fatal("空输入时 Buckets 不能是 nil slice")
	}
	for name, groups := range map[string][]Group{
		"ByKind": got.ByKind, "ByModel": got.ByModel, "ByTool": got.ByTool,
		"ByTenant": got.ByTenant, "ByReason": got.ByReason,
	} {
		if groups == nil {
			t.Fatalf("空输入时 %s 不能是 nil slice", name)
		}
	}
	if got.Calls != 0 || got.Errors != 0 || got.ErrorRate != 0 ||
		got.P50MS != 0 || got.P95MS != 0 || got.P99MS != 0 ||
		got.TTFT50MS != 0 || got.TTFT95MS != 0 || got.CostMicro != 0 {
		t.Fatalf("空输入应返回零值 Summary，实际 %+v", got)
	}
	// 1h / 5m = 12 个空桶，仍然要补齐。
	if len(got.Buckets) != 12 {
		t.Fatalf("空输入也要补齐 12 个桶，实际 %d", len(got.Buckets))
	}
	for i, b := range got.Buckets {
		if b.Calls != 0 || b.CostMicro != 0 || !b.Start.Equal(from.Add(time.Duration(i)*5*time.Minute)) {
			t.Fatalf("第 %d 个空桶不对: %+v", i, b)
		}
	}
}

// TestSummarizeCostIsInteger：成本只用 int64 微美元累加，不能出现浮点漂移。
func TestSummarizeCostIsInteger(t *testing.T) {
	var spans []Span
	for i := 0; i < 1000; i++ {
		sp := spanAt(0, 1)
		sp.CostMicro = 3 // 3 微美元 × 1000 = 3000，浮点路径上常见的 3000.0000000001 不会出现
		sp.InTokens = 7
		sp.OutTokens = 11
		spans = append(spans, sp)
	}
	got := Summarize(spans, Filter{From: aggBase, To: aggBase.Add(time.Hour)}, aggBase.Add(time.Hour))
	if got.CostMicro != 3000 || got.InTokens != 7000 || got.OutTokens != 11000 {
		t.Fatalf("累加应精确：cost=%d in=%d out=%d", got.CostMicro, got.InTokens, got.OutTokens)
	}
	if got.ByKind[0].CostMicro != 3000 {
		t.Fatalf("分组成本应精确为 3000，实际 %d", got.ByKind[0].CostMicro)
	}
}
