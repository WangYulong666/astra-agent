package local.astra.astra_mobile

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.Build
import android.os.IBinder
import android.util.Log
import java.io.File
import java.io.FileOutputStream
import java.io.PrintWriter
import java.security.SecureRandom
import java.util.ArrayDeque
import java.util.concurrent.TimeUnit

/**
 * 把手机侧 harness（Go）作为一个子进程常驻在 App 里。
 *
 * 生命周期：
 *   startForegroundService → onCreate → 前台化 → 后台线程解包二进制 → ProcessBuilder 起进程
 *   → 读 stdout 拿到真实端口并持久化 → 进程退出时写 stopped + 日志 → stopSelf。
 *
 * 关键约束（Android 侧）：
 * - API 34+ 必须显式声明前台服务类型，这里用 specialUse（本地 agent 运行时，非系统预置类别）；
 * - 进程属于 App 的 uid，随 App 被杀/卸载一起回收，不会留孤儿；
 * - 二进制放 filesDir 并 chmod 700，只给本 App 执行。
 *
 * 状态全部写进 SharedPreferences（[PREFS]），Flutter 侧通过 [PhoneSandbox] 读，
 * 不依赖进程内内存，App 重建后也能拿到上次的结果。
 */
class PhoneSandboxService : Service() {

    companion object {
        private const val TAG = "PhoneSandbox"

        /** 与 Flutter 侧约定的状态存储。 */
        const val PREFS = "astra_phone"
        const val KEY_URL = "phone.harness.url"
        const val KEY_STATE = "phone.harness.state" // starting | running | stopped
        const val KEY_PID = "phone.harness.pid"
        const val KEY_ERROR = "phone.harness.lastError"
        const val KEY_TOKEN = "phone.harness.token"
        const val KEY_STAMP = "phone.bin.stamp"

        const val ACTION_START = "local.astra.astra_mobile.phone.START"
        const val ACTION_STOP = "local.astra.astra_mobile.phone.STOP"

        const val CHANNEL_ID = "phone-sandbox"
        private const val NOTIFICATION_ID = 0x5048 // "PH"

        /** 三个可执行文件，名字必须与 assets/phone/ 下的产物一致。 */
        val BINARIES = listOf("astra-phone-harness", "acp-proxy", "acp-shell-agent")

        /** harness 启动后 stdout 的固定一行，格式由 cmd/astra-phone-harness 冻结。 */
        private val LISTEN_LINE =
            Regex("""harness listening on (http://(?:127\.0\.0\.1|\[::1]):\d+)""")

        private const val TAIL_LINES = 20

        fun prefs(context: Context) =
            context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
    }

    @Volatile
    private var process: Process? = null

    @Volatile
    private var stopping = false

    private val tail = ArrayDeque<String>(TAIL_LINES + 1)

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        ensureChannel()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_STOP) {
            Log.i(TAG, "收到停止指令")
            stopSelf()
            return START_NOT_STICKY
        }

        // 5 秒内必须前台化，所以先上占位通知，解包/起进程放后台。
        try {
            startForegroundCompat(buildNotification("正在启动…"))
        } catch (e: Exception) {
            // 通知权限被拒 / 系统拒绝前台化：仍然尝试跑，只是没有常驻通知。
            Log.w(TAG, "startForeground 失败（继续运行）: ${e.message}")
        }

        if (process?.isAlive != true) {
            writeState(state = "starting", error = null)
            Thread({ startHarness() }, "phone-harness-launch").start()
        }
        return START_STICKY
    }

    override fun onDestroy() {
        stopping = true
        val p = process
        process = null
        if (p != null) {
            // destroy() 会发 SIGTERM，harness 里 signal.Notify 捕获后正常 Close；
            // 3 秒不退再强杀。放后台线程做，避免主线程等待触发 ANR。
            Thread({
                try {
                    p.destroy()
                    if (!p.waitFor(3, TimeUnit.SECONDS)) {
                        Log.w(TAG, "harness 未在 3 秒内退出，强杀 pid=${pidOf(p)}")
                        p.destroyForcibly()
                        p.waitFor(2, TimeUnit.SECONDS)
                    }
                } catch (e: Exception) {
                    Log.w(TAG, "销毁 harness 进程出错: ${e.message}")
                    runCatching { p.destroyForcibly() }
                }
            }, "phone-harness-kill").start()
        }
        // 主动停止时 p != null，清掉上次的 lastError；崩溃路径 p 已被 onProcessExit 置空，
        // 这里必须保留它刚写入的退出原因，不能被覆盖成空。
        val editor = prefs(this).edit()
            .putString(KEY_STATE, "stopped")
            .remove(KEY_URL)
            .remove(KEY_PID)
        if (p != null) editor.remove(KEY_ERROR)
        editor.apply()
        runCatching {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
                stopForeground(STOP_FOREGROUND_REMOVE)
            } else {
                @Suppress("DEPRECATION")
                stopForeground(true)
            }
        }
        super.onDestroy()
    }

    // ------------------------------------------------------------------ 启动

    private fun startHarness() {
        val dir = File(filesDir, "phone")
        try {
            if (!dir.exists() && !dir.mkdirs()) throw IllegalStateException("无法创建 ${dir.absolutePath}")
            val files = resolveBinaries(dir)
            val harness = files.harness
            val proxy = files.proxy
            val agent = files.agent
            Log.i(TAG, "二进制来源: ${files.source}")

            val token = ensureToken()
            val logFile = File(dir, "harness.log")
            val writer = PrintWriter(FileOutputStream(logFile, false).bufferedWriter())

            val cmd = listOf(
                harness.absolutePath,
                "-addr", "127.0.0.1:0",
                "-root", dir.absolutePath,
                "-proxy", proxy.absolutePath,
                "-agent", agent.absolutePath,
                "-token", token,
                "-version", BuildConfig.VERSION_NAME
            )
            Log.i(TAG, "启动 harness: ${cmd.joinToString(" ")}")
            writer.println("$ ${cmd.joinToString(" ")}")
            writer.flush()

            val builder = ProcessBuilder(cmd)
                .directory(dir)
                .redirectErrorStream(true)
            val p = builder.start()
            process = p
            prefs(this).edit()
                .putString(KEY_PID, pidOf(p)?.toString() ?: "")
                .putString(KEY_STATE, "starting")
                .remove(KEY_URL)
                .remove(KEY_ERROR)
                .apply()

            val pump = Thread({ pumpOutput(p, writer) }, "phone-harness-log")
            pump.start()
            Thread({
                val code = try {
                    p.waitFor()
                } catch (e: InterruptedException) {
                    -1
                }
                // 等日志线程收尾，保证 harness.log / lastError 是完整的最后 20 行。
                runCatching { pump.join(1500) }
                runCatching {
                    writer.flush()
                    writer.close()
                }
                onProcessExit(code)
            }, "phone-harness-wait").start()
        } catch (e: Throwable) {
            val message = when (e) {
                is BinaryMissingException -> "二进制未打包：${e.message}"
                else -> e.message ?: e.javaClass.simpleName
            }
            Log.e(TAG, "启动 harness 失败: $message", e)
            writeState(state = "stopped", error = message, pid = null)
            updateNotification("启动失败")
            stopSelf()
        }
    }

    /** 逐行读 stdout：抓监听地址、滚动保留最后 20 行、同步写 harness.log。 */
    private fun pumpOutput(p: Process, writer: PrintWriter) {
        var announced = false
        try {
            p.inputStream.bufferedReader(Charsets.UTF_8).use { reader ->
                while (true) {
                    val line = reader.readLine() ?: break
                    writer.println(line)
                    writer.flush()
                    rememberTail(line)
                    if (!announced) {
                        val match = LISTEN_LINE.find(line)
                        if (match != null) {
                            announced = true
                            val url = match.groupValues[1]
                            Log.i(TAG, "harness 已监听: $url")
                            prefs(this).edit()
                                .putString(KEY_URL, url)
                                .putString(KEY_STATE, "running")
                                .remove(KEY_ERROR)
                                .apply()
                            updateNotification("端口 ${portOf(url)}")
                        }
                    }
                    if (line.startsWith("astra-phone:") && line.contains("失败")) {
                        // 只把 harness 自己的致命错误留作 lastError 候选；正常运行日志太多。
                        prefs(this).edit().putString(KEY_ERROR, line).apply()
                    }
                }
            }
        } catch (e: Exception) {
            Log.w(TAG, "读取 harness 输出结束: ${e.message}")
        }
    }

    private fun onProcessExit(code: Int) {
        val p = process
        if (p != null && p.isAlive) return // 正常 stop 时 onDestroy 已经接管
        process = null
        val tailText = tail.joinToString("\n")

        // 主动停止（通知/停止按钮/stopService）不算错误：退出码往往是 SIGPIPE/SIGTERM。
        if (stopping) {
            prefs(this).edit()
                .putString(KEY_STATE, "stopped")
                .remove(KEY_URL)
                .remove(KEY_PID)
                .remove(KEY_ERROR)
                .apply()
            runCatching { File(File(filesDir, "phone"), "harness.log").writeText(tailText + "\n") }
            return
        }

        val error = if (code == 0) null else "harness 退出（code=$code）\n$tailText"
        Log.i(TAG, "harness 退出 code=$code")
        prefs(this).edit()
            .putString(KEY_STATE, "stopped")
            .putString(KEY_ERROR, error ?: "")
            .remove(KEY_URL)
            .remove(KEY_PID)
            .apply()
        // 覆盖写最后 20 行，避免日志无限增长。
        runCatching {
            File(File(filesDir, "phone"), "harness.log").writeText(tailText + "\n")
        }
        updateNotification("已停止")
        stopSelf()
    }

    private fun rememberTail(line: String) {
        synchronized(tail) {
            if (tail.size >= TAIL_LINES) tail.removeFirst()
            tail.addLast(line)
        }
    }

    // ------------------------------------------------------------------ 二进制

    private class BinSet(
        val harness: File,
        val proxy: File,
        val agent: File,
        val source: String,
    )

    /**
     * 取三件套可执行文件。
     *
     * 优先 nativeLibraryDir：Android 10+ 的 W^X 策略禁止 exec 私有目录里的文件
     * （`avc: denied { execute_no_trans } ... app_data_file`），只有系统从 APK 解压到
     * `lib/arm64` 的 lib*.so（apk_data_file）才允许 execve。
     * 如果构建时没把 lib*.so 带上（例如老包），退回 assets → filesDir 的老路。
     */
    private fun resolveBinaries(dir: File): BinSet {
        val libDir = File(applicationInfo.nativeLibraryDir)
        val harness = File(libDir, "libastra_harness.so")
        val proxy = File(libDir, "libacp_proxy.so")
        val agent = File(libDir, "libacp_shell_agent.so")
        if (harness.isFile && proxy.isFile && agent.isFile && harness.canExecute()) {
            return BinSet(harness, proxy, agent, "nativeLibraryDir=${libDir.absolutePath}")
        }
        Log.w(TAG, "nativeLibraryDir 里没有 lib*.so，退回 assets 解包（API 29+ 可能被 SELinux 拒绝）")
        val extracted = extractBinaries(dir)
        return BinSet(
            extracted.getValue("astra-phone-harness"),
            extracted.getValue("acp-proxy"),
            extracted.getValue("acp-shell-agent"),
            "assets → ${dir.absolutePath}"
        )
    }

    private fun extractBinaries(dir: File): Map<String, File> {
        val assets = assets
        val available = try {
            assets.list("phone")?.toSet() ?: emptySet()
        } catch (e: Exception) {
            emptySet()
        }
        val missing = BINARIES.filter { it !in available }
        if (missing.isNotEmpty()) {
            throw BinaryMissingException("assets/phone 下缺少 ${missing.joinToString(", ")}")
        }

        // APK 更新（lastUpdateTime 变）才整体重新解包；否则单文件比对大小，
        // 大小一致且可执行就跳过，避免每次启动都覆盖 10MB 的二进制。
        val stamp = packageManager.getPackageInfo(packageName, 0).lastUpdateTime
        val prefs = prefs(this)
        val fresh = prefs.getLong(KEY_STAMP, -1L) == stamp

        val result = LinkedHashMap<String, File>()
        for (name in BINARIES) {
            val dest = File(dir, name)
            val expected = assetLength("phone/$name")
            val reusable = fresh && dest.isFile && dest.length() > 0 &&
                (expected == null || dest.length() == expected) && dest.canExecute()
            if (!reusable) {
                copyAsset("phone/$name", dest)
                if (!dest.setExecutable(true, true)) {
                    Log.w(TAG, "chmod 失败（可能仍可执行）: ${dest.absolutePath}")
                }
                dest.setReadable(true, true)
            }
            result[name] = dest
        }
        if (!fresh) prefs.edit().putLong(KEY_STAMP, stamp).apply()
        return result
    }

    /** 未压缩资源能拿到长度；压缩过的资源 openFd 会抛，返回 null 交给继续比对。 */
    private fun assetLength(path: String): Long? = try {
        assets.openFd(path).use { it.declaredLength }
    } catch (e: Exception) {
        null
    }

    private fun copyAsset(path: String, dest: File) {
        val tmp = File(dest.parentFile, "${dest.name}.tmp")
        assets.open(path).use { input ->
            FileOutputStream(tmp).use { output ->
                input.copyTo(output, 64 * 1024)
                output.fd.sync()
            }
        }
        if (!tmp.renameTo(dest)) {
            // rename 跨文件系统 / 目标存在时可能失败，退回覆盖写。
            tmp.copyTo(dest, overwrite = true)
            tmp.delete()
        }
        Log.i(TAG, "解包 $path → ${dest.absolutePath} (${dest.length()} 字节)")
    }

    private fun ensureToken(): String {
        val prefs = prefs(this)
        val existing = prefs.getString(KEY_TOKEN, null)
        if (!existing.isNullOrBlank()) return existing
        val bytes = ByteArray(24)
        SecureRandom().nextBytes(bytes)
        val token = bytes.joinToString("") { "%02x".format(it) }
        prefs.edit().putString(KEY_TOKEN, token).apply()
        return token
    }

    // ------------------------------------------------------------------ 状态

    private fun writeState(state: String, error: String?, pid: Long? = null) {
        val editor = prefs(this).edit().putString(KEY_STATE, state)
        if (error == null) editor.remove(KEY_ERROR) else editor.putString(KEY_ERROR, error)
        if (pid != null) editor.putString(KEY_PID, pid.toString())
        if (state == "stopped") editor.remove(KEY_URL)
        editor.apply()
    }

    /**
     * 子进程 pid。`java.lang.Process.pid()` 在部分 Android 编译目标里不可见
     * （API 26 起运行时有，但 android.jar 不一定暴露），用反射取，取不到就返回 null。
     */
    private fun pidOf(p: Process): Int? {
        // Android 的 java.lang.Process 实现里 pid 可能是方法，也可能只是字段，两条都试。
        runCatching {
            return (p.javaClass.getMethod("pid").invoke(p) as Number).toInt()
        }
        runCatching {
            val field = p.javaClass.getDeclaredField("pid").apply { isAccessible = true }
            return field.getInt(p)
        }
        return null
    }

    private fun portOf(url: String): String =
        url.substringAfterLast(':', "").trimEnd('/').ifEmpty { "?" }

    // ------------------------------------------------------------------ 通知

    private fun ensureChannel() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return
        val manager = getSystemService(NotificationManager::class.java) ?: return
        if (manager.getNotificationChannel(CHANNEL_ID) != null) return
        val channel = NotificationChannel(
            CHANNEL_ID,
            "手机沙箱",
            NotificationManager.IMPORTANCE_LOW // 常驻状态，不响不震
        ).apply {
            description = "Astra 手机侧 harness 运行状态"
            setShowBadge(false)
            setSound(null, null)
        }
        manager.createNotificationChannel(channel)
    }

    private fun buildNotification(text: String): Notification {
        val open = PendingIntent.getActivity(
            this,
            0,
            Intent(this, MainActivity::class.java)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        val stop = PendingIntent.getService(
            this,
            1,
            Intent(this, PhoneSandboxService::class.java).setAction(ACTION_STOP),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        val builder = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            Notification.Builder(this, CHANNEL_ID)
        } else {
            @Suppress("DEPRECATION")
            Notification.Builder(this)
        }
        return builder
            .setContentTitle("手机沙箱运行中")
            .setContentText(text)
            .setSmallIcon(android.R.drawable.stat_notify_sync)
            .setOngoing(true)
            .setShowWhen(false)
            .setContentIntent(open)
            .addAction(Notification.Action.Builder(null, "停止", stop).build())
            .build()
    }

    private fun startForegroundCompat(notification: Notification) {
        if (Build.VERSION.SDK_INT >= 34) {
            startForeground(
                NOTIFICATION_ID,
                notification,
                ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
            )
        } else {
            startForeground(NOTIFICATION_ID, notification)
        }
    }

    private fun updateNotification(text: String) {
        runCatching {
            val manager = getSystemService(NotificationManager::class.java) ?: return
            manager.notify(NOTIFICATION_ID, buildNotification(text))
        }
    }

    private class BinaryMissingException(message: String) : Exception(message)
}
