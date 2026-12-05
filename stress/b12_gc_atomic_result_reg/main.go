// B12: atomic 结果寄存器窗口（P0）。
//
// .NET#133843 迁移：x64 JIT 在 `Interlocked.Exchange(ref object, null)` 后，返回对象只在
// 寄存器存活但 GCInfo 直到下一指令/组边界才报告该根 → GC 落在窗口内 → 仍需要的对象被
// 提前回收。Go 侧对应面：`old := slot.Swap(new)` / `slot.Load()` / CAS comparand 的结果
// 仅存寄存器/临时槽，紧跟着的 safepoint（runtime.GC）必须扫到该活槽。
//
// 本场景把"结果立即 GC"窗口打到五条原子路径上（Swap / Load / CAS 重试 / atomic.Value /
// interface 装箱传递），每条路径 noinline 隔离：原子操作 → runtime.GC() → 解引用结果
// canary。任何一条路径上结果槽漏扫描 → 对象被回收 → canary 失配或崩溃 = 命中。
// 并发共享槽提供 CAS 重试压力；-race 必须干净（全部共享状态只经原子操作）。
package main

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenario = "b12_gc_atomic_result_reg"

	swapK   = 48 // 每轮共享槽 Swap 窗口次数
	casK    = 48 // 每轮 CAS 重试窗口次数
	loadK   = 48 // 每轮私有槽 Load 窗口次数
	discK   = 16 // 每轮结果丢弃窗口次数
	valK    = 16 // 每轮 atomic.Value 窗口次数
	ifaceK  = 48 // 每轮 interface 装箱窗口次数
	poolCap = 128
	maxWork = 16
)

type node struct {
	id int64
	v  int64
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

// payload：atomic.Value 载荷（含指针）。
type payload struct {
	ver uint64
	n   *node
}

var (
	slot atomic.Pointer[node] // 共享槽：多 worker Swap/CAS 的"结果立即 GC"窗口

	nodePtrType = reflect.TypeOf((*node)(nil))

	beats          int64
	gcCycles       int64
	checks         int64
	allocated      int64
	reused         int64
	poolDrop       int64
	casAttempts    int64
	casSuccess     int64
	workersStarted int64
	workersDone    int64
	gSeed          uint64
	nWorkers       int
	wSeeds         [maxWork]uint64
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

func seedForOwner(id int64) uint64 {
	if id < 0 {
		return gSeed // 哨兵节点
	}
	owner := id / 1_000_000_000
	if owner < 0 || owner >= int64(nWorkers) {
		failf("phase=canary: node owner out of range id=%d", id)
	}
	return wSeeds[owner]
}

func checkNode(n *node, phase string, r int64) {
	if n == nil {
		failf("phase=%s round=%d: nil *node (atomic 结果槽漏扫描/UAF)", phase, r)
	}
	seed := seedForOwner(n.id)
	if n.v != nodeMagic(seed, n.id) {
		failf("phase=%s round=%d: canary mismatch id=%d v=%#x want=%#x (atomic 结果槽漏扫描/UAF)",
			phase, r, n.id, n.v, nodeMagic(seed, n.id))
	}
	atomic.AddInt64(&checks, 1)
}

// swapThenGC：Swap 结果 old 只在寄存器/临时槽——紧接 GC 后解引用（.NET#133843 窗口）。
//
//go:noinline
func swapThenGC(s *atomic.Pointer[node], mine *node, r int64) *node {
	old := s.Swap(mine)
	runtime.GC() // old 在此 safepoint 必须被扫
	checkNode(old, "swap.old", r)
	return old
}

// loadThenGC：Load 结果窗口（私有槽确定性路径）。
//
//go:noinline
func loadThenGC(s *atomic.Pointer[node], r int64) *node {
	old := s.Load()
	runtime.GC()
	checkNode(old, "load.old", r)
	return old
}

// casRetryGC：CAS 重试循环——comparand 每次取当前值，成功路径立即 GC 后解引用 comparand。
//
//go:noinline
func casRetryGC(s *atomic.Pointer[node], mine *node, r int64) (int64, *node) {
	var attempts int64
	for {
		cur := s.Load()
		if cur == nil {
			attempts++
			continue // 哨兵保证实际不发生；防御性
		}
		if s.CompareAndSwap(cur, mine) {
			runtime.GC() // cur（comparand/被换出对象）仅存寄存器/临时槽——必须被扫
			checkNode(cur, "cas.old", r)
			return attempts, cur
		}
		attempts++
	}
}

// swapDiscardGC：CAS 结果被丢弃——GC 后经槽取回断言（私有槽确定性路径）。
//
//go:noinline
func swapDiscardGC(priv *atomic.Pointer[node], mine *node, r int64) {
	old := priv.Swap(mine)
	_ = old // 结果被丢弃
	runtime.GC()
	if got := priv.Load(); got != mine {
		failf("phase=swap.discard round=%d: slot got=%p want=%p", r, got, mine)
	}
	checkNode(mine, "swap.discard", r)
}

// valStoreLoadGC：atomic.Value Store/Load 指针载荷——Load 结果窗口。
//
//go:noinline
func valStoreLoadGC(av *atomic.Value, mine *node, ver uint64, r int64) {
	av.Store(payload{ver: ver, n: mine})
	v := av.Load()
	runtime.GC() // v（载荷拷贝）在临时槽——必须被扫
	pl, ok := v.(payload)
	if !ok {
		failf("phase=av round=%d: type mismatch %T", r, v)
	}
	checkNode(pl.n, "av.load", r)
}

// swapIfaceGC：结果经 interface 装箱传递后 GC 再解引用。
//
//go:noinline
func swapIfaceGC(s *atomic.Pointer[node], mine *node, r int64) *node {
	old := s.Swap(mine)
	var i any = old // 结果经 interface 传递
	runtime.GC()
	if reflect.TypeOf(i) != nodePtrType {
		failf("phase=iface round=%d: boxed type %T", r, i)
	}
	checkNode(i.(*node), "iface.old", r)
	return old
}

type worker struct {
	id     int64
	seed   uint64
	nextID int64
	rounds int64
	pool   []*node
	priv   atomic.Pointer[node] // 私有槽（Load/丢弃窗口的确定性路径）
	av     atomic.Value         // payload 槽
}

func (w *worker) takeNode() *node {
	if len(w.pool) > 0 {
		n := w.pool[len(w.pool)-1]
		w.pool = w.pool[:len(w.pool)-1]
		n.id = w.nextID
		n.v = nodeMagic(w.seed, w.nextID)
		w.nextID++
		atomic.AddInt64(&reused, 1)
		return n
	}
	n := &node{id: w.nextID, v: nodeMagic(w.seed, w.nextID)}
	w.nextID++
	atomic.AddInt64(&allocated, 1)
	return n
}

func (w *worker) recycle(n *node) {
	if n == nil {
		failf("phase=recycle: nil node")
	}
	if len(w.pool) < poolCap {
		w.pool = append(w.pool, n)
		return
	}
	atomic.AddInt64(&poolDrop, 1)
}

func (w *worker) round(r int64) {
	ver := uint64(r)*10 + 1

	// 1. 共享槽 Swap 窗口（多 worker 并发换入换出，结果立即 GC）。
	for i := 0; i < swapK; i++ {
		old := swapThenGC(&slot, w.takeNode(), r)
		w.recycle(old)
	}
	// 2. 共享槽 CAS 重试窗口（contention 制造重试；成功路径 comparand 立即 GC）。
	for i := 0; i < casK; i++ {
		att, old := casRetryGC(&slot, w.takeNode(), r)
		atomic.AddInt64(&casAttempts, att+1)
		atomic.AddInt64(&casSuccess, 1)
		w.recycle(old)
	}
	// 3. 私有槽 Load 窗口（确定性：Load 结果 == 刚存入的 mine）。
	for i := 0; i < loadK; i++ {
		mine := w.takeNode()
		w.priv.Store(mine)
		old := loadThenGC(&w.priv, r)
		if old != mine {
			failf("phase=priv round=%d: load got=%p want=%p", r, old, mine)
		}
		w.recycle(old)
	}
	// 4. 结果丢弃窗口（私有槽；GC 后经槽取回断言）。
	for i := 0; i < discK; i++ {
		swapDiscardGC(&w.priv, w.takeNode(), r)
	}
	if n := w.priv.Load(); n != nil {
		w.recycle(n)
		w.priv.Store(nil)
	}
	// 5. atomic.Value 窗口（载荷 Store/Load，结果立即 GC）。
	for i := 0; i < valK; i++ {
		valStoreLoadGC(&w.av, w.takeNode(), ver+uint64(i), r)
	}
	// 6. interface 装箱窗口（共享槽）。
	for i := 0; i < ifaceK; i++ {
		old := swapIfaceGC(&slot, w.takeNode(), r)
		w.recycle(old)
	}

	atomic.AddInt64(&beats, 1)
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
		w.rounds++
		r++
	}
}

// gcChurn：持续分配小垃圾 + 连续 runtime.GC()（与"结果立即 GC"窗口叠加压力）。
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
	workers := envInt("STRESS_WORKERS", 4, 1, maxWork)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed
	nWorkers = workers

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds swap=%d cas=%d load=%d discard=%d value=%d iface=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		swapK, casK, loadK, discK, valK, ifaceK)

	// 哨兵：共享槽初始非 nil（CAS/Load 路径不遇空槽）。
	slot.Store(&node{id: -1, v: nodeMagic(seed, -1)})

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)

	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		wSeeds[i] = seed*1_000_003 + uint64(i+1)*7919
		ws[i] = &worker{id: int64(i), seed: wSeeds[i], nextID: int64(i) * 1_000_000_000}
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

	// drain：共享槽摘空（末节点 canary 复核）。
	last := slot.Swap(nil)
	if last == nil {
		failf("phase=drain seed=%d: shared slot empty (哨兵丢失)", seed)
	}
	checkNode(last, "drain", -1)
	if slot.Load() != nil {
		failf("phase=drain seed=%d: slot not nil after drain", seed)
	}
	// 私有槽摘空。
	for _, w := range ws {
		if n := w.priv.Swap(nil); n != nil {
			checkNode(n, "drain.priv", -1)
			w.recycle(n)
		}
	}

	// final GC 后复核：av 载荷 + worker 池内节点仍逐项正确。
	runtime.GC()
	for _, w := range ws {
		if v := w.av.Load(); v != nil {
			pl, ok := v.(payload)
			if !ok {
				failf("phase=final seed=%d worker=%d: av type mismatch %T", seed, w.id, v)
			}
			checkNode(pl.n, "final.av", -1)
		}
		for _, n := range w.pool {
			checkNode(n, "final.pool", -1)
		}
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
	// CAS 重试最终成功：每次 casRetryGC 返回恰好一个已 check 的 old。
	if seconds == 0 {
		want := int64(casK) * fixed * int64(workers)
		if got := atomic.LoadInt64(&casSuccess); got != want {
			failf("phase=final seed=%d: cas success=%d want=%d", seed, got, want)
		}
	}
	if att, suc := atomic.LoadInt64(&casAttempts), atomic.LoadInt64(&casSuccess); att < suc {
		failf("phase=final seed=%d: cas attempts=%d < success=%d", seed, att, suc)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d canary_checks=%d allocated=%d reused=%d pool_drop=%d cas_attempts=%d cas_success=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, atomic.LoadInt64(&checks), atomic.LoadInt64(&allocated), atomic.LoadInt64(&reused),
		atomic.LoadInt64(&poolDrop), atomic.LoadInt64(&casAttempts), atomic.LoadInt64(&casSuccess),
		atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
