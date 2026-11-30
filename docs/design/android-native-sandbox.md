# Android 原生沙箱：跑完整 Linux 环境的选型与落地

> 结论基于 **2026-11-29 在 Android 14 (arm64) 模拟器上的实测**，不是博客转述。
> 复现命令见文末附录；无法在本机验证的部分单独标注为「未验证」。

## 一、结论先说

手机端要跑 agent 的 Linux 运行时，现实中只有三条路，且**互不替代**：

| | A. 原生 bionic | B. proot + 发行版 | C. 真虚拟机（AVF）|
|---|---|---|---|
| 是什么 | Go/静态二进制直接跑在 Android 内核上 | ptrace 拦截 syscall，把发行版 rootfs 伪装成 `/` | 用 pKVM 跑一个独立内核 + Debian |
| 需要 root | ❌ | ❌ | ❌（但需要系统权限，见下）|
| 第三方 App 能做 | ✅ 完全可控 | ✅ 实测跑通 | ❌ **API 是 `@SystemApi`，第三方 App 拿不到** |
| 启动开销 | 2.5ms/进程（实测） | 8.2ms/进程（实测，+4.6ms）| 秒级（VM 冷启；随时可暂停恢复）|
| I/O 开销 | 基线 | **写 500 小文件慢 18.7×**（实测） | 接近原生（virtio）|
| CPU 开销 | 基线 | ≈0（实测 1.0×） | 几个百分点 |
| 完整发行版（apt/glibc） | ❌ 只能用 bionic 目标包 | ✅ Debian/Alpine/Ubuntu | ✅ Debian |
| systemd / Docker | ❌ | ❌ 没有真 namespace | ✅ |
| GPU | ✅ 原生 | 有限（X11 转发/Termux:X11）| ✅ VirGL（Pixel 上已能跑 XFCE/Chromium）|
| 能否当**不可信代码**沙箱 | ❌（就是自己进程）| ❌ **ptrace 不是安全边界** | ✅ 硬件隔离 |

**选型结论：三档并存，按信任等级路由。**

- **不可信代码**（客户自传算法）→ 云 CubeSandbox（已有）；
- **完整 Linux 开发环境**（apt 装包、编译、跑 Python/Node 生态）→ proot，但只允许 trusted；
- **手机端最常跑的 agent 工具**（我们的 Go 二进制、shell、小脚本）→ **原生 bionic，根本不进 proot**。

第三档是这轮最有价值的发现：**Go 静态二进制在 Android 上原生就能跑**（实测 `astra-cli` 直接执行成功，2.5ms 启动）。proot 只在「必须要 glibc 发行版生态」时才是必需的，不该是所有工具的默认路径。

## 二、实测数据（Android 14 arm64，Apple Silicon HVF 加速）

同一分区（`/data`，ext4）、同一 rootfs，只换执行方式：

| 场景 | 原生 | proot | 倍数 |
|---|---|---|---|
| 进程启动（`true`，20 次均值） | 3.6ms | 8.2ms | 2.3× |
| 写 500 个小文件 | 8ms | 150ms | **18.7×** |
| CPU 10 万次算术循环 | 115ms | 107ms | 1.0× |
| `find /usr -type f`（全量 stat） | 7ms | 16ms | 2.3× |
| Go 二进制启动（含 proot+sh 壳） | 2.5ms | 25.4ms | **10×** |

怎么读这张表：

- **CPU 密集几乎零损耗**——proot 只在 syscall 边界插手，纯计算不碰它。所以「跑算法、算模型」不被 proot 拖累。
- **I/O 密集是灾难**（18.7×）。`npm install` / `pip install` / `cargo build` / `git clone` 这类「几万个小文件」的操作会非常难受。这不是调参能解决的，是 ptrace 拦截每个 `open/stat/write` 的固有代价。
- **每次进程启动 +5ms**。agent 一次工具调用开一个进程，100 次调用多 0.5 秒——可接受，但别在循环里疯狂 fork。
- 博客里说的「慢 30–50%」是 CPU 视角；**按 I/O 视角看是数量级的差距**，这是选型时最容易踩的判断错误。

## 三、三个方案的硬边界

### C. AVF / Android 内置 Linux 终端：能力最强，但第三方 App 拿不到

现状（截至 2026-11）：

- Android 15 QPR2 引入「Linux 终端」；Android 16 铺开；**Android 17 QPR1** 加了显示分辨率（Full/Half/Quarter）、内存上限、屏幕常亮、字号、`ttyd`/`virtio-console` 切换。
- 跑的是**改过的 Debian**，非受保护 VM，默认 1GB 内存（可调，有实测 10.6GB 的机型）。
- 已支持图形：Pixel 上能跑 XFCE、Chromium、GIMP，走 **VirGL**（OpenGL 转发到宿主）。能 systemd、能 Docker。
- 硬件：Pixel 6+（Tensor）、部分三星 Exynos、骁龙 8 Elite Gen 6（红魔 12 Pro 实测）；Android 16 起 AVF 对新机型是强制项，但**厂商可以砍**（三星一度禁用）。

**决定性约束**（这不是猜测，是 AOSP 文档原文）：

> The API classes are all in the `android.system.virtualmachine` package. All of these APIs … are all `@SystemApi` and require the restricted `android.permission.MANAGE_VIRTUAL_MACHINE` permission, **so they are not available to third party apps**. In Android 14 the permission was available only to privileged apps; in Android 15 it is available to all preinstalled apps. On both versions it can also be granted to other apps via `adb shell pm grant` for development purposes.

翻译成人话：**我们作为普通 APK，不能自己起 AVF 虚拟机。** 可行形态只有三种：

1. **预装应用**（跟 OEM/定制机合作）——那时能拿 `MANAGE_VIRTUAL_MACHINE`，可以直接用 Microdroid 跑自己的 payload（`setPayloadBinaryName`）。
2. **开发/内测**：`adb shell pm grant <pkg> android.permission.MANAGE_VIRTUAL_MACHINE`，只适合我们自己的测试机。
3. **借用系统那个「终端」App**：只能引导用户去开发者选项打开、自己去用。**没有稳定 API 让我们驱动它**（App 是 WebView 连 VM 里的 ttyd，属实现细节，不该依赖）。

所以「Android 16 原生支持 Linux 了，我们直接调」这条路**不通**。它对我们最大的价值是：**用户自己可以有一段完整 Debian**，我们可以做「检测 + 引导 + 把任务交给人」。

### B. proot：能用，但不是安全沙箱

实测已证明可行（详见第五节）。边界必须写清楚：

- **没有 namespace、没有 cgroup、没有独立 PID 空间**：`ps` 能看到整个 Android 的进程（实测确认）。
- **没有真 root**：`chown/chmod` 返回成功是伪造的；碰内核、加载模块、改硬件状态一律不行。
- **ptrace 不是安全边界**：guest 里的进程能反向逃逸（它本来就在宿主内核上，且与被追踪进程同 uid）。**绝不能让不可信代码进 proot**。它的正确定位是「能力边界」而不是「信任边界」。
- **Android 的 seccomp 会挡掉一部分 syscall**（`unshare`、`mount`、部分 `clone` 标志），proot 靠拦截至多绕过去，绕不过去的就是不支持——所以 Docker 起不来。

### 其余方案（都不可用于产品）

| 方案 | 为什么不行 |
|---|---|
| chroot / Linux Deploy | 需要 root |
| LXC / Docker / **Droidspaces-OSS**（近期热门的 ~400KB 容器运行时）| 需要 root + 内核 namespace；能力接近 AVF 但门槛是 root |
| QEMU TCG（无 KVM）| 指令翻译，慢到不可用 |
| Waydroid / Anbox | 方向相反（Linux 上跑 Android）|

## 四、「完整 Linux 系统环境」到底指什么

这个词容易被当成一个东西，实际是三种不同承诺，对应能力完全不同：

| 诉求 | proot | AVF | 云沙箱 |
|---|---|---|---|
| `apt install`、glibc 生态、编译 | ✅ | ✅ | ✅ |
| systemd 管服务、开机自启 | ❌ | ✅ | ✅ |
| Docker / 容器 | ❌ | ✅ | ✅ |
| 独立内核、内核模块 | ❌ | ⚠️ 独立内核但非特权 | ✅（云） |
| 与本机文件互通 | ✅ 直接 bind | ⚠️ 需显式共享 | ❌ 需上传下载 |

如果产品话术里承诺的是「手机上就是一个完整 Debian」，**proot 给不了 systemd 和 Docker**，这点必须提前和用户讲清楚，否则就是过度承诺。

## 五、手机端沙箱落地设计

### 5.1 三档路由

```
trust_level=untrusted  ──► 云 CubeSandbox（已有，KVM microVM）
                        └─► 设备支持 + 我们是预装应用时，可用 AVF 本地跑（未来）

trust_level=trusted ──┬─► L0 bionic 原生：Go/静态二进制、shell、小脚本
                      └─► L1 proot：需要 apt/glibc 时，按需装发行版
```

路由依据（不靠猜）：
1. 设备能力探测：`FEATURE_VIRTUALIZATION_FRAMEWORK` + `getCapabilities()`（能否 protected/non-protected）+ 是否持有 `MANAGE_VIRTUAL_MACHINE`；
2. 工具需求：要 `apt`/glibc → 只能 L1 或云；纯 Go/shell → L0；
3. 信任等级：来自 agent 策略，不由模型决定。

### 5.2 手机侧组件（Flutter + Kotlin）

```
Flutter (astra_mobile)
  └─ MethodChannel: sandbox.*
       ├─ SandboxManager (Kotlin)
       │    ├─ CapabilityProbe      设备能力 & 权限探测
       │    ├─ RootfsInstaller      下载/校验/解压到 filesDir（关键：App 自己解压）
       │    ├─ ProotSession         进程生命周期 + 输出流 + 退出码
       │    └─ ForegroundService    防 Phantom Process Killer
       └─ assets/                     proot + loader + libtalloc + 各发行版 tar
```

与控制面（Go）的连接复用刚做好的 relay 隧道：手机作为一个 device 主动出站，控制面按 `ASTRA_RELAY_DEVICE` 找到它。**不需要手机有公网 IP**。

### 5.3 实现要点（全部来自这次实测踩到的坑）

1. **rootfs 必须由 App 自己解压**。
   我用 root 解压后再 chown，跑不起来：文件属主 root、SELinux 上下文是 `app_data_file:s0`（**缺 categories**），app 域带 categories → MLS 检查失败 → `Permission denied`。
   正确做法：tar 包随 APK 或首次下载，**在 app 进程里解压到 `filesDir`**，属主和上下文自动正确。
2. **二进制只能放 `nativeLibraryDir`（这一条我一开始判断错了，已更正）**。
   - `/sdcard` 不可执行（实测 `can't execute: Permission denied`）——这条一直成立。
   - **`filesDir`（`app_data_file`）在真实 App 域里也不可执行**：实测
     `avc: denied { execute_no_trans } ... scontext=u:r:untrusted_app ... tcontext=u:object_r:app_data_file`，
     `ProcessBuilder` 直接 `error=13, Permission denied`。
   - **之前的「App 私有目录可以 exec」是假阳性**：那次是用 `run-as` 测的，域是 `runas_app`，
     它对 `app_data_file` 有 execute 权限；真实 App 是 `untrusted_app`，没有。
   - 正解：ELF 打成 `lib/arm64-v8a/lib<name>.so`，运行时用 `nativeLibraryDir` 里的路径
     （`apk_data_file` 允许 exec）。需要 `android:extractNativeLibs="true"` + `useLegacyPackaging=true`，
     并用 `keepDebugSymbols` 防止 AGP 把 Go 二进制当动态库 strip。
   - 推论：**rootfs 可以放 filesDir（只读数据），但 proot 与 loader 必须放 nativeLibraryDir**，
     所以 harness 的 proot 目录要用 `-proot-dir` 显式指过去（默认 `<Root>/proot` 只适合 adb 调试）。
3. **proot 的 loader 路径要显式给**。
   Termux 版 proot 默认找 `<自身>/../libexec/proot/loader`，脱离 Termux 目录结构就会 `execve("/bin/sh"): No such file or directory`。用 `PROOT_LOADER` 显式指定。
4. **PATH 不会被虚拟化**。
   实测 guest 里继承了 Android 的 `PATH`（`/product/bin:...:/system/bin`），导致 `ls`/`cat` 全部 not found。必须显式 `export PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin`。
5. **`PROOT_TMP_DIR` 要给**，否则 f2fs 探测会往 `/data/data/com.termux/...` 写，非 Termux 环境必失败。
6. **`-0` 只是假 root**，别指望 `chown`/`chmod` 真生效，也别指望 `systemctl`/`dockerd`。
7. **Phantom Process Killer**（Android 12+）会杀掉孤立的 tracer 进程 → proot 会话必须挂在**前台服务**上，并申请通知权限。这是「跑长任务不被系统杀」的关键。
8. **进程启动成本 +5ms**：工具调用密集时别每次 `proot` 重新启动，长驻一个 shell 会话复用。
9. **I/O 是瓶颈**：`apk add` / `npm install` 建议在 Wi-Fi + 充电时做，且给用户进度与超时提示；不要在冷启动路径上解压大包。
10. **多 ABI**：`arm64-v8a` 是主力；`armeabi-v7a` 若要支持需另一套 proot + rootfs（体积翻倍）。建议只做 arm64，用 `abiFilters` 限制。

### 5.4 与现有 Go 沙箱接口对接

`internal/sandbox` 已有 `Create / Acquire / Destroy / List` 四动作、三种实现（local / applecontainer / cube）。手机端新增 **`device` 实现**：控制面不直接执行进程，而是把「在手机上跑这段命令」下发给设备侧的沙箱服务，走已有的 device 隧道；能力声明里加 `FSWrite: true, Exec: true, Isolation: "process"`（首版如实标注，不夸大成 VM 级）。

`AgentSpec.SelfSandbox` 的教训继续适用：**设备侧如果自己已经做了隔离（AVF/proot），控制面不要再叠一层**（macOS 上就踩过 sandbox 不能嵌套）。

## 六、许可证与分发（必须提前定）

| 组件 | 许可 | 对我们的含义 |
|---|---|---|
| proot（Termux 版）| **GPL-2.0** | 独立进程调用属「聚合」，可以随 APK 分发，但要随包提供其源码/获取方式与许可证文本 |
| proot-distro | GPL-3.0 | 只是脚本，可自己重写，避免引入 |
| Alpine rootfs | 混合（多为 MIT/BSD/GPL）| 需保留各包许可文件 |
| Termux 仓库 | 各包各自许可 | 不要整体搬，按需取 |
| AVF / Microdroid | Apache-2.0 | 与红线一致 |

红线提醒：**AGPL 一律不作内核组件**这条不变；proot 是 GPL-2.0 **且以独立进程方式调用**，不传染我们的代码，但「分发二进制」这件事本身要合规（附许可证 + 源码获取途径）。如果法务不接受 GPL 二进制进包，退路是**首次启动时由用户确认后下载**（不随包分发），或自研 ptrace 引擎（成本高，不建议现在做）。

## 七、分期计划

| 期 | 内容 | 能否本机验证 |
|---|---|---|
| P0 | 能力探测（AVF/root/proot 可用性）+ 设置页展示设备档位 | ✅ 模拟器 |
| P1 | L0：Go/shell 原生执行（最快路径，覆盖 80% 工具）| ✅ 模拟器 |
| P2 | L1：proot + Alpine（首装 ~5MB，Ubuntu 可选 ~30MB）+ 会话管理 + 前台服务 | ✅ 模拟器（本次已验证核心链路）|
| P3 | 与控制面联调：手机作为 device 出站，任务下发/回传 | ✅ 本机可做 |
| P4 | AVF：仅预装/受管设备形态；先做检测与引导，不做自建 VM | ❌ 需真机 + 系统权限 |

## 八、未验证项（别当成已验证）

1. **真机没测**：全是模拟器（Android 14 arm64）。OEM 差异（三星砍 AVF、国产 ROM 限制后台/自启）未知。
2. **未测长时运行**：Phantom Process Killer 的真实行为、息屏后是否被杀、前台服务在国产 ROM 上的存活率——都要真机。
3. **未测 AVF**：模拟器不带 pKVM/Google 的 Terminal，`pm list features` 里也没有 virtualization。上面关于 AVF 的判断全部来自 AOSP 文档与公开报道，属**文档级结论**。
4. **未测 glibc 发行版的重负载**：`apt install` 因模拟器网络不稳没跑通（nodejs 装失败），只验证了 Alpine 基础系统 + Go 二进制。Debian 的可用性按理论可行推断。
5. **未测功耗与发热**：这是手机端最容易被用户投诉的点，必须真机测。

## 附录：复现步骤（本次实测）

```bash
# 1. 起模拟器（arm64，HVF 加速）
$ANDROID_HOME/emulator/emulator -avd dsh_test_arm64 -no-window -no-audio -gpu swiftshader_indirect

# 2. 取 Termux 的 proot（bionic 目标，非 glibc）
curl -sS -o packages.gz https://packages.termux.dev/apt/termux-main/dists/stable/main/binary-aarch64/Packages.gz
# 依 Packages 索引取 proot / libtalloc / libandroid-shmem 三个 deb，解 data.tar.xz

# 3. 推入并解 alpine rootfs（root 下解压后可跑；生产环境应由 App 自己解）
adb root && adb shell 'mkdir -p /data/local/tmp/rootfs && tar xzf /data/local/tmp/alpine.tgz -C /data/local/tmp/rootfs'

# 4. 运行（关键三个环境变量）
export LD_LIBRARY_PATH=.../usr/lib
export PROOT_LOADER=.../usr/libexec/proot/loader
export PROOT_TMP_DIR=.../tmp
proot -r .../rootfs -0 -w / -b /dev -b /proc -b /sys /bin/sh -c \
  'export PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin; cat /etc/alpine-release; id'

# 5. App 沙箱内验证（真实形态）
adb shell 'run-as <debuggable-pkg> sh files/pt/run.sh'
```

实测环境：Android 14（SDK 34）、`arm64-v8a`、Apple Silicon 模拟器；App 沙箱验证用 `com.dshminis.app`（targetSdk 34），另有 `local.astra.astra_mobile`（targetSdk 36）。

---

# 补充：Appine（2026-11-30 实机验证）

> 起因：用户问「appine 这个方案呢」。下面不是转述媒体稿，是**装到 Android 14 arm64 模拟器上跑出来的**。

## 一、它是什么

[github.com/mthli/appine](https://github.com/mthli/appine)，Rust 写，**AGPL-3.0**，288 star，2026-11-03 建仓、11-30 仍日更（1051 commits，v1.2.0）。

机制和 proot 完全不同，也不是虚拟机：

- **ARM64 → ARM64 二进制翻译/ JIT**，翻不了的指令用解释器兜底；
- **用户态内核**（Rust）处理 Linux syscall —— 所以不需要 root、不需要 ptrace 拦全部调用；
- 自造 `uname -r` → `6.1.0-appine`；
- 终端用 Ghostty 的 `libghostty-vt`；
- 引擎打成一个 **10.3MB 的 `lib/arm64-v8a/libappine.so`**，官方明说可以嵌进别人的 App 当 Linux Runtime；
- 随包带 Alpine 3.24 的一批 `.apk`（bash / bubblewrap / ncurses…），所以首启不需要联网。

## 二、实测（Android 14 arm64 模拟器，同机同镜像）

| 项 | 结果 |
|---|---|
| 安装包 | 19.3MB，822 个文件，`targetSdk 37`，仅 `arm64-v8a` |
| 启动 | 装上点开**直接进 `root@localhost:~#`**，无向导、无下载 |
| `apk --version` | `apk-tools 3.0.8-r0, compiled for aarch64` ✅ |
| `apk add bash` | `OK: 19.0 MiB in 31 packages` ✅（走包内自带 assets，秒装） |
| `uname -a` | `Linux localhost 6.1.0-appine #1 SMP PREEMPT appine aarch64` |
| `python3` / `gcc` | 默认没装（需 `apk add`），属正常 |
| **进程启动（10 次 `/bin/true`）** | **8ms / 10 次 = 0.8ms/次** |

把它和上一轮的两个数字放一起看：

| 场景 | 原生 Android | proot | Appine |
|---|---|---|---|
| 进程启动 | 3.6ms | 8.2ms | **0.8ms** |
| 写 500×1KB | 8ms | 150ms | 3ms（⚠️ 口径不同，见下）|

**这两行"Appine 更快"要打折看**：

- 0.8ms 的"进程"**不是真进程**——它在同一个 Android 进程里模拟出来的，没有真正的 fork/exec。快是必然的，代价是：**没法单独 kill 一个 guest 进程、一个 guest 崩了可能带走整个运行时、权限谈不上分离**。
- 3ms 的写测试口径不对等：proot 那组是 500 个不同的真实文件落在 ext4 上（有元数据开销），Appine 这组是同一个文件的 500 次 1KB 写，且很可能落在它自己的 COW/内存层。**不能据此说 Appine 的 I/O 比 proot 快 50 倍**。真实安装包的速度看 `apk add`（本地包秒装，联网包未测）。

## 三、和 proot 的取舍

| | proot | Appine |
|---|---|---|
| 真实进程 | ✅ 是（真 fork/exec） | ❌ 用户态模拟 |
| CPU 开销 | ≈0（实测 1.0×） | 官方目标 3–5×；第三方实测 gzip 2.21×、sqlite 3.34×、gcc 3.34× |
| I/O 开销 | **18.7×**（小文件） | 无 ptrace 陷阱，但全量走自己的 VFS |
| 进程启动 | +4.6ms | 0.8ms（模拟） |
| 包管理 | ✅ apk/apt | ✅ apk/apt |
| Docker | ❌ | ⚠️ 官方称「namespace 模拟」能跑，**不是真内核 namespace** |
| X11/桌面 | 有限（X11 转发） | ❌ 只到终端 + Kitty 图 + Vulkan 计算 |
| systemd | ❌ | ❌ |
| 成熟度 | 十年老工具 | **4 周，syscall 覆盖仍在补** |
| 许可证 | GPL-2.0（独立进程，聚合可接受） | **AGPL-3.0** |

一句话：**Appine 的架构比 proot 先进（没有每个 syscall 的 trap 往返），CPU 上更贵、I/O 上更便宜，进程模型更"假"。**

## 四、对我们：许可证是硬墙

`BSL / RSALv2 / SSPL / AGPL 一律不作平台内核组件`是我们自己定的红线，Appine 正好是 **AGPL-3.0-or-later**。

- **嵌 `libappine.so`** = 链接 → 我们的 App 必须整体 AGPL 开源。**不可行。**
- **随 APK 分发它的二进制让我们自己调** = 分发 AGPL 代码，同样要开源我们这边与之结合的部分。**不可行。**
- **把它作为「用户自己装的运行时」，我们通过 SSH 去驱动** = 只是网络协议交互，**不传染**。✅ 这是唯一干净的接法（它官方支持 `sshd -p 8022`，有实测）。

另外两个不该忽略的点：

1. **成熟度**：4 周、288 star、syscall 覆盖在补、GPU 只在 Galaxy S23 验过、作者自己在设计文档里写"真机验证尚未完成"。拿它当生产沙箱底座，等于把交付押在一个人的日更上。
2. **实测还看到 SELinux 拒绝**：`avc: denied { ioctl } ... ioctlcmd=0x660b` 打在它自己的 `rootfs/objects/` 上（permissive=0，被真拒）。功能上它做了兜底，但能看到"早期项目在跟 Android 平台规则打架"的痕迹。

## 五、结论与建议

1. **不作平台内核组件**（AGPL + 早期）。这条不给讨论空间，撞的是我们自己写的红线。
2. **值得做的接法**：把 Appine 列为**「外部运行时」后端**——用户在手机上自己装 Appine（或任何带 sshd 的 Linux 环境），我们在设置里填 `host:port` + 凭据，任务通过 SSH 下发。零 AGPL 代码进我们的二进制，还能立刻覆盖"用户就想用 Appine"的人群。
3. **架构上可以借它的思路**：如果将来真要自研手机端运行时，方向是"用户态内核 + 二进制翻译"而不是 ptrace。但那是另一个量级的投入，现在不碰。
4. **如果一定要内嵌**：唯一干净的路是找作者谈**双许可**（这种项目通常愿意谈，尤其国内作者），谈成再评估。在此之前别把 Appine 写进技术方案的关键路径。

## 六、本次未验证

- 联网 `apk add`（模拟器网络不稳，只用到了包内自带 assets）
- Docker / bubblewrap 的实际行为
- 真机（骁龙/天玑）上的性能与功耗
- `libappine.so` 的嵌入接口（README 未公开 JNI/FFI 契约，只有 `appine-run` CLI 宿主作参照）

---

# 补充二：Appine 的 mobile harness 是怎么搭的（读源码）

> 方法：拉 `git/trees?recursive=1` 全量文件树 + 逐个取 `Native.kt` / `TerminalService.kt` /
> `Rootfs.kt` / AndroidManifest。**只读结构与接口，没有复制任何代码**（AGPL-3.0，见上节）。

先澄清一个命名：仓库里的 `harness`（`.agents/maps/harness.md`）指的是**测试/基准那一层**
（`appine-bench`、LTP、`tests/diff` 差分、功耗 crash 测试、CI）。你说的「mobile harness」
其实是 **Android 宿主层**：`hosts/android` + `android/app`。

## 一、核心思想：guest 内核是库，不是子进程

`libappine.so` 通过 JNI 暴露一个 **machine 句柄**，App 侧拿它当「一台机器」来操作。
关键接口（`Native.kt`，347 行）分五组：

| 组 | 接口 | 说明 |
|---|---|---|
| 生命周期 | `start(store, tier, gpu) → machine`、`boot(machine)`、`shutdown`、`stop` | `tier`：0 解释器 / 1 DBT；`boot` 走 guest 的 `/etc/inittab`（OpenRC），**阻塞**到 sysinit 完成 |
| 控制台 | `openConsole(rows, cols) → id`、`spawn(machine, console, prog, argv, envp) → pid`、`read` / `write` / `resize` / `closeConsole`、`waitFor(pid) → exit`、`consoleCwd` | 控制台是**进程内 PTY**；`closeConsole` 给 session leader 发 SIGHUP；`consoleCwd` 供「恢复标签页」回到原目录 |
| 文件系统 | `importRootfs(store, tarball)`、`syncRootfs`、`withStore` + `storeWrite/ReadFile`、`browse*`（stat/list/open/import/create/remove/rename/move/sniff/search）、`takeChangedDirs` | store 是**内容寻址**的（`objects/` + `meta.db`，实测在 `files/rootfs/` 下看到）；`browse*` 直接支撑系统「文件」App 的 DocumentsProvider |
| 网络 | `takeListens(machine)`、`portMappings(machine)`、`setRoutes` | 把 guest 里的监听**桥到手机端口**——这才是 `sshd -p 8022` 能被电脑连上的原因 |
| 可观测 | `takeKills`、`bklStall`、`processes`、`guestCpuTime`、`trimMemory`、`takePower` | 谁被 bug/OOM 杀了、内核锁持有多久、guest CPU 时间——**排障口径做进了 API** |

设计上值得抄的就一条：**没有「exec 一个命令看看输出」这种土接口**，全是显式的资源与生命周期。
`Native.kt` 的注释甚至写清了「`stop` 之后继续调用是安全的：读返回 -1、`waitFor` 返回 -9、
开控制台抛异常」，把句柄失效的语义钉死在契约里。

## 二、服务层：一个 worker 线程 + 三种保活

`TerminalService.kt`（1667 行）是真正托住这条命的地方：

- **前台服务**：`startForeground(..., FOREGROUND_SERVICE_TYPE_SPECIAL_USE)`；清单里同时要
  `FOREGROUND_SERVICE`、`POST_NOTIFICATIONS`、`WAKE_LOCK`、`REQUEST_IGNORE_BATTERY_OPTIMIZATIONS`。
- **单线程执行器**：`Executors.newSingleThreadExecutor { Thread(it, "appine-worker") }`。
  所有阻塞 JNI（`read`/`write`/`waitFor`/`boot`/`shutdown`）只能在它上面跑——JNI 是同步阻塞的，
  UI 线程一旦碰就 ANR。
- **WakeLock 动态决策**：`ServiceLifecycle.wantsWakeLock(policy, machine, switching, isBusy)`——
  不是一直锁，按当前有没有活干、跑什么策略来定。配 `BatteryOptimization` 引导用户加白名单。
- **内存**：Android 14 起「有前台服务的进程」不再收到 `onTrimMemory` 的 `RUNNING_*`，
  他为此自己补了 `BackgroundImageTrim` + `trimWhenHidden`（`trimMemory` 会丢掉可重建的
  翻译缓存并提交延迟写事务）。

## 三、几个容易被忽略但很关键的设计

1. **GPU 单独进程**：`GpuService` 用 `android:process=":venus"`——Vulkan/Venus 渲染器崩了不带走主服务。
2. **rootfs 原子安装**：`importRootfs` 进临时 store → `syncRootfs` 落盘 → 加锁 rename 到位。
   配 `Rootfs.access` 读写锁：装的时候挡读，DocumentsProvider 读的时候挡装。
3. **端口桥接是显式 API**：`takeListens` 返回「guest 端口 / 宿主端口 / 绑定 IP / 进程名」，
   不是靠猜。这一条直接决定「手机能不能当一台能被访问的 Linux 机器」。
4. **watchdog 三件套**：`takeKills`（bug/oom 及其 cgroup 用量）、`bklStall`（内核锁超时，
   不占 BKL 以便主线程能查）、`takePower`（guest 里的 `reboot`/`poweroff` 请求）。
   没有它们，用户只会看到「卡住 / 被杀」而永远查不出原因。
5. **句柄失效语义写进注释**，而不是靠调用方自觉。

## 四、对我们的取舍

**能抄的只有结构，不能抄代码**（AGPL-3.0）。而且我们不该照搬 JNI 这条线：

| 维度 | Appine | 我们该怎么做 |
|---|---|---|
| 宿主接口 | JNI + machine 句柄（C ABI 直连） | **本地 HTTP/Unix socket + 会话句柄**，因为控制面是 Go、App 是 Flutter，跨语言走 RPC 比 JNI 干净 |
| 进程模型 | 用户态模拟进程 | 首版用**真进程**（proot 或原生），避免"一个崩全崩" |
| 文件系统 | 内容寻址 store + DocumentsProvider | 先做普通目录 + 显式导入导出，别一上来做 CAS |
| 端口 | `takeListens` 自动桥接 | 必须做——否则"手机上跑服务"没意义 |
| 保活 | 前台服务 + 动态 WakeLock + 白名单 | **照抄这套**（这是 Android 平台事实，不是他的发明） |
| 可观测 | `takeKills`/`bklStall` | 我们需要等价物，而且**正好能接到刚做的 AI 可观测**（tool span 里带 exit code / oom 原因） |

一句话：**他的 mobile harness 是「把内核当库 + 一套显式资源契约 + 三种保活」**。
结构值得学，代码不能用，进程模型我们反而要做得比他"真"。

---

# 决策：在「不传染 + 兼容 Linux 生态 + 免 root」三条约束下的选型

> 约束由用户明确给出（2026-11-30）。许可证均以下载 LICENSE 原文核实，非二手转述。

## 一、候选打分

| 方案 | 许可证（核实） | 不传染 | Linux 生态 | 免 root | 结论 |
|---|---|---|---|---|---|
| **proot**（`termux/proot`） | **GPL-2.0**（STMicroelectronics，COPYING） | ✅ 独立进程=聚合，不构成衍生作品 | ★★★★★ apt/apk/glibc 全通 | ✅ | **选为主力「重档」** |
| proot-distro | **GPL-3.0** | ⚠️ 脚本也受 GPL-3 | —（只是安装器） | ✅ | **不用，自己写安装器** |
| Appine | **AGPL-3.0** | ❌ 链接即传染 | ★★★★ | ✅ | 只能做「外部运行时」 |
| Droidspaces-OSS | **GPL-3.0** | ❌ | ★★★★★（真 namespace） | ❌ 需 root | 排除 |
| chroot / LXC / Docker | — | — | ★★★★★ | ❌ 需 root | 排除 |
| QEMU TCG | GPL-2.0 | ✅ 聚合 | ★★★★ | ✅ | 慢到不可用，排除 |
| Termux 原生 bionic 包 | 各包许可（多 MIT/BSD） | ✅ 干净 | ★★ 无 apt/glibc | ✅ | **选为「快档」** |
| AVF / Microdroid | **Apache-2.0** | ✅ | ★★★★★ 真内核 | ✅ | 仅预装形态可用（API 系统级） |
| CubeSandbox | **Apache-2.0**（LICENSE 已核实） | ✅ | ★★★★★ | ✅ | **选为「不可信档」** |

**没有 GPL-free 的 proot 等价物**：`proot-rs` 是 GPL-3.0，`fakechroot` 是 LGPL 但要走 glibc
`LD_PRELOAD`（Android bionic 上用不了），`bubblewrap` 是 LGPL 但依赖 unprivileged user
namespace（Android 内核关了）。所以「又免 root、又兼容发行版、又零 GPL」在现成方案里不存在。

## 二、结论：三档并存，proot 只做「重档」

```
untrusted ──────────────► 云 CubeSandbox（Apache-2.0，KVM microVM）
trusted + 要 apt/glibc ─► proot + Alpine（Debian 可选），**按需开启，不是默认**
trusted + 常规工具 ────► 原生 bionic（Go 静态二进制/shell 直接跑，2.5ms 启动）
需要「用户自带的完整 Linux」─► 外部运行时（SSH 到 Appine/Termux/任意盒）
```

依据（本仓实测）：proot 的 CPU 开销 ≈1.0×，但**小文件 I/O 18.7×**。所以凡是 `npm install`
`pip install` `cargo build` 这类工作，不该在手机上硬扛——产品上给两条替代路径：
① 用云沙箱装依赖；② 电脑上装好再同步 rootfs。

Alpine 优先（约 5MB、apk 快），Debian 作为可选下载（兼容性最好但 30MB+、I/O 更重）。

## 三、「不传染」实际要求我们做什么

1. **proot 以独立可执行文件调用**（fork/exec），不静态链接、不改源码、不把它编进
   `libappine`-式的 `.so` 里 → 属「聚合」，我们的 Go/Kotlin 代码不必开源。
2. 分发时必须：附 **GPL-2.0 全文** + 提供 **proot 对应版本源码**（或书面 offer / 可访问链接），
   并在设置页「开源许可」里列出（Appine 有同款页面，可参照格式，别参照代码）。
3. **不要**引入 proot-distro（GPL-3.0）：发行版下载/校验/解压自己写，几十行的事。
4. rootfs 内各包各自许可，保留 `/usr/share/licenses`、Debian 的 `/usr/share/doc/*/copyright`。
5. 若法务的口径是「APK 里不能出现任何 GPL 二进制」：
   - 退路 A：首次使用时下载 proot（仍在分发，只是不在包内；义务不变）；
   - 退路 B：检测用户已装的 Termux/Appine 并**借用其 runtime**（零分发，但产品上等于「依赖用户先装」）。
