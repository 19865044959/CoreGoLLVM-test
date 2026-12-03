// A04: 海量一次性唤醒风暴（P0，covers [L04,L02]）——w07 故意分块唤醒绕开的形态。
// 每轮创建 N（STRESS_GOROUTINES，默认 20000）个 goroutine：每个持指针密集帧（32 局部槽
// + 8 meta 槽 + 8 数组槽 + 16 节点环）后阻塞在各自 release channel 上。全部就绪后
// **一次性 close 全部 release channel**（无 chunk、无让出）同时唤醒全部 + 唤醒瞬间连续
// runtime.GC()（GC 与唤醒/退出风暴并发），GOMAXPROCS 阶段切换（显式 STRESS_GMX 或自动
// 1↔2↔4；初始=1 时不切保持 profile 语义）；被唤醒 goroutine 校验栈上 64 个指针槽 canary
// 后分批退出；退出同时再 GC（栈收缩风暴）。变体：半数唤醒半数继续阻塞（混合同步/异步
// 抢占路径）；唤醒后立即进入深递归（更多栈增长 + 叶部抽样 GC）。校验：全部 goroutine
// canary 通过、无死锁（watchdog）、goroutine 回基线。
package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenario = "a04_worksteal_runnable_storm"

	nodesPer    = 16
	recMaxDepth = 24 // 唤醒后立即深递归的最大深度（0..recMaxDepth-1）
	leafGCMod   = 64 // 每 N 个递归单元抽 1 个在叶部做一次 GC
)

var (
	beats     int64
	gcCycles  int64
	mainGCs   int64
	started   int64
	finished  int64
	gSeed     uint64

	peakGoroutines int64
)

func failf(format string, args ...interface{}) {
	fmt.Printf("FAIL: "+format+"\n", args...)
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	fmt.Fprintf(os.Stderr, "%s", buf[:n])
	os.Exit(1)
}

func envInt(key string, def, min, max int) int {
	s := os.Getenv(key)
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < min {
		return def
	}
	if v > max {
		return max
	}
	return v
}

func envSeed(def uint64) uint64 {
	s := os.Getenv("UAF_SEED")
	if s == "" {
		return def
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 {
		return def
	}
	return v
}

// parseGMX 解析 STRESS_GMX（如 "1,2,4"）；空串/全非法返回 nil。
func parseGMX(s string) []int {
	if s == "" {
		return nil
	}
	var out []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		v, err := strconv.Atoi(part)
		if err != nil || v < 1 || v > 256 {
			continue
		}
		out = append(out, v)
	}
	return out
}

func setupCrashOutput() {
	p := os.Getenv("STRESS_CRASH_FILE")
	if p == "" {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_ = debug.SetCrashOutput(f, debug.CrashOptions{})
}

func nodeMagic(id, idx int64) int64 {
	return id*1_000_003 + idx*7919 + 11
}

func updatePeak(n int64) {
	for {
		cur := atomic.LoadInt64(&peakGoroutines)
		if n <= cur || atomic.CompareAndSwapInt64(&peakGoroutines, cur, n) {
			return
		}
	}
}

type node struct {
	id   int64
	v    int64
	next *node
	pad  int64
}

// newNode noinline：节点对象分配到堆，只被阻塞 goroutine 的栈指针引用；
// 栈扫描一旦漏掉槽位，GC 就会回收它，唤醒后的 canary 校验立即失配。
//
//go:noinline
func newNode(id, idx int64) *node {
	return &node{id: idx, v: nodeMagic(id, idx)}
}

// armyUnit 是一个 goroutine 的唤醒通道与校验结果通道。
type armyUnit struct {
	id        int64
	recDepth  int // 唤醒后立即深递归的深度（0=不递归）
	ch        chan struct{}
	ver       chan armyResult
	wantChecks int64
}

type armyResult struct {
	id     int64
	checks int64
	err    string
}

func nodeID(n *node) int64 {
	if n == nil {
		return -1
	}
	return n.id
}

// verifySlots 校验栈上 64 个指针槽 + 节点环；返回校验项数（0 表示已有错误）。
func verifySlots(u *armyUnit, locals *[32]*node, meta *struct{ p [8]*node }, arr *[8]*node, nodes *[nodesPer]*node) (int64, string) {
	var checks int64
	bad := ""
	for i := 0; i < 32 && bad == ""; i++ {
		k := int64(i % nodesPer)
		n := locals[i]
		if n == nil || n.id != k || n.v != nodeMagic(u.id, k) || n.next != nodes[(k+1)%nodesPer] {
			bad = fmt.Sprintf("locals[%d] corrupted (nil=%v id=%d want=%d)", i, n == nil, nodeID(n), k)
		}
		checks++
	}
	for i := 0; i < 8 && bad == ""; i++ {
		k := int64((i + 3) % nodesPer)
		n := meta.p[i]
		if n == nil || n.id != k || n.v != nodeMagic(u.id, k) || n.next != nodes[(k+1)%nodesPer] {
			bad = fmt.Sprintf("meta.p[%d] corrupted (nil=%v id=%d want=%d)", i, n == nil, nodeID(n), k)
		}
		checks++
	}
	for i := 0; i < 8 && bad == ""; i++ {
		k := int64((i + 5) % nodesPer)
		n := arr[i]
		if n == nil || n.id != k || n.v != nodeMagic(u.id, k) || n.next != nodes[(k+1)%nodesPer] {
			bad = fmt.Sprintf("arr[%d] corrupted (nil=%v id=%d want=%d)", i, n == nil, nodeID(n), k)
		}
		checks++
	}
	for i := 0; i < nodesPer && bad == ""; i++ {
		k := int64(i)
		n := nodes[i]
		if n == nil || n.id != k || n.v != nodeMagic(u.id, k) || n.next != nodes[(i+1)%nodesPer] {
			bad = fmt.Sprintf("nodes[%d] corrupted (nil=%v id=%d want=%d)", i, n == nil, nodeID(n), k)
		}
		checks++
	}
	return checks, bad
}

// wakeRecurse 唤醒后立即深递归（更多栈增长）：每帧新分配节点 + 2 指针槽，unwind 校验；
// 抽样的叶部 GC 制造"深递归进行中"的扫描窗口。
//
//go:noinline
func wakeRecurse(u *armyUnit, depth int, nodes *[nodesPer]*node) (int64, string) {
	fresh := newNode(u.id, int64(depth+1000))
	var slot [2]*node
	slot[0] = fresh
	slot[1] = nodes[depth%nodesPer]
	if depth == 0 {
		if u.id%leafGCMod == 0 {
			runtime.GC()
		}
		if fresh.v != nodeMagic(u.id, 1000) || slot[1] == nil {
			return 0, "recursion leaf corrupted"
		}
		return 2, ""
	}
	c, err := wakeRecurse(u, depth-1, nodes)
	runtime.KeepAlive(fresh)
	if fresh.v != nodeMagic(u.id, int64(depth+1000)) || fresh.id != int64(depth+1000) {
		return c, fmt.Sprintf("recursion frame %d corrupted", depth)
	}
	if slot[1] == nil || slot[1].v != nodeMagic(u.id, int64(depth%nodesPer)) {
		return c, fmt.Sprintf("recursion slot %d corrupted", depth)
	}
	return c + 2, err
}

// armedGoroutine 持有指针密集帧后阻塞在各自 channel；一次性 close 唤醒后校验并退出。
//
//go:noinline
func armedGoroutine(u *armyUnit, ready chan<- struct{}, spawn *sync.WaitGroup) {
	var locals [32]*node
	var meta struct {
		p [8]*node
	}
	var arr [8]*node
	var nodes [nodesPer]*node

	for i := 0; i < nodesPer; i++ {
		nodes[i] = newNode(u.id, int64(i))
	}
	for i := 0; i < nodesPer; i++ {
		nodes[i].next = nodes[(i+1)%nodesPer]
	}
	for i := 0; i < 32; i++ {
		locals[i] = nodes[i%nodesPer]
	}
	for i := 0; i < 8; i++ {
		meta.p[i] = nodes[(i+3)%nodesPer]
		arr[i] = nodes[(i+5)%nodesPer]
	}

	// 所有槽位在唤醒后都会读取校验——它们在阻塞点必须被 liveness 判定为活根。
	ready <- struct{}{}
	spawn.Done()

	<-u.ch // 一次性 close 唤醒

	checks, err := verifySlots(u, &locals, &meta, &arr, &nodes)
	if u.recDepth > 0 && err == "" {
		rec, recErr := wakeRecurse(u, u.recDepth, &nodes)
		checks += rec
		if err == "" {
			err = recErr
		}
	}
	u.ver <- armyResult{id: u.id, checks: checks, err: err}
}

type stormWorker struct {
	id     int64
	n      int
	rounds int64
	next   int64
	checks int64
}

// wakeAll 一次性 close 全部 release channel（无 chunk、无让出）——唤醒风暴本体。
func wakeAll(units []*armyUnit) {
	for _, u := range units {
		close(u.ch)
	}
	atomic.AddInt64(&beats, 1)
}

// collect 收取已释放单元的结果并逐项校验（ver 有缓冲，goroutine 先到先发不阻塞）。
func collect(w *stormWorker, r int64, units []*armyUnit) {
	for i, u := range units {
		res := <-u.ver
		if res.err != "" {
			failf("phase=verify worker=%d round=%d unit=%d seed=%d gomaxprocs=%d: %s",
				w.id, r, res.id, gSeed, runtime.GOMAXPROCS(0), res.err)
		}
		if res.checks != u.wantChecks {
			failf("phase=verify worker=%d round=%d unit=%d seed=%d gomaxprocs=%d: checks=%d want=%d",
				w.id, r, res.id, gSeed, runtime.GOMAXPROCS(0), res.checks, u.wantChecks)
		}
		w.checks += res.checks
		if i%512 == 0 {
			atomic.AddInt64(&beats, 1)
		}
	}
}

func (w *stormWorker) round(r int64) {
	n := w.n
	variant := int((r + w.id) % 4)
	units := make([]*armyUnit, n)
	ready := make(chan struct{}, n)
	var spawn sync.WaitGroup
	base := runtime.NumGoroutine()

	for i := 0; i < n; i++ {
		u := &armyUnit{
			id:   w.id*10_000_000 + int64(i),
			ch:   make(chan struct{}),
			ver:  make(chan armyResult, 1),
		}
		switch variant {
		case 0: // full：全部一次性唤醒
		case 1: // half：半数唤醒，半数继续阻塞
			u.wantChecks = 64
		case 2: // deep：唤醒后立即深递归（更多栈增长）
			u.recDepth = int(int64(i) % recMaxDepth)
		case 3: // half+deep
			u.recDepth = int(int64(i) % recMaxDepth)
		}
		if u.recDepth > 0 {
			u.wantChecks = 64 + 2*(int64(u.recDepth)+1)
		} else {
			u.wantChecks = 64
		}
		units[i] = u
		spawn.Add(1)
		go armedGoroutine(u, ready, &spawn)
		if i%256 == 0 {
			atomic.AddInt64(&beats, 1)
		}
	}

	// 全部就绪：ready 计数 + spawn WaitGroup 双重确认。
	for i := 0; i < n; i++ {
		<-ready
	}
	spawn.Wait()
	updatePeak(int64(runtime.NumGoroutine()))
	runtime.Gosched()
	time.Sleep(time.Millisecond)

	// 阻塞态 1 次 GC（与 w07 互补的收尾式扫描）。
	runtime.GC()
	atomic.AddInt64(&mainGCs, 1)
	atomic.AddInt64(&beats, 1)

	// 一次性 close 全部 release channel（或广播）同时唤醒全部 + 唤醒瞬间 GC。
	half := n / 2
	if variant == 1 || variant == 3 {
		wakeAll(units[:half]) // 半数唤醒，半数继续阻塞（混合同步/异步抢占路径）
	} else {
		wakeAll(units)
	}
	// 唤醒瞬间连续 GC：GC 与被唤醒 goroutine 的运行/退出并发。
	runtime.GC()
	atomic.AddInt64(&mainGCs, 1)
	runtime.GC()
	atomic.AddInt64(&mainGCs, 1)
	atomic.AddInt64(&beats, 1)

	released := units
	if variant == 1 || variant == 3 {
		released = units[:half]
	}
	collect(w, r, released)

	// 退出风暴中再 GC（栈收缩风暴：退出 goroutine 的栈交回 stackpool/gFree）。
	runtime.GC()
	atomic.AddInt64(&mainGCs, 1)
	atomic.AddInt64(&beats, 1)

	if variant == 1 || variant == 3 {
		wakeAll(units[half:])
		runtime.GC()
		atomic.AddInt64(&mainGCs, 1)
		runtime.GC()
		atomic.AddInt64(&mainGCs, 1)
		atomic.AddInt64(&beats, 1)
		collect(w, r, units[half:])
		runtime.GC()
		atomic.AddInt64(&mainGCs, 1)
	}

	// 唤醒后的 goroutine 全部退出后回落到本轮基线（无死锁 + 无泄漏）。
	ng := waitGoroutines(base, 15*time.Second)
	if ng > base+4 {
		failf("phase=round worker=%d round=%d seed=%d gomaxprocs=%d: goroutines baseline=%d after=%d",
			w.id, r, gSeed, runtime.GOMAXPROCS(0), base, ng)
	}
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

// run 每 phase 调用一次：轮号从 w.next 续跑（跨 phase 全局轮号）。
func (w *stormWorker) run(deadline time.Time, seconds int, stopRound int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
	r := w.next
	for {
		if seconds > 0 {
			if !time.Now().Before(deadline) {
				break
			}
		} else if r >= stopRound {
			break
		}
		w.round(r)
		w.next = r + 1
		r++
	}
}

// gcChurn 后台 GC 压力；GOMAXPROCS=1（window/soak-single）时让出。
func gcChurn(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	var sink [][]byte
	for {
		select {
		case <-stop:
			return
		default:
		}
		for i := 0; i < 8; i++ {
			b := make([]byte, 2048)
			b[0] = byte(i)
			sink = append(sink[:0], b)
		}
		for i := range sink {
			sink[i] = nil
		}
		sink = sink[:0]
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		if runtime.GOMAXPROCS(0) == 1 {
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
	}
}

func watchdog(interval time.Duration, stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	last := atomic.LoadInt64(&beats)
	lastChange := time.Now()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			cur := atomic.LoadInt64(&beats)
			if cur != last {
				last = cur
				lastChange = time.Now()
				continue
			}
			if time.Since(lastChange) > 6*interval {
				failf("phase=watchdog seed=%d gomaxprocs=%d: no worker progress for %s (beats=%d)",
					gSeed, runtime.GOMAXPROCS(0), time.Since(lastChange), cur)
			}
		}
	}
}

func waitGoroutines(base int, grace time.Duration) int {
	giveUp := time.Now().Add(grace)
	for {
		n := runtime.NumGoroutine()
		if n <= base || time.Now().After(giveUp) {
			return n
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 1, 1, 8)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 8, 1, 1000000))
	soldiers := envInt("STRESS_GOROUTINES", 20000, 16, 200000)
	gSeed = seed

	if workers > soldiers {
		workers = soldiers
	}
	shares := make([]int, workers)
	for i := 0; i < workers; i++ {
		shares[i] = soldiers / workers
	}
	for i := 0; i < soldiers%workers; i++ {
		shares[i]++
	}

	// GOMAXPROCS 阶段：显式 STRESS_GMX 优先；否则初始 >=4 时自动 1↔2↔4、>=2 时 1↔2；
	// 初始=1（window/soak-single）时不切，保持 profile 语义。
	gmx := parseGMX(os.Getenv("STRESS_GMX"))
	auto := false
	if len(gmx) == 0 {
		if runtime.GOMAXPROCS(0) >= 4 {
			gmx = []int{1, 2, 4}
			auto = true
		} else if runtime.GOMAXPROCS(0) >= 2 {
			gmx = []int{1, 2}
			auto = true
		}
	}
	phases := len(gmx)
	if phases == 0 {
		phases = 1
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds goroutines=%d rec_max_depth=%d gmx=%v auto=%v phases=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed,
		seconds, workers, fixed, hb, soldiers, recMaxDepth, gmx, auto, phases)

	baseGoroutines := runtime.NumGoroutine()
	ws := make([]*stormWorker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &stormWorker{id: int64(i), n: shares[i]}
	}

	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	start := time.Now()
	var total time.Duration
	if seconds > 0 {
		total = time.Duration(seconds) * time.Second
	}

	for p := 0; p < phases; p++ {
		if len(gmx) > 0 {
			runtime.GOMAXPROCS(gmx[p])
		}
		pStart := fixed * int64(p) / int64(phases)
		pEnd := fixed * int64(p+1) / int64(phases)
		var phaseDeadline time.Time
		if seconds > 0 {
			if p == phases-1 {
				phaseDeadline = start.Add(total)
			} else {
				phaseDeadline = start.Add(total * time.Duration(p+1) / time.Duration(phases))
			}
			fmt.Printf("phase=%d/%d gomaxprocs=%d timed=true\n", p+1, phases, runtime.GOMAXPROCS(0))
		} else {
			fmt.Printf("phase=%d/%d gomaxprocs=%d rounds=[%d,%d)\n", p+1, phases, runtime.GOMAXPROCS(0), pStart, pEnd)
		}

		var wg sync.WaitGroup
		for _, w := range ws {
			wg.Add(1)
			go func(w *stormWorker) {
				defer wg.Done()
				w.run(phaseDeadline, seconds, pEnd)
			}(w)
		}
		wg.Wait()
	}

	close(stop)
	aux.Wait()

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers)*int64(phases) || f != s {
		failf("phase=final seed=%d: started=%d finished=%d want=%d (workers=%d phases=%d)",
			seed, s, f, int64(workers)*int64(phases), workers, phases)
	}
	var roundsTotal, checksTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		checksTotal += w.checks
		if seconds == 0 && w.next != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}
	if checksTotal == 0 {
		failf("phase=final seed=%d: no stack slot checks performed", seed)
	}

	// quiesce：最后一批被唤醒的 goroutine 退出后检查基线。
	ng := waitGoroutines(baseGoroutines, 15*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d goroutines=%d workers=%d goroutines_peak=%d wake_gcs=%d gc_churn=%d checks=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_final=%d gomaxprocs=%d\n",
		roundsTotal, soldiers, workers, atomic.LoadInt64(&peakGoroutines), atomic.LoadInt64(&mainGCs),
		atomic.LoadInt64(&gcCycles), checksTotal, m.NumGC, m.HeapAlloc, m.HeapObjects, ng, runtime.GOMAXPROCS(0))
	fmt.Printf("STRESS PASS %s\n", scenario)
}
