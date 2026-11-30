// W01: 参数寄存器溢出精确边界矩阵（P0，covers L17/L11）。
// 按 GOARCH 取本项目 ABI 的整数参数寄存器个数（amd64=6：AX,BX,CX,DI,SI,R8；
// arm64=8；其余架构保守取 8），为 3,4,5,6,7,8,9,10 个 *node 参数各声明独立
// noinline 函数（函数体内先 runtime.GC() 再逐个 canary 校验并求和），
// 恰好覆盖“寄存器已满/刚溢出”的两侧（amd64: 6→7，arm64: 8→9）。
//
// 同时覆盖聚合拆分与返回形态：
//   - struct{a,b *node; x,y int64}：混合寄存器字段；
//   - struct{p [3]*node; s string}：string 占 2 word；
//   - >128B 大 struct byval：走栈传递；
//   - (int64,*node,[2]*node,int64)：寄存器 + 聚合混合返回；
//   - (Big,int64)：goret（隐藏结果指针）+ 寄存器返回；
//   - 值 receiver 为大 struct 的方法：receiver 占参数寄存器/栈；
//   - 每个函数/方法体内先 runtime.GC()，指针参数/字段必须仍指向正确对象。
//
// 每轮按 seed 派生顺序随机调用矩阵全部形态，逐形态与纯 Go 期望 checksum 比对。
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
	scenario  = "w01_abi_arg_boundary_matrix"
	nodeCount = 16
	bigPtrs   = 12
	bigWords  = 8
)

type node struct {
	id  int64
	v   int64
	tag string
	_   int64
}

// nodeMagic 由 id 唯一决定 canary：对象一旦被回收/复用即失配。
func nodeMagic(id int64) int64 {
	return int64(uint64(id)*0x9E3779B97F4A7C15 + 0x2545F4914F6CDD1D)
}

var (
	gSeed    uint64
	beats    int64
	gcCycles int64
	started  int64
	finished int64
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

// intArgRegs 按 GOARCH 返回整数参数寄存器个数。本项目 ABI：
// amd64 = 6（AX,BX,CX,DI,SI,R8），arm64 = 8，其余架构取保守值 8。
func intArgRegs() int {
	switch runtime.GOARCH {
	case "amd64":
		return 6
	case "arm64":
		return 8
	default:
		return 8
	}
}

// validateNode 校验单个 *node 参数：GC 之后仍指向正确对象且内容未变。
//
//go:noinline
func validateNode(n *node, shape string, idx int) int64 {
	if n == nil {
		failf("phase=check shape=%s arg=%d seed=%d goarch=%s: nil node parameter",
			shape, idx, gSeed, runtime.GOARCH)
	}
	want := nodeMagic(n.id)
	if n.v != want || n.tag != "w01" {
		failf("phase=check shape=%s arg=%d seed=%d goarch=%s: node id=%d tag=%q v=%d want_v=%d (canary mismatch: pointer to freed/reused object)",
			shape, idx, gSeed, runtime.GOARCH, n.id, n.tag, n.v, want)
	}
	return n.v
}

// ---------- 精确参数计数：3..10 个 *node，每个独立 noinline 函数 ----------

//go:noinline
func callF3(p0, p1, p2 *node) int64 {
	runtime.GC()
	return validateNode(p0, "f3", 0) + validateNode(p1, "f3", 1) + validateNode(p2, "f3", 2)
}

//go:noinline
func callF4(p0, p1, p2, p3 *node) int64 {
	runtime.GC()
	return validateNode(p0, "f4", 0) + validateNode(p1, "f4", 1) +
		validateNode(p2, "f4", 2) + validateNode(p3, "f4", 3)
}

//go:noinline
func callF5(p0, p1, p2, p3, p4 *node) int64 {
	runtime.GC()
	return validateNode(p0, "f5", 0) + validateNode(p1, "f5", 1) +
		validateNode(p2, "f5", 2) + validateNode(p3, "f5", 3) + validateNode(p4, "f5", 4)
}

//go:noinline
func callF6(p0, p1, p2, p3, p4, p5 *node) int64 {
	runtime.GC()
	return validateNode(p0, "f6", 0) + validateNode(p1, "f6", 1) +
		validateNode(p2, "f6", 2) + validateNode(p3, "f6", 3) +
		validateNode(p4, "f6", 4) + validateNode(p5, "f6", 5)
}

//go:noinline
func callF7(p0, p1, p2, p3, p4, p5, p6 *node) int64 {
	runtime.GC()
	return validateNode(p0, "f7", 0) + validateNode(p1, "f7", 1) +
		validateNode(p2, "f7", 2) + validateNode(p3, "f7", 3) +
		validateNode(p4, "f7", 4) + validateNode(p5, "f7", 5) + validateNode(p6, "f7", 6)
}

//go:noinline
func callF8(p0, p1, p2, p3, p4, p5, p6, p7 *node) int64 {
	runtime.GC()
	return validateNode(p0, "f8", 0) + validateNode(p1, "f8", 1) +
		validateNode(p2, "f8", 2) + validateNode(p3, "f8", 3) +
		validateNode(p4, "f8", 4) + validateNode(p5, "f8", 5) +
		validateNode(p6, "f8", 6) + validateNode(p7, "f8", 7)
}

//go:noinline
func callF9(p0, p1, p2, p3, p4, p5, p6, p7, p8 *node) int64 {
	runtime.GC()
	return validateNode(p0, "f9", 0) + validateNode(p1, "f9", 1) +
		validateNode(p2, "f9", 2) + validateNode(p3, "f9", 3) +
		validateNode(p4, "f9", 4) + validateNode(p5, "f9", 5) +
		validateNode(p6, "f9", 6) + validateNode(p7, "f9", 7) + validateNode(p8, "f9", 8)
}

//go:noinline
func callF10(p0, p1, p2, p3, p4, p5, p6, p7, p8, p9 *node) int64 {
	runtime.GC()
	return validateNode(p0, "f10", 0) + validateNode(p1, "f10", 1) +
		validateNode(p2, "f10", 2) + validateNode(p3, "f10", 3) +
		validateNode(p4, "f10", 4) + validateNode(p5, "f10", 5) +
		validateNode(p6, "f10", 6) + validateNode(p7, "f10", 7) +
		validateNode(p8, "f10", 8) + validateNode(p9, "f10", 9)
}

// ---------- 聚合拆分：混合寄存器字段 / string(2 word) / >128B byval ----------

type mixAgg struct {
	a, b *node
	x, y int64
}

//go:noinline
func callMix(m mixAgg) int64 {
	runtime.GC()
	return validateNode(m.a, "mixAgg.a", 0) + validateNode(m.b, "mixAgg.b", 1) + m.x*3 + m.y*5
}

type ptrStrAgg struct {
	p [3]*node
	s string
}

//go:noinline
func callPtrStr(v ptrStrAgg) int64 {
	runtime.GC()
	var s int64
	for i := 0; i < 3; i++ {
		s += validateNode(v.p[i], "ptrStrAgg.p", i)
	}
	want := strconv.FormatInt(v.p[0].id, 10)
	if v.s != want {
		failf("phase=check shape=ptrStrAgg seed=%d goarch=%s: string field corrupted s=%q want=%q",
			gSeed, runtime.GOARCH, v.s, want)
	}
	return s + int64(len(v.s))
}

// Big：>128B（12*8 + 8*8 + 8*8 + 8 = 232B），byval 走栈。
type Big struct {
	Ptrs  [bigPtrs]*node
	Words [bigWords]uint64
	Pad   [bigWords]uint64
	Seq   int64
}

func makeBig(seq int64, ns []*node) Big {
	var b Big
	n := int64(len(ns))
	for i := 0; i < bigPtrs; i++ {
		b.Ptrs[i] = ns[int((seq*3+int64(i))%n)]
	}
	for i := 0; i < bigWords; i++ {
		b.Words[i] = uint64(seq)*1000 + uint64(i)*17 + 3
		b.Pad[i] = ^b.Words[i]
	}
	b.Seq = seq
	return b
}

// bigSum 是纯 Go 期望 checksum，与 checkBig 的校验口径一致。
func bigSum(b Big) int64 {
	s := b.Seq
	for _, n := range b.Ptrs {
		s += n.v
	}
	for i := 0; i < bigWords; i++ {
		s += int64(b.Words[i] & 0xffff)
	}
	return s
}

// checkBig 在 callee 内逐字段校验 byval 大 struct 的指针与 words。
//
//go:noinline
func checkBig(b Big, shape string) int64 {
	s := b.Seq
	for i := 0; i < bigPtrs; i++ {
		s += validateNode(b.Ptrs[i], shape, i)
	}
	for i := 0; i < bigWords; i++ {
		want := uint64(b.Seq)*1000 + uint64(i)*17 + 3
		if b.Words[i] != want {
			failf("phase=check shape=%s seed=%d goarch=%s: Words[%d]=%d want=%d",
				shape, gSeed, runtime.GOARCH, i, b.Words[i], want)
		}
		if b.Pad[i] != ^want {
			failf("phase=check shape=%s seed=%d goarch=%s: Pad[%d]=%d want=%d",
				shape, gSeed, runtime.GOARCH, i, b.Pad[i], ^want)
		}
		s += int64(b.Words[i] & 0xffff)
	}
	return s
}

//go:noinline
func callBigByval(b Big) int64 {
	runtime.GC()
	return checkBig(b, "bigByval")
}

// ---------- 返回形态 ----------

// retMixed：寄存器标量 + 指针 + [2]*node 聚合 + 标量混合返回。
//
//go:noinline
func retMixed(a, b *node, k int64) (int64, *node, [2]*node, int64) {
	runtime.GC()
	av := validateNode(a, "retMixed.a", 0)
	bv := validateNode(b, "retMixed.b", 1)
	return av + bv + k, a, [2]*node{b, a}, k*7 + 11
}

// retBig：goret（隐藏结果指针，Big>128B）+ 寄存器标量返回。
//
//go:noinline
func retBig(k int64, ns0, ns1 *node) (Big, int64) {
	runtime.GC()
	v0 := validateNode(ns0, "retBig.0", 0)
	v1 := validateNode(ns1, "retBig.1", 1)
	b := makeBig(k, []*node{ns0, ns1})
	return b, v0 + v1 + k
}

// ReceiverSum：值 receiver 为大 struct 的方法（receiver 占参数寄存器/栈）。
//
//go:noinline
func (b Big) ReceiverSum(k int64) int64 {
	runtime.GC()
	return checkBig(b, "recvBig") + k
}

// ---------- shape 矩阵 ----------

type shape struct {
	name string
	run  func(w *worker, r int64) (got, want int64)
}

var shapes = []shape{
	{"f3", shapeF3},
	{"f4", shapeF4},
	{"f5", shapeF5},
	{"f6", shapeF6},
	{"f7", shapeF7},
	{"f8", shapeF8},
	{"f9", shapeF9},
	{"f10", shapeF10},
	{"mixAgg", shapeMix},
	{"ptrStrAgg", shapePtrStr},
	{"bigByval", shapeBigByval},
	{"retMixed", shapeRetMixed},
	{"retBig", shapeRetBig},
	{"recvBig", shapeRecvBig},
}

type worker struct {
	id         int64
	seed       uint64
	nodes      []*node
	order      []int
	rounds     int64
	next       int64
	shapeCalls int64
	checks     int64
}

func shapeF3(w *worker, r int64) (int64, int64) {
	n := w.nodes
	return callF3(n[0], n[1], n[2]), n[0].v + n[1].v + n[2].v
}

func shapeF4(w *worker, r int64) (int64, int64) {
	n := w.nodes
	return callF4(n[0], n[1], n[2], n[3]), n[0].v + n[1].v + n[2].v + n[3].v
}

func shapeF5(w *worker, r int64) (int64, int64) {
	n := w.nodes
	return callF5(n[0], n[1], n[2], n[3], n[4]), n[0].v + n[1].v + n[2].v + n[3].v + n[4].v
}

func shapeF6(w *worker, r int64) (int64, int64) {
	n := w.nodes
	return callF6(n[0], n[1], n[2], n[3], n[4], n[5]),
		n[0].v + n[1].v + n[2].v + n[3].v + n[4].v + n[5].v
}

func shapeF7(w *worker, r int64) (int64, int64) {
	n := w.nodes
	return callF7(n[0], n[1], n[2], n[3], n[4], n[5], n[6]),
		n[0].v + n[1].v + n[2].v + n[3].v + n[4].v + n[5].v + n[6].v
}

func shapeF8(w *worker, r int64) (int64, int64) {
	n := w.nodes
	return callF8(n[0], n[1], n[2], n[3], n[4], n[5], n[6], n[7]),
		n[0].v + n[1].v + n[2].v + n[3].v + n[4].v + n[5].v + n[6].v + n[7].v
}

func shapeF9(w *worker, r int64) (int64, int64) {
	n := w.nodes
	return callF9(n[0], n[1], n[2], n[3], n[4], n[5], n[6], n[7], n[8]),
		n[0].v + n[1].v + n[2].v + n[3].v + n[4].v + n[5].v + n[6].v + n[7].v + n[8].v
}

func shapeF10(w *worker, r int64) (int64, int64) {
	n := w.nodes
	return callF10(n[0], n[1], n[2], n[3], n[4], n[5], n[6], n[7], n[8], n[9]),
		n[0].v + n[1].v + n[2].v + n[3].v + n[4].v + n[5].v + n[6].v + n[7].v + n[8].v + n[9].v
}

func shapeMix(w *worker, r int64) (int64, int64) {
	n := w.nodes
	m := mixAgg{a: n[0], b: n[1], x: r*3 + 1, y: r*5 + 2}
	return callMix(m), n[0].v + n[1].v + m.x*3 + m.y*5
}

func shapePtrStr(w *worker, r int64) (int64, int64) {
	n := w.nodes
	v := ptrStrAgg{p: [3]*node{n[2], n[3], n[4]}, s: strconv.FormatInt(n[2].id, 10)}
	return callPtrStr(v), n[2].v + n[3].v + n[4].v + int64(len(v.s))
}

func shapeBigByval(w *worker, r int64) (int64, int64) {
	b := makeBig(r*10+1, w.nodes)
	return callBigByval(b), bigSum(b)
}

func shapeRetMixed(w *worker, r int64) (int64, int64) {
	n := w.nodes
	a, b := n[5], n[6]
	k := r*11 + 7
	s, pa, arr, tail := retMixed(a, b, k)
	runtime.GC() // 返回后立刻 GC，再经返回指针读字段
	ptrSum := validateNode(pa, "retMixed.ret.a", 0) +
		validateNode(arr[0], "retMixed.ret.arr0", 1) +
		validateNode(arr[1], "retMixed.ret.arr1", 2)
	if pa != a || arr[0] != b || arr[1] != a {
		failf("phase=check shape=retMixed worker=%d round=%d seed=%d: returned pointer identities wrong pa=%p/%p arr0=%p/%p arr1=%p/%p",
			w.id, r, w.seed, pa, a, arr[0], b, arr[1], a)
	}
	if ptrSum != 2*a.v+b.v {
		failf("phase=check shape=retMixed worker=%d round=%d seed=%d: returned aggregate contents corrupted", w.id, r, w.seed)
	}
	return s + tail, (a.v + b.v + k) + (k*7 + 11)
}

func shapeRetBig(w *worker, r int64) (int64, int64) {
	n := w.nodes
	k := r*13 + 5
	b, s := retBig(k, n[7], n[8])
	runtime.GC() // goret 结果在 GC 后仍须完好
	want := makeBig(k, []*node{n[7], n[8]})
	got := checkBig(b, "retBig.ret") + s
	return got, bigSum(want) + n[7].v + n[8].v + k
}

func shapeRecvBig(w *worker, r int64) (int64, int64) {
	k := r*17 + 3
	b := makeBig(r*19+2, w.nodes)
	got := b.ReceiverSum(k)
	runtime.GC() // 调用方帧里的大 byval 局部在 GC 后仍须完好
	got += checkBig(b, "recvBig.after-gc")
	return got, bigSum(b) + k + bigSum(b)
}

// ---------- worker / harness ----------

func mix64(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	return x ^ (x >> 31)
}

func (w *worker) buildRound(r int64) {
	base := w.id*1_000_000_000 + r*1_000 + 1
	if cap(w.nodes) < nodeCount {
		w.nodes = make([]*node, nodeCount)
	}
	w.nodes = w.nodes[:nodeCount]
	for i := 0; i < nodeCount; i++ {
		id := base + int64(i)
		w.nodes[i] = &node{id: id, v: nodeMagic(id), tag: "w01"}
	}
}

func (w *worker) shuffle(r int64) {
	for i := range w.order {
		w.order[i] = i
	}
	x := mix64(w.seed ^ uint64(r)*0x9E3779B97F4A7C15)
	for i := len(w.order) - 1; i > 0; i-- {
		x = mix64(x + uint64(i))
		j := int(x % uint64(i+1))
		w.order[i], w.order[j] = w.order[j], w.order[i]
	}
}

func (w *worker) round(r int64) {
	w.buildRound(r)
	w.shuffle(r)
	for _, idx := range w.order {
		sh := shapes[idx]
		got, want := sh.run(w, r)
		if got != want {
			failf("phase=round shape=%s worker=%d round=%d seed=%d goarch=%s: checksum=%d want=%d",
				sh.name, w.id, r, w.seed, runtime.GOARCH, got, want)
		}
		w.shapeCalls++
		w.checks++
		atomic.AddInt64(&beats, 1)
	}
	w.rounds++
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
	w.order = make([]int, len(shapes))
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
				failf("phase=watchdog seed=%d goarch=%s: no worker progress for %s (beats=%d)",
					gSeed, runtime.GOARCH, time.Since(lastChange), cur)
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

	regs := intArgRegs()
	spill := regs + 1
	if spill > 10 || regs < 3 {
		failf("phase=preflight seed=%d goarch=%s: no fN shape covers spill boundary regs=%d", seed, runtime.GOARCH, regs)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds int_arg_regs=%d spill_boundary=%d shapes=%d nodes_per_round=%d big_bytes=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed,
		seconds, workers, fixed, hb, regs, spill, len(shapes), nodeCount, 232)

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

	var roundsTotal, callsTotal, checksTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		callsTotal += w.shapeCalls
		checksTotal += w.checks
		if w.shapeCalls != w.rounds*int64(len(shapes)) {
			failf("phase=final seed=%d worker=%d: shape_calls=%d want=%d", seed, w.id, w.shapeCalls, w.rounds*int64(len(shapes)))
		}
		if seconds == 0 && w.next != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d shape_calls=%d shapes=%d checks=%d int_arg_regs=%d spill_boundary=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, callsTotal, len(shapes), checksTotal, regs, spill,
		atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
