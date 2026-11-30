//go:build !linux

package phone

// 非 Linux（darwin 等）没有 /proc：machineListens 必须返回空且不报错。
// 这样观测接口在开发机上也能被调用，不因平台差异 500。

import (
	"os"
	"testing"
)

func TestMachineListensUnsupported(t *testing.T) {
	s := newTestServer(t, nil)
	in := &instance{info: Machine{ID: "probe", AgentPID: os.Getpid()}}

	got := s.machineListens(in)
	if len(got) != 0 {
		t.Fatalf("非 Linux 上 machineListens 应返回空，得到 %+v", got)
	}
}
