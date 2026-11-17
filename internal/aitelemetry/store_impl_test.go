package aitelemetry

import (
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// 测试用的固定时钟：文件名、保留期判定都依赖它，用 time.Now 会在跨零点时偶发失败。
func fixedClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func quietLogger() *log.Logger { return log.New(io.Discard, "", 0) }

func openTest(t *testing.T, cfg Config) *storeImpl {
	t.Helper()
	if cfg.Dir == "" {
		cfg.Dir = t.TempDir()
	}
	if cfg.Logger == nil {
		cfg.Logger = quietLogger()
	}
	st, err := openImpl(cfg)
	if err != nil {
		t.Fatalf("openImpl 失败: %v", err)
	}
	impl, ok := st.(*storeImpl)
	if !ok {
		t.Fatalf("openImpl 返回了非 *storeImpl: %T", st)
	}
	t.Cleanup(func() { _ = impl.Close() })
	return impl
}

// waitSpans 等到环里能看到 want 条：Record 是异步的，断言前必须等后台消费。
func waitSpans(t *testing.T, st Store, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(st.Recent(maxQueryLimit)) >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等待落库超时：期望至少 %d 条，实际 %d 条", want, len(st.Recent(maxQueryLimit)))
}

func jsonlFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读目录失败: %v", err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && dayFileRe.MatchString(e.Name()) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

func countJSONLines(t *testing.T, dir string) int {
	t.Helper()
	total := 0
	for _, p := range jsonlFiles(t, dir) {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("读 %s 失败: %v", p, err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(line) != "" {
				total++
			}
		}
	}
	return total
}

func TestOpenConfigDefaultsAndDirRequired(t *testing.T) {
	if _, err := openImpl(Config{}); err == nil {
		t.Fatal("Dir 为空必须报错")
	}
	st := openTest(t, Config{})
	if st.maxSpans != defaultMaxSpans {
		t.Fatalf("MaxSpans 默认应为 %d，实际 %d", defaultMaxSpans, st.maxSpans)
	}
	if st.maxFileBytes != defaultMaxFileBytes {
		t.Fatalf("MaxFileBytes 默认应为 %d，实际 %d", defaultMaxFileBytes, st.maxFileBytes)
	}
	if st.retentionDays != defaultRetentionDays {
		t.Fatalf("RetentionDays 默认应为 %d，实际 %d", defaultRetentionDays, st.retentionDays)
	}
	if cap(st.queue) != defaultQueueSize {
		t.Fatalf("QueueSize 默认应为 %d，实际 %d", defaultQueueSize, cap(st.queue))
	}
}

func TestRecordRecentAndQuery(t *testing.T) {
	st := openTest(t, Config{})
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 100; i++ {
		st.Record(Span{
			Kind:       KindLLM,
			Name:       "gpt-x",
			Model:      "gpt-x",
			Status:     StatusOK,
			Start:      base.Add(time.Duration(i) * time.Minute),
			DurationMS: int64(i + 1),
		})
	}
	waitSpans(t, st, 100)

	// Recent：倒序（最新在前），并且截断生效。
	recent := st.Recent(10)
	if len(recent) != 10 {
		t.Fatalf("Recent(10) 应返回 10 条，实际 %d", len(recent))
	}
	if want := base.Add(99 * time.Minute); !recent[0].Start.Equal(want) {
		t.Fatalf("Recent 第一条应是最新的 %v，实际 %v", want, recent[0].Start)
	}
	for i := 1; i < len(recent); i++ {
		if recent[i].Start.After(recent[i-1].Start) {
			t.Fatalf("Recent 必须按 Start 倒序，第 %d 条 %v 晚于第 %d 条 %v",
				i, recent[i].Start, i-1, recent[i-1].Start)
		}
	}

	// Query：时间窗过滤（含端点）。
	got, err := st.Query(Filter{
		From: base.Add(20 * time.Minute),
		To:   base.Add(29 * time.Minute),
	})
	if err != nil {
		t.Fatalf("Query 失败: %v", err)
	}
	if len(got) != 10 {
		t.Fatalf("时间窗内应有 10 条，实际 %d", len(got))
	}
	if !got[0].Start.Equal(base.Add(29*time.Minute)) || !got[len(got)-1].Start.Equal(base.Add(20*time.Minute)) {
		t.Fatalf("Query 结果必须按 Start 倒序，首尾为 %v / %v", got[0].Start, got[len(got)-1].Start)
	}

	// Limit：生效，且仍然是最新的那几条。
	limited, err := st.Query(Filter{Limit: 5})
	if err != nil {
		t.Fatalf("Query(limit) 失败: %v", err)
	}
	if len(limited) != 5 {
		t.Fatalf("Limit=5 应返回 5 条，实际 %d", len(limited))
	}
	if !limited[0].Start.Equal(base.Add(99 * time.Minute)) {
		t.Fatalf("Limit 截断必须保留最新的，首条为 %v", limited[0].Start)
	}

	// 默认 Limit=500 大于总量，返回全部；空 ID 必须被补上。
	all, err := st.Query(Filter{})
	if err != nil {
		t.Fatalf("Query 全量失败: %v", err)
	}
	if len(all) != 100 {
		t.Fatalf("默认查询应返回 100 条，实际 %d", len(all))
	}
	for i, sp := range all {
		if sp.ID == "" {
			t.Fatalf("第 %d 条 span 的 ID 为空，应在落库时自动生成", i)
		}
	}

	// 过滤维度：kind / model / status 都要生效。
	if n := len(mustQuery(t, st, Filter{Kind: KindTool})); n != 0 {
		t.Fatalf("kind=tool 不该命中，实际 %d 条", n)
	}
	if n := len(mustQuery(t, st, Filter{Model: "gpt-x"})); n != 100 {
		t.Fatalf("model=gpt-x 应命中 100 条，实际 %d", n)
	}
	if n := len(mustQuery(t, st, Filter{Tenant: "acme"})); n != 0 {
		t.Fatalf("tenant 不匹配时不该命中，实际 %d 条", n)
	}
}

func mustQuery(t *testing.T, st Store, f Filter) []Span {
	t.Helper()
	out, err := st.Query(f)
	if err != nil {
		t.Fatalf("Query 失败: %v", err)
	}
	return out
}

// TestRecordNeverBlocks 是硬约束的守卫：队列只有 2 格，200 个并发调用
// 必须在毫秒级返回，多出来的只能是「丢弃」。
func TestRecordNeverBlocks(t *testing.T) {
	// 让写盘协程**确定性地**停住，队列必然被灌满。
	//
	// 早先的写法用 GOMAXPROCS(1) 制造「来不及消费」，并断言 Dropped>0。
	// 那是调度假设，不是不变量：写盘协程跑得快时一条都不丢，用例就偶发失败。
	// 真正要保证的是两件事——
	//   1) 队列满时 Record 立刻返回（不阻塞调用方）；
	//   2) 每一次调用要么被记录、要么被计入丢弃，不会静默消失。
	block := make(chan struct{})
	setWriteStallHook(func() { <-block })
	t.Cleanup(func() { setWriteStallHook(nil); close(block) })

	st := openTest(t, Config{QueueSize: 2, MaxSpans: 16})
	const n = 200

	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(n)
	begin := time.Now()
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			<-start
			st.Record(Span{Kind: KindLLM, Status: StatusOK, Start: time.Now(), DurationMS: int64(i)})
		}(i)
	}
	close(start)
	wg.Wait()
	elapsed := time.Since(begin)

	if elapsed > 200*time.Millisecond {
		t.Fatalf("Record 阻塞了：%d 次并发写入耗时 %v（硬上限 200ms）", n, elapsed)
	}
	got := st.Stats()
	if got.Dropped == 0 {
		t.Fatalf("写盘被阻塞、队列只有 2 格，必然要丢；Dropped 却为 0")
	}
	// 不丢不重：入队的 + 丢掉的 == 调用次数。
	if got.Recorded+got.Dropped != n {
		t.Fatalf("记录数对不上：Recorded=%d + Dropped=%d != %d", got.Recorded, got.Dropped, n)
	}
}

func TestCloseFlushesQueueToDisk(t *testing.T) {
	dir := t.TempDir()
	st := openTest(t, Config{Dir: dir, QueueSize: 256})
	for i := 0; i < 60; i++ {
		st.Record(Span{Kind: KindTool, Name: "read_file", Status: StatusOK, Start: time.Now()})
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	recorded := st.Stats().Recorded
	if recorded != 60 {
		t.Fatalf("队列 256 条不该丢，Recorded 应为 60，实际 %d", recorded)
	}
	if lines := countJSONLines(t, dir); lines != int(recorded) {
		t.Fatalf("Close 后必须把队列落完：文件行数 %d，Recorded %d", lines, recorded)
	}

	// 每一行都必须是完整 JSON，且没有内容字段之外的垃圾。
	for _, p := range jsonlFiles(t, dir) {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("读 %s 失败: %v", p, err)
		}
		for i, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var sp Span
			if err := json.Unmarshal([]byte(line), &sp); err != nil {
				t.Fatalf("%s 第 %d 行不是合法 JSON: %v（%q）", p, i+1, err, line)
			}
			if sp.ID == "" {
				t.Fatalf("%s 第 %d 行缺少自动生成的 ID", p, i+1)
			}
		}
	}
}

// TestQuerySkipsBadLine：坏行只跳过，查询照常返回其余数据。
func TestQuerySkipsBadLine(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	// MaxSpans=2：环只装得下 2 条，查询必然回落到文件，才会读到坏行。
	st := openTest(t, Config{Dir: dir, MaxSpans: 2, Clock: fixedClock(base)})

	for i := 0; i < 5; i++ {
		st.Record(Span{Kind: KindLLM, Name: "m", Status: StatusOK, Start: base.Add(time.Duration(i) * time.Second)})
	}
	waitSpans(t, st, 2)

	files := jsonlFiles(t, dir)
	if len(files) != 1 {
		t.Fatalf("应只有一个日文件，实际 %d 个: %v", len(files), files)
	}
	// 等 5 条都写完，再手动插入一行坏 JSON。
	deadline := time.Now().Add(3 * time.Second)
	for countJSONLines(t, dir) < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("文件行数不足：%d", countJSONLines(t, dir))
		}
		time.Sleep(2 * time.Millisecond)
	}
	f, err := os.OpenFile(files[0], os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("打开日文件失败: %v", err)
	}
	if _, err := f.WriteString("{坏json\n"); err != nil {
		t.Fatalf("写入坏行失败: %v", err)
	}
	_ = f.Close()

	got, err := st.Query(Filter{From: base.Add(-time.Hour), To: base.Add(time.Hour), Limit: 50})
	if err != nil {
		t.Fatalf("坏行不该让查询失败: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("坏行应被跳过、其余 5 条照常返回，实际 %d 条", len(got))
	}
}

// TestQueryAcrossDays：内存环装不下时按 from/to 推断日文件，
// 跨天读取要正确去重（环里的新数据同时也存在于当天文件里）。
func TestQueryAcrossDays(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	st := openTest(t, Config{Dir: dir, MaxSpans: 2, Clock: fixedClock(base.Add(48 * time.Hour))})

	for i := 0; i < 3; i++ { // 2026-03-04
		st.Record(Span{Kind: KindLLM, Name: "m", Status: StatusOK, Start: base.Add(time.Duration(i) * time.Minute)})
	}
	for i := 0; i < 2; i++ { // 2026-03-05
		st.Record(Span{Kind: KindLLM, Name: "m", Status: StatusOK, Start: base.Add(24*time.Hour + time.Duration(i)*time.Minute)})
	}
	waitSpans(t, st, 2)
	deadline := time.Now().Add(3 * time.Second)
	for countJSONLines(t, dir) < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("等待落盘超时：%d 行", countJSONLines(t, dir))
		}
		time.Sleep(2 * time.Millisecond)
	}
	if files := jsonlFiles(t, dir); len(files) != 2 {
		t.Fatalf("两条天的数据应落在两个日文件，实际 %v", files)
	}

	got := mustQuery(t, st, Filter{Limit: 50})
	if len(got) != 5 {
		t.Fatalf("跨天查询应返回 5 条（环 2 条 + 文件补 3 条，且不重复），实际 %d", len(got))
	}
	if want := base.Add(24*time.Hour + time.Minute); !got[0].Start.Equal(want) {
		t.Fatalf("跨天查询也要最新在前，首条应为 %v，实际 %v", want, got[0].Start)
	}
	for i := 1; i < len(got); i++ {
		if got[i].Start.After(got[i-1].Start) {
			t.Fatalf("跨天查询结果未按 Start 倒序：%d/%d", i-1, i)
		}
	}

	// Stats 要能反映「落了多少盘」。
	s := st.Stats()
	if s.Files != 2 || s.Bytes <= 0 {
		t.Fatalf("Stats 的 Files/Bytes 不对: %+v", s)
	}
	if s.Oldest.IsZero() {
		t.Fatalf("Stats.Oldest 不该为零值: %+v", s)
	}
	if s.Dropped != 0 || s.LastError != "" {
		t.Fatalf("无异常时 Dropped/LastError 应为空: %+v", s)
	}
}

func TestFileRollover(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	st := openTest(t, Config{Dir: dir, MaxFileBytes: 200, Clock: fixedClock(base)})

	for i := 0; i < 10; i++ {
		st.Record(Span{
			Kind: KindTool, Name: "web_search", Status: StatusOK, Start: base,
			Attrs: map[string]string{"toolCallId": strings.Repeat("x", 60)},
		})
	}
	waitSpans(t, st, 10)
	if err := st.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}

	files := jsonlFiles(t, dir)
	if len(files) < 2 {
		t.Fatalf("超过 MaxFileBytes 后必须滚动，实际文件: %v", files)
	}
	hasRolled := false
	for _, p := range files {
		if strings.HasSuffix(p, ".1.jsonl") {
			hasRolled = true
		}
	}
	if !hasRolled {
		t.Fatalf("应出现 YYYY-MM-DD.1.jsonl，实际文件: %v", files)
	}
	// 每个文件都不该明显超过阈值（单条 line 本身比阈值大是允许的）。
	for _, p := range files {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat %s 失败: %v", p, err)
		}
		if fi.Size() > 2*200 {
			t.Fatalf("%s 大小 %d 远超阈值 200，滚动没生效", p, fi.Size())
		}
	}
}

func TestRetentionDeletesOnlyMatchingOldFiles(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)

	old := now.AddDate(0, 0, -20).UTC().Format(dayLayout)
	recent := now.AddDate(0, 0, -2).UTC().Format(dayLayout)
	write := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatalf("预置 %s 失败: %v", name, err)
		}
		return p
	}
	oldFile := write(old + ".jsonl")
	oldRolled := write(old + ".3.jsonl")
	recentFile := write(recent + ".jsonl")
	// 这些都不符合命名规则，绝不能被删。
	keep := []string{
		write("notes.txt"),
		write("backup-" + old + ".jsonl"),
		write(old + ".jsonl.bak"),
		write("2026-02-30.jsonl"), // 形状对但日期非法：解析失败就跳过
	}

	st := openTest(t, Config{Dir: dir, Clock: fixedClock(now)})
	_ = st

	for _, p := range []string{oldFile, oldRolled} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("超过保留期的文件 %s 应被删除", filepath.Base(p))
		}
	}
	if _, err := os.Stat(recentFile); err != nil {
		t.Fatalf("保留期内的文件不该被删: %v", err)
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("不符合命名的文件 %s 被误删了: %v", filepath.Base(p), err)
		}
	}
}

func TestConcurrentQueryAndRecord(t *testing.T) {
	st := openTest(t, Config{MaxSpans: 64, QueueSize: 16})
	base := time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				st.Record(Span{
					Kind: KindLLM, Name: "m", Model: "m", Status: StatusOK,
					Tenant: "acme", Start: base.Add(time.Duration(i) * time.Millisecond),
					Attrs: map[string]string{"worker": string(rune('a' + w))},
				})
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := st.Query(Filter{Limit: 20}); err != nil {
					t.Errorf("并发 Query 失败: %v", err)
					return
				}
				_ = st.Recent(10)
				_ = st.Stats()
				_, _ = st.Summary(Filter{Limit: 20})
			}
		}()
	}

	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()

	// 结束后结果仍然可用，且不超过环容量。
	if got := st.Recent(maxQueryLimit); len(got) > 64 {
		t.Fatalf("Recent 不应超过环容量 64，实际 %d", len(got))
	}
}

func TestCloseIdempotentAndRecordAfterClose(t *testing.T) {
	dir := t.TempDir()
	st := openTest(t, Config{Dir: dir})
	st.Record(Span{Kind: KindRun, Name: "done", Status: StatusOK, Start: time.Now()})

	if err := st.Close(); err != nil {
		t.Fatalf("第一次 Close 失败: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("重复 Close 应幂等且返回 nil: %v", err)
	}
	// 关闭后 Record 只能被丢弃，绝不能 panic 到调用方。
	st.Record(Span{Kind: KindRun, Name: "late", Status: StatusOK, Start: time.Now()})
	if dropped := st.Stats().Dropped; dropped == 0 {
		t.Fatalf("关闭后的 Record 应计入 Dropped")
	}
	// 查询与统计在关闭后仍然安全（只读内存与目录）。
	_ = st.Recent(10)
	_ = st.Stats()
	if _, err := st.Query(Filter{}); err != nil {
		t.Fatalf("关闭后 Query 不该报错: %v", err)
	}
	if lines := countJSONLines(t, dir); lines != 1 {
		t.Fatalf("关闭后不应再落盘，文件行数 %d", lines)
	}
}

// BenchmarkRecord 量的是「入队速率」，即调用方付出的代价（非阻塞路径）。
func BenchmarkRecord(b *testing.B) {
	dir := b.TempDir()
	st, err := openImpl(Config{
		Dir:       dir,
		QueueSize: 1 << 16,
		MaxSpans:  4096,
		Logger:    log.New(io.Discard, "", 0),
	})
	if err != nil {
		b.Fatalf("openImpl 失败: %v", err)
	}
	sp := Span{Kind: KindLLM, Name: "gpt-x", Model: "gpt-x", Status: StatusOK, DurationMS: 42}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st.Record(sp)
	}
	b.StopTimer()
	_ = st.Close()
}

// BenchmarkRecordToDisk 量「入队 + 真正写进文件」的端到端吞吐（含 syscall）。
// 固定 2 万条、队列足够大，保证不丢弃；b.N 不参与——一次跑完直接报 spans/s。
func BenchmarkRecordToDisk(b *testing.B) {
	const n = 20000
	st, err := openImpl(Config{
		Dir:          b.TempDir(),
		QueueSize:    1 << 15,
		MaxSpans:     4096,
		MaxFileBytes: 1 << 30,
		Logger:       log.New(io.Discard, "", 0),
	})
	if err != nil {
		b.Fatalf("openImpl 失败: %v", err)
	}
	impl := st.(*storeImpl)
	sp := Span{
		Kind: KindLLM, Name: "gpt-x", Model: "gpt-x", Status: StatusOK,
		DurationMS: 42, TTFTMS: 8, InTokens: 128, OutTokens: 256, CostMicro: 17,
	}
	b.ResetTimer()
	begin := time.Now()
	for i := 0; i < n; i++ {
		st.Record(sp)
	}
	for len(impl.queue) > 0 || impl.recorded.Load() < n { // 等到后台把队列全部写完
		runtime.Gosched()
	}
	elapsed := time.Since(begin)
	b.StopTimer()
	if dropped := impl.dropped.Load(); dropped != 0 {
		b.Fatalf("队列 32768 条不该丢，实际丢 %d", dropped)
	}
	_ = st.Close()
	b.ReportMetric(float64(n)/elapsed.Seconds(), "spans/s")
}
