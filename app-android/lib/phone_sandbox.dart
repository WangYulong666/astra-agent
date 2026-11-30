import 'dart:async';
import 'dart:convert';

import 'package:flutter/services.dart';

/// 手机沙箱（内嵌 Go harness）的 Dart 薄封装。
///
/// 原生实现在 `PhoneSandboxService.kt`（前台服务）与 `PhoneSandbox.kt`（channel
/// `astra.phone/sandbox`）。这里只做三件事：调方法、解 JSON、把错误统一成
/// [PhoneSandboxException]——业务层不需要关心 PlatformException / MissingPluginException。
///
/// 约定：服务没起、端口还没拿到时，原生返回 `running:false` 而不是抛错；
/// 只有「原生通道本身不可用（非 Android / 未注册）」或「原生明确报错」才抛异常。
class PhoneSandbox {
  PhoneSandbox._();

  static const MethodChannel _channel = MethodChannel('astra.phone/sandbox');

  /// 原生 start() 内部最多等 8 秒拿端口，这里再留一点余量。
  static const Duration _startTimeout = Duration(seconds: 15);
  static const Duration _callTimeout = Duration(seconds: 10);
  static const Duration _probeTimeout = Duration(seconds: 15);

  /// 启动前台服务并等 harness 报出监听地址。失败时抛 [PhoneSandboxException]。
  static Future<PhoneSandboxStatus> start() async {
    final Map<String, dynamic>? map = await _invoke(
      'start',
      timeout: _startTimeout,
    );
    return PhoneSandboxStatus.fromMap(map);
  }

  /// 停止服务（进程由服务的 onDestroy 回收）。
  static Future<PhoneSandboxStatus> stop() async {
    final Map<String, dynamic>? map = await _invoke('stop', timeout: _callTimeout);
    return PhoneSandboxStatus.fromMap(map);
  }

  /// 读当前状态，不启动任何东西。
  static Future<PhoneSandboxStatus> status() async {
    final Map<String, dynamic>? map = await _invoke('status', timeout: _callTimeout);
    return PhoneSandboxStatus.fromMap(map);
  }

  /// GET `<harness>/v1/probe`，返回服务端原始 JSON 文本；服务没跑返回 null。
  ///
  /// 网络请求在原生单线程池里做（10 秒超时），这里只等结果。
  static Future<String?> probe() async {
    try {
      return await _channel.invokeMethod<String>('probe').timeout(_probeTimeout);
    } on MissingPluginException {
      throw const PhoneSandboxException(
        code: 'unavailable',
        message: '当前平台没有手机沙箱实现',
      );
    } on PlatformException catch (e) {
      throw PhoneSandboxException(code: e.code, message: e.message ?? e.code);
    } on TimeoutException {
      throw const PhoneSandboxException(code: 'timeout', message: '探测超时');
    }
  }

  /// [probe] 的解码版本：成功返回 Map，失败/未运行返回 null。
  ///
  /// 用 [jsonDecode] 而不是让原生返回结构化数据——`/v1/probe` 的字段由 Go 侧
  /// 定义且会扩展，保持「原始 JSON 透传」最不容易两边不同步。
  static Future<Map<String, dynamic>?> probeJson() async {
    final String? raw = await probe();
    if (raw == null || raw.trim().isEmpty) return null;
    try {
      final Object? decoded = jsonDecode(raw);
      return decoded is Map<String, dynamic> ? decoded : null;
    } on FormatException catch (e) {
      throw PhoneSandboxException(
        code: 'bad_json',
        message: 'probe 返回的不是合法 JSON：${e.message}',
      );
    }
  }

  static Future<Map<String, dynamic>?> _invoke(
    String method, {
    required Duration timeout,
  }) async {
    try {
      final Map<Object?, Object?>? raw =
          await _channel.invokeMethod<Map<Object?, Object?>>(method).timeout(timeout);
      if (raw == null) return null;
      return raw.map((Object? k, Object? v) => MapEntry('$k', v));
    } on MissingPluginException {
      throw const PhoneSandboxException(
        code: 'unavailable',
        message: '当前平台没有手机沙箱实现',
      );
    } on PlatformException catch (e) {
      throw PhoneSandboxException(code: e.code, message: e.message ?? e.code);
    } on TimeoutException {
      throw PhoneSandboxException(
        code: 'timeout',
        message: '调用 $method 超时',
      );
    }
  }
}

/// 一次状态快照。[running] 只有在 harness 已监听且写回 URL 时才为 true。
class PhoneSandboxStatus {
  const PhoneSandboxStatus({
    required this.running,
    required this.url,
    required this.pid,
    this.lastError,
    this.state = 'stopped',
  });

  final bool running;

  /// 形如 `http://127.0.0.1:41234`；未拿到时为空串。
  final String url;
  final int pid;

  /// 上次启动/探测失败的原因（二进制未打包、端口没拿到、进程退出码等）。
  final String? lastError;

  /// starting / running / stopped。
  final String state;

  static const PhoneSandboxStatus unknown = PhoneSandboxStatus(
    running: false,
    url: '',
    pid: 0,
    state: 'unknown',
  );

  factory PhoneSandboxStatus.fromMap(Map<String, dynamic>? map) {
    if (map == null) return unknown;
    final Object? rawPid = map['pid'];
    final String? error = map['lastError'] as String?;
    return PhoneSandboxStatus(
      running: map['running'] == true,
      url: (map['url'] as String?) ?? '',
      pid: rawPid is int ? rawPid : int.tryParse('$rawPid') ?? 0,
      lastError: (error == null || error.isEmpty) ? null : error,
      state: (map['state'] as String?) ?? 'stopped',
    );
  }

  /// 端口号（0 表示还没拿到）。
  int get port {
    final Uri? uri = Uri.tryParse(url);
    return uri?.port ?? 0;
  }

  @override
  String toString() => 'PhoneSandboxStatus(running=$running, url=$url, pid=$pid, state=$state)';
}

/// 沙箱相关的统一异常：channel 不可用、调用超时、原生报错都走这里。
class PhoneSandboxException implements Exception {
  const PhoneSandboxException({required this.code, required this.message});

  final String code;
  final String message;

  @override
  String toString() => 'PhoneSandboxException($code): $message';
}
