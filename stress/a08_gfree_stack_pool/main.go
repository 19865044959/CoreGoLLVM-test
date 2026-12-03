// A08: gFree 栈池尺寸类复用风暴（P1）。
//
// 目标：按栈深分组的 goroutine 创建/退出风暴，逼出 gFree 栈段不同尺寸类的回收-复用窗口：
// 浅（1 帧，约 2KB 类）/中（64 帧，约 8KB 类）/深（512 帧，约 64KB 类）/更深（2048 帧，约 256KB 类）
// 四组按确定性洗牌顺序交错 spawn/退出，栈段按尺寸回收到不同 gFree 桶；一轮收齐后立刻再创建
// 同尺寸组（复用同桶栈段）。持续 GC churn 让栈回收/收缩时机随机，部分 goroutine 在满深栈底
// 触发 runtime.GC()（整个满深栈被扫描）。
//
// 每个 goroutine 在进入时把堆 canary 指针写进多层栈帧（进入时写、退出前校验：入口/栈底/
// 出栈中点/最外 2 帧/defer 退出窗口 五段校验），任何 canary 失配 = 栈扫描/copystack/栈段
// 复用缺陷当场现形（z06 曾在 cgo 路径命中同族"扫描已复用栈段"缺陷，这里是纯 Go 路径）。
//
// 与 u07 的差异：u07 是固定浅深（数百/轮）短 goroutine 翻腾；本场景按深度分组交错，
// 目标面是 gFree 栈段尺寸类复用。
package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenario = "a08_gfree_stack_pool"

	gShallow int32 = 0 // 1 帧
	gMedium  int32 = 1 // 64 帧
	gDeep    int32 = 2 // 512 帧
	gDeeper  int32 = 3 // 2048 帧
	nGroups        = 4

	dMedium = 64
	dDeep   = 512
	dDeeper = 2048

	// 每轮各组 goroutine 数（交错 spawn）：浅多深少，4 个栈尺寸类同场 churn。
	perShallow = 32
	perMedium  = 8
	perDeep    = 4
	perDeeper  = 2
	perRound   = perShallow + perMedium + perDeep + perDeeper
)

type node struct {
	id   int64
	v    int64
	g    int32
	_    int32
	next *node
}

func nodeMagic(seed uint64, id int64) int64 {
	x := seed + uint64(id)*0x9E3779B97F4A7C15
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	x ^= x >> 33
	if x == 0 {
		x = 0x5DEECE66D
	}
	return int64(x)
}

func newNode(seed uint64, id int64, g int32) *node {
	return &node{id: id, v: nodeMagic(seed, id), g: g}
}

var (
	beats          int64
	gcCycles       int64
	checks         int64
	spawned        [nGroups]int64
	finished       [nGroups]int64
	received       int64
	probeReg       int64
	probeFired     int64
	atGate         int64
	curG           int64
	peakG          int64
	workersStarted int64
	workersDone    int64
	gSeed          uint64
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

func checkNode(seed uint64, n *node, phase string, r int64, where string) {
	if n == nil {
		failf("phase=%s round=%d seed=%d %s: nil *node (栈扫描/栈段复用 UAF)", phase, r, seed, where)
	}
	if n.v != nodeMagic(seed, n.id) {
		failf("phase=%s round=%d seed=%d %s: canary mismatch id=%d g=%d v=%#x want=%#x (栈扫描/栈段复用 UAF)",
			phase, r, seed, where, n.id, n.g, n.v, nodeMagic(seed, n.id))
	}
	if n.g < 0 || n.g >= nGroups {
		failf("phase=%s round=%d seed=%d %s: bad group=%d id=%d", phase, r, seed, where, n.g, n.id)
	}
	atomic.AddInt64(&checks, 1)
}

type worker struct {
	id     int64
	seed   uint64
	nextID int64
	rounds int64
}

func groupCount(g int32) int {
	switch g {
	case gShallow:
		return perShallow
	case gMedium:
		return perMedium
	case gDeep:
		return perDeep
	default:
		return perDeeper
	}
}

func groupDepth(g int32) int {
	switch g {
	case gMedium:
		return dMedium
	case gDeep:
		return dDeep
	default:
		return dDeeper
	}
}

// groupOrder 生成本轮交错 spawn 顺序（确定性洗牌：按组计数的随机排列）。
func (w *worker) groupOrder(r int64) []int32 {
	order := make([]int32, 0, perRound)
	add := func(g int32, n int) {
		for i := 0; i < n; i++ {
			order = append(order, g)
		}
	}
	add(gShallow, perShallow)
	add(gMedium, perMedium)
	add(gDeep, perDeep)
	add(gDeeper, perDeeper)
	x := w.seed ^ uint64(r+1)*0x9E3779B97F4A7C15
	for i := len(order) - 1; i > 0; i-- {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		j := int(x % uint64(i+1))
		order[i], order[j] = order[j], order[i]
	}
	return order
}

type frameCtx struct {
	w       *worker
	r       int64
	id      int64
	checkAt int
}

// descend 是组深度递归：每帧持有两个指向 canary 对象的指针槽（进入时写、出栈抽查校验）。
//
//go:noinline
func descend(depth int, n *node, c *frameCtx) {
	var a, b *node
	a = n      // 进入时写：栈上指针 canary
	b = n.next // 同帧第二指针槽
	if depth == 0 {
		// 栈底校验；部分 goroutine 在满深栈底触发 GC（本 goroutine 满深栈被扫）
		checkNode(c.w.seed, a, "deep", c.r, "frame")
		checkNode(c.w.seed, b, "deep.next", c.r, "frame")
		if c.id%8 == 4 {
			runtime.GC()
		}
		return
	}
	descend(depth-1, n, c)
	// 出栈抽查：组中点与最外 2 帧
	if depth == c.checkAt || depth <= 2 {
		checkNode(c.w.seed, a, "unwind", c.r, "frame")
		checkNode(c.w.seed, b, "unwind.next", c.r, "frame")
	}
	runtime.KeepAlive(a)
	runtime.KeepAlive(b)
}

// stormG 是一个深度分组 goroutine 的完整生命周期：进入时写 canary → gate 放行 →
// 组深度递归（可选栈底 GC）→ 退出窗口校验 → 交回节点 → 退出。
func (w *worker) stormG(g int32, id int64, r int64, gate <-chan struct{}, res chan<- *node) {
	cur := atomic.AddInt64(&curG, 1)
	for {
		p := atomic.LoadInt64(&peakG)
		if cur <= p || atomic.CompareAndSwapInt64(&peakG, p, cur) {
			break
		}
	}
	n := newNode(w.seed, id, g)
	n.next = newNode(w.seed, -id, g)

	if id%4 == 0 {
		// 探针：goroutine 退出且父侧丢引用后对象应可回收（陈旧栈引用会阻止回收 → 收尾 FAIL）
		atomic.AddInt64(&probeReg, 1)
		runtime.AddCleanup(n, func(fid int64) {
			atomic.AddInt64(&probeFired, 1)
		}, id)
	}

	defer func() {
		// 退出窗口：栈即将交还 runtime（stackcache/gFree），指针仍必须正确
		checkNode(w.seed, n, "exit", r, "defer")
		checkNode(w.seed, n.next, "exit.next", r, "defer")
		atomic.AddInt64(&curG, -1)
		atomic.AddInt64(&finished[g], 1)
		atomic.AddInt64(&beats, 1)
	}()

	// 进入时校验（指针写入后立即读）
	checkNode(w.seed, n, "entry", r, "storm")
	checkNode(w.seed, n.next, "entry.next", r, "storm")

	// 入闸握手：父侧等全员入闸后才 close(gate)——GOMAXPROCS=1 下也保证
	// 全组同时阻塞在 gate 上（峰值并发 + 一次性唤醒调度尖峰）。
	atomic.AddInt64(&atGate, 1)
	<-gate

	if g != gShallow {
		d := groupDepth(g)
		descend(d-1, n, &frameCtx{w: w, r: r, id: id, checkAt: d / 2})
	}

	res <- n
	atomic.AddInt64(&beats, 1)
}

// round：交错 spawn 四组深度 goroutine → 收齐 → 父侧校验 → 丢引用（下一轮立刻同尺寸组再创建）。
func (w *worker) round(r int64) {
	order := w.groupOrder(r)
	idBase := w.nextID
	w.nextID += int64(perRound)
	res := make(chan *node, perRound)
	gate := make(chan struct{})
	gateBase := atomic.LoadInt64(&atGate)
	for i, g := range order {
		atomic.AddInt64(&spawned[g], 1)
		go w.stormG(g, idBase+int64(i)+1, r, gate, res)
	}
	// 等全员入闸（每个 goroutine 已完成 entry 校验并阻塞在 gate 上）再一次性放行。
	for atomic.LoadInt64(&atGate) < gateBase+perRound {
		runtime.Gosched()
	}
	close(gate)
	atomic.AddInt64(&beats, 1)

	var seen uint64
	var got [nGroups]int
	for range order {
		n := <-res
		if n == nil {
			failf("phase=parent round=%d seed=%d: nil result", r, w.seed)
		}
		// 父侧校验：goroutine 已退出（其栈可能已被回收并复用），对象必须仍存活
		checkNode(w.seed, n, "after-exit", r, "parent")
		checkNode(w.seed, n.next, "after-exit.next", r, "parent")
		idx := n.id - idBase - 1
		if idx < 0 || idx >= perRound {
			failf("phase=parent round=%d seed=%d: id=%d out of round range", r, w.seed, n.id)
		}
		if seen&(1<<uint(idx)) != 0 {
			failf("phase=parent round=%d seed=%d: duplicate id=%d", r, w.seed, n.id)
		}
		seen |= 1 << uint(idx)
		got[n.g]++
		atomic.AddInt64(&beats, 1)
	}
	for g := int32(0); g < nGroups; g++ {
		if got[g] != groupCount(g) {
			failf("phase=parent round=%d seed=%d: group=%d got=%d want=%d", r, w.seed, g, got[g], groupCount(g))
		}
	}
	atomic.AddInt64(&received, int64(perRound))
	w.rounds++
	atomic.AddInt64(&beats, 1)
	// 引用随本函数返回丢弃；下一轮同尺寸组立刻再创建 → 复用同桶栈段
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&workersStarted, 1)
	defer atomic.AddInt64(&workersDone, 1)

	r := int64(0)
	for {
		if seconds > 0 {
			if time.Now().After(deadline) {
				break
			}
		} else if r >= fixed {
			break
		}
		w.round(r)
		r++
	}
}

// gcChurn：持续分配小垃圾 + 连续 runtime.GC()（栈回收/收缩时机随机化）。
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
		// window（GOMAXPROCS=1+STW）下无休眠 GC 循环会饿死 worker/watchdog。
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
				failf("phase=watchdog seed=%d: no progress for %s (beats=%d)", gSeed, time.Since(lastChange), cur)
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

// waitProbes：全部退出后探针对象必须可回收（每轮 poll 主动 GC，30s 为活锁上限而非墙钟断言）。
func waitProbes(want int64, bound time.Duration) {
	giveUp := time.Now().Add(bound)
	for {
		if atomic.LoadInt64(&probeFired) >= want {
			return
		}
		if time.Now().After(giveUp) {
			failf("phase=quiesce seed=%d: probe objects not collectable after goroutine exit (fired=%d want=%d): 陈旧栈引用",
				gSeed, atomic.LoadInt64(&probeFired), want)
		}
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
	}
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

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 16)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 16, 1, 1000000))
	gSeed = seed

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds per_round=%d depths=1/%d/%d/%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		perRound, dMedium, dDeep, dDeeper)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)

	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:   int64(i),
			seed: seed*1_000_003 + uint64(i+1)*7919,
		}
	}

	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	var wg sync.WaitGroup
	for _, w := range ws {
		wg.Add(1)
		go func(w *worker) {
			defer wg.Done()
			w.run(seconds, deadline, fixed)
		}(w)
	}
	wg.Wait()
	close(stop)
	aux.Wait()

	// 探针：全部 goroutine 退出、父侧引用丢弃后，探针对象必须可回收
	if want := atomic.LoadInt64(&probeReg); want > 0 {
		waitProbes(want, 30*time.Second)
	}
	if got, reg := atomic.LoadInt64(&probeFired), atomic.LoadInt64(&probeReg); got != reg {
		failf("phase=quiesce seed=%d: probe fired=%d registered=%d", seed, got, reg)
	}

	// 守恒：每组的创建数 == 退出数；父侧收齐数 == 总创建数
	var totSpawned, totFinished int64
	for g := 0; g < nGroups; g++ {
		s, f := atomic.LoadInt64(&spawned[g]), atomic.LoadInt64(&finished[g])
		if s != f {
			failf("phase=final seed=%d: group=%d spawned=%d finished=%d", seed, g, s, f)
		}
		totSpawned += s
		totFinished += f
	}
	if got := atomic.LoadInt64(&received); got != totSpawned {
		failf("phase=final seed=%d: received=%d spawned=%d", seed, got, totSpawned)
	}
	if s, d := atomic.LoadInt64(&workersStarted), atomic.LoadInt64(&workersDone); s != int64(workers) || d != s {
		failf("phase=final seed=%d: workers started=%d done=%d want=%d", seed, s, d, workers)
	}
	var roundsTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		if seconds == 0 && w.rounds != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.rounds, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}
	if seconds == 0 {
		for g := int32(0); g < nGroups; g++ {
			want := int64(groupCount(g)) * fixed * int64(workers)
			if got := atomic.LoadInt64(&spawned[g]); got != want {
				failf("phase=final seed=%d: group=%d spawned=%d want=%d", seed, g, got, want)
			}
		}
	}
	if peak := atomic.LoadInt64(&peakG); peak < perRound {
		failf("phase=final seed=%d: peak concurrency too low: %d < %d (gate 未生效)", seed, peak, perRound)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d spawned=%d finished=%d received=%d canary_checks=%d probe_reg=%d probe_fired=%d peak_goroutines=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, totSpawned, totFinished, atomic.LoadInt64(&received), atomic.LoadInt64(&checks),
		atomic.LoadInt64(&probeReg), atomic.LoadInt64(&probeFired), atomic.LoadInt64(&peakG),
		atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
