package sandbox

// 端口发布：device provider 的可选能力。
//
// 手机里 agent 起的服务绑在回环上，外部访问不到。harness 提供端口发布接口，把某个
// guest 端口映射到手机回环的一个 host 端口（TCP 转发，见 internal/phone/ports.go）。
// 控制面通过 PortPublisher 调它，供后续隧道/调试使用。
//
// 不改 device.go：这里给 deviceSandbox 追加方法，并复用 device.go 的 call/do 与
// 统一错误映射（404 → ErrNotFound 等）。machine id 与 base URL 都在 deviceSandbox
// 句柄里（id + p.base），无需另存。

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/WangYulong666/astra-agent/internal/phone"
)

// PortPublisher 是 device provider 的可选能力。
//
// 上层用类型断言探测：只有实现了它的 provider/句柄才支持端口发布。
type PortPublisher interface {
	// PublishPort 把 guestPort 发布到手机回环的一个 host 端口。
	// guestPort 是 guest 进程树里真实在听的端口；返回 harness 分配的 hostPort。
	PublishPort(ctx context.Context, guestPort int) (hostPort int, err error)
	// UnpublishPort 关闭 hostPort 对应的映射。映射不存在返回 ErrNotFound。
	UnpublishPort(ctx context.Context, hostPort int) error
}

// PublishPort 发 POST /v1/machines/{id}/ports，由 harness 自动分配 hostPort。
func (s *deviceSandbox) PublishPort(ctx context.Context, guestPort int) (int, error) {
	if guestPort < 1 || guestPort > 65535 {
		return 0, fmt.Errorf("sandbox: device guestPort %d 超出 1..65535", guestPort)
	}
	payload := phone.PublishPortRequest{GuestPort: guestPort} // HostPort 0 = 自动分配
	var m phone.PortMapping
	path := machinePath(s.id) + phone.PathPorts
	if err := s.p.call(ctx, deviceTimeout, http.MethodPost, path, payload, &m); err != nil {
		return 0, err
	}
	if m.HostPort < 1 || m.HostPort > 65535 {
		return 0, fmt.Errorf("sandbox: device 发布端口响应缺少有效 hostPort（得到 %d）", m.HostPort)
	}
	return m.HostPort, nil
}

// UnpublishPort 发 DELETE /v1/machines/{id}/ports/{hostPort}。404 → ErrNotFound。
func (s *deviceSandbox) UnpublishPort(ctx context.Context, hostPort int) error {
	if hostPort < 1 || hostPort > 65535 {
		return fmt.Errorf("sandbox: device hostPort %d 超出 1..65535", hostPort)
	}
	path := fmt.Sprintf("%s%s/%d", machinePath(s.id), phone.PathPorts, hostPort)
	err := s.p.call(ctx, deviceTimeout, http.MethodDelete, path, nil, nil)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	// 404 原样以 ErrNotFound 返回，调用方（errors.Is）自行决定是否视为幂等。
	return err
}

// 让编译器提醒接口漂移时同步实现。
var _ PortPublisher = (*deviceSandbox)(nil)
