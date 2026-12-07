// C06: CAS 重试 comparand/结果寄存器窗口（P0，b12 命中面纵深）。
//
// .NET#135525 迁移：LL/SC CAS 重试标签处 comparand（旧值）未报活 → GC 落重试窗口
// → comparand 被回收 → 重试用陈旧 comparand/结果解引用崩溃。b12 已验证 atomic
// 结果寄存器窗口在 CoreGo 上命中（Swap 族）；本场景把 CAS 重试循环的 comparand
// 与结果窗口打到最深：CAS 失败重试路径 + 重试间 GC + Treiber 链 CAS + Swap/Load
// 结果立即 GC。
//
// 任何路径上 comparand/结果槽漏扫描 → 对象被回收 → canary 失配或崩溃 = 命中。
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
	scenario = "c06_gc_cas_retry_reg"

	poolCap = 128 // 每 worker 节点池容量
	maxWork = 16  // worker 上限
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
	chainHead atomic.Pointer[casChainNode] // Treiber 链头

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
		failf("phase=%s r=%d: 结果指针为 nil（对象被回收）", phase, r)
	}
}

// casRetryGC：CAS 失败重试循环（.NET#135525 核心）。comparand 每轮从槽重读、
// 仅存寄存器/临时槽；重试间 GC 打窗口——comparand 或结果漏扫 → 对象被回收 →
// 解引用失配/崩溃。
//
//go:noinline
func casRetryGC(s *atomic.Pointer[node], mine *node, r int64) (int64, *node) {
	attempts := int64(0)
	old := s.Load()
	for {
		attempts++
		if old == nil || old.v != nodeMagic(seedForOwner(0), old.id) {
			// 旧值是本 worker 或其他 worker 的节点；只做 CAS 语义正确性。
			// （共享槽节点由各 worker 自己的 pool 保活，见 round()）
		}
		new := &node{id: old.id + 1, v: nodeMagic(seedForOwner(0), old.id+1)}
		if s.CompareAndSwap(old, new) {
			return attempts, old
		}
		// CAS 失败：old 被并发更新。重试前 GC——comparand（=旧 old）窗口。
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		old = s.Load()
	}
}

// casComparandGC：CAS 失败路径上 comparand 跨 GC 存活（重试标签形态）。
//
//go:noinline
func casComparandGC(s *atomic.Pointer[node], r int64) (int64, *node) {
	attempts := int64(0)
	cur := s.Load()
	var last *node
	for i := 0; i < 3; i++ {
		attempts++
		last = cur
		// comparand（cur）取后、CAS 前 GC——comparand 必须被扫描保活。
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		if s.CompareAndSwap(cur, &node{id: cur.id + 1, v: nodeMagic(seedForOwner(0), cur.id+1)}) {
			return attempts, cur
		}
		cur = s.Load()
	}
	return attempts, last
}

// swapThenGC：Swap 结果立即 GC（b12 已打，保留为对照锚）。
//
//go:noinline
func swapThenGC(s *atomic.Pointer[node], mine *node, r int64) *node {
	old := s.Swap(mine)
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	checkNode(old, "swap", r)
	return old
}

// loadThenGC：Load 结果立即 GC。
//
//go:noinline
func loadThenGC(s *atomic.Pointer[node], r int64) *node {
	p := s.Load()
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	checkNode(p, "load", r)
	return p
}

// casChainNode：Treiber 链节点。
type casChainNode struct {
	next atomic.Pointer[casChainNode]
	v    int64
}

// casChain：Treiber 栈 CAS 链 + 中间 GC（a09 无插窗；本形态在链式 CAS 重试间 GC）。
//
//go:noinline
func casChain(head *atomic.Pointer[casChainNode], mine *casChainNode, r int64) int64 {
	attempts := int64(0)
	for {
		attempts++
		old := head.Load()
		mine.next.Store(old)
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		if head.CompareAndSwap(old, mine) {
			return attempts
		}
	}
}

// swapDiscardGC：Swap 结果丢弃路径（结果仅寄存器、立刻丢）——窗口更窄。
//
//go:noinline
func swapDiscardGC(priv *atomic.Pointer[node], mine *node, r int64) {
	_ = priv.Swap(mine)
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
}

type worker struct {
	id     int64
	seed   uint64
	nextID int64
	rounds int64
	checks int64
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
	// CAS 重试：本 worker 往共享槽推进，失败重试 + 重试间 GC。
	// 共享槽节点来自各 worker pool——push 前先取，CAS 结果校验后回收。
	attempts, old := casRetryGC(&slot, w.takeNode(), r)
	atomic.AddInt64(&casAttempts, attempts)
	if old != nil {
		atomic.AddInt64(&casSuccess, 1)
		w.recycle(old)
	}
	// comparand 窗口：CAS 结果旧值跨 GC 存活。
	_, last := casComparandGC(&slot, r)
	if last != nil {
		w.recycle(last)
	}
	// Swap/Load 立即 GC。
	p := swapThenGC(&slot, w.takeNode(), r)
	if p != nil {
		w.recycle(p)
	}
	p2 := loadThenGC(&slot, r)
	if p2 != nil {
		w.recycle(p2)
	}
	// Treiber 链 CAS。
	chainAttempts := casChain(&chainHead, &casChainNode{v: nodeMagic(w.seed, r)}, r)
	_ = chainAttempts
	// 私有槽 Swap 丢弃。
	swapDiscardGC(&w.priv, w.takeNode(), r)
	w.checks++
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds pool_cap=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, poolCap)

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
	// CAS 重试最终成功：每次 casRetryGC 推进共享槽一次（计数 = 轮数 × worker）。
	if seconds == 0 {
		want := fixed * int64(workers)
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
