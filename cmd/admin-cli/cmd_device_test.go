package main

// device 命令的 flag 解析、输出格式与退出码。
//
// 这三条都是这一层最容易踩的坑：
//   - `--token` 在 device add 里是**设备** token，与全局控制面凭据同名，
//     重复注册会 panic；测试要钉死「它不会把访问凭据也改掉」；
//   - 空 token 不能发出去（服务端按调试模式处理，发空串反而会被拒）；
//   - 退出码 1 只留给 404，其余一律 2——脚本靠它区分「这台没了」与「再试一次」。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// deviceTestServer 起一个假控制面，handler 由用例给。返回的 path 用来断言打到了哪。
func deviceTestServer(t *testing.T, fn func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(fn))
	t.Cleanup(srv.Close)
	return srv
}

func writeDeviceJSON(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = fmt.Fprint(w, body)
}

// ── 帮助与用法 ─────────────────────────────────────────────────

func TestDeviceHelpExitCode(t *testing.T) {
	var out, errW bytes.Buffer
	if code := run([]string{"device", "--help"}, &out, &errW, strings.NewReader("")); code != 0 {
		t.Fatalf("device --help 应 exit 0，实际 %d", code)
	}
	if !strings.Contains(out.String(), "device add") {
		t.Fatalf("帮助里没有子命令列表：%s", out.String())
	}
	// 帮助必须说清 --token 是设备 token，否则运维会把控制面凭据填进去。
	if !strings.Contains(out.String(), "harness") {
		t.Fatalf("帮助应说明 --token 是设备 harness 的 token：%s", out.String())
	}

	out.Reset()
	errW.Reset()
	if code := run([]string{"device"}, &out, &errW, strings.NewReader("")); code != 2 {
		t.Fatalf("device（无子命令）应 exit 2，实际 %d", code)
	}

	out.Reset()
	errW.Reset()
	if code := run([]string{"device", "bogus"}, &out, &errW, strings.NewReader("")); code != 2 {
		t.Fatalf("未知子命令应 exit 2，实际 %d", code)
	}
}

// ── add：flag 解析 ─────────────────────────────────────────────

// TestDeviceAddSendsExpectedBody 是这一组的核心：--token 必须是**设备** token，
// 且为空时整个字段不能出现；--label 可重复；--max-machines 要传下去。
func TestDeviceAddSendsExpectedBody(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]any
	srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		writeDeviceJSON(w, http.StatusCreated,
			`{"id":"d1","name":"客厅手机","url":"http://10.0.0.5:40100","enabled":true,"online":true,"running":0,"maxMachines":0}`)
	})

	var out, errW bytes.Buffer
	code := run([]string{
		"device", "add", "--name", "客厅手机", "--url", "http://10.0.0.5:40100",
		"--token", "dev-secret", "--label", "room=living", "--label", "tier=1",
		"--max-machines", "4",
		"--server", srv.URL,
	}, &out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("add 应 exit 0，实际 %d（stderr=%s）", code, errW.String())
	}
	if gotPath != "/v1/admin/devices" {
		t.Fatalf("应打 POST /v1/admin/devices，实际 %q", gotPath)
	}
	// --token 被设备 token 占用了：它绝不能顺带变成控制面凭据。
	if strings.Contains(gotAuth, "dev-secret") {
		t.Fatalf("设备 token 被当成了控制面凭据：Authorization=%q", gotAuth)
	}
	if gotBody["token"] != "dev-secret" {
		t.Fatalf("请求体应带设备 token，实际 %v", gotBody["token"])
	}
	if gotBody["name"] != "客厅手机" || gotBody["url"] != "http://10.0.0.5:40100" {
		t.Fatalf("name/url 没传下去：%v", gotBody)
	}
	if gotBody["maxMachines"] != float64(4) {
		t.Fatalf("maxMachines 应为 4，实际 %v", gotBody["maxMachines"])
	}
	labels, _ := gotBody["labels"].(map[string]any)
	if labels["room"] != "living" || labels["tier"] != "1" || len(labels) != 2 {
		t.Fatalf("--label 应可重复且都传下去：%v", gotBody["labels"])
	}
	if !strings.Contains(out.String(), "已登记设备") || !strings.Contains(out.String(), "d1") {
		t.Fatalf("输出应确认登记成功并带 id：%s", out.String())
	}
}

// TestDeviceAddOmitsEmptyToken：不给 --token 时请求体里不能有 token 字段。
// 发一个空串会让 harness 以为「有凭据但不对」而拒绝。
func TestDeviceAddOmitsEmptyToken(t *testing.T) {
	var raw string
	srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		b := new(bytes.Buffer)
		_, _ = b.ReadFrom(r.Body)
		raw = b.String()
		writeDeviceJSON(w, http.StatusCreated,
			`{"id":"d1","name":"n","url":"http://127.0.0.1:1","enabled":true,"online":false,"lastError":"连不上"}`)
	})

	var out, errW bytes.Buffer
	code := run([]string{
		"device", "add", "--name", "n", "--url", "http://127.0.0.1:1", "--server", srv.URL,
	}, &out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("add 应 exit 0，实际 %d（stderr=%s）", code, errW.String())
	}
	if strings.Contains(raw, `"token"`) {
		t.Fatalf("空 token 不该出现在请求体里：%s", raw)
	}
	// 探测失败也要如实说，并给出下一步。
	if !strings.Contains(out.String(), "离线") && !strings.Contains(out.String(), "已停用") {
		t.Fatalf("探测失败时输出应说明状态：%s", out.String())
	}
	if !strings.Contains(out.String(), "device refresh") {
		t.Fatalf("探测失败应提示下一步：%s", out.String())
	}
}

func TestDeviceAddRequiresNameAndURL(t *testing.T) {
	for _, args := range [][]string{
		{"device", "add", "--url", "http://127.0.0.1:1", "--server", "http://127.0.0.1:1"},
		{"device", "add", "--name", "n", "--server", "http://127.0.0.1:1"},
		{"device", "add", "--name", "n", "--url", "http://127.0.0.1:1", "--max-machines", "-1",
			"--server", "http://127.0.0.1:1"},
	} {
		var out, errW bytes.Buffer
		if code := run(args, &out, &errW, strings.NewReader("")); code != 2 {
			t.Fatalf("%v 应 exit 2（用法错误），实际 %d（stderr=%s）", args, code, errW.String())
		}
	}
}

// ── list：表格输出 ─────────────────────────────────────────────

func TestDeviceListHumanOutput(t *testing.T) {
	var gotPath string
	srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		writeDeviceJSON(w, http.StatusOK, `{"items":[
			{"id":"a1","name":"客厅手机","url":"http://10.0.0.5:40100","enabled":true,"online":true,
			 "running":2,"maxMachines":4,"lastSeen":"2026-11-17T10:00:00Z",
			 "probe":{"os":"android","arch":"arm64","androidApi":34,"proot":{"available":true,"distros":["alpine","debian"]}}},
			{"id":"b2","name":"旧平板","url":"http://10.0.0.6:40100","enabled":true,"online":false,
			 "running":0,"maxMachines":0,"lastError":"请求 /v1/probe 失败: connection refused 这是一段很长很长很长的错误文本需要被截断"},
			{"id":"c3","name":"停用的机器","url":"http://10.0.0.7:40100","enabled":false,"online":true,"running":0,"maxMachines":0}
		]}`)
	})

	var out, errW bytes.Buffer
	code := run([]string{"device", "list", "--server", srv.URL}, &out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("list 应 exit 0，实际 %d（stderr=%s）", code, errW.String())
	}
	if gotPath != "/v1/admin/devices" {
		t.Fatalf("应打 GET /v1/admin/devices，实际 %q", gotPath)
	}
	got := out.String()
	for _, want := range []string{
		"ID", "名称", "在线", "运行/上限", "PROOT", "最后探测 (UTC)", "最近错误",
		"a1", "客厅手机", "在线", "2/4",
		"可用(alpine,debian)",
		"b2", "旧平板", "离线", "0/∞",
		"c3", "停用的机器", "已停用",
		"共 3 台设备 · 在线 2 台",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("输出缺 %q：\n%s", want, got)
		}
	}
	// lastError 必须被截断，否则表格会被一行错误文本撑爆。
	if strings.Contains(got, "很长很长很长的错误文本需要被截断") {
		t.Fatalf("lastError 没被截断：\n%s", got)
	}
	// 时间必须标 UTC。
	if !strings.Contains(got, "UTC") {
		t.Fatalf("输出应标注 UTC：\n%s", got)
	}
}

func TestDeviceListEmptyIsArray(t *testing.T) {
	srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeDeviceJSON(w, http.StatusOK, `{"items":[]}`)
	})
	var out, errW bytes.Buffer
	code := run([]string{"device", "list", "--json", "--server", srv.URL}, &out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("应 exit 0，实际 %d（stderr=%s）", code, errW.String())
	}
	if strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("--json 应输出空数组，实际 %q", out.String())
	}
}

// ── show / rm / refresh ────────────────────────────────────────

func TestDeviceShowHitsIDPath(t *testing.T) {
	var gotPath string
	srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		writeDeviceJSON(w, http.StatusOK, `{"id":"a1","name":"客厅手机","url":"http://10.0.0.5:40100",
			"enabled":true,"online":true,"running":1,"maxMachines":3,"fails":0,
			"labels":{"tier":"1","room":"living"},
			"probe":{"os":"android","arch":"arm64","androidApi":34,"cpus":8,"memMb":8192,
			         "proot":{"available":true,"distros":["alpine"]},"warnings":["共享存储不可执行"]}}`)
	})
	var out, errW bytes.Buffer
	code := run([]string{"device", "show", "a1", "--server", srv.URL}, &out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("show 应 exit 0，实际 %d（stderr=%s）", code, errW.String())
	}
	if gotPath != "/v1/admin/devices/a1" {
		t.Fatalf("路径不对：%q", gotPath)
	}
	got := out.String()
	// 标签必须按 key 排序：map 迭代顺序随机，不排则每次输出都不同。
	if !strings.Contains(got, "room=living tier=1") {
		t.Fatalf("标签应按 key 排序输出：\n%s", got)
	}
	for _, want := range []string{"ID", "a1", "1/3", "Android API 34", "8 核", "共享存储不可执行"} {
		if !strings.Contains(got, want) {
			t.Fatalf("输出缺 %q：\n%s", want, got)
		}
	}
}

func TestDeviceRefreshHitsRefreshPath(t *testing.T) {
	var gotMethod, gotPath string
	srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		writeDeviceJSON(w, http.StatusOK, `{"id":"a1","name":"客厅手机","enabled":true,
			"online":false,"running":0,"maxMachines":0,"fails":3,"lastError":"连不上"}`)
	})
	var out, errW bytes.Buffer
	code := run([]string{"device", "refresh", "a1", "--server", srv.URL}, &out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("refresh 应 exit 0，实际 %d（stderr=%s）", code, errW.String())
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/admin/devices/a1/refresh" {
		t.Fatalf("应打 POST /v1/admin/devices/a1/refresh，实际 %s %s", gotMethod, gotPath)
	}
	if !strings.Contains(out.String(), "连不上") || !strings.Contains(out.String(), "3 次") {
		t.Fatalf("离线原因与连续失败次数应输出：%s", out.String())
	}
}

func TestDeviceRmHitsDelete(t *testing.T) {
	var gotMethod, gotPath string
	srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	})
	var out, errW bytes.Buffer
	code := run([]string{"device", "rm", "a1", "--yes", "--server", srv.URL}, &out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("rm 应 exit 0，实际 %d（stderr=%s）", code, errW.String())
	}
	if gotMethod != http.MethodDelete || gotPath != "/v1/admin/devices/a1" {
		t.Fatalf("应打 DELETE /v1/admin/devices/a1，实际 %s %s", gotMethod, gotPath)
	}
}

// ── 退出码 ─────────────────────────────────────────────────────

// TestDeviceNotFoundIsExitOne：404 是这套命令里唯一退出码 1 的情形。
func TestDeviceNotFoundIsExitOne(t *testing.T) {
	srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeDeviceJSON(w, http.StatusNotFound, `{"error":"设备不存在"}`)
	})
	for _, args := range [][]string{
		{"device", "show", "ghost", "--server", srv.URL},
		{"device", "refresh", "ghost", "--server", srv.URL},
		{"device", "rm", "ghost", "--yes", "--server", srv.URL},
	} {
		var out, errW bytes.Buffer
		if code := run(args, &out, &errW, strings.NewReader("")); code != 1 {
			t.Fatalf("%v 应 exit 1（找不到），实际 %d（stderr=%s）", args, code, errW.String())
		}
	}
}

// TestDeviceOtherErrorsAreExitTwo：403 / 409 / 503 / 500 都是 2，
// 不能与「找不到」混在一起——脚本靠 1 判断「这台设备没了」。
func TestDeviceOtherErrorsAreExitTwo(t *testing.T) {
	for _, code := range []int{
		http.StatusBadRequest, http.StatusForbidden, http.StatusConflict,
		http.StatusServiceUnavailable, http.StatusInternalServerError,
	} {
		srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			writeDeviceJSON(w, code, `{"error":"出错了"}`)
		})
		var out, errW bytes.Buffer
		got := run([]string{"device", "list", "--server", srv.URL}, &out, &errW, strings.NewReader(""))
		if got != 2 {
			t.Fatalf("HTTP %d 应 exit 2，实际 %d（stderr=%s）", code, got, errW.String())
		}
	}
}

// TestDeviceFlagBeforeSubcommand：`device --json list` 里 splitCommand 认不出 sub，
// cmdDevice 的兜底必须生效。
func TestDeviceFlagBeforeSubcommand(t *testing.T) {
	var gotPath string
	srv := deviceTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		writeDeviceJSON(w, http.StatusOK, `{"items":[]}`)
	})
	var out, errW bytes.Buffer
	code := run([]string{"device", "--json", "list", "--server", srv.URL}, &out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("应成功，实际 %d（stderr=%s）", code, errW.String())
	}
	if gotPath != "/v1/admin/devices" {
		t.Fatalf("兜底没生效，打到了 %q", gotPath)
	}
}

// TestDeviceLabelFormatError：--label 不写成 k=v 必须是用法错误（2），不是 panic。
func TestDeviceLabelFormatError(t *testing.T) {
	var out, errW bytes.Buffer
	code := run([]string{
		"device", "add", "--name", "n", "--url", "http://127.0.0.1:1",
		"--label", "bad", "--server", "http://127.0.0.1:1",
	}, &out, &errW, strings.NewReader(""))
	if code != 2 {
		t.Fatalf("非法 --label 应 exit 2，实际 %d（stderr=%s）", code, errW.String())
	}
}
