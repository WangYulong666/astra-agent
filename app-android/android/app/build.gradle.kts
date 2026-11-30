plugins {
    id("com.android.application")
    // The Flutter Gradle Plugin must be applied after the Android and Kotlin Gradle plugins.
    id("dev.flutter.flutter-gradle-plugin")
}

// 仓库根（astra-agent）：android/app → android → app-android → 仓库根。
// 手机侧 harness 的 Go 源码在这里的 cmd/ 与 internal/。
val repoRoot: File = rootProject.projectDir.parentFile.parentFile
val phoneAssetsDir: File = file("src/main/assets/phone")
val phoneJniDir: File = file("src/main/jniLibs/arm64-v8a")
val phoneBinaries = listOf("astra-phone-harness", "acp-proxy", "acp-shell-agent")

// Android 10+ 的 W^X 策略禁止 exec App 私有目录（app_data_file）里的文件，
// 只有系统解压到 nativeLibraryDir（apk_data_file）的可执行文件才允许 execve。
// 所以每份二进制同时出一份 lib*.so：运行时优先用 nativeLibraryDir，assets 作为兜底。
val phoneJniNames = mapOf(
    "astra-phone-harness" to "libastra_harness.so",
    "acp-proxy" to "libacp_proxy.so",
    "acp-shell-agent" to "libacp_shell_agent.so",
)

android {
    namespace = "local.astra.astra_mobile"
    compileSdk = flutter.compileSdkVersion
    ndkVersion = flutter.ndkVersion

    compileOptions {
        sourceCompatibility = JavaVersion.VERSION_17
        targetCompatibility = JavaVersion.VERSION_17
    }

    defaultConfig {
        // TODO: Specify your own unique Application ID (https://developer.android.com/studio/build/application-id.html).
        applicationId = "local.astra.astra_mobile"
        // You can update the following values to match your application needs.
        // For more information, see: https://flutter.dev/to/review-gradle-config.
        minSdk = flutter.minSdkVersion
        targetSdk = flutter.targetSdkVersion
        versionCode = flutter.versionCode
        versionName = flutter.versionName

        ndk {
            // 内嵌的 harness 只交叉编译了 arm64（真机 + arm64 模拟器），
            // 其它 ABI 的包里带一个跑不起来的二进制没有意义。
            abiFilters += listOf("arm64-v8a")
        }
    }

    buildTypes {
        release {
            // TODO: Add your own signing config for the release build.
            // Signing with the debug keys for now, so `flutter run --release` works.
            signingConfig = signingConfigs.getByName("debug")
        }
    }

    buildFeatures {
        // PhoneSandboxService 里用 BuildConfig.VERSION_NAME 作为 harness 的 -version。
        buildConfig = true
    }

    packaging {
        jniLibs {
            // 让系统在安装时把 lib*.so 解压到 nativeLibraryDir，才能被 execve。
            useLegacyPackaging = true
            // Go 二进制不是真正的动态库，不能让 AGP 的 strip 去改它。
            keepDebugSymbols.addAll(phoneJniNames.values.map { "**/$it" })
        }
    }
}

/**
 * 把手机侧 harness 交叉编译进 assets/phone/。
 *
 * - 与 App 一起打进 APK，安装后由 PhoneSandboxService 解包到 filesDir 再执行；
 * - go 不在 PATH（或常见安装位置）时只警告不失败：产物缺失由 App 侧报「二进制未打包」，
 *   这样没装 Go 的前端同学也能跑 flutter build；
 * - GOOS=android 在 Go 里等价于 linux，语义更贴近目标；若某个 Go 版本不认，改回 linux 即可。
 */
val buildPhoneHarness = tasks.register("buildPhoneHarness") {
    description = "交叉编译手机侧 Go harness 并写入 src/main/assets/phone/"
    group = "build"

    // 源码变了要重编；internal/ 是 harness 的主要实现。
    inputs.dir(repoRoot.resolve("cmd"))
    inputs.dir(repoRoot.resolve("internal"))
    inputs.files(repoRoot.resolve("go.mod"), repoRoot.resolve("go.sum"))
    outputs.dir(phoneAssetsDir)
    outputs.dir(phoneJniDir)

    doLast {
        val logger = project.logger
        val go = findGoExecutable()
        if (go == null) {
            logger.warn(
                "[buildPhoneHarness] 找不到 go 可执行文件（PATH / /opt/homebrew/bin / /usr/local/go/bin / ~/go/bin），" +
                    "跳过交叉编译。App 启动时会提示「二进制未打包」。"
            )
            return@doLast
        }

        phoneAssetsDir.mkdirs()
        phoneJniDir.mkdirs()
        // 防呆：assets 里没有可执行占位时 .gitkeep 保目录。
        File(phoneAssetsDir, ".gitkeep").takeIf { !it.exists() }?.writeText("")
        File(phoneJniDir, ".gitkeep").takeIf { !it.exists() }?.writeText("")

        for (name in phoneBinaries) {
            val pkg = repoRoot.resolve("cmd/$name")
            if (!pkg.isDirectory) {
                logger.warn("[buildPhoneHarness] 源目录不存在，跳过：$pkg")
                continue
            }
            val out = File(phoneAssetsDir, name)
            val cmd = listOf(
                go, "build", "-trimpath", "-ldflags", "-s -w",
                "-o", out.absolutePath, "./cmd/$name"
            )
            logger.lifecycle("[buildPhoneHarness] ${cmd.joinToString(" ")}")
            val pb = ProcessBuilder(cmd)
                .directory(repoRoot)
                .redirectErrorStream(true)
            pb.environment().apply {
                put("CGO_ENABLED", "0")
                put("GOOS", "android")
                put("GOARCH", "arm64")
                // 避免依赖用户全局 GOFLAGS / GOPATH 里的代理设置。
                remove("GOFLAGS")
            }
            val process = pb.start()
            val output = process.inputStream.bufferedReader().use { it.readText() }
            val code = process.waitFor()
            if (code != 0) {
                // 明确失败：源码在但编译不过，属于真错误，不能静默带上旧二进制。
                throw GradleException(
                    "[buildPhoneHarness] 编译 $name 失败（exit=$code）：\n$output"
                )
            }
            if (output.isNotBlank()) logger.lifecycle(output.trim())
            logger.lifecycle("[buildPhoneHarness] $name → ${out.length()} 字节")

            // 同步一份到 jniLibs（见文件头的 W^X 说明）。
            val jniName = phoneJniNames[name] ?: continue
            val jniOut = File(phoneJniDir, jniName)
            out.copyTo(jniOut, overwrite = true)
            jniOut.setExecutable(true, false)
            logger.lifecycle("[buildPhoneHarness] $jniName → ${jniOut.length()} 字节")
        }
    }
}

// 每次打包前确保二进制就位（找不到 go 时上面的任务会自行降级）。
tasks.named("preBuild") {
    dependsOn(buildPhoneHarness)
}

/** 在 PATH 与常见安装位置里找 go；找不到返回 null。 */
fun findGoExecutable(): String? {
    val isWindows = System.getProperty("os.name").lowercase().contains("win")
    val exe = if (isWindows) "go.exe" else "go"
    val fromPath = System.getenv("PATH")
        ?.split(File.pathSeparator)
        ?.mapNotNull { it.takeIf(String::isNotBlank) }
        ?.map { File(it, exe) }
        ?.firstOrNull { it.isFile && it.canExecute() }
    if (fromPath != null) return fromPath.absolutePath

    val home = System.getProperty("user.home")
    val candidates = buildList {
        if (isWindows) {
            add("C:\\Program Files\\Go\\bin\\go.exe")
        } else {
            add("/opt/homebrew/bin/go")
            add("/usr/local/bin/go")
            add("/usr/local/go/bin/go")
            add("$home/go/bin/go")
            add("$home/.local/go/bin/go")
        }
    }
    return candidates.firstOrNull { File(it).isFile && File(it).canExecute() }
}

kotlin {
    compilerOptions {
        jvmTarget = org.jetbrains.kotlin.gradle.dsl.JvmTarget.JVM_17
    }
}

flutter {
    source = "../.."
}
