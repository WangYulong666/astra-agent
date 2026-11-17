# AI 可观测：本机采集的调用指标与链路瀑布

> 页面：管理后台 → **AI 可观测**（`#/admin/ai-observability`）。
> 面向运维和开发：怎么开、采了什么、数据在哪、出问题先看哪。
> 设计取舍见代码注释（`internal/aitelemetry/aitelemetry.go`、`internal/api/aiobs.go`）。

---

## 1. 它解决什么问题

agent 的一轮对话会串起很多次模型调用、工具调用和审批等待。出问题时，
运维通常只想知道三件事：**是不是变慢了、错在哪一类、慢在哪一步**。

已有的两条路都不够：

| 方案 | 问题 |
|---|---|
| Langfuse（隔壁「可观测」页） | 要再部署一套外部 SaaS，与「全套源码可控、可自部署」的红线冲突；没配就什么都没有 |
| Prometheus / 日志 | 指标能告警，但看不出「这一次 run 的哪一步慢」；日志里翻了半天也对不上链路 |

这一层是**不配任何外部服务也必须有**的那一层：进程启动就采，数据只落本机磁盘，
页面在站内看指标、分组和瀑布。Langfuse 仍然保留，作为外部 trace 的导出选项，
两者并存、互不替代。

**它解决的是「本地归因」**：不是替代监控告警，也不是完整的外部 trace 平台。

## 2. 采什么 / 不采什么

每一次模型调用、工具调用、一次 run、一次审批，都落成一条 **span**：

| 字段 | 说明 | 例子 |
|---|---|---|
| `kind` | span 类型 | `llm` / `tool` / `run` / `approval` |
| `name` | 模型名 / 工具名 / 终态 | `gpt-4o`、`read_file`、`completed` |
| `start` / `durationMs` | 开始时间与耗时 | `2026-11-17T10:00:00Z`、`1840` |
| `status` | 三态 | `ok` / `error` / `cancelled` |
| `reason` | 归一化错误分类 | `rate_limit` / `timeout` / `auth` / `bad_request` / `upstream` / `cancelled` / `unknown` |
| `inTokens` / `outTokens` | 用量（只有 llm 有意义） | `12034` |
| `costMicro` | 微美元整数（避免浮点累积误差） | `18400` = $0.0184 |
| `ttftMs` | 首 token 耗时（仅流式且可测） | `420` |
| `model` / `provider` | 模型与供应商 | `gpt-4o`、`openai` |
| `traceId` | run id；没有 run 时用 session id | `run_8f2c…` |
| `attrs` | **白名单**键值（工具调用 id、退出码、文件数） | `{"exitCode":"0"}` |

### 明确不采

- **prompt / completion 原文**
- **工具参数与工具返回值**
- **模型回复内容、思考过程**
- **文件内容、命令输出**
- API Key、请求头、用户输入的任何正文

原因很直接：这些数据要跟着日志落盘、还要进浏览器。一旦采了，就等于把用户的
对话内容复制到了一个没人会定期清理的目录里。`attrs` 是白名单，不是自由字典；
`errorMsg` 只保留上游错误的截断描述（最长 200 字符），通常不含业务内容。

页面上也只展示模型名、工具名、耗时、token、状态和错误分类，**没有任何
「展开看原文」的入口**——不是藏起来了，是压根没有这份数据。

## 3. 四个接口

所有接口都在 `/v1/admin/ai-obs` 下，需要 `obs:read` 权限（owner / admin 有；
member 目前没有，所以这一页只对 owner / admin 可见）。
租户隔离在 handler 里用 Principal 覆盖，绝不读 query；如果将来给 member 开了权限，
handler 还会再叠一层 `user=自己`，`?user=别人的 id` 不会生效。

| 方法与路径 | 参数 | 返回 |
|---|---|---|
| `GET /overview` | `from`、`to`、`kind` | `Summary` |
| `GET /spans` | `kind`、`status`、`model`、`tool`、`traceId`、`limit`、`from`、`to` | `{ items: Span[], count }` |
| `GET /traces/{traceID}` | `from`、`to` | `{ traceId, items: Span[], count }`（时间正序） |
| `GET /stats` | 无 | `Stats` |

约定：

- `from` / `to` 是 RFC3339；**都不传时默认最近 24 小时**。不传就返回全量会把
  内存环里几天的数据一次吐给浏览器，图也画不出来。
- `limit` 默认 500，上限 5000。
- `kind` 只能是 `llm` / `tool` / `run` / `approval`，其它值 400。
- `status` 只支持 `ok` / `error` / `cancelled`。**没有按 `reason` 过滤的参数**——
  reason 只用于分组分布，明细要按原因筛就先筛 `status=error`。
- **未接入时四个接口都回 503 + `{"error": "..."}`，不返回空数组。**
  空数组会被读成「在跑但没数据」，运维会顺着去查 agent 的毛病。

### Summary 字段

| 字段 | 类型 | 含义 |
|---|---|---|
| `from` / `to` | time | 实际生效的时间窗（缺省值已补齐） |
| `calls` / `errors` / `errorRate` | int64 / float | 调用数、失败数、失败率（0..1） |
| `inTokens` / `outTokens` / `costMicro` | int64 | 用量与成本（微美元） |
| `p50Ms` / `p95Ms` / `p99Ms` | int64 | 全部 span 的耗时分位数 |
| `ttft50Ms` / `ttft95Ms` | int64 | 仅流式 LLM 的首 token 分位数；无样本时 0 |
| `byKind` / `byModel` / `byTool` / `byTenant` / `byReason` | `Group[]` | 分组聚合 |
| `buckets` | `Bucket[]` | 时间序列，**后端已补齐空桶** |

`Group` 与 `Bucket` 的字段一致：`calls`、`errors`、`inTokens`、`outTokens`、
`costMicro`、`p50Ms`、`p95Ms`，Bucket 多一个 `start`。

分桶粒度由时间窗决定（后端 `bucketPlan`）：

| 时间窗 | 粒度 | 桶数（约） |
|---|---|---|
| ≤ 6 小时 | 5 分钟 | 72 |
| ≤ 48 小时 | 1 小时 | 25–49 |
| > 48 小时 | 1 天 | 按天 |

桶数上限 500，超过就自动放大粒度。

### Stats 字段

| 字段 | 含义 |
|---|---|
| `recorded` | 进程启动以来入队成功的 span 数 |
| `dropped` | **队列满时丢掉的 span 数**（非 0 说明在丢数据） |
| `files` / `bytes` | 落盘文件数与占用 |
| `oldest` | 现存最老一条的时间 |
| `lastError` | 最近一次写盘失败的原因（空 = 正常） |

## 4. 数据在哪

```
<dataDir>/telemetry/2026-11-17.jsonl
<dataDir>/telemetry/2026-11-17.1.jsonl   ← 超过 64MB 滚动
```

- `<dataDir>` 默认 `~/.astra/data`，所以默认路径是 `~/.astra/data/telemetry`。
- 文件名严格是 `YYYY-MM-DD[.N].jsonl`；清理只认这个形状，绝不用通配符删目录。
- **保留 14 天**，超期文件在启动/滚动时删除。
- 单文件超过 **64MB** 滚动成 `.1.jsonl`、`.2.jsonl`。
- 每行是一条 span 的 JSON；单行损坏只跳过该行，不会让查询 500。
- 内存环保留最近 **2000** 条，查询先命中内存、不足再回落到按天的 JSONL 文件。

**记录不阻塞主链路**：`Record` 只往有界队列（默认 4096）里塞，满了就丢并累加
`dropped`。宁可丢一条 span，也不能让一次模型调用卡在写盘上。

## 5. 容量估算

一条 span 大约 **300–500 字节**（字段少、没有正文）：

| 每天调用量 | 每天落盘 | 14 天累计 |
|---|---|---|
| 1 万次 | ≈ 4 MB | ≈ 56 MB |
| 10 万次 | ≈ 40 MB | ≈ 560 MB |
| 100 万次 | ≈ 400 MB | ≈ 5.6 GB |

注意「一次调用」在这里指一条 span。一轮典型对话可能产生 1 条 run +
若干条 llm/tool span，按 2–3 倍估更稳。磁盘吃紧时优先调小 `RetentionDays`，
而不是关掉采集——没有数据时排障成本更高。

## 6. 怎么用（排障顺序）

1. **先看概览**：错误率有没有跳、P95 有没有抬、成本有没有异常。
   错误率 = (`error` + `cancelled`) / 全部 span。
2. **看「按模型」**：哪个模型的错误率或 P95 明显高于其它。点行 → 明细自动带上
   该 `model` 过滤。
3. **看「按错误原因」**：`rate_limit` 是限流（配额/并发），`timeout` 是上游慢，
   `auth` 是 key 失效，`upstream` 是供应商 5xx，`bad_request` 是我们发错了。
   reason 只做分布，明细只能按状态筛：点原因行会筛到 `error`（`cancelled` 单独筛）。
4. **点 trace 看瀑布**：横向是时间轴，每行一条 span，宽度按耗时归一化，
   颜色按 kind。先找最长的那条 bar，再看它前后是谁——是模型慢、工具慢，
   还是卡在审批。LLM 条上的竖线是首 token 时刻，能区分「首 token 慢」和
   「生成慢」。
5. **回到明细**：按时间、状态、token 对一遍，确认不是统计口径的问题。

> 明细与瀑布都受当前时间窗限制。如果一条 trace 的开头落在窗口之外，
> 瀑布会只显示窗口内的部分——把范围放大再看。

## 7. 排障

| 现象 | 原因 | 怎么办 |
|---|---|---|
| 整页显示「AI 可观测未接入」，接口 503 | 当前进程的 `Telemetry` 是 nil（没接入采集器） | 确认运行的是带 `aitelemetry` 的版本；服务端启动时会自动开启，不需要配置。重启后点「重新检查」 |
| 页面空白但接口 200 | 时间窗内确实没有 span | 扩大范围（1h → 24h → 7d）；先让 agent 跑一轮 |
| `Dropped` 不为 0 | 写盘跟不上，队列满 | 在 `aitelemetry.Config` 里调大 `QueueSize`（默认 4096）；或检查磁盘是否只读/满。丢的是 span，不影响请求 |
| `lastError` 有值 | 写盘失败（权限/磁盘） | 看 `<dataDir>/telemetry` 的属主与剩余空间 |
| P95 假高 | 概览统计的是**全部 span**：审批等待、run 总时长都会计入 | 看「按模型」的 P95（只统计带 `model` 的 span），或点模型行把明细筛到该模型 |
| 成本一直是 0 | 模型定价没配，`costMicro` 只能是 0 | 在网关侧配置 pricing；没有定价时按 token 自己估算 |
| 首 token P50/P95 显示「—」 | 只统计流式且可测的 LLM；非流式调用没有 TTFT | 正常现象，不是故障 |
| 某个模型名特别长 | 展示层中间截断（32 字符），hover 看全名 | 正常现象 |

## 8. 与 Prometheus / Langfuse 的分工

| 工具 | 负责什么 | 不做什么 |
|---|---|---|
| **Prometheus** | 指标采集、长期存储、告警（错误率、QPS、延迟阈值） | 不做单条链路的下钻 |
| **Langfuse** | 外部 trace 平台：完整的输入输出、评估、协作（可选，需要部署） | 不保证本地可用；没配就没有 |
| **这一页（ai-obs）** | 本地归因：看指标、按模型/工具/原因分组、点 trace 看瀑布 | 不做告警、不做长期存储、不存内容 |

一句话：**告警看 Prometheus，外部 trace 看 Langfuse，本地「慢在哪一步」看这一页。**

## 9. 界面截图

| 截图 | 内容 |
|---|---|
| [`images/iterations/aiobs-overview-1440.png`](./images/iterations/aiobs-overview-1440.png) | 概览卡 + 趋势图（1440 宽） |
| [`images/iterations/aiobs-waterfall-1440.png`](./images/iterations/aiobs-waterfall-1440.png) | trace 瀑布弹层 |
| [`images/iterations/aiobs-unavailable-1440.png`](./images/iterations/aiobs-unavailable-1440.png) | 503 未接入态 |

截图里的接口数据都是**桩**（`Fetch.fulfillRequest` 伪造的 `/v1/admin/ai-obs/*` 响应），
用于验证布局与渲染分支；不代表任何真实环境的调用量。其中未接入态也是用桩
**模拟的 503**——当前仓库的 Go 进程尚未把 `Telemetry` 接到启动流程，所以真实接口
同样会回 503，但这次截图没有连真实服务。
