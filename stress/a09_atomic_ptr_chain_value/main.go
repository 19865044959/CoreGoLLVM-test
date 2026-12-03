// A09: 无锁链 + atomic.Value（P1）。
//
// 目标（audit_based_batch #a09，concurrency G2 / runtime_core C-1 #5）：
// 1. Treiber 无锁栈：`head atomic.Pointer[tagged]`（版本号防 ABA），多 producer CAS 推入、
//    多 consumer CAS 摘除，摘除后校验 canary 再放回 worker 本地池；GC churn 并行——
//    推入/摘除瞬间对象生命周期完全依赖 atomic.Pointer 槽被 GC 正确扫描。
// 2. atomic.Value：存含指针 struct（genNode：*node + interface 装箱槽），多读者 Load +
//    断言 + GC 后复核（世代历史）。
// 3. 变体：atomic.Pointer 存接口装箱值（anyBox）；LoadPointer/StorePointer 混合（raw 槽）。
// 4. ABA 防护：head 用 (ptr,ver) 对做 CAS——任何 head 变动都使陈旧 CAS 失败重试，
//    摘除时绝不读取可能被并发重推节点的 next（next 本身是 atomic.Pointer 槽）。
//
// 校验：无锁栈最终平衡（推入数==摘除数、drain 后栈空）、每次摘除 canary；-race 必须干净
// （全部共享状态只经原子操作；节点身份写入只发生在私有期）。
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
	"unsafe"
)

const (
	scenario = "a09_atomic_ptr_chain_value"

	pushK   = 64  // 每轮每 worker 推入数
	popK    = 128 // 每轮每 worker 摘除上限（>pushK：稳态栈不膨胀）
	poolCap = 512 // worker 本地池上限
	histLen = 3   // 世代历史保留数（post-GC 复核窗口）

	maxWorkers = 16
)

type node struct {
	id   int64
	v    int64
	next atomic.Pointer[node] // 只经原子槽访问（Treiber 摘除并发安全）
}

// tagged：版本化栈顶（ABA 防护）。
type tagged struct {
	p   *node
	ver uint64
}

var head atomic.Pointer[tagged]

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

func newNode(seed uint64, id int64) *node {
	return &node{id: id, v: nodeMagic(seed, id)}
}

var (
	beats          int64
	gcCycles       int64
	checks         int64
	pushed         int64
	popped         int64
	allocated      int64
	reused         int64
	poolDrop       int64
	genAlloc       int64
	genProbeReg    int64
	genProbeFired  int64
	workersStarted int64
	workersDone    int64
	gSeed          uint64
	nWorkers       int
	wSeeds         [maxWorkers]uint64
	rawSlot        unsafe.Pointer // LoadPointer/StorePointer 混合槽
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
	owner := id / 1_000_000_000
	if owner < 0 || owner >= int64(nWorkers) {
		failf("phase=canary: node owner out of range id=%d", id)
	}
	return wSeeds[owner]
}

// checkNodeAny 校验任意 worker 的节点（按 id 编码反查 owner 种子）。
func checkNodeAny(n *node, phase string, r int64, where string) {
	if n == nil {
		failf("phase=%s round=%d %s: nil *node (atomic 槽扫描/无锁链 UAF)", phase, r, where)
	}
	seed := seedForOwner(n.id)
	if n.v != nodeMagic(seed, n.id) {
		failf("phase=%s round=%d %s: canary mismatch id=%d v=%#x want=%#x (atomic 槽扫描/无锁链 UAF)",
			phase, r, where, n.id, n.v, nodeMagic(seed, n.id))
	}
	atomic.AddInt64(&checks, 1)
}

// push：节点私有期写 next（原子槽），CAS 发布；失败重试（节点从未被他人见过）。
func push(n *node) {
	for {
		h := head.Load()
		var nh *node
		var ver uint64
		if h != nil {
			nh = h.p
			ver = h.ver
		}
		n.next.Store(nh)
		nt := &tagged{p: n, ver: ver + 1}
		if head.CompareAndSwap(h, nt) {
			return
		}
	}
}

// pop：版本化 CAS 摘除（防 ABA：head 变动即失败重试；next 经原子槽读取，绝不触碰被并发重推的节点）。
func pop() *node {
	for {
		h := head.Load()
		if h == nil || h.p == nil {
			return nil
		}
		nt := &tagged{p: h.p.next.Load(), ver: h.ver + 1}
		if head.CompareAndSwap(h, nt) {
			return h.p
		}
	}
}

// genNode：atomic.Value 载荷——含指针 + 接口装箱槽。
type genNode struct {
	ver uint64
	n   *node
	box interface{}
}

// anyBox：atomic.Pointer 存的接口装箱值。
type anyBox struct {
	val interface{}
}

// gen：每世代一个共享实例，三路槽（av/ap/apn）。
type gen struct {
	seq uint64
	av  atomic.Value         // genNode
	ap  atomic.Pointer[anyBox] // 接口装箱变体
	apn atomic.Pointer[node]  // 直接节点指针变体
}

var curGen atomic.Pointer[gen]

type worker struct {
	id     int64
	seed   uint64
	nextID int64
	rounds int64
	pool   []*node
	hist   []*gen
}

// takeNode：池取（重写新身份）或新分配。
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
	n := newNode(w.seed, w.nextID)
	w.nextID++
	atomic.AddInt64(&allocated, 1)
	return n
}

// recycle：摘除校验通过后放回本地池；池满则丢弃（交给 GC）。
func (w *worker) recycle(n *node) {
	if len(w.pool) < poolCap {
		w.pool = append(w.pool, n)
		return
	}
	atomic.AddInt64(&poolDrop, 1)
}

func checkBox(v interface{}, r int64, where string) {
	switch t := v.(type) {
	case *node:
		checkNodeAny(t, "box", r, where)
	case []*node:
		if len(t) != 1 {
			failf("phase=gen round=%d %s: box slice len=%d want=1", r, where, len(t))
		}
		checkNodeAny(t[0], "box", r, where)
	default:
		failf("phase=gen round=%d %s: unexpected box type %T", r, where, v)
	}
}

// genParticipate 参与当前世代的槽写入 + 立即回读断言。
// 本地引用随本函数返回消失——之后的存活完全依赖世代槽被 GC 正确扫描。
//
//go:noinline
func (w *worker) genParticipate(g *gen, r int64, gn *node, boxVal interface{}) {
	switch r % 3 {
	case 0:
		// atomic.Value：存含指针 struct（新版本对象）
		g.av.Store(genNode{ver: uint64(r) + 1, n: gn, box: boxVal})
		if v, ok := g.av.Load().(genNode); ok {
			checkNodeAny(v.n, "av.load", r, "value")
			checkBox(v.box, r, "value.box")
		} else if g.av.Load() != nil {
			failf("phase=gen round=%d: atomic.Value type mismatch %T", r, g.av.Load())
		}
	case 1:
		// atomic.Pointer 存接口装箱值
		g.ap.Store(&anyBox{val: boxVal})
		if ab := g.ap.Load(); ab != nil {
			checkBox(ab.val, r, "anybox")
		}
	default:
		// LoadPointer/StorePointer 混合 + atomic.Pointer[node]
		g.apn.Store(gn)
		if nn := g.apn.Load(); nn != nil {
			checkNodeAny(nn, "apn.load", r, "ptr")
		}
		atomic.StorePointer(&rawSlot, unsafe.Pointer(gn))
		got := atomic.LoadPointer(&rawSlot)
		if got == nil {
			failf("phase=gen round=%d: raw slot load nil", r)
		}
		checkNodeAny((*node)(got), "raw.load", r, "unsafeptr")
		runtime.KeepAlive(gn)
	}
}

// genRound：全员按轮次形态写入/读取/断言当前世代；轮值 owner 换代。
func (w *worker) genRound(r int64) {
	g := curGen.Load()
	if g == nil {
		g = &gen{seq: 1}
		curGen.Store(g)
	}
	gn := newNode(w.seed, w.nextID)
	w.nextID++
	atomic.AddInt64(&genAlloc, 1)
	var boxVal interface{} = gn
	if r%2 == 1 {
		sl := []*node{gn}
		boxVal = sl
	}
	w.genParticipate(g, r, gn, boxVal)

	if r%2 == 0 {
		// 探针：世代节点此后仅被原子槽持有；gen 出历史/换代后必须可回收
		atomic.AddInt64(&genProbeReg, 1)
		runtime.AddCleanup(gn, func(fid int64) {
			atomic.AddInt64(&genProbeFired, 1)
		}, gn.id)
	}

	// 立即复核：仅凭世代槽取回（本地引用已死）
	if r%3 == 0 {
		if v, ok := g.av.Load().(genNode); ok && v.n != nil {
			checkNodeAny(v.n, "av.reload", r, "value")
		}
	}

	// GC 后复核（周期显式 GC 与 churn 交错）
	if r%4 == 3 {
		runtime.GC()
		gc := curGen.Load()
		if gc != nil {
			if v, ok := gc.av.Load().(genNode); ok && v.n != nil {
				checkNodeAny(v.n, "post-gc", r, "curgen.av")
			}
			if ab := gc.ap.Load(); ab != nil {
				checkBox(ab.val, r, "curgen.ap")
			}
			if nn := gc.apn.Load(); nn != nil {
				checkNodeAny(nn, "post-gc", r, "curgen.apn")
			}
		}
		w.verifyHist("post-gc", r)
	}

	// 轮值 owner 换代：旧世代进历史（保留 histLen 个）
	if int(r)%nWorkers == int(w.id) {
		ng := &gen{seq: g.seq + 1}
		curGen.Store(ng)
		w.hist = append(w.hist, g)
		if len(w.hist) > histLen {
			w.hist = w.hist[1:]
		}
	}
}

// verifyHist：历史世代 GC 后复核（av/ap/apn 三路槽仍必须指向正确对象）。
func (w *worker) verifyHist(phase string, r int64) {
	for _, g := range w.hist {
		if v, ok := g.av.Load().(genNode); ok && v.n != nil {
			checkNodeAny(v.n, phase, r, "hist.av")
		}
		if ab := g.ap.Load(); ab != nil {
			checkBox(ab.val, r, "hist.ap")
		}
		if nn := g.apn.Load(); nn != nil {
			checkNodeAny(nn, phase, r, "hist.apn")
		}
	}
}

func (w *worker) round(r int64) {
	// A. Treiber 推入：池取/新分配，重写身份后 CAS 推入
	for i := 0; i < pushK; i++ {
		push(w.takeNode())
	}
	atomic.AddInt64(&pushed, pushK)
	// B. 摘除：校验 canary 后放回池
	got := 0
	empty := 0
	for got < popK && empty < 4 {
		n := pop()
		if n == nil {
			empty++
			continue
		}
		empty = 0
		checkNodeAny(n, "pop", r, "treiber")
		w.recycle(n)
		got++
	}
	atomic.AddInt64(&popped, int64(got))
	// C. 世代变体（atomic.Value / anyBox / raw+apn）
	w.genRound(r)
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

// gcChurn：持续分配小垃圾 + 连续 runtime.GC()（无锁链/世代槽对象生命周期 GC 压力）。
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

// waitGenProbes：世代节点（仅被原子槽持有）在历史/curGen 丢引用后必须可回收
// （每轮 poll 主动 GC，30s 为活锁上限而非墙钟断言）。
func waitGenProbes(want int64, bound time.Duration) {
	giveUp := time.Now().Add(bound)
	for {
		if atomic.LoadInt64(&genProbeFired) >= want {
			return
		}
		if time.Now().After(giveUp) {
			failf("phase=quiesce seed=%d: gen probe objects not collectable (fired=%d want=%d): atomic 槽漏扫描/过度保活",
				gSeed, atomic.LoadInt64(&genProbeFired), want)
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
	workers := envInt("STRESS_WORKERS", 4, 1, maxWorkers)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed
	nWorkers = workers

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds push=%d pop=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		pushK, popK)

	head.Store(&tagged{p: nil, ver: 0})

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)

	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		wSeeds[i] = seed*1_000_003 + uint64(i+1)*7919
		// nextID 基址编码 owner（id / 1e9 = worker id），跨 worker 唯一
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

	// drain：全部推入者停止后，把栈摘空
	drained := int64(0)
	for {
		n := pop()
		if n == nil {
			break
		}
		checkNodeAny(n, "drain", -1, "treiber")
		drained++
		atomic.AddInt64(&popped, 1)
	}
	if h := head.Load(); h != nil && h.p != nil {
		failf("phase=drain seed=%d: stack not empty after drain", seed)
	}
	if p, q := atomic.LoadInt64(&pushed), atomic.LoadInt64(&popped); p != q {
		failf("phase=drain seed=%d: treiber balance pushed=%d popped=%d (drained=%d)", seed, p, q, drained)
	}
	if p, q := atomic.LoadInt64(&allocated), atomic.LoadInt64(&reused); p+q == 0 {
		failf("phase=drain seed=%d: no treiber nodes at all", seed)
	}

	// 终态校验：worker 本地池内节点（已摘除并校验过）在终轮 GC 后复核
	runtime.GC()
	var inPool int64
	for _, w := range ws {
		for _, n := range w.pool {
			checkNodeAny(n, "final-pool", -1, "pool")
			inPool++
		}
	}
	if p, q := atomic.LoadInt64(&pushed), atomic.LoadInt64(&popped); p != q {
		failf("phase=final seed=%d: treiber balance pushed=%d popped=%d", seed, p, q)
	}

	// 世代探针：清空历史/curGen/raw 槽引用后，仅被原子槽持有的对象必须可回收
	for _, w := range ws {
		w.hist = nil
	}
	curGen.Store(nil)
	atomic.StorePointer(&rawSlot, nil)
	if want := atomic.LoadInt64(&genProbeReg); want > 0 {
		waitGenProbes(want, 30*time.Second)
	}
	if got, reg := atomic.LoadInt64(&genProbeFired), atomic.LoadInt64(&genProbeReg); got != reg {
		failf("phase=quiesce seed=%d: gen probe fired=%d registered=%d", seed, got, reg)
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
		want := int64(pushK) * fixed * int64(workers)
		if got := atomic.LoadInt64(&pushed); got != want {
			failf("phase=final seed=%d: pushed=%d want=%d", seed, got, want)
		}
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d pushed=%d popped=%d drained=%d canary_checks=%d allocated=%d reused=%d pool_drop=%d gen_alloc=%d gen_probe_reg=%d gen_probe_fired=%d in_pool=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, atomic.LoadInt64(&pushed), atomic.LoadInt64(&popped), drained,
		atomic.LoadInt64(&checks), atomic.LoadInt64(&allocated), atomic.LoadInt64(&reused),
		atomic.LoadInt64(&poolDrop), atomic.LoadInt64(&genAlloc),
		atomic.LoadInt64(&genProbeReg), atomic.LoadInt64(&genProbeFired), inPool,
		atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
