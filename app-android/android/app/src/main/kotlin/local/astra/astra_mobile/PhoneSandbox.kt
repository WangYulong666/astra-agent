package local.astra.astra_mobile

import android.Manifest
import android.app.Activity
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.util.Log
import io.flutter.plugin.common.MethodCall
import io.flutter.plugin.common.MethodChannel
import java.net.HttpURLConnection
import java.net.URL
import java.util.concurrent.Executors

/**
 * Flutter ↔ 手机沙箱的桥（channel `astra.phone/sandbox`）。
 *
 * 只做四件事：起服务、停服务、读状态、代发 `/v1/probe`。
 * 服务真正的生命周期在 [PhoneSandboxService]；状态通过 SharedPreferences 传递，
 * 所以「服务没起 / 端口还没拿到」时一律返回 running=false，而不是抛异常。
 *
 * 网络请求绝不在主线程做：用单线程池发，结果 post 回主线程再 `result.success`。
 */
class PhoneSandbox(private val activity: Activity) : MethodChannel.MethodCallHandler {

    companion object {
        const val CHANNEL = "astra.phone/sandbox"
        private const val TAG = "PhoneSandbox"
        private const val REQUEST_NOTIFICATIONS = 0xA57B

        /** start() 等服务回报端口的时长上限。 */
        private const val START_TIMEOUT_MS = 8_000L
        private const val PROBE_TIMEOUT_MS = 10_000
    }

    private val appContext: Context = activity.applicationContext
    private val io = Executors.newSingleThreadExecutor()
    private val main = Handler(Looper.getMainLooper())
    private val prefs = PhoneSandboxService.prefs(appContext)

    override fun onMethodCall(call: MethodCall, result: MethodChannel.Result) {
        when (call.method) {
            "start" -> handleStart(result)
            "stop" -> handleStop(result)
            "status" -> result.success(statusMap())
            "probe" -> handleProbe(result)
            else -> result.notImplemented()
        }
    }

    // ------------------------------------------------------------------ 启停

    private fun handleStart(result: MethodChannel.Result) {
        requestNotificationPermission()
        val intent = Intent(appContext, PhoneSandboxService::class.java)
            .setAction(PhoneSandboxService.ACTION_START)
        try {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
                appContext.startForegroundService(intent)
            } else {
                appContext.startService(intent)
            }
        } catch (e: Exception) {
            Log.e(TAG, "启动前台服务失败: ${e.message}", e)
            result.error("start_failed", e.message ?: "无法启动手机沙箱服务", null)
            return
        }

        // 起进程 + 解包二进制需要时间，轮询等 URL，最多 8 秒。
        io.execute {
            val deadline = SystemClock.elapsedRealtime() + START_TIMEOUT_MS
            while (SystemClock.elapsedRealtime() < deadline) {
                val state = prefs.getString(PhoneSandboxService.KEY_STATE, null)
                val url = prefs.getString(PhoneSandboxService.KEY_URL, null)
                if (state == "running" && !url.isNullOrEmpty()) break
                if (state == "stopped") break
                Thread.sleep(100)
            }
            main.post { result.success(statusMap()) }
        }
    }

    private fun handleStop(result: MethodChannel.Result) {
        try {
            appContext.stopService(Intent(appContext, PhoneSandboxService::class.java))
        } catch (e: Exception) {
            Log.w(TAG, "停止服务出错: ${e.message}")
        }
        prefs.edit()
            .putString(PhoneSandboxService.KEY_STATE, "stopped")
            .remove(PhoneSandboxService.KEY_PID)
            .apply()
        result.success(statusMap())
    }

    // ------------------------------------------------------------------ 状态

    private fun statusMap(): Map<String, Any?> {
        val url = prefs.getString(PhoneSandboxService.KEY_URL, null)
        val state = prefs.getString(PhoneSandboxService.KEY_STATE, null)
        val running = state == "running" && !url.isNullOrEmpty()
        return mapOf(
            "running" to running,
            "url" to (url ?: ""),
            "pid" to (prefs.getString(PhoneSandboxService.KEY_PID, null)?.toIntOrNull() ?: 0),
            "lastError" to (prefs.getString(PhoneSandboxService.KEY_ERROR, null) ?: ""),
            "state" to (state ?: "stopped")
        )
    }

    // ------------------------------------------------------------------ 探测

    /** GET <url>/v1/probe，返回原始 JSON 文本；服务没跑或请求失败返回 null。 */
    private fun handleProbe(result: MethodChannel.Result) {
        val url = prefs.getString(PhoneSandboxService.KEY_URL, null)
        val state = prefs.getString(PhoneSandboxService.KEY_STATE, null)
        if (state != "running" || url.isNullOrEmpty()) {
            result.success(null)
            return
        }
        io.execute {
            var body: String? = null
            var failure: String? = null
            var conn: HttpURLConnection? = null
            try {
                conn = (URL("$url/v1/probe").openConnection() as HttpURLConnection).apply {
                    requestMethod = "GET"
                    connectTimeout = PROBE_TIMEOUT_MS
                    readTimeout = PROBE_TIMEOUT_MS
                    setRequestProperty("Accept", "application/json")
                }
                val code = conn.responseCode
                val stream = if (code in 200..299) conn.inputStream else conn.errorStream
                val text = stream?.bufferedReader(Charsets.UTF_8)?.use { it.readText() }
                if (code in 200..299 && !text.isNullOrBlank()) {
                    body = text
                } else {
                    failure = "probe 返回 HTTP $code"
                }
            } catch (e: Exception) {
                failure = e.message ?: e.javaClass.simpleName
            } finally {
                conn?.disconnect()
            }
            if (failure != null) {
                Log.w(TAG, "probe 失败: $failure")
                prefs.edit().putString(PhoneSandboxService.KEY_ERROR, failure).apply()
            }
            val out = body
            main.post { result.success(out) }
        }
    }

    // ------------------------------------------------------------------ 权限

    private fun requestNotificationPermission() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) return
        val granted = activity.checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) ==
            PackageManager.PERMISSION_GRANTED
        if (granted) return
        // 异步申请，不阻塞启动：被拒只是没有通知，harness 照跑。
        runCatching {
            activity.requestPermissions(
                arrayOf(Manifest.permission.POST_NOTIFICATIONS),
                REQUEST_NOTIFICATIONS
            )
        }
    }
}
