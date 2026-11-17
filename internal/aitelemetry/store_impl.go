package aitelemetry

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 落盘实现：内存环 + 按天 JSONL。
//
// 分工很明确：
//   - 内存环（容量 MaxSpans）服务「最近」，查询几乎全部命在这里，不碰磁盘；
//   - JSONL 服务「历史」，按天切文件、超限滚动、按保留期删除。
//
// 三条不能破的边界（改之前先读 aitelemetry.go 顶部注释）：
//  1. Record 绝不阻塞。写盘只在后台协程里发生，队列满了就丢并计数。
//  2. 单行坏掉只跳过。一条被截断的 JSON 不能让整个查询 500——
//     那样运维在故障现场就什么都查不到了。
//  3. 删除只认严格命名的文件。绝不用通配符删目录：一条写错的正则
//     就够把用户的数据目录清空。

const (
	defaultMaxSpans      = 2000
	defaultMaxFileBytes  = 64 << 20
	defaultRetentionDays = 14
	defaultQueueSize     = 4096
	// defaultQueryLimit / maxQueryLimit 与 API 层 parseLimit(500, 5000) 对齐。
	defaultQueryLimit = 500
	maxQueryLimit     = 5000
	// closeDrainTimeout 是 Close 等后台把队列落完的上限：超时也返回，
	// 不能让一次停机卡死在这里。
	closeDrainTimeout = 3 * time.Second
	dayLayout         = "2006-01-02"
	// 连续写盘失败时日志的最小间隔：磁盘只读时按每秒几条的速率刷屏没有意义。
	writeErrLogEvery = 30 * time.Second
	// 查询时单个文件里保留的候选尾巴长度，避免一天的日志全进内存。
	scanKeepSlack = 64
)

// dayFileRe 是唯一允许被清理/查询的文件名形状：
// 2026-03-01.jsonl / 2026-03-01.7.jsonl。其它一律不碰。
var dayFileRe = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})(\.\d+)?\.jsonl$`)

type storeImpl struct {
	dir           string
	maxSpans      int
	maxFileBytes  int64
	retentionDays int
	clock         func() time.Time
	lg            *log.Logger

	queue chan Span

	// sendMu 把「向 queue 发送」与「close(queue)」串起来。
	// 只靠一个 atomic.Bool 是不够的：检查完 closed 到发送之间 Close 可能已经
	// 关了 channel，那样 Record 会 panic 到调用方——这是绝对不能发生的。
	sendMu       sync.RWMutex
	closed       atomic.Bool
	closeOnce    sync.Once
	shutdownDone chan struct{}
	quit         chan struct{}
	done         chan struct{}

	recorded atomic.Int64
	dropped  atomic.Int64
	badLines atomic.Int64

	// mu 保护内存环与统计字段。
	mu         sync.RWMutex
	ring       []Span
	head       int // 下一个写入槽位
	ringLen    int
	lastErr    string
	errStreak  int
	lastLogAt  time.Time
	lastBadLog time.Time

	// fileMu 保护当前打开的日文件。
	fileMu    sync.Mutex
	file      *os.File
	fileDay   string
	fileSeq   int
	fileBytes int64
}

func normalizeConfig(cfg Config) (Config, error) {
	if strings.TrimSpace(cfg.Dir) == "" {
		return cfg, errors.New("aitelemetry: 未配置存储目录（Config.Dir 为空）")
	}
	if cfg.MaxSpans <= 0 {
		cfg.MaxSpans = defaultMaxSpans
	}
	if cfg.MaxFileBytes <= 0 {
		cfg.MaxFileBytes = defaultMaxFileBytes
	}
	if cfg.RetentionDays <= 0 {
		cfg.RetentionDays = defaultRetentionDays
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueueSize
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	return cfg, nil
}

func openImpl(cfg Config) (Store, error) {
	cfg, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, fmt.Errorf("aitelemetry: 解析目录 %s 失败: %w", cfg.Dir, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("aitelemetry: 建目录 %s 失败: %w", dir, err)
	}

	s := &storeImpl{
		dir:           dir,
		maxSpans:      cfg.MaxSpans,
		maxFileBytes:  cfg.MaxFileBytes,
		retentionDays: cfg.RetentionDays,
		clock:         cfg.Clock,
		lg:            cfg.Logger,
		queue:         make(chan Span, cfg.QueueSize),
		shutdownDone:  make(chan struct{}),
		quit:          make(chan struct{}),
		done:          make(chan struct{}),
		ring:          make([]Span, cfg.MaxSpans),
	}
	// 启动时先清一次：进程可能停机超过保留期，等第一次定时清理就太晚了。
	s.cleanup()
	go s.loop()
	go s.maintain()
	return s, nil
}

// Record 非阻塞入队。
//
// 队列满 = 丢弃并累加 Dropped，绝不等待。宁可少一条 span，也不能让一次
// 模型调用卡在写盘上。
func (s *storeImpl) Record(sp Span) {
	if s.closed.Load() {
		s.dropped.Add(1)
		return
	}
	// Attrs 是引用类型：调用方之后改这张表会让后台协程读到半写的 map，
	// 在 -race 下就是数据竞争。进队前拷一份，代价只有几个键。
	if len(sp.Attrs) > 0 {
		attrs := make(map[string]string, len(sp.Attrs))
		for k, v := range sp.Attrs {
			attrs[k] = v
		}
		sp.Attrs = attrs
	}

	s.sendMu.RLock()
	defer s.sendMu.RUnlock()
	if s.closed.Load() { // 与 Close 抢跑：拿锁后再判一次
		s.dropped.Add(1)
		return
	}
	select {
	case s.queue <- sp:
		s.recorded.Add(1)
	default:
		s.dropped.Add(1)
	}
}

// loop 是唯一的写盘协程：串行消费队列，天然不需要给文件加写锁顺序。
// writeStall 是**测试专用**停顿点。生产路径为 nil，读一次 nil 的开销可忽略。
//
// 为什么需要它：要确定性地验证「队列满时 Record 不阻塞」，就得让写盘协程
// 真的停住。靠 GOMAXPROCS(1) 之类的调度假设是不成立的——写盘协程跑得快，
// 200 条一条都不会丢，测试就会偶发失败（本仓踩过）。
// 用 atomic.Value 而不是裸变量：测试在另一个 goroutine 里改它，裸变量会触发
// race detector（本仓踩过：-race 下直接红）。
var writeStall atomic.Value // func()

// setWriteStallHook 只给测试用；传 nil 表示移除。
func setWriteStallHook(fn func()) {
	if fn == nil {
		writeStall.Store(func() {})
		return
	}
	writeStall.Store(fn)
}

func (s *storeImpl) loop() {
	defer close(s.done)
	for sp := range s.queue {
		if fn, ok := writeStall.Load().(func()); ok && fn != nil {
			fn()
		}
		s.persist(sp)
	}
}

func (s *storeImpl) persist(sp Span) {
	if sp.ID == "" {
		sp.ID = newSpanID()
	}
	if sp.Start.IsZero() {
		sp.Start = s.clock()
	}
	// 先落盘再进环：测试与运维都能用「环里有这条」当作「已经尝试过写盘」。
	// 反过来的话，Recent 会先看到一条还没过 syscall 的记录。
	if err := s.appendLine(sp); err != nil {
		s.noteErr("写日志", err)
	} else {
		s.noteOK()
	}
	s.pushRing(sp)
}

// maintain 每天清一次过期文件。
func (s *storeImpl) maintain() {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-s.quit:
			return
		case <-t.C:
			s.cleanup()
		}
	}
}

// cleanup 删除超过保留期的日志。只认 dayFileRe 命中的名字，
// 目录、临时文件、用户自己放的东西都不动。
func (s *storeImpl) cleanup() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		s.noteErr("列出目录", err)
		return
	}
	now := s.clock().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	cutoff := today.AddDate(0, 0, -s.retentionDays)

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := dayFileRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue // 非本包命名的文件：一个字节都不碰
		}
		day, perr := time.ParseInLocation(dayLayout, m[1], time.UTC)
		if perr != nil {
			continue
		}
		if !day.Before(cutoff) {
			continue
		}
		if rerr := os.Remove(filepath.Join(s.dir, e.Name())); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			s.noteErr("删除过期文件", rerr)
		}
	}
}

func (s *storeImpl) pathFor(day string, seq int) string {
	if seq <= 0 {
		return filepath.Join(s.dir, day+".jsonl")
	}
	return filepath.Join(s.dir, fmt.Sprintf("%s.%d.jsonl", day, seq))
}

// appendLine 把一条 span 追加到当天文件，必要时滚动。
func (s *storeImpl) appendLine(sp Span) error {
	b, err := json.Marshal(sp)
	if err != nil {
		return err
	}
	line := make([]byte, 0, len(b)+1)
	line = append(line, b...)
	line = append(line, '\n')

	s.fileMu.Lock()
	defer s.fileMu.Unlock()

	day := sp.Start.UTC().Format(dayLayout)
	if s.file != nil && s.fileDay != day {
		if err := s.closeFileLocked(); err != nil {
			return err
		}
	}
	// 先判超限再写：留下半个文件比留下一条超长行更好排查。
	if s.file != nil && s.fileBytes > 0 && s.fileBytes+int64(len(line)) > s.maxFileBytes {
		if err := s.closeFileLocked(); err != nil {
			return err
		}
	}
	if s.file == nil {
		if err := s.openLocked(day); err != nil {
			return err
		}
	}

	n, err := s.file.Write(line)
	if err != nil {
		// 句柄可能已经坏了（磁盘满、被删、只读），关掉让下次重开，
		// 否则之后每一条都会在同一个坏句柄上失败。
		_ = s.closeFileLocked()
		return err
	}
	s.fileBytes += int64(n)
	return nil
}

// openLocked 打开当天最后一个未写满的文件；都满了就从下一个序号新建。
// 重启后继续往当天已有文件追加（O_APPEND），不会另起一份。
func (s *storeImpl) openLocked(day string) error {
	for seq := 0; seq < 10000; seq++ {
		p := s.pathFor(day, seq)
		size := int64(0)
		fi, err := os.Stat(p)
		switch {
		case err == nil:
			size = fi.Size()
		case errors.Is(err, os.ErrNotExist):
			// 新建
		default:
			return err
		}
		if s.maxFileBytes <= 0 || size < s.maxFileBytes {
			f, oerr := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if oerr != nil {
				return oerr
			}
			s.file, s.fileDay, s.fileSeq, s.fileBytes = f, day, seq, size
			return nil
		}
	}
	return fmt.Errorf("aitelemetry: %s 的文件序号已用尽", day)
}

func (s *storeImpl) closeFileLocked() error {
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file, s.fileDay, s.fileSeq, s.fileBytes = nil, "", 0, 0
	return err
}

// ── 内存环 ───────────────────────────────────────────────────

func (s *storeImpl) pushRing(sp Span) {
	s.mu.Lock()
	if n := len(s.ring); n > 0 {
		s.ring[s.head] = sp
		s.head = (s.head + 1) % n
		if s.ringLen < n {
			s.ringLen++
		}
	}
	s.mu.Unlock()
}

// snapshot 返回写入顺序（近似时间升序）的副本：最旧的一条在 index 0。
// 调用方要倒序自己翻，不要在这里排——环里的顺序就是「最近」的自然语义。
func (s *storeImpl) snapshot() []Span {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.ringLen == 0 {
		return nil
	}
	n := len(s.ring)
	start := s.head - s.ringLen
	if start < 0 {
		start += n
	}
	out := make([]Span, 0, s.ringLen)
	for i := 0; i < s.ringLen; i++ {
		out = append(out, s.ring[(start+i)%n])
	}
	return out
}

// ── 查询 ─────────────────────────────────────────────────────

func (s *storeImpl) Recent(limit int) []Span {
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	if limit > maxQueryLimit {
		limit = maxQueryLimit
	}
	mem := s.snapshot()
	if len(mem) == 0 {
		return []Span{}
	}
	out := make([]Span, 0, min(limit, len(mem)))
	for i := len(mem) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, mem[i])
	}
	return out
}

func (s *storeImpl) Query(f Filter) ([]Span, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = defaultQueryLimit
	}
	if limit > maxQueryLimit {
		limit = maxQueryLimit
	}

	out := make([]Span, 0, min(limit, 256))
	seen := make(map[string]struct{}, 64)

	// 第一段：内存环，倒序取（最新的先拿到）。
	mem := s.snapshot()
	for i := len(mem) - 1; i >= 0 && len(out) < limit; i-- {
		sp := mem[i]
		if !matchSpan(sp, f) {
			continue
		}
		out = append(out, sp)
		if sp.ID != "" {
			seen[sp.ID] = struct{}{}
		}
	}

	// 第二段：不足 Limit 才回落到日文件，从新到旧读。
	if len(out) < limit {
		for _, fr := range s.queryFiles(f.From, f.To) {
			if len(out) >= limit {
				break
			}
			out = append(out, s.scanFile(fr, f, limit-len(out), seen)...)
		}
	}

	sortSpansDesc(out)
	if out == nil {
		return []Span{}, nil
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Summary 在 Query 的结果上聚合。取最近 maxQueryLimit 条：聚合不该为了
// 「两周全量」把几百万条 span 拉进内存。
func (s *storeImpl) Summary(f Filter) (Summary, error) {
	now := s.clock()
	if f.To.IsZero() {
		f.To = now
	}
	if f.From.IsZero() {
		f.From = f.To.Add(-24 * time.Hour)
	}
	qf := f
	qf.Limit = maxQueryLimit // Limit 只影响条数，不影响过滤条件
	spans, err := s.Query(qf)
	if err != nil {
		return Summary{}, err
	}
	return Summarize(spans, f, now), nil
}

func (s *storeImpl) Stats() Stats {
	oldest := time.Time{}
	for _, sp := range s.snapshot() { // 取环内最早的一条；乱序写入也不能算错
		if sp.Start.IsZero() {
			continue
		}
		if oldest.IsZero() || sp.Start.Before(oldest) {
			oldest = sp.Start
		}
	}
	s.mu.RLock()
	lastErr := s.lastErr
	s.mu.RUnlock()

	files, bytes := s.dirUsage()
	return Stats{
		Recorded:  s.recorded.Load(),
		Dropped:   s.dropped.Load(),
		Files:     files,
		Bytes:     bytes,
		Oldest:    oldest,
		LastError: lastErr,
	}
}

func (s *storeImpl) dirUsage() (int, int64) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		s.noteErr("统计目录", err)
		return 0, 0
	}
	files, bytes := 0, int64(0)
	for _, e := range entries {
		if e.IsDir() || dayFileRe.FindStringSubmatch(e.Name()) == nil {
			continue
		}
		fi, ierr := e.Info()
		if ierr != nil {
			continue
		}
		files++
		bytes += fi.Size()
	}
	return files, bytes
}

func (s *storeImpl) Close() error {
	s.closeOnce.Do(func() {
		// 先关队列再等：写盘协程会 range 到把剩余条目全部落完。
		s.sendMu.Lock()
		s.closed.Store(true)
		close(s.queue)
		s.sendMu.Unlock()
		close(s.quit)

		select {
		case <-s.done:
		case <-time.After(closeDrainTimeout):
			s.noteErr("关闭", errors.New("后台落盘超时，队列可能未写完"))
		}

		s.fileMu.Lock()
		err := s.closeFileLocked()
		s.fileMu.Unlock()
		if err != nil {
			s.noteErr("关闭文件", err)
		}
		close(s.shutdownDone)
	})
	// 并发/重复 Close 都等到真正关完再返回（幂等）。
	<-s.shutdownDone
	return nil
}

// ── 文件查询 ─────────────────────────────────────────────────

type fileRef struct {
	path string
	day  string
	seq  int
}

// queryFiles 按 from/to 推断要读哪几个日文件，返回**从新到旧**的顺序
// （日期倒序，同一天内序号倒序——后滚出来的文件更新）。
func (s *storeImpl) queryFiles(from, to time.Time) []fileRef {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		// 列不动目录不是「查询失败」：内存环里的结果仍然有效。
		s.noteErr("列出目录", err)
		return nil
	}
	lo, hi := "", ""
	if !from.IsZero() {
		lo = from.UTC().Format(dayLayout)
	}
	if !to.IsZero() {
		hi = to.UTC().Format(dayLayout)
	}
	out := make([]fileRef, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := dayFileRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		if lo != "" && m[1] < lo { // YYYY-MM-DD 的字典序等于时间序
			continue
		}
		if hi != "" && m[1] > hi {
			continue
		}
		seq := 0
		if m[2] != "" {
			v, cerr := strconv.Atoi(m[2][1:])
			if cerr != nil {
				continue
			}
			seq = v
		}
		out = append(out, fileRef{path: filepath.Join(s.dir, e.Name()), day: m[1], seq: seq})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].day != out[j].day {
			return out[i].day > out[j].day
		}
		return out[i].seq > out[j].seq
	})
	return out
}

// scanFile 逐行读一个日文件。坏行只计数跳过——一条被写坏的 JSON
// 不该让整个查询失败，否则故障现场反而查不到东西。
func (s *storeImpl) scanFile(fr fileRef, f Filter, want int, seen map[string]struct{}) []Span {
	fh, err := os.Open(fr.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.noteErr("读日志文件", err)
		}
		return nil
	}
	defer fh.Close()

	var out []Span
	var bad int64
	accept := func(raw []byte) {
		var sp Span
		if err := json.Unmarshal(raw, &sp); err != nil {
			bad++
			return
		}
		if !matchSpan(sp, f) {
			return
		}
		if sp.ID != "" {
			if _, dup := seen[sp.ID]; dup {
				return
			}
			seen[sp.ID] = struct{}{}
		}
		out = append(out, sp)
		// 文件内是追加序（近似时间升序）：只留最新的一小段尾巴，
		// 免得读一天的日志就把几十万条 span 全塞进内存。
		if want > 0 && len(out) > want+scanKeepSlack {
			out = append(out[:0], out[len(out)-want:]...)
		}
	}

	br := bufio.NewReaderSize(fh, 64<<10)
	for {
		line, rerr := br.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			accept(trimmed)
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				s.noteErr("读日志文件", rerr)
			}
			break
		}
	}
	if bad > 0 {
		s.noteBadLines(bad, fr.path)
	}
	if want > 0 && len(out) > want {
		out = out[len(out)-want:]
	}
	return out
}

// matchSpan 是查询与聚合共用的过滤语义。
func matchSpan(sp Span, f Filter) bool {
	if f.Kind != "" && sp.Kind != f.Kind {
		return false
	}
	if f.Status != "" && sp.Status != f.Status {
		return false
	}
	if f.Tenant != "" && sp.Tenant != f.Tenant {
		return false
	}
	if f.User != "" && sp.User != f.User {
		return false
	}
	if f.TraceID != "" && sp.TraceID != f.TraceID {
		return false
	}
	// llm 的模型名有两种写法：Model 字段或 Name（网关常把 Name 填成模型名）。
	if f.Model != "" && sp.Model != f.Model && !(sp.Kind == KindLLM && sp.Name == f.Model) {
		return false
	}
	if f.Tool != "" && sp.Name != f.Tool && sp.Attrs["tool"] != f.Tool {
		return false
	}
	if !f.From.IsZero() && sp.Start.Before(f.From) {
		return false
	}
	if !f.To.IsZero() && sp.Start.After(f.To) {
		return false
	}
	return true
}

func sortSpansDesc(spans []Span) {
	sort.Slice(spans, func(i, j int) bool {
		if !spans[i].Start.Equal(spans[j].Start) {
			return spans[i].Start.After(spans[j].Start)
		}
		return spans[i].ID < spans[j].ID // 同刻按 ID，保证结果稳定可复现
	})
}

// ── 错误与统计的小工具 ───────────────────────────────────────

func (s *storeImpl) noteErr(where string, err error) {
	s.mu.Lock()
	s.errStreak++
	streak := s.errStreak
	s.lastErr = where + ": " + err.Error()
	now := s.clock()
	logIt := streak == 1 || now.Sub(s.lastLogAt) >= writeErrLogEvery
	if logIt {
		s.lastLogAt = now
	}
	s.mu.Unlock()
	if logIt {
		s.lg.Printf("aitelemetry: %s 失败（连续 %d 次，已限频）: %v", where, streak, err)
	}
}

func (s *storeImpl) noteOK() {
	s.mu.Lock()
	s.errStreak = 0
	s.mu.Unlock()
}

func (s *storeImpl) noteBadLines(n int64, path string) {
	s.badLines.Add(n)
	s.mu.Lock()
	now := s.clock()
	logIt := now.Sub(s.lastBadLog) >= writeErrLogEvery
	if logIt {
		s.lastBadLog = now
	}
	s.mu.Unlock()
	if logIt {
		s.lg.Printf("aitelemetry: %s 有 %d 行坏 JSON，已跳过（查询继续）", path, n)
	}
}

// newSpanID 用 crypto/rand 生成本地 ID，避免为一个 16 位十六进制串
// 把 auth 包（连带 store 依赖）拉进来。
func newSpanID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
