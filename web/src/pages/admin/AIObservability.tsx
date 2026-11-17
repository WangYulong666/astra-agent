// AI 可观测（自托管）。
//
// 与隔壁「可观测」页（Langfuse）并存，两者看的东西不一样：
//   - Langfuse 页：外部 trace，secret key 留在服务端，点行新窗口打开上游页面；
//   - 这一页：本机采集的 span，指标、分组、明细、瀑布全在站内画。
//
// 三条判据写在最前面，改之前先读：
//
// 1. **503 = 未接入，不是「没数据」。** 未接入时整页只回答两件事：现在没开、
//    数据会落在哪。绝不画空图表——一张空的趋势图会被读成「在跑但没调用」，
//    运维会顺着去查 agent 的毛病（Langfuse 那页踩过同样的坑）。
//    200 且 calls=0 才是真正的空态：「这个时间窗内没有调用」。
//
// 2. **这一屏的瀑布必须自己做。** 数据在本机、接口已经按时间正序返回，
//    没有理由为了看一条链路再跳去外部 SaaS；而且 Langfuse 那边可能压根没开。
//    上和下是两种数据源，不能互相替代。
//
// 3. **页面只出现模型名 / 工具名 / 耗时 / token / 错误分类。** 采集层就不存
//    prompt / completion / 工具参数，这里也不做任何「展开看原文」的入口——
//    哪怕只是试着展示，也是在把不该落盘的东西往浏览器里搬。

import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ApiError, aiObsApi } from '../../api'
import { clockTime, fmtNumber, fmtTime, fmtUsd, humanSize, isZeroTime, shortId } from '../../format'
import type {
  AIObsBucket,
  AIObsGroup,
  AIObsSpan,
  AIObsStats,
  AIObsSummary,
} from '../../types'
import { Empty, Loading, Modal, Notice } from '../../components/ui'
import {
  bucketPairPath,
  groupSort,
  kindLabel,
  msLabel,
  pct,
  reasonLabel,
  resolveWindow,
  shortKey,
  totalTokens,
  waterfallLayout,
} from './aiObsModel'
import type { GroupSortKey, RangeKey } from './aiObsModel'

/** 自动刷新周期。与 Langfuse 页一致：比手动刷快，又不至于把查询打满。 */
const REFRESH_MS = 30_000

/** 明细一页的大小；「加载更多」每次加这么多（后端上限 5000）。 */
const PAGE = 100

const RANGES: { key: RangeKey; label: string }[] = [
  { key: '1h', label: '1h' },
  { key: '6h', label: '6h' },
  { key: '24h', label: '24h' },
  { key: '7d', label: '7d' },
  { key: 'custom', label: '自定义' },
]

type SpanFilter = { model?: string; tool?: string; status?: string }
type GroupTab = 'model' | 'tool' | 'reason'

/** datetime-local 要的值：本地时区、精确到分钟。 */
function localInput(ms: number): string {
  const d = new Date(ms)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`
}

export function AIObservability() {
  const [range, setRange] = useState<RangeKey>('24h')
  const [customFrom, setCustomFrom] = useState(() => localInput(Date.now() - 3600_000))
  const [customTo, setCustomTo] = useState(() => localInput(Date.now()))
  const [auto, setAuto] = useState(false)

  const [sum, setSum] = useState<AIObsSummary | null>(null)
  const [spans, setSpans] = useState<AIObsSpan[] | null>(null)
  const [count, setCount] = useState(0)
  const [stats, setStats] = useState<AIObsStats | null>(null)

  const [limit, setLimit] = useState(PAGE)
  const [filter, setFilter] = useState<SpanFilter>({})
  const [tab, setTab] = useState<GroupTab>('model')

  const [err, setErr] = useState('')
  const [status, setStatus] = useState(0)
  const [rangeErr, setRangeErr] = useState('')
  const [busy, setBusy] = useState(false)
  const [at, setAt] = useState('')

  const [trace, setTrace] = useState<{ id: string; from: string; to: string } | null>(null)

  // 请求序号：范围切得快时，先发的慢请求不能覆盖后发的快请求。
  const seq = useRef(0)

  const load = useCallback(
    async (quiet = false) => {
      const win = resolveWindow(range, customFrom, customTo)
      if (!win) {
        setRangeErr('结束时间必须晚于开始时间')
        return
      }
      setRangeErr('')
      const mine = ++seq.current
      if (!quiet) {
        setBusy(true)
        setErr('')
      }
      try {
        const [s, sp, st] = await Promise.all([
          aiObsApi.overview(win),
          aiObsApi.spans({ ...win, ...filter, limit }),
          // 采集器状态失败不该拖垮整页：指标与明细才是主角。
          aiObsApi.stats().catch(() => null),
        ])
        if (mine !== seq.current) return
        setSum(s)
        setSpans(sp.items)
        setCount(sp.count)
        if (st) setStats(st)
        setErr('')
        setStatus(0)
        setAt(new Date().toISOString())
      } catch (e) {
        if (mine !== seq.current) return
        const ae = e as ApiError
        setStatus(ae instanceof ApiError ? ae.status : 0)
        setErr(ae.message || '请求失败')
        // 未接入时不保留上一次的数据：留着只会让人以为「刚才是好的」。
        setSum(null)
        setSpans(null)
      } finally {
        if (mine === seq.current) setBusy(false)
      }
    },
    [range, customFrom, customTo, filter, limit],
  )

  useEffect(() => {
    void load()
  }, [load])

  useEffect(() => {
    if (!auto) return
    const id = window.setInterval(() => void load(true), REFRESH_MS)
    return () => window.clearInterval(id)
  }, [auto, load])

  // 换范围/换筛选时回到第一页：否则会带着「已加载 300 条」去查一个全新的窗口。
  const changeRange = (next: RangeKey) => {
    setRange(next)
    setLimit(PAGE)
  }

  const openTrace = (traceId: string) => {
    const win = resolveWindow(range, customFrom, customTo)
    if (!win) return
    setTrace({ id: traceId, from: win.from, to: win.to })
  }

  const pickGroup = (dim: 'model' | 'tool', key: string) => {
    setFilter(dim === 'model' ? { model: key } : { tool: key })
    setLimit(PAGE)
    // 让明细进入视野：表格在页面下半屏，不滚过去等于没反应。
    window.setTimeout(() => {
      document.getElementById('aiobs-spans')?.scrollIntoView({ block: 'start', behavior: 'smooth' })
    }, 60)
  }

  if (status === 503) {
    return <Unavailable message={err} onRetry={() => void load()} />
  }

  const sumOrNull = sum
  const hasFilter = Boolean(filter.model || filter.tool || filter.status)

  return (
    <div className="page">
      <div className="page-head">
        <div>
          <div className="page-title">AI 可观测</div>
          <div className="page-sub">
            本机采集的调用指标、分组与链路瀑布。数据来自本机采集，不上传任何内容；
            只记模型名、token、耗时与状态，不记 prompt。
          </div>
        </div>
        <div className="seg">
          {RANGES.map((r) => (
            <button
              key={r.key}
              className={`seg-item ${range === r.key ? 'on' : ''}`}
              onClick={() => changeRange(r.key)}
            >
              {r.label}
            </button>
          ))}
        </div>
      </div>

      <div className="card">
        <div className="card-body aiobs-toolbar">
          <label className="check">
            <input type="checkbox" checked={auto} onChange={(e) => setAuto(e.target.checked)} />
            自动刷新（30s）
          </label>
          {range === 'custom' && (
            <div className="aiobs-custom">
              <input
                className="input"
                type="datetime-local"
                value={customFrom}
                onChange={(e) => setCustomFrom(e.target.value)}
              />
              <span className="dim small">至</span>
              <input
                className="input"
                type="datetime-local"
                value={customTo}
                onChange={(e) => setCustomTo(e.target.value)}
              />
            </div>
          )}
          <span className="aiobs-toolbar-gap" />
          {at && <span className="dim small">上次更新 {clockTime(at)}</span>}
          <button className="btn small" disabled={busy} onClick={() => void load()}>
            {busy ? '刷新中…' : '刷新'}
          </button>
        </div>
      </div>

      {rangeErr && <Notice kind="warn">{rangeErr}</Notice>}

      {err && status !== 503 && (
        <Notice kind="error">
          {err}
          <div className="notice-sub">
            <button className="btn small" onClick={() => void load()}>
              重试
            </button>
          </div>
        </Notice>
      )}

      {!sumOrNull && !err && (
        <div className="card">
          <div className="card-head">概览</div>
          <Loading />
        </div>
      )}

      {/* 200 + calls=0：这才是真正的空态。仍保留时间范围，方便直接扩大窗口。 */}
      {sumOrNull && sumOrNull.calls === 0 && (
        <div className="card">
          <div className="card-head">概览</div>
          <div className="card-body aiobs-empty">
            <div>这个时间窗内没有调用</div>
            <div className="dim small">
              扩大时间范围，或先让 agent 跑一轮再回来。
              {stats && stats.recorded > 0
                ? ` 采集器累计已记录 ${fmtNumber(stats.recorded)} 条 span。`
                : ' 采集器还没有记录到任何 span。'}
            </div>
          </div>
        </div>
      )}

      {sumOrNull && sumOrNull.calls > 0 && (
        <>
          <Kpis sum={sumOrNull} />
          <StatsLine stats={stats} />
          <TrendCard buckets={sumOrNull.buckets} />
          <GroupCard
            sum={sumOrNull}
            tab={tab}
            onTab={setTab}
            sortKey={tab === 'reason' ? 'errors' : 'calls'}
            onPick={pickGroup}
            onPickReason={(reason) => {
              // 接口只支持 status，不支持 reason：cancelled 能精确对上，
              // 其它原因只能落到 error（会把同类失败一起带出来）。
              setFilter({ status: reason === 'cancelled' ? 'cancelled' : 'error' })
              setLimit(PAGE)
              window.setTimeout(() => {
                document.getElementById('aiobs-spans')?.scrollIntoView({ block: 'start', behavior: 'smooth' })
              }, 60)
            }}
          />
          <SpansCard
            spans={spans}
            count={count}
            limit={limit}
            busy={busy}
            filter={filter}
            hasFilter={hasFilter}
            onClearFilter={() => {
              setFilter({})
              setLimit(PAGE)
            }}
            onMore={() => setLimit((n) => n + PAGE)}
            onTrace={openTrace}
          />
        </>
      )}

      {trace && (
        <TraceModal
          id={trace.id}
          from={trace.from}
          to={trace.to}
          onClose={() => setTrace(null)}
        />
      )}
    </div>
  )
}

// ── 未接入 ──────────────────────────────────────────────────────

function Unavailable({ message, onRetry }: { message: string; onRetry: () => void }) {
  return (
    <div className="page">
      <div className="page-head">
        <div>
          <div className="page-title">AI 可观测</div>
          <div className="page-sub">本机采集的调用指标与链路瀑布；数据不出这台机器。</div>
        </div>
      </div>
      <div className="card">
        <div className="card-head">AI 可观测未接入</div>
        <div className="card-body">
          <div className="settings-gateway-state">
            <span className="dot-tag dim">HTTP 503</span>
            <span className="dim small">{message || '当前进程没有打开 telemetry。'}</span>
          </div>
          <div className="settings-kv">
            <Kv
              k="怎么开"
              v={
                <span className="dim small">
                  服务端启动时自动开启采集，不需要任何外部服务。看到这一屏说明当前进程没接入
                  采集器（接口恒回 503）——换到带 aitelemetry 的版本后重启，再点重新检查。
                </span>
              }
            />
            <Kv
              k="数据落在哪"
              v={
                <span className="dim small">
                  <code>&lt;dataDir&gt;/telemetry/YYYY-MM-DD.jsonl</code>（默认{' '}
                  <code>~/.astra/data/telemetry</code>），保留 14 天，单文件超过 64MB 滚动。
                </span>
              }
            />
          </div>
          <div className="settings-actions">
            <button className="btn" onClick={onRetry}>
              重新检查
            </button>
          </div>
        </div>
      </div>
    </div>
  )
}

// ── 概览 ────────────────────────────────────────────────────────

function Kpis({ sum }: { sum: AIObsSummary }) {
  return (
    <div className="aiobs-kpis">
      <Stat k="调用量" v={fmtNumber(sum.calls)} sub="含 LLM / 工具 / 运行 / 审批" />
      <Stat k="错误率" v={pct(sum.errorRate)} sub={`${fmtNumber(sum.errors)} 次失败`} />
      <Stat k="输入 token" v={fmtNumber(sum.inTokens)} />
      <Stat k="输出 token" v={fmtNumber(sum.outTokens)} />
      <Stat k="成本" v={fmtUsd(sum.costMicro)} sub="微美元记账" />
      <Stat k="P50" v={msLabel(sum.p50Ms)} />
      <Stat k="P95" v={msLabel(sum.p95Ms)} />
      <Stat k="P99" v={msLabel(sum.p99Ms)} />
      <Stat
        k="首 token P50"
        v={sum.ttft50Ms > 0 ? msLabel(sum.ttft50Ms) : '—'}
        sub="仅流式 LLM"
      />
      <Stat
        k="首 token P95"
        v={sum.ttft95Ms > 0 ? msLabel(sum.ttft95Ms) : '—'}
        sub="仅流式 LLM"
      />
    </div>
  )
}

function Stat({ k, v, sub }: { k: string; v: string; sub?: string }) {
  return (
    <div className="stat">
      <div className="stat-k">{k}</div>
      <div className="stat-v">{v}</div>
      {sub && <div className="aiobs-stat-sub">{sub}</div>}
    </div>
  )
}

/** 采集器自身状态：只在真的异常（丢数据 / 写盘失败）时才醒目。 */
function StatsLine({ stats }: { stats: AIObsStats | null }) {
  if (!stats) return null
  const oldest = !isZeroTime(stats.oldest) ? fmtTime(stats.oldest) : ''
  return (
    <div className="aiobs-collector">
      <span className="dim small">
        采集器 已记录 {fmtNumber(stats.recorded)} 条
        {stats.files > 0 ? ` · ${stats.files} 个文件 · ${humanSize(stats.bytes)}` : ' · 尚未落盘'}
        {oldest ? ` · 最早 ${oldest}` : ''}
      </span>
      {stats.dropped > 0 && (
        <span className="dot-tag warn" title="队列满时丢的是 span，不是请求；调大 QueueSize 可缓解">
          已丢弃 {fmtNumber(stats.dropped)} 条
        </span>
      )}
      {stats.lastError && (
        <span className="dot-tag off" title={stats.lastError}>
          写盘失败
        </span>
      )}
    </div>
  )
}

// ── 趋势图 ──────────────────────────────────────────────────────

function TrendCard({ buckets }: { buckets: AIObsBucket[] }) {
  return (
    <div className="card">
      <div className="card-head aiobs-head">
        <span>趋势</span>
        <span className="dim small">按后端补齐的桶绘制，空桶也占位</span>
      </div>
      <div className="card-body">
        {buckets.length === 0 ? <Empty text="这个时间窗没有可画的桶" /> : <TrendChart buckets={buckets} />}
      </div>
    </div>
  )
}

function TrendChart({ buckets }: { buckets: AIObsBucket[] }) {
  const [hover, setHover] = useState<number | null>(null)
  // 按容器的真实像素宽度画：viewBox 与 CSS 宽度一致，文字才是 11px。
  // 固定 1000 的 viewBox 在手机上会把标签缩到 3–4px（等比缩放的必然结果）。
  const boxRef = useRef<HTMLDivElement>(null)
  const [W, setW] = useState(1000)

  useEffect(() => {
    const el = boxRef.current
    if (!el || typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(() => {
      const next = Math.max(320, Math.round(el.clientWidth))
      setW((cur) => (Math.abs(cur - next) > 1 ? next : cur))
    })
    ro.observe(el)
    return () => ro.disconnect()
  }, [])

  const H = 250
  const BAR_TOP = 20
  const BAR_H = 108
  const BAR_BASE = BAR_TOP + BAR_H
  const LINE_TOP = 158
  const LINE_H = 52

  const n = buckets.length
  const step = W / n
  const maxCalls = Math.max(1, ...buckets.map((b) => b.calls))
  const barW = Math.max(1, Math.min(28, step * 0.56))

  const [p50, p95] = bucketPairPath(
    buckets,
    (b) => b.p50Ms,
    (b) => b.p95Ms,
    W,
    LINE_H,
  )

  const idx = hover !== null && hover >= 0 && hover < n ? hover : null
  const hb = idx !== null ? buckets[idx] : null
  const tipLeft = idx !== null ? Math.min(88, Math.max(12, ((idx + 0.5) / n) * 100)) : 0
  const hourly = n < 2 ? true : new Date(buckets[1].start).getTime() - new Date(buckets[0].start).getTime() < 86_400_000
  const ticks = axisTicks(n)

  return (
    <div className="aiobs-chart" ref={boxRef}>
      <div className="aiobs-legend">
        <span><i className="sw calls" />调用</span>
        <span><i className="sw errors" />错误</span>
        <span><i className="sw p50" />P50</span>
        <span><i className="sw p95" />P95</span>
      </div>

      <svg
        viewBox={`0 0 ${W} ${H}`}
        role="img"
        aria-label="调用量、错误量与延迟分位数趋势"
        onMouseMove={(e) => {
          const r = e.currentTarget.getBoundingClientRect()
          const ratio = (e.clientX - r.left) / Math.max(1, r.width)
          const i = Math.floor(ratio * n)
          setHover(i < 0 ? 0 : i >= n ? n - 1 : i)
        }}
        onMouseLeave={() => setHover(null)}
      >
        {/* 柱状区基线：即使全是空桶，也有一条横轴说明范围铺满了 */}
        <line x1={0} y1={BAR_BASE} x2={W} y2={BAR_BASE} className="aiobs-axis-line" />
        <line x1={0} y1={LINE_TOP + LINE_H} x2={W} y2={LINE_TOP + LINE_H} className="aiobs-axis-line" />

        {buckets.map((b, i) => {
          const x = i * step + (step - barW) / 2
          const ch = (b.calls / maxCalls) * BAR_H
          const eh = (b.errors / maxCalls) * BAR_H
          return (
            <g key={b.start + i}>
              {/* 每个桶都留一个 2px 的底座位：空桶也能被看见，而不是「消失」 */}
              <rect
                x={x}
                y={BAR_BASE - 2}
                width={barW}
                height={2}
                className="aiobs-bar-slot"
              />
              {ch > 0 && (
                <rect x={x} y={BAR_BASE - ch} width={barW} height={ch} className="aiobs-bar calls" />
              )}
              {eh > 0 && (
                <rect
                  x={x + barW * 0.25}
                  y={BAR_BASE - eh}
                  width={Math.max(1, barW * 0.5)}
                  height={eh}
                  className="aiobs-bar errors"
                />
              )}
            </g>
          )
        })}

        <g transform={`translate(0,${LINE_TOP})`}>
          <path d={p95} className="aiobs-line p95" />
          <path d={p50} className="aiobs-line p50" />
        </g>

        {idx !== null && (
          <line
            x1={idx * step + step / 2}
            y1={8}
            x2={idx * step + step / 2}
            y2={BAR_TOP + BAR_H + 8}
            className="aiobs-hover-line"
          />
        )}

        {ticks.map((t, k) => (
          <text
            key={t}
            x={k === 0 ? 2 : k === ticks.length - 1 ? W - 2 : W / 2}
            y={H - 6}
            textAnchor={k === 0 ? 'start' : k === ticks.length - 1 ? 'end' : 'middle'}
            className="aiobs-axis-text"
          >
            {axisTime(buckets[t].start, hourly)}
          </text>
        ))}
      </svg>

      {hb && idx !== null && (
        <div className="aiobs-tip" style={{ left: `${tipLeft}%` }}>
          <div className="aiobs-tip-time">{fmtTime(hb.start)}</div>
          <div>调用 <b>{fmtNumber(hb.calls)}</b> · 错误 <b>{fmtNumber(hb.errors)}</b></div>
          <div>P50 <b>{msLabel(hb.p50Ms)}</b> · P95 <b>{msLabel(hb.p95Ms)}</b></div>
        </div>
      )}
    </div>
  )
}

function axisTime(iso: string, hourly: boolean): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  return d.toLocaleString('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    ...(hourly ? { hour: '2-digit', minute: '2-digit' } : {}),
  })
}

/** 首/中/尾三个刻度：桶太多时全标会糊成一片，太少时又看不出范围。 */
function axisTicks(n: number): number[] {
  const raw = [0, Math.floor((n - 1) / 2), n - 1]
  return raw.filter((v, i, a) => v >= 0 && a.indexOf(v) === i)
}

// ── 分组表 ──────────────────────────────────────────────────────

function GroupCard({
  sum,
  tab,
  onTab,
  sortKey,
  onPick,
  onPickReason,
}: {
  sum: AIObsSummary
  tab: GroupTab
  onTab: (t: GroupTab) => void
  sortKey: GroupSortKey
  onPick: (dim: 'model' | 'tool', key: string) => void
  onPickReason: (reason: string) => void
}) {
  const groups = tab === 'model' ? sum.byModel : tab === 'tool' ? sum.byTool : sum.byReason
  const rows = groupSort(groups, sortKey)

  return (
    <div className="card">
      <div className="card-head aiobs-head">
        <span>分组</span>
        <div className="seg">
          <button className={`seg-item ${tab === 'model' ? 'on' : ''}`} onClick={() => onTab('model')}>
            按模型
          </button>
          <button className={`seg-item ${tab === 'tool' ? 'on' : ''}`} onClick={() => onTab('tool')}>
            按工具
          </button>
          <button className={`seg-item ${tab === 'reason' ? 'on' : ''}`} onClick={() => onTab('reason')}>
            按错误原因
          </button>
        </div>
      </div>

      <div className="aiobs-kindline dim small">
        按类型：
        {sum.byKind.length === 0
          ? '—'
          : sum.byKind
              .map((g) => `${kindLabel(g.key)} ${fmtNumber(g.calls)}`)
              .join(' · ')}
      </div>

      {rows.length === 0 ? (
        <Empty text={tab === 'reason' ? '这个时间窗内没有失败记录' : '没有分组数据'} />
      ) : (
        <div className="tbl-wrap aiobs-flat">
          <table className="tbl">
            <thead>
              <tr>
                <th>Key</th>
                <th className="num" style={{ width: 88 }}>调用</th>
                <th className="num" style={{ width: 78 }}>错误</th>
                <th className="num" style={{ width: 108 }}>token</th>
                <th className="num" style={{ width: 100 }}>成本</th>
                <th className="num" style={{ width: 88 }}>P50</th>
                <th className="num" style={{ width: 88 }}>P95</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((g) => (
                <GroupRow
                  key={g.key}
                  g={g}
                  dim={tab}
                  onClick={
                    tab === 'reason'
                      ? () => onPickReason(g.key)
                      : () => onPick(tab as 'model' | 'tool', g.key)
                  }
                />
              ))}
            </tbody>
          </table>
        </div>
      )}

      {tab === 'reason' && (
        <div className="aiobs-hint dim small">
          原因只做分布：明细接口按状态筛，不按 reason 筛。点行看该状态的 span
          （rate_limit / timeout 等落到 error，cancelled 单独看）。
        </div>
      )}
    </div>
  )
}

function GroupRow({
  g,
  dim,
  onClick,
}: {
  g: AIObsGroup
  dim: GroupTab
  onClick?: () => void
}) {
  const key = shortKey(g.key, 40)
  return (
    <tr className={onClick ? 'link' : ''} onClick={onClick} title={onClick ? '按这一行过滤明细' : undefined}>
      <td>
        <span className="mono small" title={g.key}>
          {dim === 'reason' ? reasonLabel(g.key) : key}
        </span>
        {dim === 'reason' && <span className="dim small"> · {g.key}</span>}
      </td>
      <td className="num">{fmtNumber(g.calls)}</td>
      <td className="num">{g.errors > 0 ? fmtNumber(g.errors) : <span className="dim">0</span>}</td>
      <td className="num" title={`输入 ${fmtNumber(g.inTokens)} / 输出 ${fmtNumber(g.outTokens)}`}>
        {fmtNumber(totalTokens(g))}
      </td>
      <td className="num">{fmtUsd(g.costMicro)}</td>
      <td className="num">{msLabel(g.p50Ms)}</td>
      <td className="num">{msLabel(g.p95Ms)}</td>
    </tr>
  )
}

// ── 明细表 ──────────────────────────────────────────────────────

function SpansCard({
  spans,
  count,
  limit,
  busy,
  filter,
  hasFilter,
  onClearFilter,
  onMore,
  onTrace,
}: {
  spans: AIObsSpan[] | null
  count: number
  limit: number
  busy: boolean
  filter: SpanFilter
  hasFilter: boolean
  onClearFilter: () => void
  onMore: () => void
  onTrace: (id: string) => void
}) {
  return (
    <div className="card" id="aiobs-spans">
      <div className="card-head aiobs-head">
        <span>明细</span>
        <span className="dim small">
          {spans ? `已显示 ${fmtNumber(spans.length)} 条` : '加载中…'}
          {spans && count >= limit ? '（还有更多）' : ''}
        </span>
      </div>

      {hasFilter && (
        <div className="aiobs-chips">
          {filter.model && <Chip label={`模型 ${filter.model}`} onClear={onClearFilter} />}
          {filter.tool && <Chip label={`工具 ${filter.tool}`} onClear={onClearFilter} />}
          {filter.status && <Chip label={`状态 ${filter.status}`} onClear={onClearFilter} />}
        </div>
      )}

      {spans === null ? (
        <Loading />
      ) : spans.length === 0 ? (
        <Empty text={hasFilter ? '没有匹配当前筛选的 span' : '这个时间窗内没有 span'} />
      ) : (
        <div className="tbl-wrap aiobs-flat">
          <table className="tbl">
            <thead>
              <tr>
                <th style={{ width: 150 }}>时间</th>
                <th style={{ width: 68 }}>类型</th>
                <th>名称</th>
                <th style={{ width: 78 }}>状态</th>
                <th className="num" style={{ width: 88 }}>耗时</th>
                <th className="num" style={{ width: 88 }}>TTFT</th>
                <th className="num" style={{ width: 92 }}>token</th>
                <th style={{ width: 100 }}>trace</th>
              </tr>
            </thead>
            <tbody>
              {spans.map((s) => (
                <tr key={s.id}>
                  <td className="dim">{fmtTime(s.start)}</td>
                  <td>
                    <span className={`kind-dot kind-${s.kind}`} /> {kindLabel(s.kind)}
                  </td>
                  <td>
                    <span className="cell-cut" title={s.name || s.model || ''}>
                      {s.name || s.model || '—'}
                    </span>
                  </td>
                  <td>
                    <StatusTag status={s.status} reason={s.reason} />
                  </td>
                  <td className="num">{msLabel(s.durationMs)}</td>
                  <td className="num">{s.ttftMs && s.ttftMs > 0 ? msLabel(s.ttftMs) : '—'}</td>
                  <td
                    className="num"
                    title={
                      s.inTokens || s.outTokens
                        ? `输入 ${fmtNumber(s.inTokens || 0)} / 输出 ${fmtNumber(s.outTokens || 0)}`
                        : undefined
                    }
                  >
                    {s.inTokens || s.outTokens
                      ? fmtNumber((s.inTokens || 0) + (s.outTokens || 0))
                      : '—'}
                  </td>
                  <td>
                    {s.traceId ? (
                      <button className="link-btn mono small aiobs-trace" onClick={() => onTrace(s.traceId)}>
                        {shortId(s.traceId)}
                      </button>
                    ) : (
                      <span className="dim">—</span>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {spans && count >= limit && (
        <div className="aiobs-more">
          <button className="btn small" disabled={busy} onClick={onMore}>
            {busy ? '加载中…' : `加载更多（+${PAGE}）`}
          </button>
        </div>
      )}
    </div>
  )
}

function Chip({ label, onClear }: { label: string; onClear: () => void }) {
  return (
    <span className="aiobs-chip">
      <span className="mono small" title={label}>
        {shortKey(label, 48)}
      </span>
      <button className="aiobs-chip-x" onClick={onClear} title="清除筛选">
        ×
      </button>
    </span>
  )
}

/** 状态：ok / error / cancelled。取消是琥珀不是红——它不是故障。 */
function StatusTag({ status, reason }: { status: string; reason?: string }) {
  const cls = status === 'ok' ? 'ok' : status === 'error' ? 'off' : status === 'cancelled' ? 'warn' : 'dim'
  return (
    <span className={`dot-tag ${cls}`} title={reason ? reasonLabel(reason) : undefined}>
      {status || '—'}
    </span>
  )
}

// ── Trace 瀑布 ──────────────────────────────────────────────────

function TraceModal({
  id,
  from,
  to,
  onClose,
}: {
  id: string
  from: string
  to: string
  onClose: () => void
}) {
  const [items, setItems] = useState<AIObsSpan[] | null>(null)
  const [err, setErr] = useState('')
  const [nonce, setNonce] = useState(0)

  useEffect(() => {
    let alive = true
    setItems(null)
    setErr('')
    aiObsApi
      .trace(id, { from, to })
      .then((r) => {
        if (alive) setItems(r.items)
      })
      .catch((e) => {
        if (alive) setErr((e as Error).message)
      })
    return () => {
      alive = false
    }
  }, [id, from, to, nonce])

  const wf = useMemo(() => waterfallLayout(items ?? []), [items])

  return (
    <Modal title={`Trace ${shortId(id)}`} width={980} onClose={onClose}>
      <div className="aiobs-wf-head">
        <span className="mono small" title={id}>
          {id}
        </span>
        <span className="dim small">
          {items ? `${fmtNumber(wf.rows.length)} 个 span` : '加载中…'}
          {wf.errors > 0 ? ` · ${wf.errors} 个失败` : ''}
          {items && wf.totalMs > 0 ? ` · 总跨度 ${msLabel(wf.totalMs)}` : ''}
        </span>
      </div>

      {err && (
        <Notice kind="error">
          {err}
          <div className="notice-sub">
            <button className="btn small" onClick={() => setNonce((n) => n + 1)}>
              重试
            </button>
          </div>
        </Notice>
      )}

      {!err && items === null && <Loading />}
      {!err && items && items.length === 0 && (
        <Empty text="这条 trace 在当前时间窗内没有 span（可能落在窗口之外）" />
      )}

      {!err && wf.rows.length > 0 && (
        <>
          <div className="aiobs-legend">
            {(['llm', 'tool', 'run', 'approval'] as const).map((k) => (
              <span key={k}>
                <i className={`sw kind-${k}`} />
                {kindLabel(k)}
              </span>
            ))}
            <span className="dim">竖线 = 首 token</span>
          </div>

          <div className="aiobs-wf-axis">
            <span />
            <div className="aiobs-wf-axis-track">
              {[0, 25, 50, 75, 100].map((p) => (
                <span
                  key={p}
                  className={`aiobs-wf-tick ${p === 25 || p === 75 ? 'minor' : ''}`}
                  style={{
                    left: `${p}%`,
                    transform:
                      p === 0 ? 'none' : p === 100 ? 'translateX(-100%)' : 'translateX(-50%)',
                  }}
                >
                  {msLabel((wf.totalMs * p) / 100)}
                </span>
              ))}
            </div>
            <span />
          </div>

          <div className="aiobs-wf">
            {wf.rows.map((r) => (
              <div className="aiobs-wf-row" key={r.id}>
                <div
                  className="aiobs-wf-name"
                  style={{ paddingLeft: 8 + r.depth * 12 }}
                  title={`${r.name}${r.model && r.model !== r.name ? `（${r.model}）` : ''}`}
                >
                  <span className={`kind-dot kind-${r.kind}`} />
                  <span className="cell-cut">{shortKey(r.name, 30)}</span>
                </div>
                <div className="aiobs-wf-track">
                  <div
                    className={`aiobs-wf-bar kind-${r.kind} ${r.status === 'error' ? 'err' : r.status === 'cancelled' ? 'warn' : ''}`}
                    style={{ left: `${r.leftPct}%`, width: `${r.widthPct}%` }}
                    title={`${kindLabel(r.kind)} · ${r.name}\n+${msLabel(r.offsetMs)} · 持续 ${msLabel(r.durationMs)} · ${r.status}${r.reason ? ` / ${reasonLabel(r.reason)}` : ''}`}
                  >
                    {r.ttftMs > 0 && (
                      <span
                        className="aiobs-ttft"
                        style={{ left: `${r.ttftPct}%` }}
                        title={`首 token ${msLabel(r.ttftMs)}`}
                      />
                    )}
                  </div>
                </div>
                <div className="aiobs-wf-ms num">{msLabel(r.durationMs)}</div>
              </div>
            ))}
          </div>
        </>
      )}
    </Modal>
  )
}

// ── 小件 ────────────────────────────────────────────────────────

function Kv({ k, v }: { k: string; v: React.ReactNode }) {
  return (
    <div className="settings-kv-row">
      <div className="settings-kv-key">{k}</div>
      <div className="settings-kv-val">{v}</div>
    </div>
  )
}
