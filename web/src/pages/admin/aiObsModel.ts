// AI 可观测的纯逻辑层：数字格式、趋势线路径、瀑布布局、分组排序。
//
// 为什么单独一个文件：这几件事**算错了照样出图**——除零画成一条贴顶的线、
// 单点时整张图空白、超长模型名把表格撑破，界面上都只是「有点怪」，
// 但排障时看的就是这些数字。抽成纯函数就能在 node 环境逐条断言（vitest 不引 jsdom）。
//
// 这里只 import 类型，不 import api.ts：类型在编译期消失，测试不会为了一个
// 形状把整个网络层（及其对 window 的假设）拉进来。

import type { AIObsBucket, AIObsGroup, AIObsSpan } from '../../types'

// ── 文案 ────────────────────────────────────────────────────────

export const KIND_LABEL: Record<string, string> = {
  llm: 'LLM',
  tool: '工具',
  run: '运行',
  approval: '审批',
}

export const REASON_LABEL: Record<string, string> = {
  rate_limit: '限流',
  timeout: '超时',
  auth: '鉴权失败',
  bad_request: '请求不合法',
  upstream: '上游错误',
  cancelled: '已取消',
  unknown: '未知',
}

/** 未知值原样返回：后端加了新 kind 时，图示退化但不隐藏。 */
export function kindLabel(kind: string): string {
  return KIND_LABEL[kind] || kind || '—'
}

export function reasonLabel(reason?: string): string {
  if (!reason) return '—'
  return REASON_LABEL[reason] || reason
}

// ── 数字 ────────────────────────────────────────────────────────

/**
 * 延迟：< 1s 用 ms，否则用 s 保留 1 位。
 *
 * 1200ms 读成 1.2s 才有量级感；999ms 换成 0.999s 反而要多读一位小数。
 * undefined / 负数 / NaN 一律「—」——0 是「测到了但是 0」，不能混。
 */
export function msLabel(ms?: number | null): string {
  if (ms === undefined || ms === null || !Number.isFinite(ms) || ms < 0) return '—'
  if (ms < 1000) return `${Math.round(ms)} ms`
  return `${(ms / 1000).toFixed(1)} s`
}

/**
 * 错误率：入参是 0..1 的比例（Summary.errorRate 的口径）。
 *
 * 0.4% 显示成 0.4%，0.04% 显示成 <0.1% 而不是 0.0%——后者会被读成「没有错误」。
 */
export function pct(ratio?: number | null): string {
  if (ratio === undefined || ratio === null || !Number.isFinite(ratio) || ratio < 0) return '—'
  const p = ratio * 100
  if (p === 0) return '0%'
  if (p < 0.1) return '<0.1%'
  return `${p.toFixed(1)}%`
}

/** 一段时间的 token 总量。分成两列放不下时用它合并。 */
export function totalTokens(g: { inTokens: number; outTokens: number }): number {
  return (g.inTokens || 0) + (g.outTokens || 0)
}

/**
 * 超长 key 的中间截断：头部留得多一点，尾部保留便于分辨
 * （模型名常是 `vendor/model-2026-01-01`，尾部版本号才是区分点）。
 */
export function shortKey(key: string, max = 32): string {
  if (!key) return '—'
  if (max < 4) return key.length > max ? `${key.slice(0, Math.max(1, max - 1))}…` : key
  if (key.length <= max) return key
  const head = Math.ceil((max - 1) / 2)
  const tail = max - 1 - head
  return `${key.slice(0, head)}…${key.slice(key.length - tail)}`
}

// ── 趋势线 ──────────────────────────────────────────────────────

function safeVal(v: number): number {
  return Number.isFinite(v) && v > 0 ? v : 0
}

function round2(n: number): number {
  return Math.round(n * 100) / 100
}

/**
 * 把桶序列折成一条 SVG 折线（viewBox 坐标系，y 向下）。
 *
 * 几个刻意为之的分支：
 *  - **空数组**：返回空串。调用方不该渲染 <path d="">（部分浏览器会报错）。
 *  - **单点**：画一条横贯全宽的线。只有一个点在 x 上无法成线，看起来像没数据。
 *  - **全 0 / max=0**：贴底（y=height）而不是贴顶。贴顶会被读成「延迟爆表」。
 *  - **max 可外部传入**：P50 与 P95 必须共用同一根纵轴，否则两条线的相对高低全是假的。
 *
 * 要画「两条线」（P50/P95）时调用两次，传入同一个 max 即可。
 */
export function bucketPath(
  buckets: AIObsBucket[],
  pick: (b: AIObsBucket) => number,
  width = 1000,
  height = 120,
  max?: number,
): string {
  const n = buckets.length
  if (n === 0) return ''
  const w = width > 0 ? width : 1
  const h = height > 0 ? height : 1
  const vals = buckets.map((b) => safeVal(pick(b)))
  const top = max !== undefined && Number.isFinite(max) && max > 0 ? max : Math.max(1, ...vals)

  const yOf = (v: number) => round2(h - (Math.min(v, top) / top) * h)

  if (n === 1) {
    const y = yOf(vals[0])
    return `M 0,${y} L ${round2(w)},${y}`
  }

  return vals
    .map((v, i) => {
      const x = round2((i / (n - 1)) * w)
      const cmd = i === 0 ? 'M' : 'L'
      return `${cmd} ${x},${yOf(v)}`
    })
    .join(' ')
}

/** 两条线一次算完（同一根纵轴）。返回 [d1, d2]，供 <path> 直接用。 */
export function bucketPairPath(
  buckets: AIObsBucket[],
  pickA: (b: AIObsBucket) => number,
  pickB: (b: AIObsBucket) => number,
  width = 1000,
  height = 120,
): [string, string] {
  let max = 1
  for (const b of buckets) {
    max = Math.max(max, safeVal(pickA(b)), safeVal(pickB(b)))
  }
  return [
    bucketPath(buckets, pickA, width, height, max),
    bucketPath(buckets, pickB, width, height, max),
  ]
}

// ── 瀑布 ────────────────────────────────────────────────────────

export type WaterfallRow = {
  id: string
  name: string
  kind: string
  status: string
  reason?: string
  model?: string
  /** 相对整条 trace 起点的偏移，0..100（%）。 */
  leftPct: number
  /** 占整条 trace 的比例，0..100（%）。零耗时也给一个可见下限。 */
  widthPct: number
  /** 嵌套层级：0 是顶层，越大越深。缩进由展示层按它加。 */
  depth: number
  offsetMs: number
  durationMs: number
  ttftMs: number
  /** TTFT 在**这条 bar 内**的相对位置 0..100；0 表示没有/不可测。 */
  ttftPct: number
}

export type Waterfall = {
  startMs: number
  endMs: number
  /** 整条 trace 的跨度（ms），至少 1（防除零）。 */
  totalMs: number
  errors: number
  rows: WaterfallRow[]
}

/** 零耗时 span 的可见宽度（%）。0.5% 在 1000px 宽上约 5px，够看见。 */
const MIN_BAR_PCT = 0.5

function clamp(v: number, lo: number, hi: number): number {
  return v < lo ? lo : v > hi ? hi : v
}

/**
 * span 列表 → 瀑布每一行的 left/width/depth。
 *
 * **跨度可能是 0**：同一毫秒内的几个 span（或者全是零耗时的 run/审批）会让
 * end-start=0。这里把总跨度兜到 1ms，并对每条 bar 设 0.5% 的下限，
 * 保证不出现 NaN / Infinity / 宽度为 0 的不可见条。
 *
 * 嵌套不用后端给 parentId（Span 里本来就没有）：按开始时间排序后，
 * 用「仍在进行中的 span 栈」判断包含关系——外层先开始且后结束，自然是父级。
 * 这个推断对 agent 的真实结构（run → llm/tool）足够，也不依赖额外字段。
 */
export function waterfallLayout(spans: AIObsSpan[]): Waterfall {
  const items = (spans || [])
    .map((s) => {
      const start = new Date(s.start).getTime()
      return {
        span: s,
        start: Number.isFinite(start) ? start : 0,
        dur: Number.isFinite(s.durationMs) && s.durationMs > 0 ? s.durationMs : 0,
      }
    })
    .sort((a, b) => a.start - b.start || b.dur - a.dur || a.span.id.localeCompare(b.span.id))

  if (items.length === 0) {
    return { startMs: 0, endMs: 0, totalMs: 0, errors: 0, rows: [] }
  }

  const startMs = items[0].start
  let endMs = startMs
  for (const it of items) endMs = Math.max(endMs, it.start + it.dur)
  const totalMs = Math.max(1, endMs - startMs)

  const stack: number[] = [] // 每层父级尚未结束的 end 时间
  const rows: WaterfallRow[] = items.map((it) => {
    while (stack.length > 0 && stack[stack.length - 1] <= it.start) stack.pop()
    const depth = Math.min(stack.length, 8)
    stack.push(it.start + it.dur)

    const offset = it.start - startMs
    const left = clamp((offset / totalMs) * 100, 0, 100 - MIN_BAR_PCT)
    const rawWidth = (it.dur / totalMs) * 100
    const width = clamp(Math.max(rawWidth, MIN_BAR_PCT), MIN_BAR_PCT, 100 - left)

    const ttft = it.span.ttftMs && it.span.ttftMs > 0 ? it.span.ttftMs : 0
    // TTFT 只在这条 bar 内部定位；比整段还长就贴右端（数据异常时也不出界）。
    const ttftPct = ttft > 0 ? clamp((ttft / Math.max(it.dur, 1)) * 100, 0, 100) : 0

    return {
      id: it.span.id,
      name: it.span.name || it.span.model || '—',
      kind: it.span.kind,
      status: it.span.status,
      reason: it.span.reason,
      model: it.span.model,
      leftPct: round2(left),
      widthPct: round2(width),
      depth,
      offsetMs: offset,
      durationMs: it.dur,
      ttftMs: ttft,
      ttftPct: round2(ttftPct),
    }
  })

  return {
    startMs,
    endMs,
    totalMs,
    errors: rows.filter((r) => r.status === 'error' || r.status === 'cancelled').length,
    rows,
  }
}

// ── 分组 ────────────────────────────────────────────────────────

export type GroupSortKey = 'calls' | 'errors' | 'tokens' | 'cost' | 'p50' | 'p95'

function sortValue(g: AIObsGroup, key: GroupSortKey): number {
  switch (key) {
    case 'errors':
      return g.errors
    case 'tokens':
      return totalTokens(g)
    case 'cost':
      return g.costMicro
    case 'p50':
      return g.p50Ms
    case 'p95':
      return g.p95Ms
    default:
      return g.calls
  }
}

/**
 * 分组排序：主键降序，同值按调用量降序、再按 key 升序。
 *
 * 后两级不是洁癖——同一批数据渲染两次顺序不能跳，否则图例/行位置会随机变化。
 * 返回新数组，不原地改（React 的 props 可能被别的视图共用）。
 */
export function groupSort(groups: AIObsGroup[], key: GroupSortKey = 'calls'): AIObsGroup[] {
  return (groups || []).slice().sort((a, b) => {
    const d = sortValue(b, key) - sortValue(a, key)
    if (d !== 0) return d
    if (a.calls !== b.calls) return b.calls - a.calls
    return a.key.localeCompare(b.key)
  })
}

// ── 时间窗 ──────────────────────────────────────────────────────

/** 时间范围的快捷档；custom 由两个 datetime-local 输入决定。 */
export type RangeKey = '1h' | '6h' | '24h' | '7d' | 'custom'

export const RANGE_HOURS: Record<Exclude<RangeKey, 'custom'>, number> = {
  '1h': 1,
  '6h': 6,
  '24h': 24,
  '7d': 24 * 7,
}

/**
 * 把界面上的档位换算成 API 的 from/to（RFC3339）。
 *
 * custom 的输入是 `datetime-local`（本地时区、无时区后缀），`new Date(str)`
 * 会按浏览器本地时区解释——这正是输入框的意思。结束早于开始时返回 null，
 * 由调用方提示，而不是发一个必然 400 的请求。
 */
export function resolveWindow(
  range: RangeKey,
  customFrom: string,
  customTo: string,
  now = Date.now(),
): { from: string; to: string } | null {
  if (range === 'custom') {
    const f = new Date(customFrom).getTime()
    const t = new Date(customTo).getTime()
    if (!Number.isFinite(f) || !Number.isFinite(t) || t <= f) return null
    return { from: new Date(f).toISOString(), to: new Date(t).toISOString() }
  }
  const hours = RANGE_HOURS[range] ?? 24
  return {
    from: new Date(now - hours * 3600_000).toISOString(),
    to: new Date(now).toISOString(),
  }
}
