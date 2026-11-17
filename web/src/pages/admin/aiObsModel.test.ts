// AI 可观测纯函数的单测。
//
// 重点不是覆盖率，而是**除零与单点**这两类「画出来不报错、但会骗人」的分支：
// 空桶贴顶、单点消失、跨度 0 的瀑布把 width 算成 NaN——这些在浏览器里
// 只会表现为一张怪图，没人会在排障时怀疑图表本身。

import { describe, expect, it } from 'vitest'
import type { AIObsBucket, AIObsGroup, AIObsSpan } from '../../types'
import {
  bucketPairPath,
  bucketPath,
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

function bucket(patch: Partial<AIObsBucket> = {}): AIObsBucket {
  return {
    start: '2026-11-17T00:00:00Z',
    calls: 0,
    errors: 0,
    inTokens: 0,
    outTokens: 0,
    costMicro: 0,
    p50Ms: 0,
    p95Ms: 0,
    ...patch,
  }
}

function span(patch: Partial<AIObsSpan> = {}): AIObsSpan {
  return {
    id: 's1',
    traceId: 't1',
    kind: 'llm',
    name: 'gpt-4o',
    start: '2026-11-17T00:00:00Z',
    durationMs: 1000,
    status: 'ok',
    ...patch,
  }
}

function group(key: string, patch: Partial<AIObsGroup> = {}): AIObsGroup {
  return {
    key,
    calls: 1,
    errors: 0,
    inTokens: 0,
    outTokens: 0,
    costMicro: 0,
    p50Ms: 0,
    p95Ms: 0,
    ...patch,
  }
}

describe('msLabel', () => {
  it('小于 1 秒用毫秒，不带小数', () => {
    expect(msLabel(0)).toBe('0 ms')
    expect(msLabel(1)).toBe('1 ms')
    expect(msLabel(999)).toBe('999 ms')
  })

  it('大于等于 1 秒换秒并保留 1 位', () => {
    expect(msLabel(1000)).toBe('1.0 s')
    expect(msLabel(1234)).toBe('1.2 s')
    expect(msLabel(60_000)).toBe('60.0 s')
  })

  it('未知/负值给破折号，不冒充 0', () => {
    expect(msLabel(undefined)).toBe('—')
    expect(msLabel(null)).toBe('—')
    expect(msLabel(-1)).toBe('—')
    expect(msLabel(Number.NaN)).toBe('—')
    expect(msLabel(Number.POSITIVE_INFINITY)).toBe('—')
  })
})

describe('pct', () => {
  it('0 与常见比例', () => {
    expect(pct(0)).toBe('0%')
    expect(pct(0.004)).toBe('0.4%')
    expect(pct(0.5)).toBe('50.0%')
    expect(pct(1)).toBe('100.0%')
  })

  it('极小的非零值不显示成 0.0%', () => {
    expect(pct(0.0004)).toBe('<0.1%')
  })

  it('非法值给破折号', () => {
    expect(pct(undefined)).toBe('—')
    expect(pct(-0.1)).toBe('—')
    expect(pct(Number.NaN)).toBe('—')
  })
})

describe('totalTokens', () => {
  it('输入输出相加', () => {
    expect(totalTokens({ inTokens: 1200, outTokens: 340 })).toBe(1540)
    expect(totalTokens({ inTokens: 0, outTokens: 0 })).toBe(0)
  })
})

describe('shortKey', () => {
  it('短名原样返回', () => {
    expect(shortKey('gpt-4o')).toBe('gpt-4o')
  })

  it('超长模型名中间截断，保留头尾', () => {
    const name = 'vendor/an-extremely-long-model-name-with-version-2026-11-17'
    const out = shortKey(name, 32)
    expect(out.length).toBeLessThanOrEqual(32)
    expect(out).toContain('…')
    expect(out.startsWith('vendor/a')).toBe(true)
    // 尾部版本号是区分点，必须留着
    expect(out.endsWith('11-17')).toBe(true)
  })

  it('空值给破折号，极小的 max 也不越界', () => {
    expect(shortKey('')).toBe('—')
    expect(shortKey('abcdef', 3)).toBe('ab…')
  })
})

describe('bucketPath', () => {
  it('空数组返回空串，不产出 d="" 的 path', () => {
    expect(bucketPath([], (b) => b.calls)).toBe('')
  })

  it('单点画成横贯全宽的线（否则在图上等于消失）', () => {
    const d = bucketPath([bucket({ calls: 10 })], (b) => b.calls, 1000, 100)
    expect(d).toBe('M 0,0 L 1000,0')
  })

  it('全 0 桶贴底而不是贴顶', () => {
    const d = bucketPath([bucket(), bucket(), bucket()], (b) => b.calls, 1000, 100)
    expect(d).toBe('M 0,100 L 500,100 L 1000,100')
  })

  it('最大值贴顶，其余按比例', () => {
    const bs = [bucket({ calls: 0 }), bucket({ calls: 50 }), bucket({ calls: 100 })]
    expect(bucketPath(bs, (b) => b.calls, 1000, 100)).toBe(
      'M 0,100 L 500,50 L 1000,0',
    )
  })

  it('外部 max 让两条线共用同一根纵轴', () => {
    // p95 的最大值 200 决定了纵轴，p50 的 100 只到一半
    const bs = [bucket({ p50Ms: 100, p95Ms: 200 }), bucket({ p50Ms: 100, p95Ms: 200 })]
    const [p50, p95] = bucketPairPath(bs, (b) => b.p50Ms, (b) => b.p95Ms, 1000, 100)
    expect(p50).toBe('M 0,50 L 1000,50')
    expect(p95).toBe('M 0,0 L 1000,0')
  })

  it('负值/NaN 按 0 处理，不产出 NaN 坐标', () => {
    const bs = [
      bucket({ calls: -5 }),
      bucket({ calls: Number.NaN }),
      bucket({ calls: 10 }),
    ]
    const d = bucketPath(bs, (b) => b.calls, 1000, 100)
    expect(d).not.toContain('NaN')
    expect(d).toBe('M 0,100 L 500,100 L 1000,0')
  })

  it('宽高为 0 时兜底为 1，不出现除零', () => {
    const d = bucketPath([bucket({ calls: 1 }), bucket({ calls: 1 })], (b) => b.calls, 0, 0)
    expect(d).toBe('M 0,0 L 1,0')
  })
})

describe('waterfallLayout', () => {
  it('空列表返回零跨度，不崩', () => {
    expect(waterfallLayout([])).toEqual({
      startMs: 0,
      endMs: 0,
      totalMs: 0,
      errors: 0,
      rows: [],
    })
  })

  it('跨度 0（同一毫秒、全零耗时）不出现 NaN/Infinity', () => {
    const at = '2026-11-17T10:00:00.000Z'
    const wf = waterfallLayout([
      span({ id: 'a', start: at, durationMs: 0, kind: 'run', name: 'run' }),
      span({ id: 'b', start: at, durationMs: 0, kind: 'llm', name: 'gpt-4o' }),
    ])
    expect(wf.totalMs).toBe(1)
    for (const r of wf.rows) {
      expect(Number.isFinite(r.leftPct)).toBe(true)
      expect(Number.isFinite(r.widthPct)).toBe(true)
      expect(r.widthPct).toBeGreaterThan(0)
      expect(r.leftPct + r.widthPct).toBeLessThanOrEqual(100)
    }
  })

  it('按耗时归一化，并按包含关系算层级', () => {
    const wf = waterfallLayout([
      span({
        id: 'run',
        kind: 'run',
        name: 'run',
        start: '2026-11-17T10:00:00.000Z',
        durationMs: 4000,
        status: 'ok',
      }),
      span({
        id: 'llm',
        kind: 'llm',
        name: 'gpt-4o',
        start: '2026-11-17T10:00:00.500Z',
        durationMs: 1500,
        ttftMs: 300,
      }),
      span({
        id: 'tool',
        kind: 'tool',
        name: 'read_file',
        start: '2026-11-17T10:00:02.500Z',
        durationMs: 500,
        status: 'error',
        reason: 'timeout',
      }),
    ])

    expect(wf.totalMs).toBe(4000)
    expect(wf.errors).toBe(1)
    expect(wf.rows.map((r) => r.id)).toEqual(['run', 'llm', 'tool'])

    const run = wf.rows[0]
    const llm = wf.rows[1]
    const tool = wf.rows[2]

    expect(run).toMatchObject({ leftPct: 0, widthPct: 100, depth: 0 })
    expect(llm).toMatchObject({ leftPct: 12.5, widthPct: 37.5, depth: 1 })
    expect(llm.ttftPct).toBe(20) // 300 / 1500
    expect(tool).toMatchObject({ leftPct: 62.5, widthPct: 12.5, depth: 1 })
  })

  it('顺序错乱的输入按开始时间排好（后端保证正序，但前端不依赖它）', () => {
    const wf = waterfallLayout([
      span({ id: 'b', start: '2026-11-17T10:00:00.100Z', durationMs: 100 }),
      span({ id: 'a', start: '2026-11-17T10:00:00.000Z', durationMs: 100 }),
    ])
    expect(wf.rows.map((r) => r.id)).toEqual(['a', 'b'])
    expect(wf.rows[1].leftPct).toBeCloseTo(50, 1)
  })

  it('起点非法时按 0 处理，不产出 NaN', () => {
    const wf = waterfallLayout([
      span({ id: 'x', start: 'not-a-date', durationMs: 100 }),
      span({ id: 'y', start: '2026-11-17T10:00:01.000Z', durationMs: 100 }),
    ])
    expect(wf.rows.every((r) => Number.isFinite(r.leftPct))).toBe(true)
  })
})

describe('groupSort', () => {
  const groups = [
    group('b', { calls: 10, errors: 1 }),
    group('a', { calls: 10, errors: 3 }),
    group('c', { calls: 30, errors: 0 }),
  ]

  it('默认按调用量降序，同量按 key 升序', () => {
    expect(groupSort(groups).map((g) => g.key)).toEqual(['c', 'a', 'b'])
  })

  it('可按错误数 / token / 成本排序', () => {
    expect(groupSort(groups, 'errors').map((g) => g.key)).toEqual(['a', 'b', 'c'])
    expect(
      groupSort([group('x', { inTokens: 10 }), group('y', { outTokens: 99 })], 'tokens').map(
        (g) => g.key,
      ),
    ).toEqual(['y', 'x'])
  })

  it('返回新数组，不改原顺序', () => {
    const before = groups.map((g) => g.key)
    groupSort(groups, 'errors')
    expect(groups.map((g) => g.key)).toEqual(before)
    expect(groupSort([], 'calls')).toEqual([])
  })
})

describe('resolveWindow', () => {
  const now = Date.parse('2026-11-17T12:00:00.000Z')

  it('快捷档按小时回推', () => {
    expect(resolveWindow('1h', '', '', now)).toEqual({
      from: '2026-11-17T11:00:00.000Z',
      to: '2026-11-17T12:00:00.000Z',
    })
    expect(resolveWindow('7d', '', '', now)?.from).toBe('2026-11-10T12:00:00.000Z')
  })

  it('自定义范围按输入解释，结束不晚于开始时返回 null', () => {
    expect(resolveWindow('custom', '2026-11-17T10:00', '2026-11-17T11:00', now)).not.toBeNull()
    expect(resolveWindow('custom', '2026-11-17T11:00', '2026-11-17T11:00', now)).toBeNull()
    expect(resolveWindow('custom', '', '', now)).toBeNull()
  })
})

describe('文案映射', () => {
  it('已知值与未知值都不吞掉', () => {
    expect(kindLabel('llm')).toBe('LLM')
    expect(kindLabel('weird')).toBe('weird')
    expect(kindLabel('')).toBe('—')
    expect(reasonLabel('rate_limit')).toBe('限流')
    expect(reasonLabel('brand_new')).toBe('brand_new')
    expect(reasonLabel(undefined)).toBe('—')
  })
})
