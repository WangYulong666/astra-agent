package obs

// AI 可观测指标的导出测试。
//
// 直接 Gather 本包的专用 registry（不走 promhttp）：这里要断言的是
// 「指标真的注册了、label 真的只有一个维度」，而不是 HTTP 输出格式。

import (
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
)

func gatherFamily(t *testing.T, name string) *dto.MetricFamily {
	t.Helper()
	mfs, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name {
			return mf
		}
	}
	t.Fatalf("没有导出指标 %s", name)
	return nil
}

func labelPairs(m *dto.Metric) map[string]string {
	out := map[string]string{}
	for _, lp := range m.GetLabel() {
		out[lp.GetName()] = lp.GetValue()
	}
	return out
}

func findWithLabels(mf *dto.MetricFamily, want map[string]string) *dto.Metric {
	for _, m := range mf.GetMetric() {
		got := labelPairs(m)
		match := len(got) == len(want)
		for k, v := range want {
			if got[k] != v {
				match = false
			}
		}
		if match {
			return m
		}
	}
	return nil
}

func TestLLMLatencyHistogramExported(t *testing.T) {
	SetEnabled(true)
	RecordLLMLatency("deepseek-chat", 1200*time.Millisecond, 200*time.Millisecond)

	mf := gatherFamily(t, "astra_llm_latency_seconds")
	m := findWithLabels(mf, map[string]string{"model": "deepseek-chat"})
	if m == nil {
		t.Fatalf("没有 model=deepseek-chat 的样本：%v", mf)
	}
	h := m.GetHistogram()
	if h.GetSampleCount() == 0 {
		t.Fatal("耗时应至少观测到一次")
	}
	// 桶必须覆盖到 60s：否则长回答全落 +Inf，P95 无从算起。
	// 新版 client_golang 不在 proto 里带 +Inf，最后一个 bucket 就是 60s。
	buckets := h.GetBucket()
	if len(buckets) != 11 {
		t.Fatalf("桶数应为 11，实际 %d", len(buckets))
	}
	if got := buckets[len(buckets)-1].GetUpperBound(); got != 60 {
		t.Fatalf("最后一个桶应为 60s，实际 %v", got)
	}
}

func TestLLMTTFTHistogram(t *testing.T) {
	SetEnabled(true)
	// 直方图是全局的，样本和/样本数会随 -count=N 累加，
	// 只能断言「这一次观测带来的增量」。
	sumBefore, countBefore := ttftOf(t, "ttft-model")
	RecordLLMLatency("ttft-model", 5*time.Second, 350*time.Millisecond)

	mf := gatherFamily(t, "astra_llm_ttft_seconds")
	m := findWithLabels(mf, map[string]string{"model": "ttft-model"})
	if m == nil || m.GetHistogram().GetSampleCount() == 0 {
		t.Fatalf("TTFT 应被观测：%v", m)
	}
	if got := m.GetHistogram().GetSampleSum() - sumBefore; got < 0.349 || got > 0.351 {
		t.Fatalf("TTFT 增量应为 350ms，实际 %v（基准 %v）", got, sumBefore)
	}
	if got := m.GetHistogram().GetSampleCount() - countBefore; got != 1 {
		t.Fatalf("TTFT 样本数应 +1，实际 +%d", got)
	}

	// ttft=0 不观测（非流式）：再记一次，样本数不能变。
	before := m.GetHistogram().GetSampleCount()
	RecordLLMLatency("ttft-model", 2*time.Second, 0)
	mf = gatherFamily(t, "astra_llm_ttft_seconds")
	m = findWithLabels(mf, map[string]string{"model": "ttft-model"})
	if got := m.GetHistogram().GetSampleCount(); got != before {
		t.Fatalf("ttft=0 不应观测，样本数 %d → %d", before, got)
	}
}

func TestLLMErrorsReasonAllowlist(t *testing.T) {
	SetEnabled(true)
	RecordLLMError(ReasonRateLimit)
	RecordLLMError("upstream-body-with-secret") // 非枚举 → unknown

	mf := gatherFamily(t, "astra_llm_errors_total")
	if m := findWithLabels(mf, map[string]string{"reason": ReasonRateLimit}); m == nil ||
		m.GetCounter().GetValue() < 1 {
		t.Fatalf("rate_limit 应被计数：%v", mf)
	}
	if m := findWithLabels(mf, map[string]string{"reason": ReasonUnknown}); m == nil ||
		m.GetCounter().GetValue() < 1 {
		t.Fatalf("未知原因应收敛成 unknown：%v", mf)
	}
	// 只要白名单内的 reason，label 基数不会因为上游错误文本而爆。
	for _, m := range mf.GetMetric() {
		r := labelPairs(m)["reason"]
		if !aiObsReasons[r] {
			t.Fatalf("出现了非枚举 reason label：%q", r)
		}
	}
}

func TestToolDurationLabels(t *testing.T) {
	SetEnabled(true)
	RecordToolDuration("", "ok", 50*time.Millisecond)         // 空 tool → unknown
	RecordToolDuration("bash", "weird-status", 2*time.Second) // 非三态 → unknown
	RecordToolDuration("bash", AIObsOK, 300*time.Millisecond)

	mf := gatherFamily(t, "astra_tool_duration_seconds")
	if m := findWithLabels(mf, map[string]string{"tool": "unknown", "status": AIObsOK}); m == nil {
		t.Fatalf("空 tool 应兜底 unknown：%v", mf)
	}
	if m := findWithLabels(mf, map[string]string{"tool": "bash", "status": "unknown"}); m == nil {
		t.Fatalf("非法 status 应兜底 unknown：%v", mf)
	}
	if m := findWithLabels(mf, map[string]string{"tool": "bash", "status": AIObsOK}); m == nil {
		t.Fatalf("bash/ok 应有样本：%v", mf)
	}

	// 基数控制：tool/status 之外不能有第三个 label（run id 之类绝不能进 label）。
	for _, m := range mf.GetMetric() {
		if n := len(m.GetLabel()); n != 2 {
			t.Fatalf("tool 耗时的 label 维度应为 2，实际 %d：%v", n, labelPairs(m))
		}
	}
	// 桶覆盖到 5 分钟。
	h := findWithLabels(mf, map[string]string{"tool": "bash", "status": AIObsOK}).GetHistogram()
	buckets := h.GetBucket()
	if got := buckets[len(buckets)-1].GetUpperBound(); got != 300 {
		t.Fatalf("最后一个显式桶应为 300s，实际 %v", got)
	}
}

func TestLabelValueTruncatesByRune(t *testing.T) {
	long := ""
	for i := 0; i < 100; i++ {
		long += "模"
	}
	got := labelValue(long)
	if n := len([]rune(got)); n != 64 {
		t.Fatalf("应截断到 64 个字符，实际 %d", n)
	}
	if labelValue("   ") != "unknown" {
		t.Fatal("空白应兜底 unknown")
	}
}

// ttftOf 取某个 model 当前的 TTFT 样本和与样本数，供增量断言使用。
//
// 注意**不能**用 gatherFamily：它在家族不存在时直接 Fatal。而 HistogramVec
// 在还没任何子指标时根本不会出现在 Gather 结果里——第一次观测之前取基准值
// 就是这种情况（-shuffle 下这条用例先跑就会红）。
func ttftOf(t *testing.T, model string) (sum float64, count uint64) {
	t.Helper()
	mfs, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "astra_llm_ttft_seconds" {
			continue
		}
		m := findWithLabels(mf, map[string]string{"model": model})
		if m == nil {
			return 0, 0
		}
		return m.GetHistogram().GetSampleSum(), m.GetHistogram().GetSampleCount()
	}
	return 0, 0
}
