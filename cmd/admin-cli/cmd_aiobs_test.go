package main

// aiobs 命令的退出码与关键输出。命令分发/flag 值声明是这一层最容易踩的坑，
// 这几条把「503 不算通用错误」「参数错回 2」钉死。

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAIObsHelpExitCode(t *testing.T) {
	var out, errW bytes.Buffer
	if code := run([]string{"aiobs", "--help"}, &out, &errW, strings.NewReader("")); code != 0 {
		t.Fatalf("aiobs --help 应 exit 0，实际 %d", code)
	}
	if !strings.Contains(out.String(), "aiobs overview") {
		t.Fatalf("帮助里没有子命令列表：%s", out.String())
	}

	out.Reset()
	errW.Reset()
	if code := run([]string{"aiobs"}, &out, &errW, strings.NewReader("")); code != 2 {
		t.Fatalf("aiobs（无子命令）应 exit 2，实际 %d", code)
	}
}

func TestAIObsBadKindIsUseError(t *testing.T) {
	var out, errW bytes.Buffer
	code := run([]string{"aiobs", "overview", "--kind", "nope", "--server", "http://127.0.0.1:1"},
		&out, &errW, strings.NewReader(""))
	if code != 2 {
		t.Fatalf("非法 kind 应 exit 2，实际 %d（stderr=%s）", code, errW.String())
	}
	if !strings.Contains(errW.String(), "kind 只能是") {
		t.Fatalf("错误信息应说明取值范围：%s", errW.String())
	}
}

func TestAIObsNotEnabledIsExitOne(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"error":"AI 可观测未接入"}`)
	}))
	defer srv.Close()

	var out, errW bytes.Buffer
	code := run([]string{"aiobs", "stats", "--server", srv.URL}, &out, &errW, strings.NewReader(""))
	if code != 1 {
		t.Fatalf("503 应 exit 1，实际 %d", code)
	}
	if !strings.Contains(errW.String(), "AI 可观测未接入") {
		t.Fatalf("503 应给出明确提示，实际：%s", errW.String())
	}
}

func TestAIObsOverviewHumanOutput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/admin/ai-obs/overview" {
			t.Errorf("路径不对：%s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{
			"from":"2026-11-17T00:00:00Z","to":"2026-11-17T12:00:00Z",
			"calls":10,"errors":2,"errorRate":0.2,"inTokens":100,"outTokens":20,"costMicro":1500,
			"p50Ms":800,"p95Ms":3200,"p99Ms":5000,"ttft50Ms":200,"ttft95Ms":900,
			"byModel":[{"key":"deepseek-chat","calls":10,"errors":2,"p50Ms":800,"p95Ms":3200}]
		}`)
	}))
	defer srv.Close()

	var out, errW bytes.Buffer
	code := run([]string{"aiobs", "overview", "--server", srv.URL, "--from", "2026-11-17", "--to", "2026-11-18"},
		&out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("overview 应 exit 0，实际 %d（stderr=%s）", code, errW.String())
	}
	for _, want := range []string{"范围：", "调用 10", "P95 3.2s", "按模型", "deepseek-chat"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("输出缺 %q：\n%s", want, out.String())
		}
	}
	// 时间必须标 UTC：不标时区在跨时区排障时会把 8 小时的偏差算成故障。
	if !strings.Contains(out.String(), "UTC") {
		t.Fatalf("输出应标注 UTC：\n%s", out.String())
	}
}

func TestAIObsTraceWaterfall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"traceId":"run-1","items":[
			{"id":"a","kind":"run","name":"completed","start":"2026-11-17T10:00:00Z","durationMs":10000,"status":"ok"},
			{"id":"b","kind":"llm","name":"deepseek-chat","start":"2026-11-17T10:00:02Z","durationMs":3000,"status":"ok"}
		],"count":2}`)
	}))
	defer srv.Close()

	var out, errW bytes.Buffer
	code := run([]string{"aiobs", "trace", "run-1", "--server", srv.URL}, &out, &errW, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("trace 应 exit 0，实际 %d（stderr=%s）", code, errW.String())
	}
	if !strings.Contains(out.String(), "TRACE run-1") || !strings.Contains(out.String(), "█") {
		t.Fatalf("瀑布输出不对：\n%s", out.String())
	}
}
