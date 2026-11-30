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
