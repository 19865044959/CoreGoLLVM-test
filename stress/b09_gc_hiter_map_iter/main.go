// B09: map 迭代器 hiter 栈槽生命周期（P0）。
//
// go#9384：map 迭代器 hiter 在栈上，迭代体内首行分配（makemap）触发的 GC 扫到 hiter 槽的
// 第二字 it.value——若该字含陈旧/未初始化指针（旧 map 桶）→ "garbage collector found
// invalid heap pointer"。go#20029：歧义存活的内层 range hiter 在 VARKILL 处未清零，循环底
// 的 GC 扫到陈旧迭代器字段 → 扫已释放的 map。
//
// 本场景六形态（全部合法程序，stock 全绿）：
//
//	a) 迭代体首行分配 + runtime.GC()（9384 形态；迭代前用死指针预热同深栈槽）；
//	b) 迭代 mAlt 同时向另一个 map mWrite 写（迭代+写并存，周期 GC）；
//	c) 迭代中 delete 当前 key（Go 允许）——每删一 key 校验其 v，终验 map 空；
//	d) 嵌套迭代（外层 map 迭代内层 map 迭代，两层 hiter 栈槽同活）+ 20029 的
//	   continue outer 破出 + 循环底 GC 形态；
//	e) 迭代体把 k/v 指针收集到全局切片，期间周期 GC，收后 final GC 再逐一校验。
//
// 校验：迭代后 map 内容 / 收集指针 canary 正确；陈旧 hiter 槽被扫到 → 崩溃 = 命中。
// 每轮换图：上一轮的旧 map 桶成为垃圾（陈旧 hiter 槽的潜在目标）。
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
	scenario = "b09_gc_hiter_map_iter"

	mapN     = 64 // 每 map 键数（0..mapN-1，恒含 key 5 → 20029 continue outer 恒触发）
	nestOut  = 8  // 嵌套外层键数
	nestIn   = 16 // 嵌套内层键数
	formReps = 3  // 每轮每形态重复次数（hiter 栈槽复用压力）
	maxWork  = 16
)

type mnode struct {
	id int64
	v  int64
}

func mnodeMagic(seed uint64, id int64) int64 {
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

func idFrom(r int64, k int) int64 { return r*mapN + int64(k) }

func newMNode(seed uint64, id int64) *mnode {
	return &mnode{id: id, v: mnodeMagic(seed, id)}
}

func buildMap(seed uint64, r int64) map[int]*mnode {
	m := make(map[int]*mnode, mapN)
	for k := 0; k < mapN; k++ {
		m[k] = newMNode(seed, idFrom(r, k))
	}
	return m
}

func buildNest(seed uint64, r int64) map[int]map[int]*mnode {
	o := make(map[int]map[int]*mnode, nestOut)
	for k := 0; k < nestOut; k++ {
		inner := make(map[int]*mnode, nestIn)
		for kk := 0; kk < nestIn; kk++ {
			inner[kk] = newMNode(seed, r*100000+int64(k*1000+kk))
		}
		o[k] = inner
	}
	return o
}

var (
	beats          int64
	gcCycles       int64
	checks         int64
	iterCount      int64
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

func checkMNode(n *mnode, seed uint64, phase string, r int64, where string) {
	if n == nil {
		failf("phase=%s round=%d seed=%d %s: nil *mnode (hiter 槽/UAF)", phase, r, seed, where)
	}
	if n.v != mnodeMagic(seed, n.id) {
		failf("phase=%s round=%d seed=%d %s: canary mismatch id=%d v=%#x want=%#x (hiter 槽/UAF)",
			phase, r, seed, where, n.id, n.v, mnodeMagic(seed, n.id))
	}
	atomic.AddInt64(&checks, 1)
}

// hiterShape：runtime hiter 同量级（~11 字）的栈槽形状——预热同深帧的指针槽。
type hiterShape struct {
	p0, p1, p2, p3 *mnode
	q0, q1         *mnode
	w              [16]uintptr
}

// preheatDirty：同深下降铺满指针槽（a/b/c/d 为即将死亡的节点）。返回后引用即死，
// 槽内存留陈旧指针：若 hiter 初始化不完整（9384）或调用方 liveness 误标死槽 live，
// GC 扫到已死指针 → 崩溃 = 命中。
//
//go:noinline
func preheatDirty(depth int, a, b, c, d *mnode) {
	var shape hiterShape
	shape.p0, shape.p1 = a, b
	shape.p2, shape.p3 = c, d
	shape.q0, shape.q1 = b, c
	for i := range shape.w {
		shape.w[i] = uintptr(0xdead0000 + i)
	}
	if depth > 0 {
		preheatDirty(depth-1, a, b, c, d)
	}
	runtime.KeepAlive(&shape)
}

// iterBodyFirstLineGC：a) 迭代体首行分配（makemap 落点，9384）+ runtime.GC——hiter 槽被扫。
// 返回迭代次数（应为 mapN）。
//
//go:noinline
func iterBodyFirstLineGC(m map[int]*mnode, seed uint64, r int64) int {
	// 脏槽预热：同帧先铺死指针，随后引用即死（a/b/c/d 此后不再使用）——
	// 帧槽内存留陈旧指针，liveness 误标 live 或 hiter 清零不全即被 GC 扫到。
	a := newMNode(seed, -1_000_000-int64(r))
	b := newMNode(seed, -1_000_001-int64(r))
	c := newMNode(seed, -1_000_002-int64(r))
	d := newMNode(seed, -1_000_003-int64(r))
	preheatDirty(2, a, b, c, d)

	n := 0
	for k, v := range m {
		tmp := make(map[int]*mnode, 4) // 迭代体首行分配（9384 的 makemap 落点）
		tmp[k] = v
		runtime.GC() // hiter 栈槽（it.key/it.value）被扫
		checkMNode(v, seed, "body.firstline", r, "v")
		n++
	}
	return n
}

// iterWriteOther：b) 迭代 src 同时向另一个 map dst 写（合法：仅写同一 map 才 panic）。
// 返回写入数（应为 mapN）。
//
//go:noinline
func iterWriteOther(src, dst map[int]*mnode, seed uint64, r int64) int {
	n := 0
	for k, v := range src {
		dst[k] = v // 迭代+写并存
		if n%8 == 7 {
			runtime.GC() // 写与迭代并存时 GC
		}
		checkMNode(v, seed, "iter.write", r, "v")
		n++
	}
	return n
}

// iterDeleteCurrent：c) 迭代中 delete 当前 key（Go 允许）；每删一 key 校验其 v；终验 map 空。
//
//go:noinline
func iterDeleteCurrent(m map[int]*mnode, seed uint64, r int64) {
	for k, v := range m {
		delete(m, k) // 删除当前 key——合法
		checkMNode(v, seed, "del.current", r, "v")
	}
	if len(m) != 0 {
		failf("phase=del.current round=%d seed=%d: map not empty after delete-current (len=%d)", r, seed, len(m))
	}
}

// iterNested：d) 嵌套迭代——外层 map 迭代内层 map 迭代，两层 hiter 栈槽同活；周期 GC。
// 返回内层迭代次数。
//
//go:noinline
func iterNested(outer map[int]map[int]*mnode, seed uint64, r int64) int {
	n := 0
	for k, inner := range outer {
		if k < 0 || k >= nestOut {
			failf("phase=nested round=%d seed=%d: outer key %d out of range", r, seed, k)
		}
		for kk, v := range inner { // 两层 hiter 栈槽同活
			if kk < 0 || kk >= nestIn {
				failf("phase=nested round=%d seed=%d: inner key %d out of range", r, seed, kk)
			}
			checkMNode(v, seed, "nested", r, "v")
			n++
		}
		if n%11 == 10 {
			runtime.GC() // 两层 hiter 同时被扫
		}
	}
	return n
}

// iterContinueOuter：20029 形态——内层 range 的 hiter 在 VARKILL 处（continue outer 破出 /
// 循环底）应死；若未清零且被歧义标 live，循环底与循环后的 GC 扫陈旧 hiter 槽。
// 返回破出次数（应为 4）。
//
//go:noinline
func iterContinueOuter(m map[int]*mnode, seed uint64, r int64) int {
	inner := 0
outer:
	for i := 0; i < 4; i++ {
		for k, v := range m {
			if k == 5 {
				checkMNode(v, seed, "cont.outer", r, "v")
				inner++
				continue outer
			}
		}
		runtime.GC() // 内层 hiter 已 VARKILL——此处不应活
		break
	}
	runtime.GC() // VARKILL 未清零 + 歧义标 live → 扫陈旧 hiter 槽
	return inner
}

// iterCollectGlobal：e) 迭代体把 k/v 指针收集到全局（out 逃逸），期间周期 GC，收后使用。
// 返回收集数（应为 mapN）。
//
//go:noinline
func iterCollectGlobal(m map[int]*mnode, out *[]*mnode, seed uint64, r int64) int {
	*out = (*out)[:0]
	n := 0
	for k, v := range m {
		if k < 0 || k >= mapN {
			failf("phase=collect round=%d seed=%d: key %d out of range", r, seed, k)
		}
		*out = append(*out, v)
		if n%8 == 7 {
			runtime.GC()
			checkMNode(v, seed, "collect", r, "v")
		}
		n++
	}
	return n
}

type worker struct {
	id        int64
	seed      uint64
	rounds    int64
	m         map[int]*mnode         // 当前图
	mAlt      map[int]*mnode         // 上一轮图（本轮迭代源）
	mWrite    map[int]*mnode         // 迭代写目标（每轮清空）
	mDel      map[int]*mnode         // 删除形态图（每轮重建）
	mNest     map[int]map[int]*mnode // 嵌套图
	collected []*mnode               // 收集切片（逃逸堆）
}

func (w *worker) round(r int64) {
	seed := w.seed

	// 换图：本轮新图入 w.m；上一轮图留作迭代源（旧桶同时成为陈旧 hiter 槽的潜在目标）。
	if w.m != nil {
		w.mAlt = w.m
	} else {
		w.mAlt = buildMap(seed, -1)
	}
	w.m = buildMap(seed, r)
	w.mWrite = make(map[int]*mnode, mapN)
	w.mDel = buildMap(seed, r)
	w.mNest = buildNest(seed, r)

	// a) 迭代体首行分配 + GC（9384 形态；函数内自带脏槽预热）。
	for i := 0; i < formReps; i++ {
		if n := iterBodyFirstLineGC(w.m, seed, r); n != mapN {
			failf("phase=body.firstline round=%d seed=%d: iterated=%d want=%d", r, seed, n, mapN)
		}
		atomic.AddInt64(&iterCount, 1)
	}

	// b) 迭代 + 写并存（写另一个 map；写后逐键验证指针同一性 + canary）。
	for i := 0; i < formReps; i++ {
		for k := range w.mWrite {
			delete(w.mWrite, k)
		}
		if n := iterWriteOther(w.mAlt, w.mWrite, seed, r); n != mapN {
			failf("phase=iter.write round=%d seed=%d: written=%d want=%d", r, seed, n, mapN)
		}
		if len(w.mWrite) != mapN {
			failf("phase=iter.write round=%d seed=%d: dst len=%d want=%d", r, seed, len(w.mWrite), mapN)
		}
		for k, v := range w.mWrite {
			if got := w.mAlt[k]; got != v {
				failf("phase=iter.write round=%d seed=%d: dst[%d]=%p want src=%p", r, seed, k, v, got)
			}
			checkMNode(v, seed, "iter.write.verify", r, "v")
		}
		atomic.AddInt64(&iterCount, 1)
	}

	// c) 迭代中 delete 当前 key（终验 map 空在函数内）。
	for i := 0; i < formReps; i++ {
		iterDeleteCurrent(w.mDel, seed, r)
		w.mDel = buildMap(seed, r) // 每轮重建（下一形态复用）
		atomic.AddInt64(&iterCount, 1)
	}

	// d) 嵌套迭代（两层 hiter）+ 20029 continue outer 形态。
	for i := 0; i < formReps; i++ {
		if n := iterNested(w.mNest, seed, r); n != nestOut*nestIn {
			failf("phase=nested round=%d seed=%d: inner=%d want=%d", r, seed, n, nestOut*nestIn)
		}
		if n := iterContinueOuter(w.m, seed, r); n != 4 {
			failf("phase=cont.outer round=%d seed=%d: breaks=%d want=4", r, seed, n)
		}
		atomic.AddInt64(&iterCount, 1)
	}

	// e) 收集到全局 + 周期 GC；收后 final GC 再逐一校验。
	for i := 0; i < formReps; i++ {
		if n := iterCollectGlobal(w.m, &w.collected, seed, r); n != mapN {
			failf("phase=collect round=%d seed=%d: collected=%d want=%d", r, seed, n, mapN)
		}
		runtime.GC()
		for _, v := range w.collected {
			checkMNode(v, seed, "collect.post", r, "v")
		}
		atomic.AddInt64(&iterCount, 1)
	}

	// 全图终验：当前图/旧图/嵌套图逐键 canary 与 id 对应。
	for k, v := range w.m {
		if v.id != idFrom(r, k) {
			failf("phase=verify round=%d seed=%d: m[%d].id=%d want=%d", r, seed, k, v.id, idFrom(r, k))
		}
		checkMNode(v, seed, "verify", r, "m")
	}
	for k, v := range w.mAlt {
		if v.id != idFrom(r-1, k) {
			failf("phase=verify round=%d seed=%d: mAlt[%d].id=%d want=%d", r, seed, k, v.id, idFrom(r-1, k))
		}
		checkMNode(v, seed, "verify", r, "mAlt")
	}
	for k, inner := range w.mNest {
		for kk, v := range inner {
			if v.id != r*100000+int64(k*1000+kk) {
				failf("phase=verify round=%d seed=%d: nest[%d][%d].id=%d", r, seed, k, kk, v.id)
			}
			checkMNode(v, seed, "verify", r, "nest")
		}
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

// gcChurn：持续分配小垃圾 + 连续 runtime.GC()（hiter 槽扫描窗口之外再叠加 GC 压力）。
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds mapN=%d nest=%dx%d reps=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		mapN, nestOut, nestIn, formReps)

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

	// 终态：final GC 后全图/收集切片再复核。
	runtime.GC()
	for _, w := range ws {
		if len(w.m) != mapN {
			failf("phase=final seed=%d worker=%d: m len=%d want=%d", seed, w.id, len(w.m), mapN)
		}
		for k, v := range w.m {
			checkMNode(v, w.seed, "final", -1, "m")
			if v.id != idFrom(w.rounds-1, k) {
				failf("phase=final seed=%d worker=%d: m[%d].id=%d want=%d", seed, w.id, k, v.id, idFrom(w.rounds-1, k))
			}
		}
		if len(w.collected) != mapN {
			failf("phase=final seed=%d worker=%d: collected len=%d want=%d", seed, w.id, len(w.collected), mapN)
		}
		for _, v := range w.collected {
			checkMNode(v, w.seed, "final", -1, "collected")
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
	if seconds == 0 {
		want := int64(formReps*5) * fixed * int64(workers)
		if got := atomic.LoadInt64(&iterCount); got != want {
			failf("phase=final seed=%d: iteration forms=%d want=%d", seed, got, want)
		}
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d iter_forms=%d canary_checks=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, atomic.LoadInt64(&iterCount), atomic.LoadInt64(&checks), atomic.LoadInt64(&gcCycles),
		m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
