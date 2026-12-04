// 本文件实现 device.Manager：设备注册表（登记 / 探测 / 调度）。
//
// 三件事，对应三个设计取舍：
//
//  1. **探测与状态分离**：探测是网络 IO，绝不在持锁时做。做法是「锁内取快照 → 锁外探测
//     → 重新加锁写回并确认设备还在」。这样一台手机卡住（超时 5s）不会阻塞整个注册表的读写，
//     也不会因为探测期间设备被删掉而把快照写回一个不存在的 id。
//
//  2. **离线判定用连续失败**：手机在 Wi-Fi/蜂窝切换、App 被系统冻结时，单次探测失败是常态。
//     一次抖动就判离线 → 调度会把负载全甩给剩下的设备 → 剩下的被打满 → 雪崩。
//     所以 Fails 累加到 OfflineAfter 才置 Online=false，且成功后立刻清零。
//
//  3. **Pick 必须可解释**：挑不到设备时如果只返回「没有设备」，用户和排障都无从下手。
//     这里对每台设备按固定顺序判定「卡在哪一条」，全部不满足时把原因汇总进 error；
//     排序用全序比较器（最后按 ID 兜底），保证同样输入必然得到同样结果。
package device

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/WangYulong666/astra-agent/internal/phone"
)

const (
	defaultInterval     = 30 * time.Second
	defaultTimeout      = 5 * time.Second
	defaultOfflineAfter = 3

	// probeConcurrency 是 RefreshAll 的并发上限。手机侧 harness 是单端口小服务，
	// 一次打太多请求反而会把它们挤掉；8 够用又不至于把某台打死。
	probeConcurrency = 8

	// errTextLimit 是 LastError 的长度上限（按字符，不是字节：中文错误不能被切成半个字）。
	errTextLimit = 200
	// respLimit 是探测响应体的读取上限。协议响应都很小，防御性兜底。
	respLimit = 1 << 20

	// fileVersion 写进持久化文件，方便以后加字段时识别老文件。
	fileVersion = 1

	// pickReasonLimit 是 ErrNoDevice 里最多列几台设备的原因。
	pickReasonLimit = 5
)

// diskEntry 是落盘用的设备形状。
//
// Device.Token 是 json:"-"（绝不能出现在任何列表接口里），但注册表**必须**能把它存下来
// ——否则重启后控制面就再也驱动不了那台手机。所以这里嵌一个 Device 再单独补一个 Token 字段：
// 匿名嵌入的字段会被 encoding/json 展平，Device.Token 因为 tag 是 "-" 不会与之冲突。
type diskEntry struct {
	Device
	Token string `json:"token,omitempty"`
}

type diskFile struct {
	Version int         `json:"version"`
	Devices []diskEntry `json:"devices"`
}

// registry 是 Manager 的实现。
type registry struct {
	mu   sync.RWMutex
	devs map[string]Device // 值类型：换出即换入，外部拿不到内部指针

	path         string
	interval     time.Duration
	timeout      time.Duration
	offlineAfter int
	log          interface{ Printf(format string, v ...any) }

	// client 专用且带超时。**不复用 http.DefaultClient**：它没有 Timeout，
	// 一台不响应的手机会把探测 goroutine 永久挂住。
	client *http.Client

	stopOnce sync.Once
	stop     chan struct{}
	bgCancel context.CancelFunc
	wg       sync.WaitGroup
}

// New 构造注册表并启动后台巡检。
func New(cfg Config) (Manager, error) {
	r := &registry{
		devs:         make(map[string]Device),
		path:         cfg.Path,
		interval:     cfg.Interval,
		timeout:      cfg.Timeout,
		offlineAfter: cfg.OfflineAfter,
		log:          cfg.Logger,
		stop:         make(chan struct{}),
	}
	if r.interval <= 0 {
		r.interval = defaultInterval
	}
	if r.timeout <= 0 {
		r.timeout = defaultTimeout
	}
	if r.offlineAfter <= 0 {
		r.offlineAfter = defaultOfflineAfter
	}
	r.client = &http.Client{Timeout: r.timeout}

	if r.path != "" {
		if err := r.load(); err != nil {
			return nil, err
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	r.bgCancel = cancel
	r.wg.Add(1)
	go r.loop(ctx)
	return r, nil
}

func (r *registry) logf(format string, v ...any) {
	if r.log != nil {
		r.log.Printf(format, v...)
	}
}

// ── 后台巡检 ────────────────────────────────────────────────────

func (r *registry) loop(ctx context.Context) {
	defer r.wg.Done()
	t := time.NewTicker(r.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.stop:
			return
		case <-t.C:
			if err := r.RefreshAll(ctx); err != nil {
				r.logf("device: 巡检中断: %v", err)
			}
		}
	}
}

// Close 停后台巡检。幂等：第二次调用只是再等一次（已经结束的）goroutine。
func (r *registry) Close() error {
	r.stopOnce.Do(func() {
		if r.bgCancel != nil {
			r.bgCancel() // 让正在飞的探测立刻收手，不必等满 timeout
		}
		close(r.stop)
	})
	r.wg.Wait()
	return nil
}

// ── CRUD ────────────────────────────────────────────────────────

func (r *registry) Add(ctx context.Context, req AddRequest) (Device, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return Device{}, errors.New("device: name 不能为空")
	}
	if req.MaxMachines < 0 {
		return Device{}, fmt.Errorf("device: maxMachines 不能为负（得到 %d）", req.MaxMachines)
	}
	base, err := normalizeURL(req.URL)
	if err != nil {
		return Device{}, err
	}

	now := time.Now()
	d := Device{
		Name:        name,
		URL:         base,
		Token:       req.Token,
		TenantID:    req.TenantID,
		Labels:      copyLabels(req.Labels),
		Enabled:     true, // 新登记的设备默认启用；停用是显式动作
		MaxMachines: req.MaxMachines,
		CreatedAt:   now,
	}

	r.mu.Lock()
	if r.nameTakenLocked(name, "") {
		r.mu.Unlock()
		return Device{}, ErrDuplicate
	}
	id, err := r.newIDLocked()
	if err != nil {
		r.mu.Unlock()
		return Device{}, err
	}
	d.ID = id
	r.devs[id] = d
	if err := r.persistLocked(); err != nil {
		delete(r.devs, id) // 写盘失败就整体回滚：内存与磁盘必须一致
		r.mu.Unlock()
		return Device{}, err
	}
	r.mu.Unlock()

	if req.ProbeNow {
		// 失败也照样登记：探测结果（含 LastError）写回快照，error 不往上传。
		r.probeInto(ctx, id, d)
	}
	return r.get(id)
}

func (r *registry) Update(ctx context.Context, id string, req UpdateRequest) (Device, error) {
	r.mu.Lock()
	old, ok := r.devs[id]
	if !ok {
		r.mu.Unlock()
		return Device{}, ErrNotFound
	}
	d := old

	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" {
			r.mu.Unlock()
			return Device{}, errors.New("device: name 不能为空")
		}
		if name != d.Name && r.nameTakenLocked(name, id) {
			r.mu.Unlock()
			return Device{}, ErrDuplicate
		}
		d.Name = name
	}
	// 换了地址或凭据，旧的在线状态与能力快照就不可信了，必须重新探测。
	reprobe := false
	if req.URL != nil {
		base, err := normalizeURL(*req.URL)
		if err != nil {
			r.mu.Unlock()
			return Device{}, err
		}
		if base != d.URL {
			d.URL = base
			reprobe = true
		}
	}
	if req.Token != nil && *req.Token != d.Token {
		d.Token = *req.Token
		reprobe = true
	}
	if req.Labels != nil {
		d.Labels = copyLabels(*req.Labels)
	}
	if req.Enabled != nil {
		d.Enabled = *req.Enabled
	}
	if req.MaxMachines != nil {
		if *req.MaxMachines < 0 {
			r.mu.Unlock()
			return Device{}, fmt.Errorf("device: maxMachines 不能为负（得到 %d）", *req.MaxMachines)
		}
		d.MaxMachines = *req.MaxMachines
	}

	r.devs[id] = d
	if err := r.persistLocked(); err != nil {
		r.devs[id] = old
		r.mu.Unlock()
		return Device{}, err
	}
	r.mu.Unlock()

	if reprobe {
		r.probeInto(ctx, id, d)
	}
	return r.get(id)
}

func (r *registry) Remove(ctx context.Context, id string) error {
	r.mu.Lock()
	old, ok := r.devs[id]
	if !ok {
		r.mu.Unlock()
		return ErrNotFound
	}
	delete(r.devs, id)
	if err := r.persistLocked(); err != nil {
		r.devs[id] = old
		r.mu.Unlock()
		return err
	}
	r.mu.Unlock()
	return nil
}

func (r *registry) Get(ctx context.Context, id string) (Device, error) {
	return r.get(id)
}

func (r *registry) List(ctx context.Context) ([]Device, error) {
	r.mu.RLock()
	out := make([]Device, 0, len(r.devs))
	for _, d := range r.devs {
		out = append(out, cloneDevice(d))
	}
	r.mu.RUnlock()
	// 名字 + id 兜底：让列表顺序稳定，调用方 diff 起来不抖。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// get 返回副本；不存在返回 ErrNotFound。
func (r *registry) get(id string) (Device, error) {
	r.mu.RLock()
	d, ok := r.devs[id]
	r.mu.RUnlock()
	if !ok {
		return Device{}, ErrNotFound
	}
	return cloneDevice(d), nil
}

func (r *registry) nameTakenLocked(name, exceptID string) bool {
	for id, d := range r.devs {
		if id != exceptID && d.Name == name {
			return true
		}
	}
	return false
}

func (r *registry) newIDLocked() (string, error) {
	for i := 0; i < 8; i++ {
		var b [6]byte // 12 位 hex
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("device: 生成 id 失败: %w", err)
		}
		id := hex.EncodeToString(b[:])
		if _, exists := r.devs[id]; !exists {
			return id, nil
		}
	}
	return "", errors.New("device: 生成唯一 id 失败")
}

// normalizeURL 校验并规范化 harness 地址：只允许 http/https，只去掉尾部 "/"。
// 不重排路径——harness 可能挂在反向代理的子路径下。
func normalizeURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("device: url 不能为空")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("device: url %q 不是合法 URL: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("device: url %q 的 scheme 必须是 http 或 https（得到 %q）", raw, u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("device: url %q 缺少主机名", raw)
	}
	return strings.TrimRight(s, "/"), nil
}

// ── 探测 ────────────────────────────────────────────────────────

func (r *registry) Refresh(ctx context.Context, id string) (Device, error) {
	r.mu.RLock()
	d, ok := r.devs[id]
	r.mu.RUnlock()
	if !ok {
		return Device{}, ErrNotFound
	}
	r.probeInto(ctx, id, d)
	return r.get(id)
}

// RefreshAll 并发探测全部设备（并发上限 probeConcurrency）。
// 单台探测失败不算 RefreshAll 失败——失败是「设备状态」，已经写进各自的快照。
func (r *registry) RefreshAll(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.RLock()
	targets := make([]Device, 0, len(r.devs))
	for _, d := range r.devs {
		targets = append(targets, d)
	}
	r.mu.RUnlock()

	sem := make(chan struct{}, probeConcurrency)
	var wg sync.WaitGroup
	for _, d := range targets {
		wg.Add(1)
		go func(d Device) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			r.probeInto(ctx, d.ID, d)
		}(d)
	}
	wg.Wait()
	return ctx.Err()
}

// probeInto 在锁外探测一台设备并把结果写回。
// 调用方已取消（ctx.Err() != nil）时**不写回**：取消不是设备的错，
// 不该让它攒一次 Fails、更不该在 Close 时把整表打成离线。
func (r *registry) probeInto(ctx context.Context, id string, d Device) {
	if ctx.Err() != nil {
		return
	}
	res, err := r.probeOnce(ctx, d)
	if ctx.Err() != nil {
		return
	}
	r.applyProbe(id, res, err)
}

// probeResult 是一次成功探测的快照。
type probeResult struct {
	probe   *phone.Probe
	running int
}

// probeOnce 探一台设备：/v1/probe 拿能力，/v1/machines 数负载。两步都成功才算在线。
func (r *registry) probeOnce(ctx context.Context, d Device) (*probeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	var p phone.Probe
	if err := r.getJSON(ctx, d, phone.PathProbe, &p); err != nil {
		return nil, err
	}
	var list phone.MachineList
	if err := r.getJSON(ctx, d, phone.PathMachines, &list); err != nil {
		return nil, err
	}
	return &probeResult{probe: &p, running: len(list.Machines)}, nil
}

func (r *registry) getJSON(ctx context.Context, d Device, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.URL+path, nil)
	if err != nil {
		return fmt.Errorf("构造请求 %s 失败: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	// /v1/probe 本身免鉴权，但带上 token 无害，且 machines 必须带。
	if d.Token != "" {
		req.Header.Set("Authorization", "Bearer "+d.Token)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("请求 %s 失败: %w", path, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, respLimit))
	if err != nil {
		return fmt.Errorf("读取 %s 响应失败: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.Join(strings.Fields(string(body)), " ")
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return fmt.Errorf("%s 返回 %d: %s", path, resp.StatusCode, msg)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s 响应解析失败: %w", path, err)
	}
	return nil
}

// applyProbe 把探测结果写回。写回时重新加锁并确认设备还在（探测期间可能被 Remove）。
func (r *registry) applyProbe(id string, res *probeResult, probeErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devs[id]
	if !ok {
		return
	}
	if probeErr != nil {
		d.Fails++
		d.LastError = truncateErrText(probeErr.Error())
		// 只有连续失败到阈值才判离线：单次抖动（切网、系统冻结 App）不算掉线。
		if d.Fails >= r.offlineAfter {
			d.Online = false
		}
	} else {
		d.Online = true
		d.Fails = 0
		d.LastError = ""
		d.LastSeen = time.Now()
		d.Probe = res.probe
		d.Running = res.running
	}
	r.devs[id] = d
}

// ── 调度 ────────────────────────────────────────────────────────

func (r *registry) Pick(ctx context.Context, req PickRequest) (Device, error) {
	if err := ctx.Err(); err != nil {
		return Device{}, err
	}
	r.mu.RLock()
	all := make([]Device, 0, len(r.devs))
	for _, d := range r.devs {
		all = append(all, cloneDevice(d))
	}
	r.mu.RUnlock()
	// 先按 ID 排一遍：map 迭代顺序随机，而后面的淘汰原因汇总要可复现。
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })

	exclude := make(map[string]struct{}, len(req.Exclude))
	for _, id := range req.Exclude {
		exclude[id] = struct{}{}
	}

	var cands []Device
	var reasons []string
	for i := range all {
		d := all[i]
		if reason := rejectReason(&d, req, exclude); reason != "" {
			reasons = append(reasons, fmt.Sprintf("%s(%s): %s", d.Name, d.ID, reason))
			continue
		}
		cands = append(cands, d)
	}
	if len(cands) == 0 {
		return Device{}, noDeviceError(reasons, len(all))
	}
	sort.Slice(cands, func(i, j int) bool { return pickLess(&cands[i], &cands[j], req) })
	return cands[0], nil
}

// rejectReason 按固定顺序判定一台设备卡在哪一条，返回空串表示可选。
//
// 顺序即优先级：先说「人为关掉的」，再说「客观不可用」，最后才是「能力不匹配」——
// 用户看到的第一条原因就是最该先处理的那条。
func rejectReason(d *Device, req PickRequest, exclude map[string]struct{}) string {
	if !d.Enabled {
		return "已停用"
	}
	if !d.Online {
		return fmt.Sprintf("离线（lastError=%s）", orNone(d.LastError))
	}
	if _, ok := exclude[d.ID]; ok {
		return "本轮已排除"
	}
	if req.TenantID != "" && d.TenantID != req.TenantID {
		return "不属于该租户"
	}
	if d.MaxMachines > 0 && effRunning(d, req) >= d.MaxMachines {
		return fmt.Sprintf("已满载（%d/%d）", effRunning(d, req), d.MaxMachines)
	}
	if k, v, ok := missingLabel(d.Labels, req.Labels); !ok {
		return fmt.Sprintf("标签不匹配（缺 %s=%s）", k, v)
	}
	if req.Runtime == phone.RuntimeProot {
		if d.Probe == nil || !d.Probe.Proot.Available {
			return prootUnavailable(d.Probe)
		}
		// Rootfs 为空时不检查发行版：调用方没指定，装了什么都行。
		if req.Rootfs != "" && !containsString(d.Probe.Proot.Distros, req.Rootfs) {
			return fmt.Sprintf("未安装 rootfs %s（已装：%s）", req.Rootfs, distrosText(d.Probe.Proot.Distros))
		}
	}
	return ""
}

// effRunning 是「此刻这台设备上真实的 machine 数」：巡检快照与调用方已知负载取较大者。
// 调用方刚建完 machine 时快照还没刷新，只信快照会把两个会话堆到同一台（实测复现）。
func effRunning(d *Device, req PickRequest) int {
	if n, ok := req.LocalLoad[d.ID]; ok && n > d.Running {
		return n
	}
	return d.Running
}

// pickLess 是全序比较器：Running 少 → 余量大的优先 → 最近见过的优先 → ID 兜底。
// 最后一条保证「同样输入必然同样结果」，否则 map 迭代顺序会让排障变成玄学。
func pickLess(a, b *Device, req PickRequest) bool {
	if ra, rb := effRunning(a, req), effRunning(b, req); ra != rb {
		return ra < rb
	}
	if ca, cb := capacityRank(a.MaxMachines), capacityRank(b.MaxMachines); ca != cb {
		return ca > cb
	}
	if !a.LastSeen.Equal(b.LastSeen) {
		return a.LastSeen.After(b.LastSeen)
	}
	return a.ID < b.ID
}

// capacityRank 把「不限」（MaxMachines==0）当成最大余量。
func capacityRank(maxMachines int) int {
	if maxMachines <= 0 {
		return math.MaxInt
	}
	return maxMachines
}

func noDeviceError(reasons []string, total int) error {
	if total == 0 {
		return fmt.Errorf("%w: 注册表里没有任何设备", ErrNoDevice)
	}
	var b strings.Builder
	for i, reason := range reasons {
		if i == pickReasonLimit {
			fmt.Fprintf(&b, "…等 %d 台", len(reasons))
			break
		}
		if i > 0 {
			b.WriteString("；")
		}
		b.WriteString(reason)
	}
	// 用 %w 包住 ErrNoDevice：provider 靠 errors.Is 决定「换一台」还是「整体不可用」。
	return fmt.Errorf("%w: %s", ErrNoDevice, b.String())
}

func missingLabel(have, want map[string]string) (string, string, bool) {
	if len(want) == 0 {
		return "", "", true
	}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys) // 缺多个标签时报哪一个也要稳定
	for _, k := range keys {
		if v, ok := have[k]; !ok || v != want[k] {
			return k, want[k], false
		}
	}
	return "", "", true
}

func prootUnavailable(p *phone.Probe) string {
	if p == nil {
		return "不支持 proot（尚未探测到能力）"
	}
	if p.Proot.Reason != "" {
		return fmt.Sprintf("不支持 proot（%s）", p.Proot.Reason)
	}
	return "不支持 proot"
}

func distrosText(distros []string) string {
	if len(distros) == 0 {
		return "无"
	}
	return strings.Join(distros, ",")
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func orNone(s string) string {
	if s == "" {
		return "无"
	}
	return s
}

// ── 持久化 ──────────────────────────────────────────────────────

// load 启动时读文件。**损坏不 panic、不覆盖原文件**：先把字节原样备份成 .corrupt，
// 再当空表继续跑——控制面不该因为一个坏文件起不来，用户的数据也还在盘上。
func (r *registry) load() error {
	data, err := os.ReadFile(r.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("device: 读取 %s 失败: %w", r.path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	var f diskFile
	if err := json.Unmarshal(data, &f); err != nil {
		r.backupCorrupt(data, err)
		return nil
	}
	for _, e := range f.Devices {
		d := e.Device
		if d.ID == "" || strings.TrimSpace(d.Name) == "" {
			r.logf("device: 忽略 %s 里的无效条目（id=%q name=%q）", r.path, d.ID, d.Name)
			continue
		}
		if _, dup := r.devs[d.ID]; dup {
			r.logf("device: 忽略 %s 里重复的 id %q", r.path, d.ID)
			continue
		}
		if r.nameTakenLocked(d.Name, "") {
			r.logf("device: 忽略 %s 里重名的设备 %q", r.path, d.Name)
			continue
		}
		d.Token = e.Token
		r.devs[d.ID] = d
	}
	return nil
}

func (r *registry) backupCorrupt(data []byte, cause error) {
	backup := r.path + ".corrupt"
	if err := os.WriteFile(backup, data, 0o600); err != nil {
		r.logf("device: 注册表 %s 已损坏（%v），且备份到 %s 失败: %v；本次按空表运行，原文件保持不变",
			r.path, cause, backup, err)
		return
	}
	r.logf("device: 注册表 %s 已损坏（%v），已备份为 %s；本次按空表运行，原文件未被覆盖",
		r.path, cause, backup)
}

// persistLocked 落盘。调用方必须持有写锁：把「改内存」和「写文件」放进同一个临界区，
// 写失败就能干净回滚，内存与磁盘不会各说各话。
func (r *registry) persistLocked() error {
	if r.path == "" {
		return nil
	}
	f := diskFile{Version: fileVersion, Devices: make([]diskEntry, 0, len(r.devs))}
	for _, d := range r.devs {
		f.Devices = append(f.Devices, diskEntry{Device: d, Token: d.Token})
	}
	sort.Slice(f.Devices, func(i, j int) bool { return f.Devices[i].ID < f.Devices[j].ID })
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("device: 编码 %s 失败: %w", r.path, err)
	}
	if err := writeFileAtomic(r.path, data); err != nil {
		return fmt.Errorf("device: 写入 %s 失败: %w", r.path, err)
	}
	return nil
}

// writeFileAtomic 是「临时文件 + rename」：rename 在同一文件系统内是原子的，
// 进程在写到一半时被杀，磁盘上要么是完整的旧文件，要么是完整的新文件。
// 权限 0600：文件里有 harness token，能驱动别人的机器。
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	tmpName = "" // rename 成功，别再删
	return nil
}

// ── 小工具 ──────────────────────────────────────────────────────

// cloneDevice 深拷贝：Labels map 与 Probe 里的切片都要拷。
// 调用方拿到的是副本，改它不能影响内部状态——否则「Get 之后改一下」就成了隐蔽的竞态源。
func cloneDevice(d Device) Device {
	out := d
	out.Labels = copyLabels(d.Labels)
	out.Probe = cloneProbe(d.Probe)
	return out
}

func copyLabels(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneProbe(p *phone.Probe) *phone.Probe {
	if p == nil {
		return nil
	}
	c := *p
	c.Proot.Distros = append([]string(nil), p.Proot.Distros...)
	c.ExecDirs = append([]phone.ExecProbe(nil), p.ExecDirs...)
	c.Warnings = append([]string(nil), p.Warnings...)
	return &c
}

// truncateErrText 压成单行并截到 errTextLimit 个字符（不切半个 UTF-8 字符）。
func truncateErrText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= errTextLimit {
		return s
	}
	return string([]rune(s)[:errTextLimit-1]) + "…"
}
