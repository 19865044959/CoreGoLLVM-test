// W02: defer 的按值大拷贝（P0，covers L17/L04）。
//
// consumeBigCopy(bv Big, tag int64)：Big 264B（16 指针 + words/pad），
// noinline；函数体内先 runtime.GC()，随后逐字段校验指针 canary 与
// words/pad 的确定性内容。
//
// rec(d int, bv Big) 每层：bv 按值跨递归层传递 → defer consumeBigCopy(bv, tag)
// （defer 语句处再按值拷贝进栈上 defer 记录）→ 改写局部 bv（defer 必须保留
// 快照）→ 递归 → 返回时按 LIFO 执行全部 defer，每次执行内 GC。
// depth 200–600（seed 派生）：数百个 defer 记录 × 264B，栈占用数百 KB，
// 递归中触发多次栈增长，defer 记录随栈复制。
//
// 变体：
//   - recNest：某一层的 defer 闭包里再 defer consumeBigCopy（defer 里再 defer）；
//   - recPanic + recoverPanic：panic 展开路径执行同批 defer（记录在展开中复制），
//     展开的每一层 defer 内都 GC；
//   - defer 内 runtime.GC()：consumeBigCopy 每次执行都 GC。
//
// 校验：每次 defer 执行时 bv.Seq/指针/words 均等于该层期望（由 tag 唯一决定）；
// 汇总 defer 执行总次数 == 所有调用 depth 之和；返回值 sum == 闭式公式。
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
	scenario = "w02_defer_byval_copies"

	bigPtrs  = 16
	bigWords = 8
	bigPad   = 8
	minDepth = 200
	maxDepth = 600 // 与 Big 264B 乘积约 158KB，远低于 goroutine 栈上限
	nestedAt = 3   // nest 层 = depth/nestedAt
)

type node struct {
	id  int64
	v   int64
	tag string
	_   int64
}

func nodeMagic(id int64) int64 {
	return int64(uint64(id)*0x9E3779B97F4A7C15 + 0x2545F4914F6CDD1D)
}

var (
	gSeed    uint64
	beats    int64
	gcCycles int64
	started  int64
	finished int64

	gDeferExec      int64 // consumeBigCopy 总执行次数
	gNested         int64 // 嵌套 defer 闭包执行次数
	gPanicRecovered int64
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

// Big：128B 指针 + 64B words + 64B pad + 8B seq = 264B。
type Big struct {
	Ptrs  [bigPtrs]*node
	Words [bigWords]uint64
	Pad   [bigPad]uint64
	Seq   int64
}

// makeLayer 构造第 d 层快照：指针指向新分配的短命 node（只被本 Big 引用），
// 因此 defer 记录中的指针必须在 GC 时被正确扫描，否则 node 被回收 → canary 失配。
func makeLayer(d int) Big {
	var b Big
	for i := 0; i < bigPtrs; i++ {
		id := int64(d)*100 + int64(i)
		b.Ptrs[i] = &node{id: id, v: nodeMagic(id), tag: "w02"}
	}
	for i := 0; i < bigWords; i++ {
		b.Words[i] = uint64(d)*131 + uint64(i)*7 + 3
		b.Pad[i] = uint64(d)*7919 + uint64(i)*13 + 1
	}
	b.Seq = int64(d)
	return b
}

// layerSum 是第 d 层快照的纯 Go checksum（与 consumeBigCopy 校验口径一致）。
func layerSum(d int64) int64 {
	s := d
	for i := 0; i < bigPtrs; i++ {
		s += nodeMagic(d*100 + int64(i))
	}
	for i := 0; i < bigWords; i++ {
		s += int64((uint64(d)*131 + uint64(i)*7 + 3) & 0xffff)
	}
	return s
}

// consumeBigCopy 是被 defer 调用的大 byval 目标：defer 语句处 Big 必须按值
// 拷进 defer 记录；执行时记录内容必须仍是该层快照，且 GC 后指针仍有效。
//
//go:noinline
func consumeBigCopy(bv Big, tag int64) int64 {
	runtime.GC()
	atomic.AddInt64(&beats, 1)
	if bv.Seq != tag {
		failf("phase=defer-exec seed=%d tag=%d seq=%d: defer did not capture the value at defer time (copy-time semantics broken)",
			gSeed, tag, bv.Seq)
	}
	s := tag
	for i := 0; i < bigPtrs; i++ {
		wantID := tag*100 + int64(i)
		n := bv.Ptrs[i]
		if n == nil {
			failf("phase=defer-exec seed=%d tag=%d ptr[%d]: nil pointer in defer-record copy", gSeed, tag, i)
		}
		if n.id != wantID || n.v != nodeMagic(wantID) || n.tag != "w02" {
			failf("phase=defer-exec seed=%d tag=%d ptr[%d]: id=%d want=%d tag=%q v=%d want_v=%d (defer-record copy corrupted or target reclaimed/UAF)",
				gSeed, tag, i, n.id, wantID, n.tag, n.v, nodeMagic(wantID))
		}
		s += n.v
	}
	for i := 0; i < bigWords; i++ {
		want := uint64(tag)*131 + uint64(i)*7 + 3
		if bv.Words[i] != want {
			failf("phase=defer-exec seed=%d tag=%d words[%d]=%d want=%d", gSeed, tag, i, bv.Words[i], want)
		}
		wantPad := uint64(tag)*7919 + uint64(i)*13 + 1
		if bv.Pad[i] != wantPad {
			failf("phase=defer-exec seed=%d tag=%d pad[%d]=%d want=%d", gSeed, tag, i, bv.Pad[i], wantPad)
		}
		s += int64(bv.Words[i] & 0xffff)
	}
	atomic.AddInt64(&gDeferExec, 1)
	return s
}

// rec：d 从 depth-1 递减到 0，共 depth 层 defer。bv 本身按值跨递归层传递
// （参数区），defer 语句处再按值拷贝一份进栈上 defer 记录。
//
//go:noinline
func rec(d int, bv Big) int64 {
	defer consumeBigCopy(bv, int64(d)) // 按值拷贝进 defer 记录（栈上）
	bv = makeLayer(d + 1)              // defer 后改写局部：defer 必须保留 defer 时刻快照
	if bv.Seq != int64(d+1) {
		failf("phase=rec seed=%d d=%d: local Big corrupted after rewrite", gSeed, d)
	}
	sum := layerSum(int64(d))
	if d > 0 {
		sum += rec(d-1, makeLayer(d-1))
	}
	return sum
}

// recNest：某一层的 defer 闭包里再 defer consumeBigCopy（defer 里再 defer）。
//
//go:noinline
func recNest(d int, bv Big, nest int) int64 {
	if d == nest {
		defer func(tag int64, snap Big) {
			defer consumeBigCopy(snap, tag)
			atomic.AddInt64(&gNested, 1)
		}(int64(d), bv)
	} else {
		defer consumeBigCopy(bv, int64(d))
	}
	bv = makeLayer(d + 1)
	if bv.Seq != int64(d+1) {
		failf("phase=rec-nest seed=%d d=%d: local Big corrupted after rewrite", gSeed, d)
	}
	sum := layerSum(int64(d))
	if d > 0 {
		sum += recNest(d-1, makeLayer(d-1), nest)
	}
	return sum
}

type panicPayload struct {
	depth int
	tag   string
	ptrs  [8]*node
}

// recPanic：递归到最底层 panic，展开路径执行各层 defer。
//
//go:noinline
func recPanic(d int, bv Big, tag string) int64 {
	defer consumeBigCopy(bv, int64(d))
	bv = makeLayer(d + 1)
	if bv.Seq != int64(d+1) {
		failf("phase=rec-panic seed=%d d=%d: local Big corrupted after rewrite", gSeed, d)
	}
	if d == 0 {
		var pp panicPayload
		for i := 0; i < 8; i++ {
			id := int64(777000 + i)
			pp.ptrs[i] = &node{id: id, v: nodeMagic(id), tag: "w02p"}
		}
		pp.tag = tag
		panic(pp)
	}
	return layerSum(int64(d)) + recPanic(d-1, makeLayer(d-1), tag)
}

// recoverPanic 在顶层 recover，校验 panic payload 在展开后仍完好。
//
//go:noinline
func recoverPanic(depth int, tag string) (sum int64, recovered bool) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		pp, ok := r.(panicPayload)
		if !ok {
			failf("phase=recover seed=%d: unexpected panic payload type %T", gSeed, r)
		}
		if pp.tag != tag || pp.depth != 0 {
			failf("phase=recover seed=%d: payload tag=%q want=%q depth=%d", gSeed, pp.tag, tag, pp.depth)
		}
		for i := 0; i < 8; i++ {
			n := pp.ptrs[i]
			wantID := int64(777000 + i)
			if n == nil || n.id != wantID || n.v != nodeMagic(wantID) || n.tag != "w02p" {
				failf("phase=recover seed=%d: payload ptr[%d] corrupted (id=%d want=%d)", gSeed, i, n.id, wantID)
			}
		}
		atomic.AddInt64(&gPanicRecovered, 1)
		recovered = true
	}()
	return recPanic(depth-1, makeLayer(depth-1), tag), false
}

// ---------- worker / harness ----------

func mix64(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	return x ^ (x >> 31)
}

func depthFor(seed uint64, r int64) int {
	x := mix64(seed ^ (uint64(r)+1)*0x9E3779B97F4A7C15)
	return minDepth + int(x%uint64(maxDepth-minDepth+1))
}

type worker struct {
	id     int64
	seed   uint64
	rounds int64
	next   int64

	expectedDefers int64
	sums           int64
	checks         int64
	panics         int64
	nestedRounds   int64
	minDepth       int
	maxDepth       int
}

func (w *worker) round(r int64) {
	depth := depthFor(w.seed, r)
	if w.minDepth == 0 || depth < w.minDepth {
		w.minDepth = depth
	}
	if depth > w.maxDepth {
		w.maxDepth = depth
	}

	// 普通递归：defer 记录随递归栈增长被多次复制。
	want := int64(0)
	for k := 0; k < depth; k++ {
		want += layerSum(int64(k))
	}
	sum := rec(depth-1, makeLayer(depth-1))
	if sum != want {
		failf("phase=rec-sum worker=%d round=%d depth=%d seed=%d: sum=%d want=%d",
			w.id, r, depth, w.seed, sum, want)
	}
	w.expectedDefers += int64(depth)

	// 嵌套 defer（defer 里再 defer）。
	nest := depth / nestedAt
	sum2 := recNest(depth-1, makeLayer(depth-1), nest)
	if sum2 != want {
		failf("phase=nest-sum worker=%d round=%d depth=%d nest=%d seed=%d: sum=%d want=%d",
			w.id, r, depth, nest, w.seed, sum2, want)
	}
	w.expectedDefers += int64(depth) // 每层恰好一次 consume（nest 层由闭包内层 defer 承担）
	w.nestedRounds++

	// panic 展开：同批 defer 在展开路径执行。
	tag := "w02-panic-" + strconv.FormatInt(w.id, 10) + "-" + strconv.FormatInt(r, 10)
	sum3, recovered := recoverPanic(depth, tag)
	if !recovered {
		failf("phase=panic-recover worker=%d round=%d depth=%d seed=%d: panic did not recover", w.id, r, depth, w.seed)
	}
	if sum3 != 0 {
		failf("phase=panic-recover worker=%d round=%d seed=%d: unexpected sum=%d", w.id, r, w.seed, sum3)
	}
	w.expectedDefers += int64(depth)
	w.panics++

	w.sums += sum + sum2
	w.checks++
	w.rounds++
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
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

	if sz := unsafe.Sizeof(Big{}); sz < 264 {
		failf("phase=preflight seed=%d: Big size=%d want>=264", seed, sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds big_bytes=%d depth=%d..%d nested_at=1/%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed,
		seconds, workers, fixed, hb, unsafe.Sizeof(Big{}), minDepth, maxDepth, nestedAt)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: int64(i), seed: seed*1_000_003 + uint64(i+1)*7919}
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

	var roundsTotal, expectedDefers, sums, checks, panics, nestedRounds int64
	dMin, dMax := maxDepth, minDepth
	for _, w := range ws {
		roundsTotal += w.rounds
		expectedDefers += w.expectedDefers
		sums += w.sums
		checks += w.checks
		panics += w.panics
		nestedRounds += w.nestedRounds
		if w.minDepth < dMin {
			dMin = w.minDepth
		}
		if w.maxDepth > dMax {
			dMax = w.maxDepth
		}
		if seconds == 0 && w.next != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}

	gotDefers := atomic.LoadInt64(&gDeferExec)
	if gotDefers != expectedDefers {
		failf("phase=final seed=%d: defer executions=%d want=%d (some deferred copy did not run)",
			seed, gotDefers, expectedDefers)
	}
	if gotNested, wantNested := atomic.LoadInt64(&gNested), nestedRounds; gotNested != wantNested {
		failf("phase=final seed=%d: nested defer executions=%d want=%d", seed, gotNested, wantNested)
	}
	if gotPanics, wantPanics := atomic.LoadInt64(&gPanicRecovered), panics; gotPanics != wantPanics {
		failf("phase=final seed=%d: panic recoveries=%d want=%d", seed, gotPanics, wantPanics)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d defer_exec=%d expected_defers=%d nested=%d panic_recoveries=%d checks=%d sums=%d depth_min=%d depth_max=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, gotDefers, expectedDefers, atomic.LoadInt64(&gNested), panics, checks, sums,
		dMin, dMax, atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
