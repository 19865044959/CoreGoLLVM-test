// W07: 海量 goroutine 栈扫描（P0，covers [L04,L17,L18]）。
// 每轮创建 N 个同时存活 goroutine：每个持有指针密集帧（32 个 *node 槽 + 8 指针结构 +
// [8]*node 局部数组 + 16 节点环），在 ready 计数后阻塞在各自的 channel / select /
// mutex / WaitGroup / 短 sleep 上，保持栈可扫描。全部就绪后主 goroutine 连续 runtime.GC()
// （每轮扫描 N 份栈），后台 gcChurn 同时 GC；随后分两批（每批再分 chunk）释放并逐 goroutine
// 唤醒校验栈上 64 个指针槽的 canary 与对象环。20k × ~2KB 栈 ≈ 40MB，兼容 GOMEMLIMIT=256MiB。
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
	scenario = "w07_goroutine_army_scan"

	nodesPer       = 16
	expectedChecks = 32 + 8 + 8 + nodesPer // 64 个指针槽逐槽校验
)

type node struct {
	id   int64
	v    int64
	next *node
	pad  int64
}

// armyUnit 是一个 goroutine 的阻塞形态与唤醒/校验通道。
type armyUnit struct {
	id   int64
	mode int
	ch   chan struct{}
	ch2  chan struct{}
	mu   sync.Mutex
	wg   sync.WaitGroup
	ver  chan armyResult
}

type armyResult struct {
	id     int64
	mode   int
	checks int64
	err    string
}

var (
	beats    int64
	gcCycles int64
	mainGCs  int64
	started  int64
	finished int64
	gSeed    uint64

	peakGoroutines int64
	sleepTick      = 20 * time.Millisecond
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

// newNode noinline：节点对象分配到堆，只被阻塞 goroutine 的栈指针引用；
// 栈扫描一旦漏掉槽位，GC 就会回收它，唤醒后的 canary 校验立即失配。
//
//go:noinline
func newNode(id, idx int64) *node {
	return &node{id: idx, v: nodeMagic(id, idx)}
}

// modeOf 决定阻塞形态：channel 占多数，select/mutex/WaitGroup/sleep 各一档。
func modeOf(i int) int {
	switch i % 8 {
	case 0, 1, 2, 7:
		return 0 // 各自的 channel
	case 3:
		return 1 // select 多 channel
	case 4:
		return 2 // mutex
	case 5:
		return 3 // WaitGroup
	default:
		return 4 // 短 sleep 循环 + release
	}
}

// armedGoroutine 持有指针密集帧后阻塞；唤醒后逐槽校验，结果写入 u.ver。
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

	// 所有槽位在唤醒后都会读取校验 —— 它们在阻塞点必须被 liveness 判定为活根。
	ready <- struct{}{}
	spawn.Done()

	switch u.mode {
	case 0:
		<-u.ch
	case 1:
		select {
		case <-u.ch:
		case <-u.ch2:
		}
	case 2:
		// 主 goroutine 在 spawn 前已 Lock；这里阻塞在 Lock 上，主 goroutine Unlock 释放。
		u.mu.Lock()
		u.mu.Unlock()
	case 3:
		u.wg.Wait()
	case 4:
	sleepLoop:
		for {
			select {
			case <-u.ch:
				break sleepLoop
			case <-time.After(sleepTick):
			}
		}
	default:
		u.ver <- armyResult{id: u.id, mode: u.mode, err: "unknown blocking mode"}
		return
	}

	var checks int64
	bad := ""
	for i := 0; i < 32 && bad == ""; i++ {
		k := int64(i % nodesPer)
		n := locals[i]
		if n == nil || n.id != k || n.v != nodeMagic(u.id, k) || n.next != nodes[(k+1)%nodesPer] {
			bad = fmt.Sprintf("locals[%d] corrupted (nil=%v id=%d want=%.0f)", i, n == nil, nodeID(n), float64(k))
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
	u.ver <- armyResult{id: u.id, mode: u.mode, checks: checks, err: bad}
}

func nodeID(n *node) int64 {
	if n == nil {
		return -1
	}
	return n.id
}

type armyWorker struct {
	id     int64
	n      int
	rounds int64
	next   int64
	checks int64
}

// releaseRange 分批释放并逐 goroutine 收取校验结果；chunk 之间让出，
// 避免 N 个 goroutine 一次性同时唤醒造成调度尖峰。
func releaseRange(units []*armyUnit) int64 {
	chunk := len(units) / 32
	if chunk < 32 {
		chunk = 32
	}
	var checks int64
	for from := 0; from < len(units); from += chunk {
		to := from + chunk
		if to > len(units) {
			to = len(units)
		}
		for i := from; i < to; i++ {
			u := units[i]
			switch u.mode {
			case 0, 1, 4:
				u.ch <- struct{}{}
			case 2:
				u.mu.Unlock()
			case 3:
				u.wg.Done()
			default:
				failf("phase=release unit=%d mode=%d: unknown blocking mode", u.id, u.mode)
			}
		}
		for i := from; i < to; i++ {
			res := <-units[i].ver
			if res.err != "" {
				failf("phase=verify unit=%d mode=%d seed=%d gomaxprocs=%d: %s", res.id, res.mode, gSeed, runtime.GOMAXPROCS(0), res.err)
			}
			if res.checks != expectedChecks {
				failf("phase=verify unit=%d mode=%d seed=%d: checks=%d want=%d", res.id, res.mode, gSeed, res.checks, expectedChecks)
			}
			checks += res.checks
		}
		atomic.AddInt64(&beats, 1)
		runtime.Gosched()
		if to < len(units) {
			time.Sleep(time.Millisecond)
		}
	}
	return checks
}

func (w *armyWorker) round(r int64, gcPasses int) {
	n := w.n
	units := make([]*armyUnit, n)
	ready := make(chan struct{}, n)
	var spawn sync.WaitGroup
	base := runtime.NumGoroutine()

	for i := 0; i < n; i++ {
		u := &armyUnit{
			id:   w.id*10_000_000 + int64(i),
			mode: modeOf(i),
			ch:   make(chan struct{}),
			ver:  make(chan armyResult, 1),
		}
		if u.mode == 1 {
			u.ch2 = make(chan struct{})
		}
		if u.mode == 2 {
			u.mu.Lock() // 主 goroutine 持锁，被释放时唤醒阻塞的 Lock
		}
		if u.mode == 3 {
			u.wg.Add(1)
		}
		units[i] = u
		spawn.Add(1)
		go armedGoroutine(u, ready, &spawn)
	}

	// 全部就绪：ready channel 计数 + spawn WaitGroup 双重确认。
	for i := 0; i < n; i++ {
		<-ready
		if i%256 == 0 {
			atomic.AddInt64(&beats, 1)
		}
	}
	spawn.Wait()
	updatePeak(int64(runtime.NumGoroutine()))
	// 让刚发完 ready 的 goroutine 走到各自阻塞点。
	runtime.Gosched()
	time.Sleep(time.Millisecond)

	// 连续 GC：每轮扫描全部 N 份栈（后台 gcChurn 也在 GC）。
	for p := 0; p < gcPasses; p++ {
		runtime.GC()
		atomic.AddInt64(&mainGCs, 1)
		atomic.AddInt64(&beats, 1)
		runtime.Gosched()
	}

	// 分段释放：先一半，GC，再其余。
	half := n / 2
	w.checks += releaseRange(units[:half])
	runtime.GC()
	w.checks += releaseRange(units[half:])
	runtime.GC()

	// 唤醒后的 goroutine 正在退出，回落到本轮基线再进下一轮。
	ng := waitGoroutines(base, 10*time.Second)
	if ng > base+4 {
		failf("phase=round worker=%d round=%d seed=%d: goroutines baseline=%d after=%d", w.id, r, gSeed, base, ng)
	}
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *armyWorker) run(deadline time.Time, seconds int, fixed int64, gcPasses int) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
	r := int64(0)
	for {
		if seconds > 0 {
			if time.Now().After(deadline) {
				break
			}
		} else if r >= fixed {
			break
		}
		w.round(r, gcPasses)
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
				failf("phase=watchdog seed=%d: 无 worker 进展 %s (beats=%d)", gSeed, time.Since(lastChange), cur)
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

// 把 fatal/panic 的 crash 文本写到 runner 指定的文件（core 不可用的环境用）。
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
	workers := envInt("STRESS_WORKERS", 1, 1, 8)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 8, 1, 1000000))
	gcPasses := envInt("STRESS_GC_PASSES", 4, 1, 64)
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds goroutines=%d gc_passes=%d sleep_tick=%s\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		soldiers, gcPasses, sleepTick)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*armyWorker, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		w := &armyWorker{id: int64(i), n: shares[i]}
		ws[i] = w
		wg.Add(1)
		go func(w *armyWorker) {
			defer wg.Done()
			w.run(deadline, seconds, fixed, gcPasses)
		}(w)
	}
	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	wg.Wait()
	close(stop)
	aux.Wait()

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("phase=final seed=%d: started=%d finished=%d workers=%d", seed, s, f, workers)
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
	ng := waitGoroutines(baseGoroutines, 10*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d army=%d workers=%d goroutines_peak=%d gc_passes=%d gc_churn=%d checks=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, soldiers, workers, atomic.LoadInt64(&peakGoroutines), atomic.LoadInt64(&mainGCs),
		atomic.LoadInt64(&gcCycles), checksTotal, m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
