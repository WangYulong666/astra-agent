package phone

// 端口发布：把 guest 进程树里监听的端口映射到手机回环的一个 host 端口。
//
// 两个能力：
//   1. GET  /v1/machines/{id}/ports        读 /proc 得出「真实在听」的端口
//   2. POST /v1/machines/{id}/ports        发布（TCP 转发）
//      DELETE /v1/machines/{id}/ports/{p}  取消
//
// 一个硬约束：server.go 冻结，不能给 Server 结构体加字段。所以映射表用包级
// 注册表按 *Server 分桶保存（逻辑上等价于 Server 上的一个字段）。它有自己的锁，
// 任何需要同时看 s.machines 与本表的地方都先取快照再动锁，避免锁序死锁。
//
// 清理策略：Close 与 handleDelete 都在 server.go，不能挂钩。所以：
//   - 每次处理端口请求前 reconcile 一次：关掉「machine 已不存在」或「harness 已关闭」
//     的全部 forward；
//   - machine 被 DELETE 后，下一次该 machine / 任意 machine 的端口请求都会把它收掉。
// 这是惰性清理，代价是「删了 machine 但再也没碰过端口接口」时，forward 会活到进程退出。
// 对手机 harness（进程生命周期即服务生命周期）可以接受；详见汇报。

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ── 映射表 ────────────────────────────────────────────────────

// portForward 是一条 hostPort → guestPort 的 TCP 转发。
type portForward struct {
	machineID string
	hostPort  int
	guestPort int
	ln        net.Listener

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

func (f *portForward) mapping() PortMapping {
	return PortMapping{
		MachineID: f.machineID,
		HostPort:  f.hostPort,
		GuestPort: f.guestPort,
		Protocol:  "tcp",
	}
}

// serve 接受连接并各起一个协程转发。listener 关闭后退出。
func (f *portForward) serve() {
	for {
		client, err := f.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// 非「自己关的」错误（例如暂时性 EMFILE）：退避后重试，别空转。
			time.Sleep(10 * time.Millisecond)
			continue
		}
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			_ = client.Close()
			return
		}
		if f.conns == nil {
			f.conns = make(map[net.Conn]struct{})
		}
		f.conns[client] = struct{}{}
		f.mu.Unlock()
		go f.handle(client)
	}
}

// handle 把一条 client 连接桥接到 guest 端口。
//
// 两端任一方向读到 EOF 时只做「半关闭」（CloseWrite），不直接 Close：
// 否则一方先发完请求就关，会把另一方还在回写的响应截断。两个方向都结束后
// 才由 defer 全关。
func (f *portForward) handle(client net.Conn) {
	defer func() {
		_ = client.Close()
		f.mu.Lock()
		delete(f.conns, client)
		f.mu.Unlock()
	}()

	upstream, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", f.guestPort), 5*time.Second)
	if err != nil {
		return
	}
	defer upstream.Close()

	var wg sync.WaitGroup
	wg.Add(2)
	// client -> guest
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstream, client)
		closeWrite(upstream)
	}()
	// guest -> client
	go func() {
		defer wg.Done()
		_, _ = io.Copy(client, upstream)
		closeWrite(client)
	}()
	wg.Wait()
}

// Close 停掉 listener 并关闭所有在途连接。幂等。
func (f *portForward) Close() {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	_ = f.ln.Close()
	conns := make([]net.Conn, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// closeWrite 在支持半关闭的连接上只关写方向；不支持时退化为整条关闭。
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// portTable 是按 *Server 分桶的映射表。servers[s][machineID][hostPort] = forward。
type portTable struct {
	mu      sync.Mutex
	servers map[*Server]map[string]map[int]*portForward
}

var portReg = &portTable{servers: make(map[*Server]map[string]map[int]*portForward)}

// reconcilePorts 关闭已不存在 machine（或已关闭 harness）的全部 forward。
// 只持一把锁、不嵌套：先按 s.mu 取快照，释放后再动注册表的锁。
func (s *Server) reconcilePorts() {
	s.mu.Lock()
	live := make(map[string]struct{}, len(s.machines))
	for id := range s.machines {
		live[id] = struct{}{}
	}
	closed := s.closed
	s.mu.Unlock()

	portReg.mu.Lock()
	sm := portReg.servers[s]
	if sm == nil {
		portReg.mu.Unlock()
		return
	}
	var stale []*portForward
	for id, m := range sm {
		_, alive := live[id]
		if closed || !alive {
			for _, f := range m {
				stale = append(stale, f)
			}
			delete(sm, id)
		}
	}
	if len(sm) == 0 {
		delete(portReg.servers, s)
	}
	portReg.mu.Unlock()

	// 关闭动作放在锁外：Close 可能阻塞，不能拖住其他机器。
	for _, f := range stale {
		f.Close()
	}
}

// publishPort 发布一条映射。created 为 false 表示命中已有映射（幂等）。
func (s *Server) publishPort(machineID string, req PublishPortRequest) (PortMapping, bool, error) {
	portReg.mu.Lock()
	sm := portReg.servers[s]
	if sm != nil {
		if m := sm[machineID]; m != nil {
			for _, f := range m {
				if f.guestPort == req.GuestPort {
					pm := f.mapping()
					portReg.mu.Unlock()
					return pm, false, nil
				}
			}
		}
	}

	// 只绑回环：0.0.0.0 在手机上等于对局域网开放，绝不能做。
	addr := "127.0.0.1:0"
	if req.HostPort != 0 {
		addr = fmt.Sprintf("127.0.0.1:%d", req.HostPort)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		portReg.mu.Unlock()
		return PortMapping{}, false, fmt.Errorf("绑定 %s 失败（端口可能已被占用）: %w", addr, err)
	}
	hostPort := ln.Addr().(*net.TCPAddr).Port

	f := &portForward{
		machineID: machineID,
		hostPort:  hostPort,
		guestPort: req.GuestPort,
		ln:        ln,
		conns:     make(map[net.Conn]struct{}),
	}
	if sm == nil {
		sm = make(map[string]map[int]*portForward)
		portReg.servers[s] = sm
	}
	if sm[machineID] == nil {
		sm[machineID] = make(map[int]*portForward)
	}
	sm[machineID][hostPort] = f
	portReg.mu.Unlock()

	go f.serve()
	return f.mapping(), true, nil
}

// unpublishPort 关闭并删除一条映射；找不到返回 false。
func (s *Server) unpublishPort(machineID string, hostPort int) bool {
	portReg.mu.Lock()
	sm := portReg.servers[s]
	var f *portForward
	if sm != nil {
		if m := sm[machineID]; m != nil {
			if f = m[hostPort]; f != nil {
				delete(m, hostPort)
				if len(m) == 0 {
					delete(sm, machineID)
				}
			}
		}
		if len(sm) == 0 {
			delete(portReg.servers, s)
		}
	}
	portReg.mu.Unlock()

	if f == nil {
		return false
	}
	f.Close()
	return true
}

// mappingsFor 返回某台 machine 当前所有映射，按 HostPort 升序。
func (s *Server) mappingsFor(machineID string) []PortMapping {
	portReg.mu.Lock()
	defer portReg.mu.Unlock()
	out := make([]PortMapping, 0)
	sm := portReg.servers[s]
	if sm == nil {
		return out
	}
	for _, f := range sm[machineID] {
		out = append(out, f.mapping())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HostPort < out[j].HostPort })
	return out
}

// ── HTTP 处理器 ──────────────────────────────────────────────

func (s *Server) handlePorts(w http.ResponseWriter, r *http.Request) {
	// 先 reconcile：即便这台 machine 刚被删，也借这次调用把它的 forward 收掉。
	s.reconcilePorts()

	id := r.PathValue("id")
	in, ok := s.lookup(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "machine 不存在")
		return
	}
	writeJSON(w, http.StatusOK, PortList{
		Listens:  s.machineListens(in),
		Mappings: s.mappingsFor(id),
	})
}

func (s *Server) handlePublishPort(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.lookup(id); !ok {
		s.reconcilePorts()
		writeErr(w, http.StatusNotFound, "machine 不存在")
		return
	}

	var req PublishPortRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if req.GuestPort < 1 || req.GuestPort > 65535 {
		writeErr(w, http.StatusBadRequest, "guestPort 必须在 1..65535")
		return
	}
	if req.HostPort != 0 && (req.HostPort < 1 || req.HostPort > 65535) {
		writeErr(w, http.StatusBadRequest, "hostPort 必须在 0..65535（0 表示自动分配）")
		return
	}

	s.reconcilePorts()
	m, created, err := s.publishPort(id, req)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	code := http.StatusCreated
	if !created {
		code = http.StatusOK
	}
	writeJSON(w, code, m)
}

func (s *Server) handleUnpublishPort(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port < 1 || port > 65535 {
		writeErr(w, http.StatusBadRequest, "port 必须是 1..65535")
		return
	}
	if _, ok := s.lookup(id); !ok {
		s.reconcilePorts()
		writeErr(w, http.StatusNotFound, "machine 不存在")
		return
	}
	s.reconcilePorts()
	if !s.unpublishPort(id, port) {
		writeErr(w, http.StatusNotFound, "该机器上不存在这个 hostPort 的映射")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ── /proc 监听探测 ──────────────────────────────────────────

// machineListens 返回这台 machine 进程树里真实在监听的端口。
//
// 非 Linux（darwin）没有 /proc，所有读取都会失败并跳过，最终返回空切片——不报错，
// 这是观测接口，不是强一致接口。
func (s *Server) machineListens(in *instance) []Listen {
	if in == nil {
		return []Listen{}
	}
	// 读 cmd/pid 需要和 pause/resume/edit 竞争，按 s.mu 取。
	s.mu.Lock()
	pid := in.info.AgentPID
	if in.cmd != nil && in.cmd.Process != nil {
		pid = in.cmd.Process.Pid
	}
	s.mu.Unlock()

	if pid <= 0 {
		return []Listen{}
	}
	out := scanListens(pid)
	if out == nil {
		out = []Listen{}
	}
	return out
}

// scanListens 是探测主体：/proc/net/tcp{,6} 找 LISTEN 的端口与 inode，
// 再只在 rootPID 的进程树里扫 fd，把 inode 对应回端口。
func scanListens(rootPID int) []Listen {
	inodes := readProcNetListen()
	if len(inodes) == 0 {
		return []Listen{}
	}
	pids := collectTree(rootPID)
	if len(pids) == 0 {
		return []Listen{}
	}
	ordered := make([]int, 0, len(pids))
	for p := range pids {
		ordered = append(ordered, p)
	}
	sort.Ints(ordered)

	byPort := make(map[int]Listen)
	for _, pid := range ordered {
		fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
		entries, err := os.ReadDir(fdDir)
		if err != nil {
			continue // 权限不足 / 进程已退出：跳过
		}
		var (
			comm       string
			commLoaded bool
		)
		for _, e := range entries {
			link, err := os.Readlink(filepath.Join(fdDir, e.Name()))
			if err != nil {
				continue
			}
			inode, ok := parseSocketInode(link)
			if !ok {
				continue
			}
			port, ok := inodes[inode]
			if !ok {
				continue
			}
			if _, dup := byPort[port]; dup {
				continue // 同端口只留第一个（按 pid 升序，结果稳定）
			}
			if !commLoaded {
				comm = procComm(pid)
				commLoaded = true
			}
			byPort[port] = Listen{Port: port, PID: pid, Proc: comm}
		}
	}

	out := make([]Listen, 0, len(byPort))
	for _, l := range byPort {
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

// readProcNetListen 解析 /proc/net/tcp 与 tcp6，返回 inode → 端口。
// 只收本地地址为 127.0.0.1 / ::1 / 0.0.0.0 / :: 且状态为 LISTEN(0A) 的条目。
func readProcNetListen() map[uint64]int {
	out := make(map[uint64]int)
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue // darwin 上不存在；其他错误也跳过
		}
		lines := strings.Split(string(data), "\n")
		for i := 1; i < len(lines); i++ { // 跳过表头
			fields := strings.Fields(lines[i])
			if len(fields) < 10 {
				continue
			}
			if !strings.EqualFold(fields[3], "0A") { // LISTEN
				continue
			}
			ipHex, portHex, ok := strings.Cut(fields[1], ":")
			if !ok {
				continue
			}
			ip := decodeProcIP(ipHex)
			if ip == nil || !(ip.IsLoopback() || ip.IsUnspecified()) {
				continue
			}
			port, err := strconv.ParseUint(portHex, 16, 32)
			if err != nil {
				continue
			}
			inode, err := strconv.ParseUint(fields[9], 10, 64)
			if err != nil || inode == 0 {
				continue
			}
			out[inode] = int(port)
		}
	}
	return out
}

// decodeProcIP 把 /proc 里的十六进制地址还原成 net.IP。
// /proc 按 4 字节字（host 小端）存储，所以每个 4 字节组要翻转。
func decodeProcIP(s string) net.IP {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) == 0 {
		return nil
	}
	for i := 0; i+4 <= len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	return net.IP(b)
}

// collectTree 从 rootPID 出发，按 /proc/<pid>/stat 的 ppid 建父子关系做 BFS，
// 收集 root 自己与全部后代。读不到的进程跳过。
func collectTree(rootPID int) map[int]struct{} {
	if rootPID <= 0 {
		return map[int]struct{}{}
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return map[int]struct{}{} // 非 Linux：没有 /proc
	}
	children := make(map[int][]int)
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if ppid, ok := readPPID(pid); ok {
			children[ppid] = append(children[ppid], pid)
		}
	}

	seen := map[int]struct{}{rootPID: {}}
	queue := []int{rootPID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, ch := range children[cur] {
			if _, ok := seen[ch]; ok {
				continue
			}
			seen[ch] = struct{}{}
			queue = append(queue, ch)
		}
	}
	return seen
}

// readPPID 从 /proc/<pid>/stat 取父进程号。comm 可能含空格/括号，取最后一个 ')' 之后解析。
func readPPID(pid int) (int, bool) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, false
	}
	close := bytes.LastIndexByte(data, ')')
	if close < 0 || close+2 >= len(data) {
		return 0, false
	}
	rest := strings.Fields(string(data[close+1:]))
	if len(rest) < 2 {
		return 0, false
	}
	// rest[0]=state, rest[1]=ppid
	ppid, err := strconv.Atoi(rest[1])
	if err != nil {
		return 0, false
	}
	return ppid, true
}

func procComm(pid int) string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// parseSocketInode 从 readlink 目标 "socket:[12345]" 取 inode。
func parseSocketInode(link string) (uint64, bool) {
	const prefix = "socket:["
	if !strings.HasPrefix(link, prefix) || !strings.HasSuffix(link, "]") {
		return 0, false
	}
	inode, err := strconv.ParseUint(link[len(prefix):len(link)-1], 10, 64)
	if err != nil {
		return 0, false
	}
	return inode, true
}
