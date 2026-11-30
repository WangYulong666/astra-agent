package phone

// 端口发布的跨平台测试：发布 → 转发 → 取消 → 拒绝、幂等、只绑回环、参数校验、
// 以及惰性清理（machine 删除后 forward 被 reconcile 收掉）。
//
// machineListens 的真探测在 Linux 上跑（ports_linux_test.go），降级在 macOS 上跑
// （ports_other_test.go）。本文件不依赖 /proc。

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// startEchoServer 起一个「收到 N 字节就原样回写」的 guest 服务，返回其端口。
func startEchoServer(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("起 guest 服务: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						if _, werr := c.Write(buf[:n]); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func dialEcho(t *testing.T, port int, msg string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second)
	if err != nil {
		t.Fatalf("连 hostPort %d: %v", port, err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("设置 deadline: %v", err)
	}
	if _, err := conn.Write([]byte(msg)); err != nil {
		t.Fatalf("写: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("读回显: %v", err)
	}
	return string(buf)
}

func TestPublishForwardAndUnpublish(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	c.create("p1")

	guestPort := startEchoServer(t)

	resp, body := c.do(http.MethodPost, "/v1/machines/p1/ports", PublishPortRequest{GuestPort: guestPort})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish = %d body=%s", resp.StatusCode, body)
	}
	m := decode[PortMapping](t, body)
	if m.MachineID != "p1" || m.GuestPort != guestPort || m.HostPort == 0 || m.Protocol != "tcp" {
		t.Fatalf("映射字段异常: %+v", m)
	}

	if got := dialEcho(t, m.HostPort, "ping"); got != "ping" {
		t.Fatalf("转发回显 = %q", got)
	}

	// GET 应列出该映射。
	resp, body = c.do(http.MethodGet, "/v1/machines/p1/ports", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET ports = %d body=%s", resp.StatusCode, body)
	}
	pl := decode[PortList](t, body)
	found := false
	for _, got := range pl.Mappings {
		if got.HostPort == m.HostPort && got.GuestPort == guestPort {
			found = true
		}
	}
	if !found {
		t.Fatalf("GET ports 未包含刚发布的映射: %+v", pl.Mappings)
	}

	// 取消 → 204，再连应被拒。
	resp, body = c.do(http.MethodDelete, fmt.Sprintf("/v1/machines/p1/ports/%d", m.HostPort), nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("unpublish = %d body=%s", resp.StatusCode, body)
	}
	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", m.HostPort), 300*time.Millisecond); err == nil {
		conn.Close()
		t.Fatalf("unpublish 后 hostPort %d 仍可连接", m.HostPort)
	}

	// 再次删除 → 404。
	resp, _ = c.do(http.MethodDelete, fmt.Sprintf("/v1/machines/p1/ports/%d", m.HostPort), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("重复 unpublish 应 404，实际 %d", resp.StatusCode)
	}
}

func TestPublishIdempotent(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	c.create("p2")

	resp, body := c.do(http.MethodPost, "/v1/machines/p2/ports", PublishPortRequest{GuestPort: 6500})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("首次 publish = %d body=%s", resp.StatusCode, body)
	}
	first := decode[PortMapping](t, body)

	resp, body = c.do(http.MethodPost, "/v1/machines/p2/ports", PublishPortRequest{GuestPort: 6500})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("重复 publish 应 200（幂等），实际 %d body=%s", resp.StatusCode, body)
	}
	second := decode[PortMapping](t, body)
	if second.HostPort != first.HostPort {
		t.Fatalf("幂等应复用同一 hostPort: %d vs %d", first.HostPort, second.HostPort)
	}
}

func TestPublishBindsLoopbackOnly(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	c.create("p3")

	resp, body := c.do(http.MethodPost, "/v1/machines/p3/ports", PublishPortRequest{GuestPort: 6501})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish = %d body=%s", resp.StatusCode, body)
	}
	m := decode[PortMapping](t, body)

	portReg.mu.Lock()
	f := portReg.servers[s]["p3"][m.HostPort]
	var addr string
	if f != nil {
		addr = f.ln.Addr().String()
	}
	portReg.mu.Unlock()

	if f == nil {
		t.Fatal("注册表里找不到刚发布的 forward")
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("listener 应只绑 127.0.0.1，实际 %q", addr)
	}
}

func TestPublishValidation(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	c.create("pv")

	for _, gp := range []int{0, -1, 70000, 65536} {
		resp, body := c.do(http.MethodPost, "/v1/machines/pv/ports", PublishPortRequest{GuestPort: gp})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("guestPort=%d 应 400，实际 %d body=%s", gp, resp.StatusCode, body)
		}
	}
	resp, _ := c.do(http.MethodPost, "/v1/machines/pv/ports", PublishPortRequest{GuestPort: 8080, HostPort: 70000})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("hostPort=70000 应 400，实际 %d", resp.StatusCode)
	}

	// 未知 machine → 404。
	resp, _ = c.do(http.MethodPost, "/v1/machines/nope/ports", PublishPortRequest{GuestPort: 8080})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未知 machine publish 应 404，实际 %d", resp.StatusCode)
	}
	resp, _ = c.do(http.MethodGet, "/v1/machines/nope/ports", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未知 machine GET ports 应 404，实际 %d", resp.StatusCode)
	}
}

// TestPortsLazyCleanup 验证惰性清理：machine 删除后，下一次端口调用会关掉其 forward。
func TestPortsLazyCleanup(t *testing.T) {
	s := newTestServer(t, nil)
	c := newClient(t, s)
	c.create("pc")

	resp, body := c.do(http.MethodPost, "/v1/machines/pc/ports", PublishPortRequest{GuestPort: 6502})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("publish = %d body=%s", resp.StatusCode, body)
	}
	m := decode[PortMapping](t, body)

	resp, _ = c.do(http.MethodDelete, "/v1/machines/pc", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete machine = %d", resp.StatusCode)
	}

	// 该 machine 的端口接口现在 404，但会触发 reconcile 关闭 forward。
	resp, _ = c.do(http.MethodGet, "/v1/machines/pc/ports", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("删除后 GET ports 应 404，实际 %d", resp.StatusCode)
	}

	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", m.HostPort), 300*time.Millisecond); err == nil {
		conn.Close()
		t.Fatalf("machine 删除后 forward 应被关闭，hostPort %d 仍可连接", m.HostPort)
	}
}

// TestMachineListensEmptyPID 在任意平台都成立：没有 agent pid 时返回空。
func TestMachineListensEmptyPID(t *testing.T) {
	s := newTestServer(t, nil)
	if got := s.machineListens(&instance{info: Machine{ID: "x"}}); len(got) != 0 {
		t.Fatalf("pid 为 0 时应返回空，得到 %+v", got)
	}
	if got := s.machineListens(nil); len(got) != 0 {
		t.Fatalf("in 为 nil 时应返回空，得到 %+v", got)
	}
}
