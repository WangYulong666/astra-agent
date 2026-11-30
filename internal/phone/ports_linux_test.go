//go:build linux

package phone

// Linux 上真跑 /proc 探测：起一个回环 listener 当「guest 服务」，用当前测试进程的
// pid 作为 machine 的 agent pid，断言能读到那个端口及其 pid。

import (
	"net"
	"os"
	"testing"
)

func TestMachineListensFindsLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("起 listener: %v", err)
	}
	defer ln.Close()
	wantPort := ln.Addr().(*net.TCPAddr).Port

	s := newTestServer(t, nil)
	// 把当前测试进程当作 machine 的 agent 进程；listener 的 fd 就在这个进程里。
	in := &instance{info: Machine{ID: "probe", AgentPID: os.Getpid()}}

	got := s.machineListens(in)

	var found *Listen
	for i := range got {
		if got[i].Port == wantPort {
			found = &got[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("未探测到监听端口 %d；实际 %+v", wantPort, got)
	}
	if found.PID != os.Getpid() {
		t.Fatalf("端口 %d 的 pid = %d，期望 %d", wantPort, found.PID, os.Getpid())
	}
	if found.Proc == "" {
		t.Fatalf("端口 %d 的 proc 不应为空", wantPort)
	}

	// 结果按端口升序。
	for i := 1; i < len(got); i++ {
		if got[i-1].Port > got[i].Port {
			t.Fatalf("结果未按端口升序: %+v", got)
		}
	}
}
