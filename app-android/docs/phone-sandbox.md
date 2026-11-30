# App 内嵌手机沙箱（Flutter 壳侧）

> 协议与控制面视角见仓库根的 `docs/phone-sandbox.md`。
> 本文只讲**这个 Flutter App 怎么把 harness 跑起来**。

## 一、结构

```
app-android/
├─ android/app/src/main/assets/phone/      # 构建产物：3 个 arm64 可执行文件（不进 git）
│   ├─ astra-phone-harness
│   ├─ acp-proxy
│   └─ acp-shell-agent
├─ android/app/src/main/jniLibs/arm64-v8a/ # 同一份二进制的 lib*.so 副本（不进 git，见 §二）
│   ├─ libastra_harness.so
│   ├─ libacp_proxy.so
│   └─ libacp_shell_agent.so
├─ android/app/src/main/kotlin/local/astra/astra_mobile/
│   ├─ PhoneSandboxService.kt              # 前台服务：取二进制 → 起进程 → 读端口 → 保活
│   ├─ PhoneSandbox.kt                     # MethodChannel astra.phone/sandbox
│   └─ MainActivity.kt                     # 注册 channel（与 NativeBridge 同款写法）
└─ lib/phone_sandbox.dart                  # Dart 薄封装
```

安装包里的三件套来自 `cmd/` 的 Go 源码，由 Gradle 任务 `buildPhoneHarness` 交叉编译，
**不手工拷贝**。assets 与 jniLibs 目录里只有 `.gitkeep`，二进制被 `.gitignore` 排除。

## 二、为什么同时放 assets 和 jniLibs（W^X）

第一版按「assets → filesDir → chmod 700 → exec」实现，模拟器上直接失败：

```
avc: denied { execute_no_trans } for path=".../files/phone/astra-phone-harness"
    scontext=u:r:untrusted_app ... tcontext=u:object_r:app_data_file ...
java.io.IOException: Cannot run program "...": error=13, Permission denied
```

Android 10+ 的 W^X 策略不允许 App 执行私有目录（`app_data_file`）里的文件。
系统从 APK 解压到 `nativeLibraryDir`（`lib/arm64/lib*.so`，label `apk_data_file`）的文件才允许 `execve`。
所以 `buildPhoneHarness` 每份产物出两份：

| 位置 | 用途 |
|---|---|
| `assets/phone/<name>` | 兜底路径；也是 `-root`/日志所在目录的来源说明 |
| `jniLibs/arm64-v8a/lib<name>.so` | **实际执行路径**（`android:extractNativeLibs="true"` 保证安装时解压） |

运行时优先用 `applicationInfo.nativeLibraryDir/lib*.so`，缺失时才退回 assets 解包 + chmod 700。
`packaging.jniLibs` 里 `useLegacyPackaging = true` + `keepDebugSymbols`，避免 AGP 把 Go 二进制当动态库 strip 坏。

## 三、生命周期

```
用户点「启动」（或 App 调 PhoneSandbox.start）
  → startForegroundService(ACTION_START)
  → onCreate: 建 channel `phone-sandbox`
  → onStartCommand: 立即 startForeground(占位通知)，后台线程：
       1. 优先 nativeLibraryDir/lib*.so；没有则校验并解包 assets/phone 三件套
          （缺了 → lastError=「二进制未打包」；APK lastUpdateTime 变了才整体重解，
           否则按大小比对跳过，避免每次启动覆盖 20MB）
       2. setExecutable(true, true) → 700
       3. ProcessBuilder 起 harness（-addr 127.0.0.1:0，token 从 SharedPreferences 复用）
       4. 读 stdout 第一行 `harness listening on http://127.0.0.1:PORT`
  → 拿到端口：写 SharedPreferences(phone.harness.url) + 通知改成「端口 N」
  → 进程退出：状态写 stopped、Tail 20 行写 filesDir/phone/harness.log、stopSelf
  → onDestroy：destroy()（SIGTERM，harness 会走 srv.Close()），3 秒不退 destroyForcibly()
```

进程属于 App 的 uid，App 被杀/卸载时内核一并回收，`onDestroy` 只是提前收尾，**不会留孤儿**。

停止入口有三个，都走同一条 `stopSelf → onDestroy` 路径：

- 通知上的「停止」按钮（PendingIntent 到 service，action=STOP）；
- App 里「手机沙箱 → 停止」（`stopService`）；
- 系统回收（START_STICKY 会被拉起，重新解包/起进程）。

## 四、端口发现与持久化

harness 绑 `127.0.0.1:0` 由内核分配端口，唯一可靠来源是它 stdout 的第一行：

```
harness listening on http://127.0.0.1:41234
```

Service 用正则抓这一行，写进 `SharedPreferences("astra_phone")`：

| key | 含义 |
|---|---|
| `phone.harness.url` | `http://127.0.0.1:PORT` |
| `phone.harness.state` | starting / running / stopped |
| `phone.harness.pid` | 子进程 pid |
| `phone.harness.lastError` | 上次失败原因（含进程退出码与 tail） |
| `phone.harness.token` | harness 鉴权 token（首次生成后复用，重启不换） |
| `phone.bin.stamp` | 已解包 APK 的 lastUpdateTime，避免每次启动覆盖二进制 |

Flutter 侧不缓存端口，`status()` / `probe()` 每次从原生读，App 重启后仍能拿到上次的 URL。

## 五、权限与通知

| 项 | 处理 |
|---|---|
| `FOREGROUND_SERVICE` | Manifest 静态声明 |
| `FOREGROUND_SERVICE_SPECIAL_USE` | Manifest 静态声明 |
| `POST_NOTIFICATIONS` | Manifest 声明 + API 33+ 点「启动」时运行时申请；**拒绝也继续跑**，只是没有常驻通知 |
| service 类型 | `android:foregroundServiceType="specialUse"` + `PROPERTY_SPECIAL_USE_FGS_SUBTYPE="local agent sandbox runtime"` |
| startForeground | API 34+ 带 `FOREGROUND_SERVICE_TYPE_SPECIAL_USE`；低版本用无类型重载 |
| channel | `phone-sandbox`，IMPORTANCE_LOW，不响不震 |

API 33+ 若通知权限被拒，`startForeground` 仍会成功（系统只是不展示通知），harness 不受影响。

## 六、Gradle：Go 交叉编译

`android/app/build.gradle.kts`：

```kotlin
val buildPhoneHarness = tasks.register("buildPhoneHarness") { ... }
tasks.named("preBuild") { dependsOn(buildPhoneHarness) }
```

- 逐个 `go build -trimpath -ldflags "-s -w" -o src/main/assets/phone/<name> ./cmd/<name>`，
  再复制一份到 `src/main/jniLibs/arm64-v8a/lib<name>.so`（W^X，见 §二）；
- 环境 `CGO_ENABLED=0 GOOS=android GOARCH=arm64`（`GOOS=android` 在 Go 里等价 linux，
  更贴近目标；个别 Go 版本不认时改回 `linux` 即可）；
- **找不到 go 不失败**：依次查 `PATH`、`/opt/homebrew/bin`、`/usr/local/go/bin`、`~/go/bin`；
  都没有就 `logger.warn` 并跳过，APK 照常出包，App 里会显示「二进制未打包：…」；
- Go 源码本身编译失败（exit≠0）则**明确抛 GradleException**，不会静默带旧二进制；
- 输入声明为 `cmd/` + `internal/` + `go.mod/go.sum`，Go 代码改动会触发重编；
- `defaultConfig.ndk.abiFilters = ["arm64-v8a"]`：与 Go 产物 ABI 对齐，其它 ABI 不带了。

## 七、验证（Android 14 arm64 模拟器实测）

```bash
cd app-android
flutter build apk --debug --target-platform android-arm64
adb install -r build/app/outputs/flutter-apk/app-debug.apk

# 方式 A：命令行直接起前台服务。release 里 service 是 exported=false，shell 起不了；
# debug 包用 src/debug/AndroidManifest.xml 把 exported 覆盖成 true（只影响 debug）。
adb shell am start-foreground-service -n local.astra.astra_mobile/.PhoneSandboxService

# 方式 B：App → 服务器地址页 → 「手机沙箱」→ 启动

adb logcat -d | grep -iE "PhoneSandbox|phone-harness|harness listening"

# 端口从 status/通知/logcat 里拿到后（本次实测 40929）：
adb forward tcp:40101 tcp:40929
curl -s http://127.0.0.1:40101/v1/probe
```

本次实测（Pixel/Android 14，API 34，arm64，模拟器）：

```
I PhoneSandbox: 二进制来源: nativeLibraryDir=/data/app/~~...==/lib/arm64
I PhoneSandbox: 启动 harness: .../libastra_harness.so -addr 127.0.0.1:0 -root .../files/phone                  -proxy .../libacp_proxy.so -agent .../libacp_shell_agent.so -token 4c92... -version 0.2.0
I PhoneSandbox: harness 已监听: http://127.0.0.1:40929
```

```
$ adb forward tcp:40101 tcp:40929 && curl -s http://127.0.0.1:40101/v1/probe
{"os":"android","arch":"arm64","kernel":"6.1.23-android14-4-00257-g7e35917775b8-ab9964412",
 "abi":"arm64-v8a","androidApi":34,"root":false,"avf":false,
 "proot":{"available":false,"reason":"找不到 proot：..."},
 "cpus":4,"memMb":2478,
 "execDirs":[{"dir":"/data/user/0/local.astra.astra_mobile/files/phone","ok":false,
              "err":"fork/exec .../.astra-execprobe: permission denied"}, ...],
 "workspaceRoot":"/data/user/0/local.astra.astra_mobile/files/phone",
 "warnings":["共享存储不可执行，rootfs 必须放在 App 私有目录", ...],
 "version":"0.2.0"}
```

App 内路径同样验证过：服务器地址页 → 手机沙箱 → 启动（状态变成「运行中」+ URL + pid），
探测按钮把同一段 JSON 渲染在对话框里；停止后 prefs 变成 `stopped`，`ps` 里 harness 进程消失。

> 注意 `execDirs` 全 false 是 harness 在探测「workspace 目录能否直接放可执行文件」。
> App 私有目录同样受 W^X 限制，这个结论是对的；harness 自身靠 nativeLibraryDir 运行不受影响。
> 后续如果要让 agent 在 workspace 里跑子进程，需要把 agent 也放进 nativeLibraryDir 或改走 proot/gomobile。

## 八、已知限制

1. **产物重复**：同一份二进制既进 assets 又进 jniLibs，APK 里多约 20MB。
   若确认不再需要 assets 兜底，可只保留 jniLibs（`resolveBinaries` 已有 nativeLibraryDir 分支）。
2. `-root`（workspace）仍在 filesDir，`/v1/probe` 的 `execDirs` 会如实报 false；
   agent 若要在 workspace 里 spawn 子进程仍会被 SELinux 拒，需要后续走 proot 或 gomobile。
3. 二进制只编了 arm64；x86_64 模拟器装上去会走 assets 兜底，然后被 SELinux 拒（`permission denied`）。
4. 未做开机自启与电池优化白名单引导，进程被国产 ROM 冻结时靠用户手动重启。
