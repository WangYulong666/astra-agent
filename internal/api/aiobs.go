package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/WangYulong666/astra-agent/internal/aitelemetry"
	"github.com/WangYulong666/astra-agent/internal/store"
)

// 自托管 AI 可观测的四个接口。
//
// 三条边界（改之前先读）：
//  1. **租户隔离在 handler 里做**：tenant 一律用 Principal 覆盖，绝不读 query。
//     member 再叠一层 user 过滤——否则 ?user=别人的 id 就能看到别人的调用。
//  2. **未接入就 503**，不返回空数组。空数组会被读成「在跑但没数据」，
//     运维会顺着去查 agent 的毛病（Langfuse 那页也踩过同样的坑）。
//  3. **不返回任何内容字段**：span 里只有模型名/token/耗时/错误分类，
//     本来就没有 prompt，接口层也就无从泄露。

// aiObsStore 取出采集器；未接入时写完 503 并返回 false。
func (h *handler) aiObsStore(w http.ResponseWriter) (aitelemetry.Store, bool) {
	if h.cfg.Telemetry == nil {
		fail(w, http.StatusServiceUnavailable, "AI 可观测未接入（服务端未开启 telemetry，见 docs/ai-observability.md）")
		return nil, false
	}
	return h.cfg.Telemetry, true
}

// aiObsFilter 解析公共过滤条件。
//
// from/to 缺省是「最近 24 小时」：不传范围时返回全量会把内存环里几天的数据
// 一次吐给浏览器，图表也画不出来。
func (h *handler) aiObsFilter(w http.ResponseWriter, r *http.Request) (aitelemetry.Filter, bool) {
	q := r.URL.Query()
	now := time.Now().UTC()
	to, err := parseTimeParam(q.Get("to"))
	if err != nil {
		fail(w, http.StatusBadRequest, "to: "+err.Error())
		return aitelemetry.Filter{}, false
	}
	from, err := parseTimeParam(q.Get("from"))
	if err != nil {
		fail(w, http.StatusBadRequest, "from: "+err.Error())
		return aitelemetry.Filter{}, false
	}
	if from.IsZero() {
		from = now.Add(-24 * time.Hour)
	}
	if to.IsZero() {
		to = now
	}
	if to.Before(from) {
		fail(w, http.StatusBadRequest, "to 必须晚于 from")
		return aitelemetry.Filter{}, false
	}

	p := h.principal(r)
	f := aitelemetry.Filter{
		Kind:    aitelemetry.Kind(strings.TrimSpace(q.Get("kind"))),
		Status:  strings.TrimSpace(q.Get("status")),
		Model:   strings.TrimSpace(q.Get("model")),
		Tool:    strings.TrimSpace(q.Get("tool")),
		TraceID: strings.TrimSpace(q.Get("traceId")),
		Tenant:  p.TenantID,
		From:    from,
		To:      to,
		Limit:   parseLimit(r, 500, 5000),
	}
	if p.Role == store.RoleMember {
		f.User = p.UserID
	}
	if f.Kind != "" && !validKind(f.Kind) {
		fail(w, http.StatusBadRequest, "kind 只能是 llm / tool / run / approval")
		return aitelemetry.Filter{}, false
	}
	return f, true
}

func validKind(k aitelemetry.Kind) bool {
	switch k {
	case aitelemetry.KindLLM, aitelemetry.KindTool, aitelemetry.KindRun, aitelemetry.KindApproval:
		return true
	}
	return false
}

// aiObsOverview 是概览：调用量、错误率、token、成本、P50/P95/P99、按模型/工具/租户分组。
func (h *handler) aiObsOverview(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiObsStore(w)
	if !ok {
		return
	}
	f, ok := h.aiObsFilter(w, r)
	if !ok {
		return
	}
	sum, err := st.Summary(f)
	if err != nil {
		fail(w, http.StatusInternalServerError, "聚合失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

// aiObsSpans 是明细列表（最新的在前）。
func (h *handler) aiObsSpans(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiObsStore(w)
	if !ok {
		return
	}
	f, ok := h.aiObsFilter(w, r)
	if !ok {
		return
	}
	items, err := st.Query(f)
	if err != nil {
		fail(w, http.StatusInternalServerError, "查询失败: "+err.Error())
		return
	}
	if items == nil {
		items = []aitelemetry.Span{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// aiObsTrace 返回一条链路（按 run 串起来的所有 span），按时间正序。
// 正序是给瀑布图用的：调用方不需要自己再排一次。
func (h *handler) aiObsTrace(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiObsStore(w)
	if !ok {
		return
	}
	traceID := strings.TrimSpace(r.PathValue("traceID"))
	if traceID == "" {
		fail(w, http.StatusBadRequest, "缺少 traceID")
		return
	}
	f, ok := h.aiObsFilter(w, r)
	if !ok {
		return
	}
	f.TraceID = traceID
	f.Kind = ""
	items, err := st.Query(f)
	if err != nil {
		fail(w, http.StatusInternalServerError, "查询失败: "+err.Error())
		return
	}
	if items == nil {
		items = []aitelemetry.Span{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"traceId": traceID, "items": items, "count": len(items)})
}

// aiObsStats 是采集器自身状态：是不是在丢数据、落了多少盘。
func (h *handler) aiObsStats(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiObsStore(w)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, st.Stats())
}
