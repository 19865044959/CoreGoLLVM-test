// V04: 槽复用后未清零（P0，covers L17/L11）。
// goret 根因族的其余形态（stress_batch8 v04）：goret 是"入口未清零"，本场景是
// "复用后未清零"——同一函数内两个生命周期不重叠的局部共享一个栈槽（编译器槽
// 复用；默认优化下大概率复用同一槽，-N 禁用优化会退化为两个槽——不依赖特定
// 复用，只是提高命中概率）：
//   - 数组槽：if cond { var a [8]*node; fill; consume（a 死亡） } gcGate();
//     { var b [8]*node; gcGate()（写前 GC：复用槽上旧 a 残留指针被扫 = 命中窗口）;
//     写一半字段; gcGate()（半写扫描）}——b 未写字段必须零；
//   - Big 槽：两个 264B 大结构局部复用，写前 checkZeroBig + 半写 canary；
//   - interface/slice 槽：any / []*node 局部复用，写前必须 nil；
//   - 循环迭代间复用：循环体每轮重新声明的 [8]*node 跨迭代复用同一栈位，
//     每轮写前 GC——上一轮旧值（已死）被扫；
//   - doA 用 r%2 分支：两条路径都跑到（a 存在/不存在时 b 槽的旧内容不同）；
//   - 每轮 gcChurn 并行；window profile（STW+checkmark）为放大器。
//
// 官方 Go 恒 PASS（局部声明即零化）；崩溃 = 编译器 bug（槽复用跳过零化 +
// 栈图标活 → 旧 a 的残留指针被当活指针扫）；FAIL 零值/canary = 确定性 UAF。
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
	scenario = "v04_slot_reuse_unzeroed"

	arrN    = 8
	arrHalf = 4

	bigPtrs  = 16
	bigWords = 8
	bigPad   = 7 // Big = 128+64+8+8+56 = 264B（33 words；17 个指针字段）

	sliceN    = 3
	loopIters = 6

	roundStride = 50_000

	offArr   = 0
	offBig   = 10_000
	offIface = 20_000
	offSlice = 30_000
	offLoop  = 40_000
)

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

// Big：264B，17 个指针字段（16 前置 + 尾指针）。
type Big struct {
	Ptrs  [bigPtrs]*node
	Words [bigWords]uint64
	Tail  *node
	Seq   int64
	Pad   [bigPad]uint64
}

var (
	gBeats    int64
	gChecks   int64
	gGates    int64
	gGcChurn  int64
	gReuse    int64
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

//go:noinline
func mkNode(seed uint64, id int64) *node {
	return &node{id: id, v: nodeMagic(seed, id)}
}

func mkSlice(seed uint64, base int64, n int) []*node {
	sl := make([]*node, n)
	for i := range sl {
		sl[i] = mkNode(seed, base+int64(i))
	}
	return sl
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
func checkAny(v any, seed uint64, wantID int64, phase string) {
	n, ok := v.(*node)
	if !ok {
		failf("phase=%s: 接口断言失败 type=%T want=*node", phase, v)
	}
	checkNode(n, seed, wantID, phase)
}

//go:noinline
func makeBig(seed uint64, base int64) Big {
	var b Big
	for i := range b.Ptrs {
		b.Ptrs[i] = mkNode(seed, base+int64(i))
	}
	b.Tail = mkNode(seed, base+bigPtrs)
	for i := range b.Words {
		b.Words[i] = uint64(base)*0x2545F491 + uint64(i)*0x5EED5EED + seed
	}
	for i := range b.Pad {
		b.Pad[i] = uint64(base)*0x9E37 + uint64(i) + 1
	}
	b.Seq = base
	return b
}

//go:noinline
func checkBig(b Big, seed uint64, base int64, phase string) {
	for i := range b.Ptrs {
		checkNode(b.Ptrs[i], seed, base+int64(i), phase+".P")
	}
	checkNode(b.Tail, seed, base+bigPtrs, phase+".Tail")
	if b.Seq != base {
		failf("phase=%s: Seq=%d want=%d", phase, b.Seq, base)
	}
	runtime.KeepAlive(&b)
}

// checkZeroBig：写前/半写时未写字段必须全零（槽复用跳过零化即现形）。
//
//go:noinline
func checkZeroBig(b Big, phase string) {
	for i := range b.Ptrs {
		if b.Ptrs[i] != nil {
			failf("phase=%s: Ptrs[%d]=%p want=nil（复用槽未清零，残留旧值指针）", phase, i, b.Ptrs[i])
		}
	}
	if b.Tail != nil {
		failf("phase=%s: Tail=%p want=nil（复用槽未清零，残留旧值指针）", phase, b.Tail)
	}
	if b.Seq != 0 {
		failf("phase=%s: Seq=%d want=0（复用槽未清零）", phase, b.Seq)
	}
	for i := range b.Words {
		if b.Words[i] != 0 {
			failf("phase=%s: Words[%d]=%#x want=0（复用槽未清零）", phase, i, b.Words[i])
		}
	}
	runtime.KeepAlive(&b)
}

// ---------------------------------------------------------------- 槽复用变体

// slotReuseArr：两个 [8]*node 局部（生命周期不重叠）共享一个栈槽。
// a 填满后消费（最后使用点），a 死亡；b 声明后先 GC 再填充——GC 在 b 的槽上
// （若复用 a 的槽且零化被跳过）扫到旧 a 的残留指针 = 命中窗口。
//
//go:noinline
func slotReuseArr(seed uint64, base int64, doA bool) {
	if doA {
		var a [arrN]*node
		for i := range a {
			a[i] = mkNode(seed, base+int64(i))
		}
		for i := range a {
			checkNode(a[i], seed, base+int64(i), "v04.arr.a") // 消费：a 的最后使用点
		}
		// a 死亡 → 槽可复用
	}
	gcGate() // a 死亡后的 safepoint：a 的节点成为垃圾
	{
		var b [arrN]*node // 可能与 a 共用同一栈槽
		gcGate()          // b 声明后、写前 GC：复用槽上的旧值被扫
		for i := range b {
			if b[i] != nil {
				failf("phase=v04.arr: b[%d]=%p want=nil（复用槽未清零，泄漏 a 的残留指针）", i, b[i])
			}
		}
		for i := 0; i < arrHalf; i++ {
			b[i] = mkNode(seed, base+1000+int64(i)) // 写一半字段
		}
		gcGate() // 半写状态扫描：已写字段必须活、未写字段必须零
		for i := 0; i < arrHalf; i++ {
			checkNode(b[i], seed, base+1000+int64(i), "v04.arr.b")
		}
		for i := arrHalf; i < arrN; i++ {
			if b[i] != nil {
				failf("phase=v04.arr: b[%d]=%p want=nil（半写时未写字段必须零值）", i, b[i])
			}
		}
	}
	atomic.AddInt64(&gReuse, 1)
}

// slotReuseBig：两个大结构体局部复用（同 slotReuseArr 窗口）。
//
//go:noinline
func slotReuseBig(seed uint64, base int64, doA bool) {
	if doA {
		var a Big
		a = makeBig(seed, base)
		checkBig(a, seed, base, "v04.big.a") // 消费：a 的最后使用点
	}
	gcGate()
	{
		var b Big
		gcGate()
		checkZeroBig(b, "v04.big.pre") // 写前必须全零
		for i := 0; i < bigPtrs/2; i++ {
			b.Ptrs[i] = mkNode(seed, base+1000+int64(i)) // 写一半指针字段
		}
		gcGate()
		for i := 0; i < bigPtrs/2; i++ {
			checkNode(b.Ptrs[i], seed, base+1000+int64(i), "v04.big.b")
		}
		for i := bigPtrs / 2; i < bigPtrs; i++ {
			if b.Ptrs[i] != nil {
				failf("phase=v04.big: Ptrs[%d]=%p want=nil（半写时未写字段必须零值）", i, b.Ptrs[i])
			}
		}
		if b.Tail != nil {
			failf("phase=v04.big: Tail=%p want=nil（半写时未写字段必须零值）", b.Tail)
		}
	}
	atomic.AddInt64(&gReuse, 1)
}

// slotReuseIface：interface 局部复用——写前必须 nil 接口。
//
//go:noinline
func slotReuseIface(seed uint64, base int64, doA bool) {
	if doA {
		var a any = mkNode(seed, base)
		n, ok := a.(*node)
		if !ok || n == nil {
			failf("phase=v04.iface: a 断言失败 type=%T", a)
		}
		checkNode(n, seed, base, "v04.iface.a") // 消费：a 的最后使用点
	}
	gcGate()
	{
		var b any
		gcGate()
		if b != nil {
			failf("phase=v04.iface: b=%v want=nil（复用槽未清零，残留旧接口）", b)
		}
		b = mkNode(seed, base+2000)
		gcGate()
		checkAny(b, seed, base+2000, "v04.iface.b")
	}
	atomic.AddInt64(&gReuse, 1)
}

// slotReuseSlice：slice 局部复用——写前必须 nil 切片。
//
//go:noinline
func slotReuseSlice(seed uint64, base int64, doA bool) {
	if doA {
		a := mkSlice(seed, base, sliceN)
		for i := range a {
			checkNode(a[i], seed, base+int64(i), "v04.slice.a") // 消费：a 的最后使用点
		}
	}
	gcGate()
	{
		var b []*node
		gcGate()
		if b != nil {
			failf("phase=v04.slice: b=%v want=nil（复用槽未清零，残留旧切片头）", b)
		}
		b = mkSlice(seed, base+3000, sliceN)
		gcGate()
		for i := range b {
			checkNode(b[i], seed, base+3000+int64(i), "v04.slice.b")
		}
	}
	atomic.AddInt64(&gReuse, 1)
}

// slotReuseLoop：循环迭代间复用——循环体每轮重新声明的 [8]*node 跨迭代复用
// 同一栈位；每轮写前 GC：槽上是上一轮迭代的旧值（已死），必须已零化。
//
//go:noinline
func slotReuseLoop(seed uint64, base int64) {
	for i := 0; i < loopIters; i++ {
		var v [arrN]*node // 每轮迭代重新声明：同一栈位跨迭代复用
		gcGate()          // 写前 GC：槽上是上一轮迭代的旧值（已死）
		for j := range v {
			if v[j] != nil {
				failf("phase=v04.loop i=%d: v[%d]=%p want=nil（迭代间槽复用未清零）", i, j, v[j])
			}
		}
		for j := range v {
			v[j] = mkNode(seed, base+int64(i)*100+int64(j))
		}
		gcGate()
		for j := range v {
			checkNode(v[j], seed, base+int64(i)*100+int64(j), "v04.loop.v")
		}
	}
	atomic.AddInt64(&gReuse, 1)
}

// ---------------------------------------------------------------- worker

type worker struct {
	id     int64
	seed   uint64
	base0  int64
	rounds int64
}

func (w *worker) round(r int64) {
	base := w.base0 + r*roundStride
	doA := r%2 == 0 // 两条路径都跑到：a 存在/不存在时 b 槽的旧内容不同

	slotReuseArr(w.seed, base+offArr, doA)
	slotReuseBig(w.seed, base+offBig, doA)
	slotReuseIface(w.seed, base+offIface, doA)
	slotReuseSlice(w.seed, base+offSlice, doA)
	slotReuseLoop(w.seed, base+offLoop)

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
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 60, 1, 1000000))
	gSeed = seed

	if sz := reflect.TypeOf(Big{}).Size(); sz < 256 {
		failf("phase=preflight: Big size=%d want >=256", sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds big_size=%d arr_n=%d loop_iters=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, reflect.TypeOf(Big{}).Size(), arrN, loopIters)
	fmt.Printf("scenario=%s phase=preflight note=slot_reuse_unzeroed; variants=arr,big,iface,slice,loop_iter; window=prewrite_gc_and_halfwrite_gc\n", scenario)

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

	var rounds int64
	for _, w := range ws {
		rounds += w.rounds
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
	if want := rounds * 5; atomic.LoadInt64(&gReuse) != want {
		failf("phase=final: 槽复用站点=%d want=%d", atomic.LoadInt64(&gReuse), want)
	}

	runtime.GC()
	runtime.GC()
	ng := waitBaseline(baseGoroutines, 6, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final: goroutines baseline=%d after=%d: goroutine 泄漏", baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d canary_checks=%d gates=%d gc_churn=%d reuse_sites=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d\n",
		rounds, atomic.LoadInt64(&gChecks), atomic.LoadInt64(&gGates),
		atomic.LoadInt64(&gGcChurn), atomic.LoadInt64(&gReuse),
		m.NumGC, m.HeapAlloc, m.HeapObjects, baseGoroutines, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
