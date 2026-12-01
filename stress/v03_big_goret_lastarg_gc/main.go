// V03: 大结构 goret 槽——GC 在最后一个返回表达式内（P0，covers L17）。
// stress_batch8 v03：issue_x05/g01 最小回归的强化——大匿名返回槽（Big 528B）
// 与"最后一个返回表达式内含 GC"的组合（返回槽扫描窗口）：
//   - fBigInt: func f(seed) (Big, int64) { return makeBig(seed), explodeWithGC(seed) }
//     大结构 + GC 在最后一个表达式内——makeBig 的临时槽跨 GC，int64 结果槽
//     在整个 GC 期间未写；
//   - fBigBig2: (Big, Big2)——最后一个表达式先构造 Big2 再 GC 再返回：
//     Big2 临时槽跨 GC + Big 结果槽在 GC 期间未写；
//   - fBigNode: (Big, *node)——同上，*node 变体；
//   - 深度抖动：dirtyRec 递归（d=3+i%64，同 y01 手法）在调用前后改变栈布局
//     ——dirtyRec 各层帧刷满短命指针后 depth 0 gcGate 清扫成悬挂，victimRec
//     同深度下降（同签名同 carrier → 帧尺寸一致），使返回槽落在脏字上；
//   - 调用方在拿到返回值后立即 gcGate() 再分字段消费 Big 全字段 canary；
//   - weak 强引用断言 + 每轮 gcChurn 并行；window profile（STW+checkmark）为放大器。
//
// 官方 Go 恒 PASS；崩溃（found bad pointer in Go heap / pointer to free
// object / marked free object）= 编译器 bug（返回槽未入口清零/栈图漏标）；
// FAIL canary/零值 = 确定性 UAF。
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
	"weak"
)

const (
	scenario = "v03_big_goret_lastarg_gc"

	bigPtrs  = 16
	bigWords = 8
	bigPad   = 40 // Ptrs(16)+Words(8)+Pad(40)=64 words → Tail 落在位图 word1

	big2Ptrs  = 8
	big2Words = 4
	big2Pad   = 12

	depthJitter = 64 // d = 3 + i%64
	roundStride = 50_000
	gcN         = 3

	off1 = 0
	off2 = 10_000
	off3 = 20_000
	offW = 30_000
)

// Big：528B（16 指针 + words/pad 混合，指针位跨两个位图 word，与 y01 同构）。
type Big struct {
	Ptrs  [bigPtrs]*node
	Words [bigWords]uint64
	Pad   [bigPad]uint64
	Tail  *node
	Seq   int64
}

// Big2：224B（8 前置指针 + 尾指针），与 Big 并置时槽布局不同。
type Big2 struct {
	Ptrs  [big2Ptrs]*node
	N0    int64
	N1    int64
	Words [big2Words]uint64
	Pad   [big2Pad]uint64
	Tail  *node
	Seq   int64
}

type node struct {
	id  int64
	v   int64
	pad [2]uint64
}

// nodeMagic 与 y01/u01 一致：canary 由 (seed,id) 决定，任何回收/复用都会失配。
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

func wordPattern(seed uint64, base int64, i int) uint64 {
	return seed*0x9E3779B97F4A7C15 + uint64(base)*uint64(i+1)*0x2545F4914F6CDD1D + uint64(i)*0x5EED5EED
}

var (
	gBeats    int64
	gChecks   int64
	gGates    int64
	gGcChurn  int64
	gWeak     int64
	gStarted  int64
	gFinished int64
	gSeed     uint64
)

func failf(format string, args ...interface{}) {
	fmt.Printf("FAIL: seed=%d "+format+"\n", append([]interface{}{gSeed}, args...)...)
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

// gcGate：noinline helper 承载 GC——调用点的 caller 帧 liveness/栈图是
// 被测对象（扫描窗口精确落在 helper 调用点）。
//
//go:noinline
func gcGate() {
	runtime.GC()
	atomic.AddInt64(&gGates, 1)
}

func gcChurn(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	oneP := runtime.GOMAXPROCS(0) == 1
	for {
		select {
		case <-stop:
			return
		default:
		}
		runtime.GC()
		atomic.AddInt64(&gGcChurn, 1)
		runtime.Gosched()
		if oneP {
			// GOMAXPROCS=1（window profile）：必须 Gosched+1ms sleep，
			// 否则 churn 抢占 P 饿死 worker/watchdog。
			time.Sleep(time.Millisecond)
		}
	}
}

func watchdog(interval time.Duration, stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	last := atomic.LoadInt64(&gBeats)
	lastChange := time.Now()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			cur := atomic.LoadInt64(&gBeats)
			if cur != last {
				last = cur
				lastChange = time.Now()
				continue
			}
			if time.Since(lastChange) > 6*interval {
				failf("phase=watchdog: 6 个心跳周期无进展 (%s, beats=%d)", time.Since(lastChange), cur)
			}
		}
	}
}

func waitBaseline(base, need int, grace time.Duration) int {
	giveUp := time.Now().Add(grace)
	stable := 0
	for {
		n := runtime.NumGoroutine()
		if n <= base+4 {
			stable++
			if stable >= need {
				return n
			}
		} else {
			stable = 0
		}
		if time.Now().After(giveUp) {
			return runtime.NumGoroutine()
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------------------------------------------------------------- 核心

// explodeVal：explodeWithGC 的确定性返回值。
func explodeVal(seed uint64) int64 {
	return int64(seed*0x9E3779B97F4A7C15 ^ 0x2545F4914F6CDD1D)
}

// explodeWithGC：制造垃圾 + gcN 次 GC 后返回。作为最后一个返回表达式——
// GC 期间调用方的其余结果槽未写（v03 核心扫描窗口）。
//
//go:noinline
func explodeWithGC(seed uint64) int64 {
	garbage := make([][]byte, 0, 64)
	for i := 0; i < 64; i++ {
		buf := make([]byte, 256+int(seed%64))
		buf[0] = byte(i)
		garbage = append(garbage, buf)
	}
	for i := 0; i < gcN; i++ {
		runtime.GC()
	}
	runtime.KeepAlive(garbage)
	return explodeVal(seed)
}

// explodeBig2：先构造 Big2 再 GC 再返回——Big2 临时槽必须跨 GC 存活。
//
//go:noinline
func explodeBig2(seed uint64, base int64) Big2 {
	b := makeBig2(seed, base)
	for i := 0; i < gcN; i++ {
		runtime.GC()
	}
	return b
}

// explodeNode：先构造 *node 再 GC 再返回——指针临时槽必须跨 GC 存活。
//
//go:noinline
func explodeNode(seed uint64, base int64) *node {
	p := newNode(seed, base)
	for i := 0; i < gcN; i++ {
		runtime.GC()
	}
	return p
}

// fBigInt: (Big, int64)——大结构 + GC 在最后一个表达式内：Big 临时槽跨 GC，
// int64 结果槽在 GC 期间未写。
//
//go:noinline
func fBigInt(seed uint64, base int64) (Big, int64) {
	return makeBig(seed, base), explodeWithGC(seed)
}

// fBigBig2: (Big, Big2)——最后一个表达式（Big2 构造+GC）内含 GC。
//
//go:noinline
func fBigBig2(seed uint64, base int64) (Big, Big2) {
	return makeBig(seed, base), explodeBig2(seed, base)
}

// fBigNode: (Big, *node)——最后一个表达式（*node 构造+GC）内含 GC。
//
//go:noinline
func fBigNode(seed uint64, base int64) (Big, *node) {
	return makeBig(seed, base), explodeNode(seed, base)
}

// ---------------------------------------------------------------- 构造与校验

//go:noinline
func makeBig(seed uint64, base int64) Big {
	var b Big
	for i := range b.Ptrs {
		b.Ptrs[i] = newNode(seed, base+int64(i))
	}
	b.Tail = newNode(seed, base+bigPtrs)
	for i := range b.Words {
		b.Words[i] = wordPattern(seed, base, i)
	}
	for i := range b.Pad {
		b.Pad[i] = uint64(base)*0x9E37 + uint64(i) + 1
	}
	b.Seq = base
	return b
}

//go:noinline
func makeBig2(seed uint64, base int64) Big2 {
	var b Big2
	for i := range b.Ptrs {
		b.Ptrs[i] = newNode(seed, base+int64(i))
	}
	b.Tail = newNode(seed, base+big2Ptrs)
	b.N0 = base + 50
	b.N1 = base + 51
	for i := range b.Words {
		b.Words[i] = wordPattern(seed, base, 100+i)
	}
	for i := range b.Pad {
		b.Pad[i] = uint64(base)*0x9E37 + uint64(i) + 1
	}
	b.Seq = base
	return b
}

//go:noinline
func checkNode(n *node, seed uint64, wantID int64, phase string) {
	if n == nil {
		failf("phase=%s: nil *node want id=%d (UAF/栈图漏标)", phase, wantID)
	}
	if n.id != wantID || n.v != nodeMagic(seed, n.id) {
		failf("phase=%s: canary mismatch id=%d want=%d v=%#x want=%#x (UAF/复用)",
			phase, n.id, wantID, n.v, nodeMagic(seed, wantID))
	}
	atomic.AddInt64(&gChecks, 1)
	runtime.KeepAlive(n)
}

//go:noinline
func checkBig(b Big, seed uint64, base int64, phase string) {
	for i := range b.Ptrs {
		checkNode(b.Ptrs[i], seed, base+int64(i), phase+".P")
	}
	checkNode(b.Tail, seed, base+bigPtrs, phase+".Tail")
	for i := range b.Words {
		if b.Words[i] != wordPattern(seed, base, i) {
			failf("phase=%s: Words[%d]=%#x want=%#x", phase, i, b.Words[i], wordPattern(seed, base, i))
		}
	}
	if b.Pad[0] != uint64(base)*0x9E37+1 || b.Pad[bigPad-1] != uint64(base)*0x9E37+uint64(bigPad) {
		failf("phase=%s: Pad corrupted [%#x %#x]", phase, b.Pad[0], b.Pad[bigPad-1])
	}
	if b.Seq != base {
		failf("phase=%s: Seq=%d want=%d", phase, b.Seq, base)
	}
	runtime.KeepAlive(&b)
}

//go:noinline
func checkBig2(b Big2, seed uint64, base int64, phase string) {
	for i := range b.Ptrs {
		checkNode(b.Ptrs[i], seed, base+int64(i), phase+".P")
	}
	checkNode(b.Tail, seed, base+big2Ptrs, phase+".Tail")
	if b.N0 != base+50 || b.N1 != base+51 {
		failf("phase=%s: N0/N1=%d/%d want=%d/%d", phase, b.N0, b.N1, base+50, base+51)
	}
	for i := range b.Words {
		if b.Words[i] != wordPattern(seed, base, 100+i) {
			failf("phase=%s: Words[%d]=%#x want=%#x", phase, i, b.Words[i], wordPattern(seed, base, 100+i))
		}
	}
	if b.Seq != base {
		failf("phase=%s: Seq=%d want=%d", phase, b.Seq, base)
	}
	runtime.KeepAlive(&b)
}

// ---------------------------------------------------------------- 脏栈 + 同构下降（y01 手法）

// fillDirty 把 Big 的全部指针字段刷成指向短命堆对象的指针（帧刷脏）。
func fillDirty(b *Big, seed uint64, base int64) {
	for i := range b.Ptrs {
		b.Ptrs[i] = newNode(seed, base+int64(i))
	}
	b.Tail = newNode(seed, base+bigPtrs)
	b.Seq = base
}

// checksum 读取全部指针字段：刷脏写的最后使用点先于递归调用，递归调用的
// safepoint 处这些槽已死，depth 0 的 gcGate 把短命对象清扫成悬挂。
//
//go:noinline
func checksum(b *Big) int64 {
	var s int64
	for i := range b.Ptrs {
		s += b.Ptrs[i].v
	}
	s += b.Tail.v
	return s
}

type leafFn func(w *worker, seed uint64, base int64, dirty bool) Big

// dirtyRec：深度 d 递归把各层帧刷满指向短命堆对象的指针，depth 0 处经叶子
// 刷入返回槽后 gcGate 清扫成悬挂。与 victimRec 同签名 → 帧尺寸一致。
// base 全程不变；层内刷脏 id 随 d 推进。
//
//go:noinline
func dirtyRec(w *worker, seed uint64, base int64, d int, c Big, leaf leafFn) Big {
	cc := c
	fillDirty(&cc, seed, base+int64(d)*1000)
	s := checksum(&cc)
	if d == 0 {
		_ = leaf(w, seed, base, true)
		gcGate() // 清扫：本帧 carrier + 叶子返回槽 → 悬挂
		return cc
	}
	r := dirtyRec(w, seed, base, d-1, cc, leaf)
	_ = s
	return r
}

// victimRec：同深度下降（同签名同 carrier → 各层帧落在旧 dirtyRec 帧的脏字上），
// depth 0 处调叶子（fBig* 的返回槽落在脏字上）。
//
//go:noinline
func victimRec(w *worker, seed uint64, base int64, d int, c Big, leaf leafFn) Big {
	cc := c
	fillDirty(&cc, seed, base+int64(d)*1000)
	s := checksum(&cc)
	if d == 0 {
		bv := leaf(w, seed, base, false)
		_ = s
		return bv
	}
	bv := victimRec(w, seed, base, d-1, cc, leaf)
	_ = s
	return bv
}

// victimGate：一轮完整复刻——先脏栈（调用前），再同深度下降（调用）。
//
//go:noinline
func victimGate(w *worker, seed uint64, base int64, d int, leaf leafFn) Big {
	dirtyRec(w, seed, base, d, Big{}, leaf)
	return victimRec(w, seed, base, d, Big{}, leaf)
}

// ---------------------------------------------------------------- 叶子

// leafBigInt: (Big, int64)——调用后立即 GC 再校验 Big 全字段 + 标量。
//
//go:noinline
func leafBigInt(w *worker, seed uint64, base int64, dirty bool) Big {
	b, n := fBigInt(seed, base)
	if dirty {
		return b
	}
	gcGate()
	checkBig(b, seed, base, "v03.bigint.big")
	if n != explodeVal(seed) {
		failf("phase=v03.bigint: n=%#x want=%#x", n, explodeVal(seed))
	}
	return b
}

// leafBigBig2: (Big, Big2)——调用后立即 GC 再校验两个大结构全字段。
//
//go:noinline
func leafBigBig2(w *worker, seed uint64, base int64, dirty bool) Big {
	b, b2 := fBigBig2(seed, base)
	if dirty {
		return b
	}
	gcGate()
	checkBig(b, seed, base, "v03.bigbig2.big")
	checkBig2(b2, seed, base, "v03.bigbig2.big2")
	return b
}

// leafBigNode: (Big, *node)——调用后立即 GC 再校验。
//
//go:noinline
func leafBigNode(w *worker, seed uint64, base int64, dirty bool) Big {
	b, p := fBigNode(seed, base)
	if dirty {
		return b
	}
	gcGate()
	checkBig(b, seed, base, "v03.bignode.big")
	checkNode(p, seed, base, "v03.bignode.p")
	return b
}

// ---------------------------------------------------------------- worker

type worker struct {
	id     int64
	seed   uint64
	base0  int64
	rounds int64

	depthSum int64
	depthMin int
	depthMax int
}

func (w *worker) round(r int64) {
	base := w.base0 + r*roundStride
	d := 3 + int(r%depthJitter) // 3..66
	w.depthSum += int64(d)
	if w.depthMin == 0 || d < w.depthMin {
		w.depthMin = d
	}
	if d > w.depthMax {
		w.depthMax = d
	}

	bv := victimGate(w, w.seed, base+off1, d, leafBigInt)
	gcGate()
	checkBig(bv, w.seed, base+off1, "v03.caller.bigint")

	bv = victimGate(w, w.seed, base+off2, d, leafBigBig2)
	gcGate()
	checkBig(bv, w.seed, base+off2, "v03.caller.bigbig2")

	bv = victimGate(w, w.seed, base+off3, d, leafBigNode)
	gcGate()
	checkBig(bv, w.seed, base+off3, "v03.caller.bignode")

	// weak 强引用断言：结果仍被强引用时对象不得被回收（返回槽漏标探针）。
	probe := makeBig(w.seed, base+offW)
	wp := weak.Make(probe.Ptrs[0])
	gcGate()
	pv := wp.Value()
	if pv == nil {
		failf("phase=v03.weak worker=%d round=%d: 结果仍被强引用却已回收（返回槽漏标）", w.id, r)
	}
	checkNode(pv, w.seed, base+offW, "v03.weak")
	atomic.AddInt64(&gWeak, 1)
	checkBig(probe, w.seed, base+offW, "v03.weak.full")

	w.rounds++
	atomic.AddInt64(&gBeats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&gStarted, 1)
	defer atomic.AddInt64(&gFinished, 1)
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

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 16)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 40, 1, 1000000))
	gSeed = seed

	if sz := reflect.TypeOf(Big{}).Size(); sz < 512 {
		failf("phase=preflight: Big size=%d want >=512 (Tail 必须落在位图 word1)", sz)
	}
	if est := int64(depthJitter+3) * 4096; est > 32<<20 {
		failf("phase=preflight: depth=%d 估算栈用量 %d 超过安全线", depthJitter+3, est)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds depth_jitter=%d big_size=%d big2_size=%d gc_n=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, depthJitter, reflect.TypeOf(Big{}).Size(), reflect.TypeOf(Big2{}).Size(), gcN)
	fmt.Printf("scenario=%s phase=preflight note=big_goret_lastarg_gc; forms=(Big,int64),(Big,Big2),(Big,*node); variants=dirty_victim_recursion_d3_i64\n", scenario)

	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:    int64(i),
			seed:  seed*1_000_003 + uint64(i+1)*7919,
			base0: int64(i)*1_000_000_000 + 1_000_000,
		}
	}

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

	var rounds, depthTotal int64
	for _, w := range ws {
		rounds += w.rounds
		depthTotal += w.depthSum
		if seconds == 0 && w.rounds != fixed {
			failf("phase=final worker=%d: rounds=%d want=%d", w.id, w.rounds, fixed)
		}
	}
	if rounds == 0 {
		failf("phase=final: 没有完成任何轮次")
	}
	if s, f := atomic.LoadInt64(&gStarted), atomic.LoadInt64(&gFinished); s != int64(workers) || f != s {
		failf("phase=final: workers started=%d finished=%d want=%d", s, f, workers)
	}
	if atomic.LoadInt64(&gChecks) == 0 {
		failf("phase=final: 没有执行 canary 校验")
	}
	if want := rounds; atomic.LoadInt64(&gWeak) != want {
		failf("phase=final: weak 探针=%d want=%d", atomic.LoadInt64(&gWeak), want)
	}

	runtime.GC()
	runtime.GC()
	ng := waitBaseline(baseGoroutines, 6, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final: goroutines baseline=%d after=%d: goroutine 泄漏", baseGoroutines, ng)
	}

	var dmin, dmax int
	for _, w := range ws {
		if dmin == 0 || w.depthMin < dmin {
			dmin = w.depthMin
		}
		if w.depthMax > dmax {
			dmax = w.depthMax
		}
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d canary_checks=%d gates=%d gc_churn=%d weak=%d depth_min=%d depth_max=%d depth_avg=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d\n",
		rounds, atomic.LoadInt64(&gChecks), atomic.LoadInt64(&gGates),
		atomic.LoadInt64(&gGcChurn), atomic.LoadInt64(&gWeak),
		dmin, dmax, depthTotal/max(rounds, 1),
		m.NumGC, m.HeapAlloc, m.HeapObjects, baseGoroutines, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
