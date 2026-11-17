package main

// AI 可观测（自托管）查询命令。
//
// 与 `obs` 的分工：obs 是 Langfuse（外部 SaaS）的状态与 trace 反查，
// aiobs 是本进程自己落盘的 span（不配任何外部服务也有）。两边的数据源不同，
// 所以不合并成一个命令——合并后每次都要解释「这条为什么查不到」。
//
// 参数解析沿用三段式（splitCommand → clikit.SplitFlags → flag.FlagSet），
// 带值 flag 必须列进 aiobsValueFlags，否则值会被当位置参数（logs 踩过）。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/WangYulong666/astra-agent/internal/client"
	"github.com/WangYulong666/astra-agent/internal/client/clikit"
)

const aiobsHelp = `用法：
  admin-cli aiobs overview [--from T] [--to T] [--kind K]        概览（调用/错误率/token/成本/P50/P95/P99）
  admin-cli aiobs spans [--kind K] [--status S] [--model M] [--tool T]
                        [--limit N] [--from T] [--to T]             span 明细（最新在前）
  admin-cli aiobs trace <traceID>                                一条链路的瀑布（按时间正序）
  admin-cli aiobs stats                                          采集器状态（Recorded/Dropped/Files/Bytes）

时间格式：RFC3339（2026-11-17T10:00:00Z）或纯日期（2026-11-17，按 UTC 当天 0 点）。
所有时间按 UTC 显示。不传 --from/--to 时服务端默认最近 24 小时。
kind 取值：llm / tool / run / approval；status 取值：ok / error / cancelled。
traceID 就是 run id（没有 run 时是 session id）。
所有命令都支持 --json 输出原始响应。
`

// 带值 flag（含全局 server/token）。bool 型（--json / -v）不要列进来。
var aiobsValueFlags = clikit.BoolFlags(
	"server", "token", "from", "to", "kind", "status", "model", "tool", "limit",
)

func isAIObsSub(s string) bool {
	switch s {
	case "overview", "spans", "trace", "stats":
		return true
	}
	return false
}

func (a *app) cmdAIObs(sub string, args []string) int {
	if sub == "" {
		_, pos := clikit.SplitFlags(args, aiobsValueFlags)
		if len(pos) > 0 && isAIObsSub(pos[0]) {
			sub = pos[0]
			for i, v := range args {
				if v == sub {
					args = append(append([]string{}, args[:i]...), args[i+1:]...)
					break
				}
			}
		}
	}
	switch sub {
	case "overview":
		return a.aiobsOverview(args)
	case "spans", "ls", "list":
		return a.aiobsSpans(args)
	case "trace":
		return a.aiobsTrace(args)
	case "stats":
		return a.aiobsStats(args)
	default:
		if wantsHelp(args) || sub == "" {
			fmt.Fprint(a.out, aiobsHelp)
			if sub == "" && !wantsHelp(args) {
				return 2
			}
			return 0
		}
		fmt.Fprintf(a.err, "aiobs 没有子命令 %q\n\n%s", sub, aiobsHelp)
		return 2
	}
}

// ── overview ─────────────────────────────────────────────────

func (a *app) aiobsOverview(args []string) int {
	fs := a.newFlagSet("aiobs overview")
	from := fs.String("from", "", "起始时间（UTC）")
	to := fs.String("to", "", "结束时间（UTC）")
	kind := fs.String("kind", "", "只看某一类 span：llm/tool/run/approval")
	if _, code, done := a.parse(fs, args, aiobsValueFlags); done {
		return code
	}
	if err := validateKind(*kind); err != nil {
		return a.fail(err)
	}
	c, err := a.api()
	if err != nil {
		return a.fail(err)
	}
	sum, err := c.AIObsOverview(context.Background(), client.AIObsQuery{From: *from, To: *to, Kind: *kind})
	if err != nil {
		return a.aiobsFail(err)
	}
	return a.jsonOut(sum, func() error {
		fmt.Fprintf(a.out, "范围：%s → %s\n\n", formatTime(sum.From), formatTime(sum.To))
		fmt.Fprintf(a.out, "调用 %s · 错误 %s（%s）· 输入 %s · 输出 %s · 成本 %s\n",
			num(sum.Calls), num(sum.Errors), pct(sum.ErrorRate),
			num(sum.InTokens), num(sum.OutTokens), microUSD(sum.CostMicro))
		fmt.Fprintf(a.out, "耗时 P50 %s · P95 %s · P99 %s\n",
			msCell(sum.P50MS), msCell(sum.P95MS), msCell(sum.P99MS))
		if sum.TTFT50MS > 0 || sum.TTFT95MS > 0 {
			fmt.Fprintf(a.out, "首 token P50 %s · P95 %s\n", msCell(sum.TTFT50MS), msCell(sum.TTFT95MS))
		}
		fmt.Fprintln(a.out, "")

		a.printAIObsGroups("按类型", sum.ByKind, false)
		a.printAIObsGroups("按模型", sum.ByModel, true)
		a.printAIObsGroups("按工具", sum.ByTool, false)
		a.printAIObsGroups("按错误原因", sum.ByReason, false)
		return nil
	})
}

// printAIObsGroups 打一张分组表。showCost 只在模型分组上为真：
// 工具/原因分组没有成本口径，打一列 0 会误导。
func (a *app) printAIObsGroups(title string, groups []client.AIObsGroup, showCost bool) {
	if len(groups) == 0 {
		return
	}
	header := []string{"KEY", "调用", "错误", "输入", "输出", "P50", "P95"}
	right := map[int]bool{1: true, 2: true, 3: true, 4: true, 5: true, 6: true}
	if showCost {
		header = []string{"KEY", "调用", "错误", "输入", "输出", "成本", "P50", "P95"}
		right = map[int]bool{1: true, 2: true, 3: true, 4: true, 5: true, 6: true, 7: true}
	}
	t := &clikit.Table{Header: header, Right: right}
	for _, g := range groups {
		row := []string{clikit.Trunc(dash(g.Key), 28), num(g.Calls), num(g.Errors),
			num(g.InTokens), num(g.OutTokens)}
		if showCost {
			row = append(row, microUSD(g.CostMicro))
		}
		row = append(row, msCell(g.P50MS), msCell(g.P95MS))
		t.Rows = append(t.Rows, row)
	}
	fmt.Fprintf(a.out, "%s：\n", title)
	t.Render(a.out)
	fmt.Fprintln(a.out, "")
}

// ── spans ────────────────────────────────────────────────────

func (a *app) aiobsSpans(args []string) int {
	fs := a.newFlagSet("aiobs spans")
	q := client.AIObsQuery{}
	fs.StringVar(&q.From, "from", "", "起始时间（UTC）")
	fs.StringVar(&q.To, "to", "", "结束时间（UTC）")
	fs.StringVar(&q.Kind, "kind", "", "类型：llm/tool/run/approval")
	fs.StringVar(&q.Status, "status", "", "状态：ok/error/cancelled")
	fs.StringVar(&q.Model, "model", "", "模型名（精确匹配）")
	fs.StringVar(&q.Tool, "tool", "", "工具名（精确匹配）")
	fs.IntVar(&q.Limit, "limit", 100, "返回条数（服务端上限 5000）")
	if _, code, done := a.parse(fs, args, aiobsValueFlags); done {
		return code
	}
	if err := validateKind(q.Kind); err != nil {
		return a.fail(err)
	}
	if q.Status != "" && !contains(client.AIObsStatusLegend(), q.Status) {
		return a.fail(&client.UseError{Msg: "status 只能是 " + client.AIObsLegend(client.AIObsStatusLegend())})
	}
	if q.Limit > 5000 {
		q.Limit = 5000
	}
	c, err := a.api()
	if err != nil {
		return a.fail(err)
	}
	items, err := c.AIObsSpans(context.Background(), q)
	if err != nil {
		return a.aiobsFail(err)
	}
	return a.jsonOut(items, func() error {
		t := &clikit.Table{
			Header: []string{"时间(UTC)", "类型", "名称", "状态", "耗时", "TTFT", "输入", "输出", "TRACE"},
			Right:  map[int]bool{4: true, 5: true, 6: true, 7: true},
		}
		for _, s := range items {
			status := dash(s.Status)
			if s.Reason != "" {
				status += "/" + s.Reason
			}
			t.Rows = append(t.Rows, []string{
				formatTimeSec(s.Start), dash(s.Kind), clikit.Trunc(dash(s.Name), 24), status,
				msCell(s.DurationMS), msCell(s.TTFTMS),
				numCell(s.InTokens), numCell(s.OutTokens), dash(s.TraceID),
			})
		}
		t.Render(a.out)
		fmt.Fprintf(a.out, "共 %d 条 span\n", len(items))
		return nil
	})
}

// ── trace 瀑布 ───────────────────────────────────────────────

func (a *app) aiobsTrace(args []string) int {
	fs := a.newFlagSet("aiobs trace")
	from := fs.String("from", "", "起始时间（UTC）")
	to := fs.String("to", "", "结束时间（UTC）")
	pos, code, done := a.parse(fs, args, aiobsValueFlags)
	if done {
		return code
	}
	if err := a.needArgs(pos, 1, "admin-cli aiobs trace <traceID> [--from T] [--to T]"); err != nil {
		return a.fail(err)
	}
	c, err := a.api()
	if err != nil {
		return a.fail(err)
	}
	tr, err := c.AIObsTrace(context.Background(), pos[0], client.AIObsQuery{From: *from, To: *to, Limit: 5000})
	if err != nil {
		return a.aiobsFail(err)
	}
	return a.jsonOut(tr, func() error {
		renderWaterfall(a.out, tr)
		return nil
	})
}

// waterfallWidth 是瀑布条的总宽度（字符数）。终端 80 列时减去左侧标签还够看。
const waterfallWidth = 40

// renderWaterfall 打一条链路的纯文本瀑布。
//
// 归一化以「最早开始 → 最晚结束」为轴：span 之间有间隔（等用户审批、
// 等上游排队）时，间隔也占宽度——那正是排障时最想看到的东西。
func renderWaterfall(w io.Writer, tr client.AIObsTrace) {
	fmt.Fprintf(w, "TRACE %s · %d 条 span（UTC）\n", dash(tr.TraceID), tr.Count)
	if len(tr.Items) == 0 {
		fmt.Fprintln(w, "（空）")
		return
	}
	start := tr.Items[0].Start
	end := start
	for _, s := range tr.Items {
		if s.Start.Before(start) {
			start = s.Start
		}
		if e := s.Start.Add(time.Duration(s.DurationMS) * time.Millisecond); e.After(end) {
			end = e
		}
	}
	total := end.Sub(start)
	if total <= 0 {
		total = time.Millisecond
	}

	fmt.Fprintf(w, "起点 %s · 总跨度 %s\n", formatTime(start), humanDur(total.Milliseconds()))
	fmt.Fprintf(w, "轴：0 ────────────────────────────────────── %s\n", humanDur(total.Milliseconds()))
	fmt.Fprintln(w, "")

	for _, s := range tr.Items {
		offset := s.Start.Sub(start)
		if offset < 0 {
			offset = 0
		}
		col := int(float64(offset) / float64(total) * waterfallWidth)
		if col > waterfallWidth {
			col = waterfallWidth
		}
		bar := int(float64(time.Duration(s.DurationMS)*time.Millisecond) / float64(total) * waterfallWidth)
		if bar < 1 {
			bar = 1
		}
		if col+bar > waterfallWidth {
			bar = waterfallWidth - col
			if bar < 1 {
				bar = 1
			}
		}

		label := fmt.Sprintf("%s %s", dash(s.Kind), clikit.Trunc(dash(s.Name), 22))
		status := dash(s.Status)
		if s.Reason != "" {
			status += "/" + s.Reason
		}
		// 条形区固定 40 列再拼标签：宽度随耗时变，不补齐的话后面的列会歪。
		barArea := strings.Repeat(" ", col) + strings.Repeat("█", bar)
		fmt.Fprintf(w, "%7s  %s  %-30s %-14s %s\n",
			humanDur(offset.Milliseconds()),
			padRight(barArea, waterfallWidth),
			label, status, humanDur(s.DurationMS))
	}
}

// ── stats ────────────────────────────────────────────────────

func (a *app) aiobsStats(args []string) int {
	fs := a.newFlagSet("aiobs stats")
	if _, code, done := a.parse(fs, args, aiobsValueFlags); done {
		return code
	}
	c, err := a.api()
	if err != nil {
		return a.fail(err)
	}
	st, err := c.AIObsStats(context.Background())
	if err != nil {
		return a.aiobsFail(err)
	}
	return a.jsonOut(st, func() error {
		fmt.Fprintf(a.out, "已记录：%s 条\n", num(st.Recorded))
		fmt.Fprintf(a.out, "已丢弃：%s 条\n", num(st.Dropped))
		fmt.Fprintf(a.out, "落盘：%d 个文件 · %s\n", st.Files, clikit.HumanSize(st.Bytes))
		fmt.Fprintf(a.out, "最旧：%s\n", formatTime(st.Oldest))
		if st.LastError != "" {
			fmt.Fprintf(a.out, "最近错误：%s\n", st.LastError)
		}
		if st.Dropped > 0 {
			fmt.Fprintln(a.out, "")
			fmt.Fprintln(a.out, "提示：有丢弃说明写入跟不上。span 是旁路数据，丢弃不影响主链路，")
			fmt.Fprintln(a.out, "      但看板会少数据——可调大 telemetry QueueSize 或检查磁盘。")
		}
		return nil
	})
}

// ── 小工具 ───────────────────────────────────────────────────

// aiobsFail 统一处理「服务端没接入」：503 是一个明确的运维状态，
// 不该降级成一句通用的「错误：503 Service Unavailable」。
func (a *app) aiobsFail(err error) int {
	if client.IsStatus(err, http.StatusServiceUnavailable) {
		fmt.Fprintln(a.err, "AI 可观测未接入（服务端未开启 telemetry，见 docs/ai-observability.md）")
		return 1
	}
	return a.fail(err)
}

func validateKind(k string) error {
	if k == "" || contains(client.AIObsKindLegend(), k) {
		return nil
	}
	return &client.UseError{Msg: "kind 只能是 " + client.AIObsLegend(client.AIObsKindLegend())}
}

func contains(vs []string, v string) bool {
	for _, x := range vs {
		if x == v {
			return true
		}
	}
	return false
}

func num(n int64) string { return strconv.FormatInt(n, 10) }

// padRight 按显示宽度补空格（条形的 █ 是宽字符，用 len 补会多补）。
func padRight(s string, width int) string {
	if d := clikit.DisplayWidth(s); d < width {
		return s + strings.Repeat(" ", width-d)
	}
	return s
}

// formatTimeSec 是秒级时间：span 表里同一分钟内的多条记录必须能区分先后。
func formatTimeSec(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05 MST")
}

// numCell 让表格里的 0 显示成 "-"：0 token 和「没这一列」在视觉上要能分开。
func numCell(n int64) string {
	if n == 0 {
		return "-"
	}
	return num(n)
}

func pct(v float64) string { return fmt.Sprintf("%.2f%%", v*100) }

// msCell 是耗时单元格：0 表示不可测（非流式没有 TTFT），显示 "-"。
func msCell(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return humanDur(ms)
}

// humanDur 把毫秒变可读：<1s 用 ms，<1min 用 s，再长用 m。
func humanDur(ms int64) string {
	switch {
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 60000:
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	default:
		return fmt.Sprintf("%.1fm", float64(ms)/60000)
	}
}
