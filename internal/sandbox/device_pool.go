package sandbox

// device provider 的多机（资源池）模式。
//
// 单设备模式（现状）完全不动：`Options.DeviceURL != ""` 时 NewDevicePool 直接
// 返回 device.go 的 NewDevice(opts)，一个字节的行为都不改，避免回归。
//
// 池模式只在 `DeviceURL == "" && DeviceRegistry != nil` 时启用：每次 Create 向
// 注册表 Pick 一台满足能力与负载的设备，再在那台设备上建 machine。
//
// 关键取舍：**不复制 HTTP 层**。注册表里的每台设备都被包成一个
// device.go 的 deviceProvider（用该设备自己的 URL/Token 构造），于是
// 请求拼装、错误映射（404→ErrNotFound、502/503→ErrNotRunning）、endpoint 推导、
// parseTemplate 全部复用同一份实现；句柄 deviceSandbox 天然记着自己属于哪台设备，
// 后续 Exec/Pause/Resume/Kill/Info 都打到那台设备上。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/WangYulong666/astra-agent/internal/device"
	"github.com/WangYulong666/astra-agent/internal/phone"
)

// devicePoolAttempts 是 Create 的最大尝试次数：每次失败换一台设备（把失败设备
// 加进 Exclude 再 Pick），超过就整体报错。取 3 是因为「刚掉线」通常是偶发，
// 再多也只是把一次 Create 拖成几十秒。
const devicePoolAttempts = 3

// NewDevicePool 是 device provider 的统一入口。
//
//   - DeviceURL != ""                      → 单设备模式（NewDevice，行为不变）
//   - DeviceURL == "" && Registry != nil   → 池模式
//   - 两者都为空                           → 仍走 NewDevice，由它给出「未配置 DeviceURL」
//     的明确错误（构造期不能返回 error，这个约定见 NewDevice 的注释）
func NewDevicePool(opts Options) Provider {
	if strings.TrimSpace(opts.DeviceURL) == "" && opts.DeviceRegistry != nil {
		return &devicePoolProvider{
			opts:     opts,
			registry: opts.DeviceRegistry,
			owners:   make(map[string]string),
		}
	}
	return NewDevice(opts)
}

// devicePoolProvider 是池模式的 provider。只读配置 + 一张 machine→device 映射表，
// 可被多个 goroutine 并发使用。
type devicePoolProvider struct {
	opts     Options
	registry device.Manager

	mu sync.RWMutex
	// owners 是 machineID → deviceID。它只是**加速定位**的缓存：
	// 丢了（进程重启、另一副本建的 machine）也能靠遍历注册表找回，
	// 所以不落盘、不做一致性保证。
	owners map[string]string
}

func (p *devicePoolProvider) Name() string { return "device" }

func (p *devicePoolProvider) String() string {
	return fmt.Sprintf("device(pool: %d 台已映射 machine)", p.mapped())
}

// providerFor 把注册表里的一台设备包成 device.go 的单设备 provider。
//
// 每次都现构造而不缓存：设备可能被 Update 改 URL/Token，缓存会把旧凭据用下去；
// 构造代价只是一个 http.Client（Transport 为 nil 时复用 http.DefaultTransport，
// 连接池不会漏）。
func (p *devicePoolProvider) providerFor(d device.Device) (*deviceProvider, error) {
	dp, ok := NewDevice(Options{
		DeviceURL:   d.URL,
		DeviceToken: d.Token,
		Verbose:     p.opts.Verbose,
	}).(*deviceProvider)
	if !ok {
		return nil, fmt.Errorf("sandbox: device 池内部错误：NewDevice 未返回 *deviceProvider（设备 %s/%s）", d.Name, d.ID)
	}
	if dp.cfgErr != nil {
		return nil, fmt.Errorf("sandbox: device 池设备 %s/%s 配置不可用: %w", d.Name, d.ID, dp.cfgErr)
	}
	return dp, nil
}

// Create 在池里挑一台设备建 machine。
func (p *devicePoolProvider) Create(ctx context.Context, req CreateRequest) (Sandbox, error) {
	if err := validateID(req.ID); err != nil {
		return nil, err
	}
	// runtime/rootfs 复用 device.go 的 parseTemplate（不复制一份，否则两边会漂移）。
	rt, rootfs := parseTemplate(req.Template)

	// 注册表的 Running 是 30s 巡检快照（最终一致）。刚建完一台紧接着再建第二台时，
	// 快照还没刷新，两台都显示 0/1，会把两个会话堆到同一台（e2e 实测复现）。
	// 所以把本进程已知的负载喂给 Pick：容量判定与排序都用 max(快照, 本地)。
	// 不用「预排除」——那会让报错文案变成「本轮已排除」，用户看不出真正原因是满载。
	localLoad := p.localLoad()
	var exclude []string
	var lastErr error
	for attempt := 1; attempt <= devicePoolAttempts; attempt++ {
		// TenantID 故意留空（不限租户）：CreateRequest 与 Options 里都没有租户字段，
		// provider 无从得知也不该猜。租户隔离由 API 层在**注册设备时**保证
		// （device.AddRequest.TenantID 来自 principal），provider 不重复做一遍过滤。
		d, err := p.registry.Pick(ctx, device.PickRequest{
			Runtime:   rt,
			Rootfs:    rootfs,
			Exclude:   exclude,
			LocalLoad: localLoad,
		})
		if err != nil {
			// 挑不到设备：原样保留 Pick 的原因（ErrNoDevice 的文本里写了卡在哪一条：
			// 离线 / 满载 / 没装这个 rootfs），不能吞成「创建失败」。
			return nil, fmt.Errorf("sandbox: device 池挑选设备失败: %w", err)
		}

		sb, err := p.createOn(ctx, d, req)
		if err == nil {
			p.bind(req.ID, d.ID)
			// 建完立刻刷新这台设备的快照，让 Running/Online 立刻反映现实
			//（否则 CLI 与调度还要等下一个巡检周期）。失败不影响本次创建。
			if _, rerr := p.registry.Refresh(ctx, d.ID); rerr != nil {
				log.Printf("sandbox: device 池刷新设备 %s 失败（忽略，不影响本次创建）: %v", d.Name, rerr)
			}
			return sb, nil
		}
		lastErr = err
		exclude = append(exclude, d.ID)
		log.Printf("sandbox: device 池第 %d/%d 次尝试失败（设备 %s/%s）: %v；换下一台重试",
			attempt, devicePoolAttempts, d.Name, d.ID, err)
		// ctx 已取消/超时就不必再换设备了，换了也发不出去。
		if ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("sandbox: device 池连续 %d 次建 machine 失败: %w", devicePoolAttempts, lastErr)
}

// createOn 在指定设备上建 machine。走 deviceProvider.Create，
// 于是 payload 形状、幂等、错误映射全与单设备模式一致。
func (p *devicePoolProvider) createOn(ctx context.Context, d device.Device, req CreateRequest) (Sandbox, error) {
	dp, err := p.providerFor(d)
	if err != nil {
		return nil, err
	}
	return dp.Create(ctx, req)
}

// Acquire 接管已存在的 machine。
func (p *devicePoolProvider) Acquire(ctx context.Context, id string) (Sandbox, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	d, m, err := p.locate(ctx, id)
	if err != nil {
		return nil, err
	}
	if m.State != phone.StateRunning {
		return nil, fmt.Errorf("%w: device machine %s（设备 %s/%s）状态为 %q，可尝试 Resume",
			ErrNotRunning, id, d.Name, d.ID, m.State)
	}
	dp, err := p.providerFor(d)
	if err != nil {
		return nil, err
	}
	p.bind(id, d.ID)
	// wrap 出来的句柄绑定在这台设备的 provider 上，后续操作都打到这台设备。
	return dp.wrap(id, m), nil
}

// Destroy 定位设备后删除；找不到（等于 404）视为已不存在，幂等。
func (p *devicePoolProvider) Destroy(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	d, _, err := p.locate(ctx, id)
	p.unbind(id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	dp, err := p.providerFor(d)
	if err != nil {
		return err
	}
	// deviceProvider.Destroy 内部已把 404 当成功。
	return dp.Destroy(ctx, id)
}

// List 合并所有设备上的 machine。Detail 带上 device=<name>/<id>：
// 池模式下「哪台机器」是排障的第一问题，不写进去等于把用户推去翻注册表。
func (p *devicePoolProvider) List(ctx context.Context) ([]Info, error) {
	devs, err := p.registry.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("sandbox: device 池列出设备失败: %w", err)
	}
	out := make([]Info, 0, len(devs))
	var firstErr error
	okDevs := 0
	for _, d := range devs {
		dp, err := p.providerFor(d)
		if err != nil {
			p.logf("device 池跳过设备 %s/%s: %v", d.Name, d.ID, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		var list phone.MachineList
		if err := dp.call(ctx, deviceTimeout, http.MethodGet, phone.PathMachines, nil, &list); err != nil {
			// 单台设备掉线不该让整个 List 失败：其余设备的 machine 仍然要能看到。
			p.logf("device 池列举设备 %s/%s 失败: %v", d.Name, d.ID, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		okDevs++
		for _, m := range list.Machines {
			info := dp.info(m)
			info.Detail = withDeviceDetail(d, info.Detail)
			p.bind(m.ID, d.ID)
			out = append(out, info)
		}
	}
	// 一台都没连上时不能返回空列表：那是「连不上」，不是「没有沙箱」。
	if len(devs) > 0 && okDevs == 0 {
		return nil, fmt.Errorf("sandbox: device 池所有 %d 台设备都不可用: %w", len(devs), firstErr)
	}
	return out, nil
}

// locate 找出 machine 所在的设备。
//
// 先查映射表（热路径：worker 自己 Create 的 machine 一定命中）；没命中或命中后
// 查不到（映射过期：设备被删/换了地址/machine 已迁走），就遍历注册表全部设备，
// 逐台 GET /v1/machines 找。设备数量级是几台到几十台，这个代价可接受，
// 换来的是「映射丢了也能接管」，这对 failover 是硬要求。
func (p *devicePoolProvider) locate(ctx context.Context, id string) (device.Device, phone.Machine, error) {
	if devID, ok := p.lookup(id); ok {
		if d, err := p.registry.Get(ctx, devID); err == nil {
			if dp, perr := p.providerFor(d); perr == nil {
				var m phone.Machine
				if err := dp.call(ctx, deviceTimeout, http.MethodGet, machinePath(id), nil, &m); err == nil {
					return d, m, nil
				} else if !errors.Is(err, ErrNotFound) {
					p.logf("device 池映射指向的设备 %s/%s 不可用，回退全量扫描: %v", d.Name, d.ID, err)
				}
			}
		}
		// 落到下面的全量扫描。
	}

	devs, err := p.registry.List(ctx)
	if err != nil {
		return device.Device{}, phone.Machine{}, fmt.Errorf("sandbox: device 池列出设备失败: %w", err)
	}
	for _, d := range devs {
		dp, err := p.providerFor(d)
		if err != nil {
			p.logf("device 池跳过设备 %s/%s: %v", d.Name, d.ID, err)
			continue
		}
		var list phone.MachineList
		if err := dp.call(ctx, deviceTimeout, http.MethodGet, phone.PathMachines, nil, &list); err != nil {
			p.logf("device 池扫描设备 %s/%s 失败: %v", d.Name, d.ID, err)
			continue
		}
		for _, m := range list.Machines {
			if m.ID == id {
				p.bind(id, d.ID)
				return d, m, nil
			}
		}
	}
	return device.Device{}, phone.Machine{}, ErrNotFound
}

// withDeviceDetail 在 Detail 前挂上设备标识。
func withDeviceDetail(d device.Device, detail string) string {
	tag := "device=" + d.Name + "/" + d.ID
	if detail == "" {
		return tag
	}
	return tag + " " + detail
}

// localLoad 返回本进程已知的每台设备 machine 数（设备 id → 数量）。
// 只算本进程建的；别的控制面建的仍由巡检快照覆盖。
func (p *devicePoolProvider) localLoad() map[string]int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.owners) == 0 {
		return nil
	}
	out := make(map[string]int, len(p.owners))
	for _, devID := range p.owners {
		out[devID]++
	}
	return out
}

func (p *devicePoolProvider) bind(machineID, deviceID string) {
	p.mu.Lock()
	p.owners[machineID] = deviceID
	p.mu.Unlock()
}

func (p *devicePoolProvider) unbind(machineID string) {
	p.mu.Lock()
	delete(p.owners, machineID)
	p.mu.Unlock()
}

func (p *devicePoolProvider) lookup(machineID string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	id, ok := p.owners[machineID]
	return id, ok
}

func (p *devicePoolProvider) mapped() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.owners)
}

// logf 只在 Verbose 下打日志：全量扫描会逐台走一遍，默认静音免得刷屏。
// Create 的重试是无条件 log.Printf——那是真出问题了，必须留痕。
func (p *devicePoolProvider) logf(format string, v ...any) {
	if p.opts.Verbose {
		log.Printf("sandbox: "+format, v...)
	}
}

// 让编译器提醒接口漂移时同步实现。
var (
	_ Provider     = (*devicePoolProvider)(nil)
	_ fmt.Stringer = (*devicePoolProvider)(nil)
)
