package sandbox

// device PortPublisher 的契约测试：用 httptest 起一个假 harness，钉住
// PublishPort / UnpublishPort 的 method、path、body 与错误映射。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/WangYulong666/astra-agent/internal/phone"
)

type portCall struct {
	method string
	path   string
	body   []byte
	auth   string
}

type fakePortHarness struct {
	url    string
	mu     sync.Mutex
	calls  []portCall
	status int // 非 0 时所有请求返回该状态码
	resp   phone.PortMapping
}

func newFakePortHarness(t *testing.T) *fakePortHarness {
	t.Helper()
	f := &fakePortHarness{
		resp: phone.PortMapping{MachineID: "m1", HostPort: 55001, GuestPort: 8000, Protocol: "tcp"},
	}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *fakePortHarness) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.calls = append(f.calls, portCall{
		method: r.Method,
		path:   r.URL.Path,
		body:   body,
		auth:   r.Header.Get("Authorization"),
	})
	st := f.status
	resp := f.resp
	f.mu.Unlock()

	if st != 0 {
		w.WriteHeader(st)
		_, _ = io.WriteString(w, `{"error":"boom"}`)
		return
	}
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *fakePortHarness) last(t *testing.T, method, path string) portCall {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if f.calls[i].method == method && f.calls[i].path == path {
			return f.calls[i]
		}
	}
	t.Fatalf("没有收到 %s %s；实际请求：%+v", method, path, f.calls)
	return portCall{}
}

func newPortSandbox(t *testing.T, f *fakePortHarness) *deviceSandbox {
	t.Helper()
	prov := NewDevice(Options{DeviceURL: f.url, DeviceToken: "tok"}).(*deviceProvider)
	return prov.wrap("m1", phone.Machine{ID: "m1", State: phone.StateRunning})
}

func TestDevicePublishPort(t *testing.T) {
	f := newFakePortHarness(t)
	sb := newPortSandbox(t, f)

	hostPort, err := sb.PublishPort(context.Background(), 8000)
	if err != nil {
		t.Fatalf("PublishPort: %v", err)
	}
	if hostPort != 55001 {
		t.Fatalf("hostPort = %d，期望 55001", hostPort)
	}

	call := f.last(t, http.MethodPost, "/v1/machines/m1/ports")
	var req phone.PublishPortRequest
	if err := json.Unmarshal(call.body, &req); err != nil {
		t.Fatalf("解析请求体: %v body=%s", err, call.body)
	}
	if req.GuestPort != 8000 || req.HostPort != 0 {
		t.Fatalf("请求体异常: %+v", req)
	}
	if call.auth != "Bearer tok" {
		t.Fatalf("Authorization = %q，期望 Bearer tok", call.auth)
	}
}

func TestDevicePublishPortBadResponse(t *testing.T) {
	f := newFakePortHarness(t)
	f.resp = phone.PortMapping{MachineID: "m1", HostPort: 0, GuestPort: 8000}
	sb := newPortSandbox(t, f)

	if _, err := sb.PublishPort(context.Background(), 8000); err == nil {
		t.Fatal("响应缺 hostPort 时应报错")
	}
}

func TestDeviceUnpublishPort(t *testing.T) {
	f := newFakePortHarness(t)
	sb := newPortSandbox(t, f)

	if err := sb.UnpublishPort(context.Background(), 55001); err != nil {
		t.Fatalf("UnpublishPort: %v", err)
	}
	call := f.last(t, http.MethodDelete, "/v1/machines/m1/ports/55001")
	if call.auth != "Bearer tok" {
		t.Fatalf("Authorization = %q", call.auth)
	}
}

func TestDevicePortNotFound(t *testing.T) {
	f := newFakePortHarness(t)
	f.status = http.StatusNotFound
	sb := newPortSandbox(t, f)

	if _, err := sb.PublishPort(context.Background(), 8000); !errors.Is(err, ErrNotFound) {
		t.Fatalf("publish 404 应映射 ErrNotFound，得到 %v", err)
	}
	if err := sb.UnpublishPort(context.Background(), 55001); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unpublish 404 应映射 ErrNotFound，得到 %v", err)
	}
}
