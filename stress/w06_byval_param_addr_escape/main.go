// W06: byval 参数取址逃逸（P0，covers L17/L18）。
//
// escapeParam(b Big) *Big { return &b }：Big >128B 含指针；返回参数地址，
// 编译器必须把参数副本堆化。若错误地让返回值指向调用方参数区/旧栈帧，
// 调用方返回 + GC + 脏栈复用后即 UAF。
//
// 变体：
//
//	a) 返回 &b.field（内部指针，&b.p[3]）；
//	b) 返回 []*node{&b.p[0], &b.p[7]}（内部指针切片）；
//	c) 值 receiver 方法 func (b Big) Addr() *Big；
//	d) 泛型 func addr[T any](v T) *T 实例化 Big；
//	e) 参数地址存入全局数组 / chan 后调用方返回 → GC → 读。
//
// 探针：逃逸出的 *Big 注册 finalizer（可达对象被提前回收 = FAIL）+ weak.Make
// （强引用期间 weak 被清空 = FAIL）；调用方在返回后立刻 GC，再经逃逸指针
// 读全部字段；脏栈铺垫（同 y01 手法，深度抖动）让“错误指向旧参数区”更易显形。
// 每轮多种形态 × 2 次、GC churn 并行；window（GOMAXPROCS=1+STW）必跑。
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
	"weak"
)

const (
	scenario = "w06_byval_param_addr_escape"

	bigPtrs    = 12
	bigInline  = 8
	bigWords   = 8
	roundNodes = 16
	dirtyNodes = 24
)

const (
	varParam = iota
	varField
	varSlice
	varMethod
	varGeneric
	varGlobal
	varChan
	numVariants
)

type node struct {
	id   int64
	v    int64
	tag  string
	next *node
}

func nodeMagic(id int64) int64 {
	return int64(uint64(id)*0x9E3779B97F4A7C15 + 0x2545F4914F6CDD1D)
}

var (
	gSeed      uint64
	beats      int64
	gcCycles   int64
	gGates     int64
	gFinalized int64
	started    int64
	finished   int64

	gGlobal [32]*Big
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

// gcGate：noinline helper 承载 GC——调用点的 caller 帧 liveness/栈图是被测对象。
//
//go:noinline
func gcGate() {
	runtime.GC()
	atomic.AddInt64(&gGates, 1)
}

// Big：12*8 + 8*sizeof(node) + 8*8 + 8 = 488B（>128B），含指针与内联 node。
type Big struct {
	Ptrs  [bigPtrs]*node
	p     [bigInline]node // 内部指针目标（&b.p[i]）
	Words [bigWords]uint64
	Seq   int64
}

func makeEscapeBig(seq int64, ns []*node) Big {
	var b Big
	n := int64(len(ns))
	for i := 0; i < bigPtrs; i++ {
		b.Ptrs[i] = ns[int((seq*5+int64(i*3))%n)]
	}
	for i := 0; i < bigInline; i++ {
		id := seq*1000 + int64(i)
		b.p[i] = node{id: id, v: nodeMagic(id), tag: "w06i"}
	}
	for i := 0; i < bigWords; i++ {
		b.Words[i] = uint64(seq)*37 + uint64(i)*11 + 5
	}
	b.Seq = seq
	return b
}

// ---------- 逃逸形态 ----------

//go:noinline
func escapeParam(b Big) *Big { return &b }

//go:noinline
func escapeField(b Big) *node { return &b.p[3] }

//go:noinline
func escapeSlice(b Big) []*node { return []*node{&b.p[0], &b.p[7]} }

//go:noinline
func (b Big) Addr() *Big { return &b }

//go:noinline
func addr[T any](v T) *T { return &v }

//go:noinline
func escapeToGlobal(idx int, b Big) { gGlobal[idx] = &b }

//go:noinline
func escapeToChan(ch chan *Big, b Big) { ch <- &b }

type escRes struct {
	big   *Big
	node  *node
	slice []*node
}

// ---------- 脏栈铺垫（同 y01 手法，深度抖动） ----------

// dirtyRec 把各层帧的指针槽刷满短命 node，并在最深层 GC 让它们晋升；
// 返回后对象变为不可达，后续 GC 释放它们，但栈槽仍留下陈旧指针字。
//
//go:noinline
func dirtyRec(w *worker, d, k int, out *[]escRes) {
	var slots [dirtyNodes]*node
	for i := range slots {
		id := int64(d)*1000 + int64(i) + int64(k&0xffff)
		slots[i] = &node{id: id, v: nodeMagic(id), tag: "w06d"}
	}
	if d == 0 {
		runtime.KeepAlive(slots)
		gcGate()
		runtime.KeepAlive(slots)
		return
	}
	dirtyRec(w, d-1, k, out)
	runtime.KeepAlive(slots)
}

// victimRec 与 dirtyRec 同签名、同帧尺寸，同深度下降；底层调用逃逸函数
// 使逃逸函数的参数区落在脏栈上。未初始化指针数组必须被入口 zero-point 清零。
//
//go:noinline
func victimRec(w *worker, d, k int, out *[]escRes) {
	var slots [dirtyNodes]*node
	if slots[0] != nil || slots[dirtyNodes-1] != nil {
		failf("phase=victim worker=%d depth=%d seed=%d: uninitialized stack pointer slot not zeroed",
			w.id, d, w.seed)
	}
	if d == 0 {
		*out = append(*out, w.escapeBottom())
		runtime.KeepAlive(slots)
		return
	}
	victimRec(w, d-1, k, out)
	runtime.KeepAlive(slots)
}

// ---------- 校验 ----------

func (w *worker) verifyBig(phase string, p *Big, want Big) {
	if p == nil {
		failf("phase=%s worker=%d round=%d seed=%d: escaped *Big is nil", phase, w.id, w.next, w.seed)
	}
	if p.Seq != want.Seq {
		failf("phase=%s worker=%d round=%d seed=%d: escaped *Big Seq=%d want=%d (param copy not heapified? stale arg area)",
			phase, w.id, w.next, w.seed, p.Seq, want.Seq)
	}
	for i := 0; i < bigPtrs; i++ {
		n := p.Ptrs[i]
		wn := want.Ptrs[i]
		if n == nil {
			failf("phase=%s worker=%d round=%d seed=%d: Ptrs[%d] nil after GC", phase, w.id, w.next, w.seed, i)
		}
		if n.id != wn.id || n.v != nodeMagic(wn.id) || n.tag != "w06" {
			failf("phase=%s worker=%d round=%d seed=%d: Ptrs[%d] id=%d want=%d v=%d want_v=%d tag=%q (UAF: stale pointer into former param area)",
				phase, w.id, w.next, w.seed, i, n.id, wn.id, n.v, nodeMagic(wn.id), n.tag)
		}
	}
	for i := 0; i < bigInline; i++ {
		n := &p.p[i]
		wn := &want.p[i]
		if n.id != wn.id || n.v != nodeMagic(wn.id) || n.tag != "w06i" {
			failf("phase=%s worker=%d round=%d seed=%d: inline p[%d] id=%d want=%d v=%d want_v=%d tag=%q (stale inline copy)",
				phase, w.id, w.next, w.seed, i, n.id, wn.id, n.v, nodeMagic(wn.id), n.tag)
		}
	}
	for i := 0; i < bigWords; i++ {
		if p.Words[i] != want.Words[i] {
			failf("phase=%s worker=%d round=%d seed=%d: Words[%d]=%d want=%d",
				phase, w.id, w.next, w.seed, i, p.Words[i], want.Words[i])
		}
	}
}

func (w *worker) verifyInlineNode(phase string, n *node, want Big, idx int) {
	wn := &want.p[idx]
	if n == nil {
		failf("phase=%s worker=%d round=%d seed=%d: inline &p[%d] nil after GC", phase, w.id, w.next, w.seed, idx)
	}
	if n.id != wn.id || n.v != nodeMagic(wn.id) || n.tag != "w06i" {
		failf("phase=%s worker=%d round=%d seed=%d: inline &p[%d] id=%d want=%d v=%d want_v=%d tag=%q (interior pointer into stack arg copy?)",
			phase, w.id, w.next, w.seed, idx, n.id, wn.id, n.v, nodeMagic(wn.id), n.tag)
	}
}

// ---------- worker ----------

type worker struct {
	id    int64
	seed  uint64
	nodes []*node
	ch    chan *Big

	variant    int
	pending    Big
	dirtyDepth int
	depthBase  int

	rounds  int64
	next    int64
	escapes int64
	checks  int64
	probes  int64

	lastProbe *Big
	lastWant  Big
	hasLast   bool
}

func mix64(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	return x ^ (x >> 31)
}

func (w *worker) buildRound(r int64) {
	base := w.id*1_000_000_000 + r*1_000 + 1
	if cap(w.nodes) < roundNodes {
		w.nodes = make([]*node, roundNodes)
	}
	w.nodes = w.nodes[:roundNodes]
	for i := 0; i < roundNodes; i++ {
		id := base + int64(i)
		w.nodes[i] = &node{id: id, v: nodeMagic(id), tag: "w06"}
	}
}

// escapeBottom 在 victimRec 最底层调用各逃逸形态。
//
//go:noinline
func (w *worker) escapeBottom() escRes {
	b := w.pending
	switch w.variant {
	case varParam:
		return escRes{big: escapeParam(b)}
	case varField:
		return escRes{node: escapeField(b)}
	case varSlice:
		return escRes{slice: escapeSlice(b)}
	case varMethod:
		return escRes{big: b.Addr()}
	case varGeneric:
		return escRes{big: addr(b)}
	case varGlobal:
		escapeToGlobal(int(w.id), b)
		return escRes{}
	case varChan:
		escapeToChan(w.ch, b)
		return escRes{}
	}
	failf("phase=escape worker=%d: unknown variant %d", w.id, w.variant)
	return escRes{}
}

func (w *worker) oneEscape(v int, seq int64) {
	w.variant = v
	w.pending = makeEscapeBig(seq, w.nodes)
	var out []escRes
	dirtyRec(w, w.dirtyDepth, int(seq), &out)
	victimRec(w, w.dirtyDepth, int(seq), &out)

	// 调用方取回逃逸指针后立刻 GC。
	gcGate()

	var big *Big
	switch v {
	case varGlobal:
		big = gGlobal[w.id]
	case varChan:
		big = <-w.ch
	default:
		if len(out) != 1 {
			failf("phase=escape worker=%d variant=%d seq=%d seed=%d: got %d results", w.id, v, seq, w.seed, len(out))
		}
		switch v {
		case varField:
			w.verifyInlineNode("escape", out[0].node, w.pending, 3)
			w.checks++
		case varSlice:
			if len(out[0].slice) != 2 {
				failf("phase=escape worker=%d seq=%d seed=%d: slice len=%d want=2", w.id, seq, w.seed, len(out[0].slice))
			}
			w.verifyInlineNode("escape", out[0].slice[0], w.pending, 0)
			w.verifyInlineNode("escape", out[0].slice[1], w.pending, 7)
			w.checks += 2
		default:
			big = out[0].big
		}
	}
	if v != varField && v != varSlice {
		w.verifyBig("escape", big, w.pending)
		w.checks++
	}
	w.escapes++
	atomic.AddInt64(&beats, 1)
}

func probeFinalizer(*Big) { atomic.AddInt64(&gFinalized, 1) }

// probe：逃逸 *Big 注册 finalizer + weak.Make；可达期间被终结/弱指针清空 = FAIL。
func (w *worker) probe(r int64) {
	v := []int{varParam, varMethod, varGeneric, varGlobal, varChan}[int(r)%5]
	seq := r*11 + 999
	w.variant = v
	w.pending = makeEscapeBig(seq, w.nodes)
	var out []escRes
	dirtyRec(w, w.dirtyDepth, int(seq), &out)
	victimRec(w, w.dirtyDepth, int(seq), &out)
	gcGate()

	var p *Big
	switch v {
	case varGlobal:
		p = gGlobal[w.id]
	case varChan:
		p = <-w.ch
	default:
		if len(out) != 1 {
			failf("phase=probe worker=%d variant=%d seed=%d: got %d results", w.id, v, w.seed, len(out))
		}
		p = out[0].big
	}
	if p == nil {
		failf("phase=probe worker=%d variant=%d seed=%d: escaped *Big nil", w.id, v, w.seed)
	}

	before := atomic.LoadInt64(&gFinalized)
	runtime.SetFinalizer(p, probeFinalizer)
	wk := weak.Make(p)
	gcGate()
	runtime.KeepAlive(p)
	if got := atomic.LoadInt64(&gFinalized); got != before {
		failf("phase=probe worker=%d variant=%d seed=%d: reachable escaped *Big was finalized", w.id, v, w.seed)
	}
	if wk.Value() != p {
		failf("phase=probe worker=%d variant=%d seed=%d: weak pointer cleared while *Big strongly reachable", w.id, v, w.seed)
	}
	w.verifyBig("probe", p, w.pending)
	runtime.SetFinalizer(p, nil)

	w.lastProbe, w.lastWant, w.hasLast = p, w.pending, true
	w.probes++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) round(r int64) {
	if w.hasLast {
		// 跨轮次：逃逸指针在后续 GC 后仍必须可读。
		gcGate()
		w.verifyBig("carry", w.lastProbe, w.lastWant)
		w.checks++
		w.lastProbe, w.hasLast = nil, false
	}

	w.buildRound(r)
	w.dirtyDepth = w.depthBase + int((w.seed+uint64(r)*13)%24)

	reps := 2
	for rep := 0; rep < reps; rep++ {
		for v := 0; v < numVariants; v++ {
			seq := r*7 + 1 + int64(rep)*100_000
			w.oneEscape(v, seq)
		}
	}
	w.probe(r)
	w.rounds++
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
	w.ch = make(chan *Big, 1)
	w.depthBase = 6 + int((w.seed>>3)%8) // 深度抖动：6..13 + round 抖动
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
		w.next = r + 1
		r++
	}
}

func gcChurn(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	var sink [][]byte
	for {
		select {
		case <-stop:
			return
		default:
		}
		for i := 0; i < 4; i++ {
			b := make([]byte, 1024)
			b[0] = byte(i)
			sink = append(sink[:0], b)
		}
		for i := range sink {
			sink[i] = nil
		}
		sink = sink[:0]
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		runtime.Gosched()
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
				failf("phase=watchdog seed=%d: no worker progress for %s (beats=%d)",
					gSeed, time.Since(lastChange), cur)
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
	workers := envInt("STRESS_WORKERS", 4, 1, 32)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed

	if sz := unsafe.Sizeof(Big{}); sz <= 128 {
		failf("phase=preflight seed=%d: Big size=%d want>128", seed, sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds big_bytes=%d variants=%d dirty_nodes=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed,
		seconds, workers, fixed, hb, unsafe.Sizeof(Big{}), numVariants, dirtyNodes)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:         int64(i),
			seed:       seed*1_000_003 + uint64(i+1)*7919,
			dirtyDepth: 6 + int(uint64(i)*3),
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

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("phase=final seed=%d: started=%d finished=%d workers=%d", seed, s, f, workers)
	}

	var roundsTotal, escapesTotal, checksTotal, probesTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		escapesTotal += w.escapes
		checksTotal += w.checks
		probesTotal += w.probes
		if w.escapes != w.rounds*int64(2*numVariants) {
			failf("phase=final seed=%d worker=%d: escapes=%d want=%d", seed, w.id, w.escapes, w.rounds*int64(2*numVariants))
		}
		if seconds == 0 && w.next != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}
	if fin := atomic.LoadInt64(&gFinalized); fin != 0 {
		failf("phase=final seed=%d: finalized=%d: reachable escaped parameter object was collected", seed, fin)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d escapes=%d variants=%d probes=%d checks=%d finalized=%d gc_gates=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, escapesTotal, numVariants, probesTotal, checksTotal,
		atomic.LoadInt64(&gFinalized), atomic.LoadInt64(&gGates), atomic.LoadInt64(&gcCycles),
		m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
