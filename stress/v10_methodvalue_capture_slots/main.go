// V10: 方法值/闭包捕获槽（P0，covers L17/L06）。
// batch8 v10 条目：方法值构造（code+receiver 两字段的闭包/方法值结构）与闭包
// 捕获指针的栈槽，构造后立即 GC 再调用；捕获槽的"未初始化路径"（if 分支内
// 创建、另一分支 GC、join 后按分支调用/跳过）。栈图把未写/垃圾捕获槽标活 →
// GC 扫到脏字（dirtyRec 铺垫的悬挂指针）→ 崩溃；已写捕获槽不标活 → 对象被
// 提前回收 → canary 失配。
//
// 形态：
//   - 值接收者方法值：mv := obj.sum（code + 264B 接收者拷贝两字段结构），构造
//     后立即 GC 再调用；与直接调用对照；方法值复用跨多次 GC；
//   - 指针接收者方法值：pmv := pobj.psum（code + 指针接收者）；
//   - 闭包捕获单指针：f := func() *node { return p }（p 局部，捕获引用语义——
//     重赋值后闭包跟随）；多捕获（p、s、arr []*node、big 264B）；
//   - 捕获槽"未初始化路径"：闭包/方法值在 if 分支内创建，另一分支 GC，
//     join 后按分支调用/跳过（未写槽必须为零可扫）；
//   - 方法表达式：bigRecv.sum(obj)（接收者+参数构造后 GC）与
//     sumExtra(obj, x, gcAndReturnNode(...))（参数求值内 GC——参数区半写）。
//
// 官方 Go 恒 PASS；崩溃 = 编译器 bug（捕获槽未零化/栈图漏标）；FAIL canary =
// 确定性 UAF（对象被提前回收/复用）。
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
	scenario = "v10_methodvalue_capture_slots"

	bigPtrs  = 16 // bigRecv：16 指针 + 16 字 + tail = 264B 值接收者
	bigWords = 16
	carrierN = 16 // dirtyRec/victimRec 帧的指针槽数（帧型一致）
	depthJit = 48 // 深度抖动：d = 3 + r%depthJit

	fixedRoundsDefault = 100
)

// node：探针对象。canary 由 (seed,id) 决定，任何回收/复用/脏值扫描都会失配。
type node struct {
	id  int64
	v   int64
	pad [2]uint64
}

// bigRecv：264B 值接收者（16 指针 + 16 字 + tail = 264B）——方法值构造时
// 接收者按值拷贝进 code+receiver 两字段结构。
type bigRecv struct {
	ptrs  [bigPtrs]*node
	words [bigWords]uint64
	tail  *node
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

func newNode(seed uint64, id int64) *node {
	return &node{id: id, v: nodeMagic(seed, id)}
}

func wordPattern(seed uint64, base int64, i int) uint64 {
	return seed*0x9E3779B97F4A7C15 + uint64(base)*uint64(i+1)*0x2545F4914F6CDD1D + uint64(i)*0x5EED5EED
}

// fillBigRecv 原地填充 264B 接收者（&b 取址 → 强制栈槽）。
func fillBigRecv(b *bigRecv, seed uint64, base int64) {
	for i := range b.ptrs {
		b.ptrs[i] = newNode(seed, base+int64(i))
	}
	b.tail = newNode(seed, base+bigPtrs)
	for i := range b.words {
		b.words[i] = wordPattern(seed, base, i)
	}
}

// sum/psum/sumExtra：方法值/方法表达式载体。
// sum 保持小（方法值 wrapper 的生成代码引用它；本体不要求内联）。
func (b bigRecv) sum() int64 {
	var s int64
	for i := range b.ptrs {
		s += b.ptrs[i].v
	}
	s += b.tail.v
	for i := range b.words {
		s += int64(b.words[i])
	}
	return s
}

func (b *bigRecv) psum() int64 {
	var s int64
	for i := range b.ptrs {
		s += b.ptrs[i].v
	}
	s += b.tail.v
	for i := range b.words {
		s += int64(b.words[i])
	}
	return s
}

func (b bigRecv) sumExtra(x int64, y *node) int64 {
	return b.sum() + x + y.v
}

// bigRecvWant：sum/psum 的确定性期望值。
func bigRecvWant(seed uint64, base int64) int64 {
	var s int64
	for i := 0; i < bigPtrs; i++ {
		s += nodeMagic(seed, base+int64(i))
	}
	s += nodeMagic(seed, base+bigPtrs)
	for i := 0; i < bigWords; i++ {
		s += int64(wordPattern(seed, base, i))
	}
	return s
}

var (
	gBeats      int64
	gGates      int64
	gChurn      int64
	gShapes     int64
	gNodeChecks int64
	gStarted    int64
	gFinished   int64
	gSeed       uint64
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

// gcHelper：noinline helper 承载 GC——调用点的 caller 帧 liveness/栈图是被测
// 对象（扫描窗口精确落在 helper 调用点）。
//
//go:noinline
func gcHelper() {
	runtime.GC()
	atomic.AddInt64(&gGates, 1)
}

// gcAndReturnNode：参数求值内 GC 载体（方法表达式参数区半写窗口）。
//
//go:noinline
func gcAndReturnNode(seed uint64, id int64) *node {
	gcHelper()
	return newNode(seed, id)
}

//go:noinline
func checkNode(n *node, seed uint64, wantID int64, phase string) {
	if n == nil {
		failf("phase=%s: nil *node want id=%d（捕获槽漏标/UAF）", phase, wantID)
	}
	if n.id != wantID || n.v != nodeMagic(seed, n.id) {
		failf("phase=%s: canary mismatch id=%d want=%d v=%#x want=%#x（UAF/复用）",
			phase, n.id, wantID, n.v, nodeMagic(seed, wantID))
	}
	atomic.AddInt64(&gNodeChecks, 1)
	runtime.KeepAlive(n)
}

//go:noinline
func checkBigRecv(b bigRecv, seed uint64, base int64, phase string) {
	for i := range b.ptrs {
		checkNode(b.ptrs[i], seed, base+int64(i), phase+".P")
	}
	checkNode(b.tail, seed, base+bigPtrs, phase+".Tail")
	if b.words[0] != wordPattern(seed, base, 0) || b.words[bigWords-1] != wordPattern(seed, base, bigWords-1) {
		failf("phase=%s: words corrupted", phase)
	}
}

// ---------- 脏栈制造 + 同构下降（y01/g01 手法，issue2 §2.1） ----------

//go:noinline
func fillDirty(c *[carrierN]*node, seed uint64, base int64) {
	for i := range c {
		c[i] = newNode(seed, base+int64(i))
	}
}

// checksumDirty 读取全部指针槽：使刷脏写成为活代码（防 DSE），且 c 的最后使用
// 点先于递归调用——depth 0 的 gcHelper 把刷入的短命对象清扫成悬挂，此后各层
// 帧字节 = 悬挂指针（脏栈）。
//
//go:noinline
func checksumDirty(c *[carrierN]*node) int64 {
	var s int64
	for i := range c {
		s += c[i].id
	}
	return s
}

//go:noinline
func dirtyRec(seed uint64, base int64, d int, carrier [carrierN]*node) int64 {
	c := carrier
	fillDirty(&c, seed, base+int64(d)*1000)
	sum := checksumDirty(&c)
	if d == 0 {
		gcHelper() // 清扫：本帧指针全部悬空（脏栈）
		return sum
	}
	r := dirtyRec(seed, base, d-1, c)
	return sum + r
}

// victimRec：与 dirtyRec 同签名同 carrier 同深度下降（帧尺寸一致）——各层帧
// 落在旧 dirtyRec 帧的脏字上；depth 0 处调用 victimBody（其捕获槽落在脏字上）。
//
//go:noinline
func victimRec(seed uint64, base int64, d int, carrier [carrierN]*node) int64 {
	c := carrier
	fillDirty(&c, seed, base+int64(d)*1000)
	sum := checksumDirty(&c)
	if d == 0 {
		return victimBody(seed, base)
	}
	r := victimRec(seed, base, d-1, c)
	return sum + r
}

// victimGate：一轮完整复刻——先脏栈，再同深度下降。
//
//go:noinline
func victimGate(seed uint64, base int64, d int) int64 {
	dirtyRec(seed, base, d, [carrierN]*node{})
	return victimRec(seed, base, d, [carrierN]*node{})
}

// ---------- 形态主体 ----------

// victimBody：全部方法值/闭包捕获形态（本帧落在旧 dirtyRec 帧的脏字上）。
// base 奇偶由 worker 注入（r&1），决定"未初始化路径"走哪个分支。
//
//go:noinline
func victimBody(seed uint64, base int64) int64 {
	var sum int64
	want := bigRecvWant(seed, base)

	// 1) 值接收者方法值：构造（code + 264B 接收者拷贝）后立即 GC 再调用。
	obj := bigRecv{}
	fillBigRecv(&obj, seed, base) // &obj → 264B 栈局部
	mv := obj.sum                // 方法值：code+receiver 两字段结构
	gcHelper()                   // 构造后立即 GC：接收者拷贝的 16 指针字段必须标活
	r1 := mv()
	gcHelper() // 首次读后再 GC
	r2 := obj.sum()
	if r1 != want || r2 != want {
		failf("phase=v10.valrecv mv=%d direct=%d want=%d（接收者拷贝槽损坏）", r1, r2, want)
	}
	checkBigRecv(obj, seed, base, "v10.valrecv")
	// 方法值复用：跨多次 GC 后再次调用。
	gcHelper()
	if r3 := mv(); r3 != want {
		failf("phase=v10.valrecv reuse=%d want=%d", r3, want)
	}
	sum += r1 + r2

	// 2) 指针接收者方法值：code + 指针接收者。
	pobj := new(bigRecv)
	fillBigRecv(pobj, seed, base+1000)
	pmv := pobj.psum
	gcHelper()
	pr1 := pmv()
	pr2 := pobj.psum()
	wantPtr := bigRecvWant(seed, base+1000)
	if pr1 != wantPtr || pr2 != wantPtr {
		failf("phase=v10.ptrrecv mv=%d direct=%d want=%d", pr1, pr2, wantPtr)
	}
	gcHelper()
	checkBigRecv(*pobj, seed, base+1000, "v10.ptrrecv")
	sum += pr1

	// 3) 闭包捕获单指针：构造后立即 GC 再调用；捕获引用语义（重赋值后跟随）。
	p := newNode(seed, base+2000)
	f := func() *node { return p }
	gcHelper() // 构造后 GC：捕获槽（指向 p 变量槽的栈指针）必须标活
	checkNode(f(), seed, base+2000, "v10.closure.single")
	gcHelper()
	checkNode(f(), seed, base+2000, "v10.closure.single.reuse")
	p = newNode(seed, base+2001) // 捕获引用语义：闭包跟随变量重赋值
	gcHelper()
	checkNode(f(), seed, base+2001, "v10.closure.reassign")
	sum += f().v

	// 4) 多捕获：p、s、arr []*node、big（264B）。
	s := "v10-" + strconv.FormatInt(base, 10)
	arr := []*node{newNode(seed, base+3000), newNode(seed, base+3001), newNode(seed, base+3002)}
	big := bigRecv{}
	fillBigRecv(&big, seed, base+4000)
	g := func() int64 {
		return p.v + int64(len(s)) + int64(len(arr)) + big.tail.v
	}
	gcHelper() // 构造后 GC：捕获槽（指向变量组）必须标活
	gWant := nodeMagic(seed, base+2001) + int64(len(s)) + 3 + nodeMagic(seed, base+4000+bigPtrs)
	if got := g(); got != gWant {
		failf("phase=v10.multi got=%d want=%d", got, gWant)
	}
	// 捕获变量本体跨 GC 完整。
	checkNode(p, seed, base+2001, "v10.multi.p")
	for k, q := range arr {
		checkNode(q, seed, base+3000+int64(k), "v10.multi.arr")
	}
	checkBigRecv(big, seed, base+4000, "v10.multi.big")
	gcHelper()
	if got := g(); got != gWant {
		failf("phase=v10.multi reuse got=%d want=%d", got, gWant)
	}
	sum += g()

	// 5) 捕获槽"未初始化路径"：闭包/方法值在 if 分支内创建，另一分支 GC，
	// join 后按分支调用/跳过（未写槽必须为零可扫）。
	var fc func() *node
	var fm func() int64
	if base&1 == 0 {
		q := newNode(seed, base+5000)
		fc = func() *node { return q }
		fm = mv
	} else {
		gcHelper() // 另一分支 GC：fc/fm 槽未写入（必须为零值可扫）
	}
	gcHelper() // join 后 GC：branch A 槽已写必须标活；branch B 槽必须为零
	if base&1 == 0 {
		checkNode(fc(), seed, base+5000, "v10.uninit.branchA")
		if got := fm(); got != want {
			failf("phase=v10.uninit: fm=%d want=%d", got, want)
		}
	} else {
		if fc != nil || fm != nil {
			failf("phase=v10.uninit: 未初始化路径 fc/fm 非零")
		}
	}
	sum += want

	// 6) 方法表达式：T.Method(obj, args)——接收者+参数构造后 GC。
	mx := bigRecv.sum // 方法表达式函数值（code 字段；无接收者捕获）
	gcHelper()
	ra := mx(obj) // 264B 接收者拷入参数区
	gcHelper()    // 调用后 GC：参数区已写/结果已写
	rb := bigRecv.sum(obj)
	if ra != want || rb != want {
		failf("phase=v10.mexpr mx=%d direct=%d want=%d", ra, rb, want)
	}
	// 参数求值内 GC：接收者拷贝 + x 已写、y 槽未写的半写窗口。
	rc := bigRecv.sumExtra(obj, 7, gcAndReturnNode(seed, base+6000))
	gcHelper()
	wantRC := want + 7 + nodeMagic(seed, base+6000)
	if rc != wantRC {
		failf("phase=v10.mexpr.extra=%d want=%d", rc, wantRC)
	}
	sum += ra + rc

	atomic.AddInt64(&gShapes, 1)
	return sum
}

// ---------- worker ----------

type worker struct {
	id     int64
	seed   uint64
	base0  int64
	rounds int64

	depthSum int64
	depthMin int
	depthMax int
}

//go:noinline
func (w *worker) round(r int64) {
	// r&1 注入 base 奇偶：轮次交替走"未初始化路径"的两个分支。
	base := w.base0 + r*100_000 + (r & 1)
	d := 3 + int(r%depthJit)
	w.depthSum += int64(d)
	if w.depthMin == 0 || d < w.depthMin {
		w.depthMin = d
	}
	if d > w.depthMax {
		w.depthMax = d
	}

	s := victimGate(w.seed, base, d)
	_ = s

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

// ---------- 通用 harness ----------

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
		atomic.AddInt64(&gChurn, 1)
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

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 16)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", fixedRoundsDefault, 1, 1000000))
	gSeed = seed

	if sz := reflect.TypeOf(bigRecv{}).Size(); sz != 264 {
		failf("phase=preflight: bigRecv size=%d want=264（探针结构退化）", sz)
	}
	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds depth_jitter=%d bigrecv_size=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, depthJit, reflect.TypeOf(bigRecv{}).Size())
	fmt.Printf("scenario=%s phase=preflight note=methodvalue_capture_slots; shapes=valrecv_mv,ptrrecv_mv,closure_single,closure_multi,uninit_path,mexpr\n", scenario)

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
	if want := rounds; atomic.LoadInt64(&gShapes) != want {
		failf("phase=final: 形态计数=%d want=%d", atomic.LoadInt64(&gShapes), want)
	}
	if atomic.LoadInt64(&gNodeChecks) == 0 {
		failf("phase=final: 没有执行 canary 校验")
	}

	runtime.GC()
	runtime.GC()
	ng := waitBaseline(baseGoroutines, 6, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final: goroutines baseline=%d after=%d: goroutine 泄漏", baseGoroutines, ng)
	}

	var dmin, dmax int
	var depthTotal int64
	for _, w := range ws {
		depthTotal += w.depthSum
		if dmin == 0 || w.depthMin < dmin {
			dmin = w.depthMin
		}
		if w.depthMax > dmax {
			dmax = w.depthMax
		}
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d shapes=%d canary_checks=%d gates=%d gc_churn=%d depth_min=%d depth_max=%d depth_avg=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d\n",
		rounds, atomic.LoadInt64(&gShapes), atomic.LoadInt64(&gNodeChecks),
		atomic.LoadInt64(&gGates), atomic.LoadInt64(&gChurn),
		dmin, dmax, depthTotal/max(rounds, 1),
		m.NumGC, m.HeapAlloc, m.HeapObjects, baseGoroutines, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
