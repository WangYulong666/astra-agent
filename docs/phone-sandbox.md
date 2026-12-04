# 手机作为沙箱宿主（device provider + phone harness）

> 状态：**已实现并在 Android 14 (arm64) 模拟器上端到端跑通**。
> 选型依据与实测数据见 `docs/design/android-native-sandbox.md`。

## 一、这套东西解决什么

控制面原来只能把 agent 跑在三种地方：本机进程（local）、Apple 容器、云上 microVM（Cube）。
现在多一种：**用户自己的手机**。

约束是手机上不能随便起进程、不能随便绑端口、不能读任意路径，所以手机侧不是"再写一个 local"，
而是一个**常驻 harness，只绑一个端口**，把四件事收在同一个 HTTP 服务上：

```
       控制面 astra-server                       手机（App 内 / adb 调试）
┌──────────────────────────┐            ┌──────────────────────────────────┐
│ provider=device          │  HTTP/WS   │ astra-phone-harness              │
│  internal/sandbox/device │ ─────────► │  /v1/probe     能力探测          │
│                          │            │  /v1/machines  建/停/销毁        │
│  Exec / Pause / Kill     │            │  /v1/machines/{id}/exec          │
│  全部走一个 base URL     │            │  /v1/machines/{id}/acp  (WS)     │
└──────────────────────────┘            └───────────────┬──────────────────┘
                                                        │ 反代到 127.0.0.1:<port>
                                                ┌───────▼────────┐
                                                │ acp-proxy      │
                                                │  └ acp-shell-agent / dsh
                                                └────────────────┘
```

**只有一条通道**：控制面只知道 harness 的地址。手机内部 acp-proxy 监听哪个端口、
agent 进程怎么起，都收在 harness 里——这正好绕开 Android 的端口与后台限制。

## 二、协议（`internal/phone/protocol.go`，冻结）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/v1/probe` | 能力探测，**唯一免鉴权**的接口 |
| POST | `/v1/machines` | 建 machine（同 ID 幂等，返回 200 + 现有） |
| GET | `/v1/machines` | 列表 |
| GET | `/v1/machines/{id}` | 单个 |
| POST | `/v1/machines/{id}/pause` | 停 agent，保留 workspace |
| POST | `/v1/machines/{id}/resume` | 重启 agent（**重新挑端口**，不复用旧的） |
| DELETE | `/v1/machines/{id}` | 销毁（`?purge=1` 连 workspace 删） |
| POST | `/v1/machines/{id}/exec` | 同步执行，有超时与输出截断 |
| GET | `/v1/machines/{id}/acp` | WebSocket，反代到本机 acp-proxy |

鉴权：`Authorization: Bearer <harness-token>`，WS 也接受 `?token=`。
`-token` 为空 = 调试模式，**只允许回环来源**（手机上不能无鉴权对局域网开放）。

⚠️ **两套 token 同名不同值**，这是实现里最容易踩的坑：
- harness token：控制面 → harness
- machine token：客户端 → acp-proxy（放在 `/acp?token=`）

所以 `/acp` 通道**不走 harness 鉴权**，由 acp-proxy 自己校验；harness 先把 query 里的 token
摘出来塞进 `X-Astra-Token` 再转发（acp-proxy 两者都认，见 `cmd/acp-proxy/main.go:272`）。
第一版没做这个区分，结果一直是 401——记在这儿，别重复。

## 三、`device` provider（`internal/sandbox/device.go`）

与其它 provider 的关键差别：**不启动任何本地进程**。

| 方法 | 行为 |
|---|---|
| `Create` | `POST /v1/machines`，body 里**不带宿主路径**（`req.Workspace` 是 Mac/服务器上的路径，手机上不存在） |
| `Endpoint()` | `ws(s)://<harness>/v1/machines/{id}/acp?token=<machine token>`；scheme 跟着 DeviceURL 走 |
| `Acquire` | 404 → `ErrNotFound`；state≠running → `ErrNotRunning`（提示 Resume） |
| `Exec` | `POST /exec`，`ExecOpts` 原样映射（cmd/dir/env/stdin/timeout） |
| `Snapshot` | `ErrUnsupported`——手机上不做快照，不假装 |
| `Kill/Destroy` | `DELETE`，404 视为成功（幂等） |

错误映射：404→`ErrNotFound`；502/503→`ErrNotRunning`；其余非 2xx → 带状态码 + **响应体截断 200 字**。

**agent 命令的坑**：控制面把 `-agent shell` 解析成宿主上的绝对路径（`/Users/x/bin/acp-shell-agent`），
手机上根本没有这个文件。这事只能由设备自己判断——harness 在 Create 时检查 `argv[0]` 是否可执行，
不可执行就退回自己的 `-agent` 默认值，并写日志。否则会报一个用户永远修不了的路径错误。

## 四、怎么跑（两种形态）

### 开发/调试：adb 直连

```bash
# 1. 交叉编译（我们的代码全是纯 Go，CGO_ENABLED=0 即可）
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/phone/{astra-phone-harness,acp-proxy,acp-shell-agent} ./cmd/...

# 2. 推到设备（/data/local/tmp 可执行；正式版应放 App 私有目录）
adb push /tmp/phone/* /data/local/tmp/phone/ && adb shell chmod 755 /data/local/tmp/phone/*

# 3. 起 harness
adb shell 'cd /data/local/tmp/phone && nohup ./astra-phone-harness \
  -addr 127.0.0.1:40101 -root /data/local/tmp/phone/machines \
  -proxy ./acp-proxy -agent ./acp-shell-agent -token devtoken > harness.log 2>&1 &'

# 4. 端口转出来（相当于未来的隧道）
adb forward tcp:40101 tcp:40101

# 5. 控制面指向它
astra-server -provider device -device-url http://127.0.0.1:40101 -device-token devtoken ...
```

### 产品形态（未实现，见"边界"）

App 内嵌 harness（同一个 Go 二进制，用 gomobile/JNI 或独立进程），绑 `127.0.0.1:0`，
再由 App 用已有的 relay 隧道把端口映射到控制面。**保活三件套**按 Appine 的经验照做：
前台服务（`FOREGROUND_SERVICE_TYPE_SPECIAL_USE`）+ 动态 WakeLock + 电池优化白名单。

## 五、实测（Android 14 arm64 模拟器）

`GET /v1/probe` 的真实返回：

```json
{"os":"linux","arch":"arm64",
 "kernel":"6.1.23-android14-4-00257-...","abi":"arm64-v8a","androidApi":34,
 "root":false,"avf":false,
 "proot":{"available":false,"reason":"PATH 里没有 proot"},
 "cpus":4,"memMb":2478,
 "execDirs":[{"dir":"/data/local/tmp","ok":true},
             {"dir":"/sdcard","ok":false,"err":"fork/exec /sdcard/.astra-execprobe: permission denied"}]}
```

**`/sdcard` 那条是产品层面对「共享存储 noexec」的直接证据**，不是文档里的说法。

完整链路（控制面 → device provider → 手机 harness → agent）：

```
run → completed (1s)
ai-obs: tool | execute | ok | 10ms | tenant=<租户>
设备侧: /data/local/tmp/phone/machines/<id>/workspace/proof.txt = "phone-side-proof"
宿主 /tmp: 无同名文件
```

最后两行是「命令真的在手机上执行」的证据——只写文件不够，必须确认宿主上没有。

## 六、边界（现在没做的）

1. **App 内嵌没做**：目前是 adb 推送 + 手动起 harness，还没打进 APK、没有前台服务与保活。
2. **proot 档没接**：`Probe.Proot` 会如实上报，但还没实现「rootfs 安装 + proot 会话」这条路。
   设计已定（见设计文档），实现待做。
3. **端口发布没做**：手机里跑的服务（如 sshd 8022）还不能被外部访问。`takeListens` 那种自动桥接要等 App 侧。
4. **会话持久化**：harness 重启后 machine 表不恢复（workspace 还在，acp-proxy 需重建）。
5. **文件双向**：只能通过 exec 读写，没有 DocumentsProvider 那种宿主侧浏览。
6. **真机未验**：全是模拟器。国产 ROM 的后台存活、`/sdcard` 行为、ABI 差异都要真机。

---

# 第二轮：proot 档 / 端口发布 / App 内嵌（2026-11-30）

## 1. proot 档：手机上跑完整发行版

新增接口：

```
GET  /v1/rootfs     列出已安装发行版 + proot 可用性/版本
POST /v1/rootfs     {name, tarball|url, sha256, force} 安装（**必须给 sha256**）
```

`POST /v1/machines` 增加 `runtime` / `rootfs`：`{"runtime":"proot","rootfs":"alpine"}`。
控制面通过 `-sandbox-template proot:alpine` 传下来（复用 `CreateRequest.Template`，
不给所有 provider 长一个 device 专用参数）。

### 实测（Android 14 arm64）

```
POST /v1/rootfs  {"name":"alpine","tarball":".../alpine.tgz","sha256":"041fa34a..."}
→ {"name":"alpine","path":".../rootfs/alpine","bytes":8825364,"sha256":"041fa34a..."}

GET /v1/rootfs → prootAvailable=true, prootVersion="... 5.1.107.102"

POST /v1/machines {"id":"m-proot","runtime":"proot","rootfs":"alpine"} → 201, state=running

POST /v1/machines/m-proot/exec {"cmd":["sh","-c","cat /etc/alpine-release; id; ls /"]}
→ exit=0, stdout="3.20.3\nuid=0(root)...\nbin dev etc"
```

控制面侧同样闭环（`-sandbox-template proot:alpine` 建会话跑任务）：
工具结果 `3.20.3\n0`，ai-obs 记到 `run`+`tool` 两条 span。

### 三个必须知道的实现约束

1. **proot + loader 必须放 `nativeLibraryDir`**，不能放 `filesDir`。
   Android 10+ 的 `untrusted_app` 域对 `app_data_file` 没有 execute 权限
   （`avc: denied { execute_no_trans }`），只能执行 `apk_data_file`（即 `lib*.so`）。
   rootfs 本身是只读数据，放 filesDir 没问题。所以 harness 加了 `-proot-dir`。
2. **agent 二进制要 bind 进 guest**：`acp-proxy` 在 rootfs 里起 agent 时，宿主路径不可见
   （实测 `proot error: '/data/local/tmp/phone/acp-shell-agent' not found`）。
   harness 自动把 agent 所在目录 `-b <dir>:/.astra/bin` 并改写 argv[0]。
   ⚠️ `-b` **必须插在 guest 命令之前**——直接 append 会被当成 agent 的参数。
3. **PATH 不会被虚拟化**：proot 档必须显式给 Linux 的 PATH，否则 guest 继承
   Android 的 `/product/bin:...:/system/bin`，`ls`/`cat` 全 not found。

安装侧的防护（都有单测）：sha256 先校验后解压；tar 条目拒绝绝对路径 / `..` / NUL / fifo；
符号链接相对目标不得逃逸；借已落地符号链接写父路径也会被拒；临时目录解压后一次 `os.Rename` 原子落位；
`force` 覆盖走「旧→.old → 新→正式 → 删 .old」，任意时刻都是完整版本。

## 2. 端口发布：手机里跑的服务能被访问

```
GET    /v1/machines/{id}/ports         → {listens:[{port,pid,proc}], mappings:[...]}
POST   /v1/machines/{id}/ports         {guestPort, hostPort?} → 映射
DELETE /v1/machines/{id}/ports/{port}  → 204
```

- `listens` 从 `/proc/net/tcp{,6}` 读 LISTEN 的 socket inode，再扫 **该 machine 进程树**的
  `/proc/<pid>/fd` 把 inode 映射回 pid。实测能扫到 `acp-proxy` 自己（41299）。
- 发布只绑 **127.0.0.1**，绝不绑 `0.0.0.0`（手机上那等于对局域网开放）。
- 转发用双向 `io.Copy` + `CloseWrite()` 半关闭，避免「客户端关写 → 服务端响应被截断」。

实测：发布 guest:41299 → host:39755，从 Mac `adb forward` 后
`curl http://127.0.0.1:18081/health` → **200**；DELETE 后 204。

⚠️ 已知边界：`listens` 只覆盖**agent 进程树**。guest 里 daemonize 的进程会被 reparent 到 init，
扫不到（但发布仍可用，只要知道端口号）。

## 3. App 内嵌（`app-android`）

- `PhoneSandboxService.kt`：前台服务（`specialUse` + `PROPERTY_SPECIAL_USE_FGS_SUBTYPE`），
  从 `nativeLibraryDir` 起 harness，解析 stdout 的 `harness listening on http://127.0.0.1:PORT`
  写进 SharedPreferences，通知带「停止」。
- `PhoneSandbox.kt`：MethodChannel `astra.phone/sandbox`：`start/stop/status/probe`；
  网络调用走线程池，绝不在主线程。
- Gradle：`buildPhoneHarness` 任务用 Go 交叉编译三个二进制，同时输出到 `assets/phone/`
  与 `jniLibs/arm64-v8a/lib<name>.so`（后者才是可执行的），挂 `preBuild.dependsOn`；
  `go` 不在 PATH 时只告警不失败。`keepDebugSymbols` 防 AGP strip。
- 实测（模拟器）：装 APK → 起服务 → `adb forward` → `curl /v1/probe` 返回真实 JSON；
  `ps` 可见 `libastra_harness.so` 的 PPID 是 App。

## 4. 这轮踩到并修掉的问题（都在设备上复现过）

| 现象 | 根因 | 修法 |
|---|---|---|
| 安装 alpine 失败「拒绝条目 "./"」 | `./` 是根目录条目，被当成空路径 | 识别 `errEmptyTarPath` 并跳过 |
| `-proxy ./acp-proxy` 报 no such file | spawnProxy 把 cwd 切到 workspace | New 里统一转绝对路径 |
| proot 可用但 `--version` 失败 | Termux proot 动态链接 libtalloc | 探测时带 `LD_LIBRARY_PATH` |
| 版本显示 `_____ _____` | 取到 ASCII banner 首行 | 优先取含版本号的行 |
| `agent not found (root=...)` | agent 在宿主，guest 看不见 | 自动 `-b <dir>:/.astra/bin` |
| `-b` 被当成 agent 参数 | 追加到命令之后 | 插到 guest 命令之前 |
| `runtime` 回显为空 | create 时没写 `info.Runtime` | 补赋值 |

## 5. 仍未做

- UDP 端口、非回环暴露。
- rootfs 不还原 uid/gid/mtime/xattr（无 root 做不了）。
- 开机自启、电池优化白名单引导。
- 真机（国产 ROM 后台存活、功耗、`/sdcard` 差异）。

---

# 第三轮：多机管理（设备注册表 + 资源池 + 管理接口）

一台控制面对多台手机，需要三件事：登记设备、持续探测健康与负载、按能力挑一台。

## 1. 设备注册表（`internal/device`）

```go
type Manager interface {
    Add / Update / Remove / Get / List
    Refresh(ctx, id) (Device, error)   // 立刻探测一台
    RefreshAll(ctx) error
    Pick(ctx, PickRequest) (Device, error)   // 调度
    Close() error
}
```

- 持久化：`<DataDir>/devices.json`（**0600**，含 token；临时文件 + fsync + rename 原子替换）。
  损坏文件不 panic、不覆盖——先备份成 `.corrupt` 再当空表。**单节点语义**，多副本要换 store 表。
- 探测：`GET /v1/probe` + `GET /v1/machines` → 刷新 `Online / Running / LastSeen / Probe`。
  **连续失败 `OfflineAfter`（默认 3）次才判离线**——手机切 Wi-Fi/蜂窝时单次失败是常态，
  一次抖动就判离线会把负载全甩给剩下的设备，然后雪崩。失败时保留上次的能力快照，只换 `LastError`。
- 后台巡检默认 30s，并发上限 8；`Close()` 幂等。
- `Get/List` 返回深拷贝；`Token` 是 `json:"-"`，**任何列表接口都不会带出它**。

### Pick 的淘汰顺序（可解释性是硬要求）

按固定顺序过 7 条，**第一处不满足即返回该条原因**：
停用 → 离线 → 本轮已排除 → 不属于该租户 → 已满载（running/max）→ 标签不匹配 → proot 能力（不可用 / 未装这个 rootfs）。

全部不可用时 `ErrNoDevice` 里逐台列原因（最多 5 台）。排序是**全序**（负载少 → 余量大 → 最近见过 → ID 兜底），
同样输入必然同样结果——否则 map 迭代顺序会让排障变成玄学。

## 2. 池模式（`internal/sandbox/device_pool.go`）

`Options.DeviceURL != ""` → 单设备（行为不变）；`DeviceURL == ""` 且有 `DeviceRegistry` → 池模式。
`machineID → deviceID` 映射只是**加速缓存**，丢了就遍历所有设备的 `/v1/machines` 找回；
建 machine 失败会把该设备加进 `Exclude` 换下一台（最多 3 次），挑不到设备时**原样保留 Pick 的原因**。

### ⚠️ 一个只有 e2e 才抓得到的 bug

注册表的 `Running` 是 30s 巡检快照（**最终一致**）。刚建完一台、紧接着建第二台时快照还没刷新，
两台都显示 `0/1` → 两个会话全堆到同一台。实测复现：A:0 B:2。

修法不是「把已满的设备预排除」——那会让报错文案变成「本轮已排除」，用户看不出真正原因是满载。
正确做法是给 `PickRequest` 加 `LocalLoad map[string]int`（调用方已知的负载），
注册表用 `max(快照, 本地)` 判定容量与排序，原因文案仍然是 `已满载（1/1）`。

## 3. 管理接口与 CLI

```
GET    /v1/admin/devices                列表
POST   /v1/admin/devices                登记（tenantId 只从 principal 取，请求体传了也忽略）
GET    /v1/admin/devices/{id}
PATCH  /v1/admin/devices/{id}
DELETE /v1/admin/devices/{id}
POST   /v1/admin/devices/{id}/refresh   立刻探测
```
读用 `ActionSandboxRead`、写用 `ActionSandboxManage`（`refresh` 会真打一次探测，所以归 manage）。
租户口径与 remotedesk 一致：**不匹配一律 404**，不区分「不存在」与「不是你的」。
契约：`internal/api/openapi.yaml` 与 `openapi_test.go` 的 `codeRoutes` 两处同步（双向漂移测试会红）。

```
admin-cli device list | add --name N --url U [--token T] [--label k=v] [--max-machines N]
             | show <id> | rm <id> | refresh <id>
```
退出码：0 成功 / 1 找不到（404）/ 2 其它。
注意 `--token` 在 `device add` 上是**设备 harness 的 token**，控制面凭据走 `ASTRA_TOKEN`
（同一个 FlagSet 不能注册两个 `--token`）。

## 4. 实测（两台本地 harness 当两台设备）

```
登记 dev-A / dev-B（各 maxMachines=1）→ online=true
会话1 → completed；会话2 → completed
A:1  B:1                       ← 容量正确分散
会话3 → 500 {"error":"…没有可用设备: dev-B: 已满载（1/1）；dev-A: 已满载（1/1）"}
```
另外验过：杀掉一台后新会话故障转移；单设备模式行为不变（有回归用例）。

## 5. 没做

- 多副本控制面（注册表是单节点文件）。
- 设备能力之外的调度策略（没有地理位置、电量、成本权重）。
- Web 管理界面（目前只有 API + CLI）。
- 真机多设备联调。
