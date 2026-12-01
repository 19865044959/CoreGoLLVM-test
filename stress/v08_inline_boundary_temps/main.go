// V08: 内联边界临时槽（P0，covers L17/L11）。
// batch8 v08 条目：可内联小函数（指针参数 + 内部 GC 点）内联进调用方后，参数/
// 结果映射到调用方临时槽；noinline gcHelper 承载的 GC 落在"参数槽未完全写好 /
// 结果槽未写"的边界上。栈图把未写槽标活 → GC 扫到脏字（dirtyRec 铺垫的悬挂
// 指针）→ 崩溃；槽已写却不标活 → 对象被提前回收 → canary 失配。
//
// 形态：
//   a) x := tiny(tinyCtor(s), gcAndReturnNode(s))：第二参数求值内 GC——参数0
//      已写、参数1/结果槽未写（求值顺序边界）；
//   b) r := tinyCtor(s); gcHelper(); use(r)：内联分配结果跨 GC 活越
//      （live-across-call spill 槽）+ 取址导出强制栈槽变体（y09 手法）；
//   c) tiny(tinyCtor(a), tinyCtor(b)) 纯链式 + tinyChain（链式 ctor + 中间 GC，
//      整体可内联）；
//   d) tinyAgg([4]*node{...})：聚合字面量临时槽，元素构造中途 GC（元素用函数
//      调用填充）；
//   e) tinyGated：函数体内置 GC 点，内联后 GC 落在调用方帧的参数槽映射上；
//   f) tinyIface：接口临时槽（装箱后 GC 再读回）；
//   g) 同一调用点循环复用（同栈位反复，每轮顶部 GC）。
// 每个形态均有 //go:noinline 对照版本，同校验（结果一致）。
//
// 官方 Go 恒 PASS；崩溃（found bad pointer in Go heap / pointer to free
// object）= 编译器 bug（内联后临时槽未零化/栈图漏标）；FAIL canary = 确定性
// UAF（对象被提前回收/复用）。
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
	scenario = "v08_inline_boundary_temps"

	carrierN = 16 // dirtyRec/victimRec 帧的指针槽数（帧型一致）
	depthJit = 48 // 深度抖动：d = 3 + r%depthJit
	hotCalls = 4  // 同一调用点复用轮数

	fixedRoundsDefault = 60
)

// node：探针对象。canary 由 (seed,id) 决定，任何回收/复用/脏值扫描都会失配。
type node struct {
	id  int64
	v   int64
	pad [2]uint64
}

// nodeMagic 与 u01/x05/y01 一致：canary 由 (seed,id) 决定，任何回收/复用都会失配。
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

// gcAndReturnNode：参数求值内 GC 载体（第二参数求值/聚合元素构造的中途 GC）。
//
//go:noinline
func gcAndReturnNode(seed uint64, id int64) *node {
	gcHelper()
	return newNode(seed, id)
}

//go:noinline
func checkNode(n *node, seed uint64, wantID int64, phase string) {
	if n == nil {
		failf("phase=%s: nil *node want id=%d（临时槽漏标/UAF）", phase, wantID)
	}
	if n.id != wantID || n.v != nodeMagic(seed, n.id) {
		failf("phase=%s: canary mismatch id=%d want=%d v=%#x want=%#x（UAF/复用）",
			phase, n.id, wantID, n.v, nodeMagic(seed, wantID))
	}
	atomic.AddInt64(&gNodeChecks, 1)
	runtime.KeepAlive(n)
}

// ---------- 可内联小函数 + noinline 对照 ----------
// 每个可内联函数都配一个 //go:noinline 对照：同参数同校验，结果必须一致。
// 可内联版本内联后参数/结果映射到调用方临时槽；对照版本走 callee 参数区——
// 两条实现路径都覆盖（y09 形态 A 同款思路）。

func tiny(a, b *node) int64 { return a.v + b.v }

//go:noinline
func tinyN(a, b *node) int64 { return a.v + b.v }

func tinyIface(i any) int64 { return i.(*node).v }

//go:noinline
func tinyIfaceN(i any) int64 { return i.(*node).v }

func tinyAgg(n [4]*node) int64 { return n[0].v + n[1].v + n[2].v + n[3].v }

//go:noinline
func tinyAggN(n [4]*node) int64 { return n[0].v + n[1].v + n[2].v + n[3].v }

// tinyCtor：内联分配结果（&node{...} 逃逸到堆，但结果槽在调用方）。
func tinyCtor(seed uint64, id int64) *node { return newNode(seed, id) }

//go:noinline
func tinyCtorN(seed uint64, id int64) *node { return newNode(seed, id) }

// tinyChain：链式 ctor + 中间 GC。单个 noinline 调用 + 两个可内联调用——整体
// 可能被内联（内联后 gcHelper 落在调用方帧的链式临时槽边界：A 槽已写、B 槽
// 未构造）；不内联则覆盖自身帧的参数/结果槽。两种结果都命中内联边界临时槽路径。
func tinyChain(seed uint64, a, b int64) int64 {
	pa := tinyCtor(seed, a)
	gcHelper() // 中间 GC：A 槽已写、B 槽未构造
	return tiny(pa, tinyCtor(seed, b))
}

//go:noinline
func tinyChainN(seed uint64, a, b int64) int64 {
	pa := tinyCtorN(seed, a)
	gcHelper()
	return tinyN(pa, tinyCtorN(seed, b))
}

// tinyGated：函数体内置 GC 点（单个 noinline 调用 + 少量算术 → 可内联）。
// 内联后 gcHelper 落在调用方帧——参数槽映射的边界。
func tinyGated(a, b *node) int64 {
	gcHelper()
	return a.v + b.v
}

//go:noinline
func tinyGatedN(a, b *node) int64 {
	gcHelper()
	return a.v + b.v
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
// 落在旧 dirtyRec 帧的脏字上；depth 0 处调用 victimBody（其局部槽落在脏字上）。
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

// victimBody：全部内联边界形态（本帧落在旧 dirtyRec 帧的脏字上）。
//
//go:noinline
func victimBody(seed uint64, base int64) int64 {
	var sum int64

	// a) 第二参数求值内 GC：参数0槽已写、参数1槽与结果槽未写（求值顺序边界）。
	x := tiny(tinyCtor(seed, base), gcAndReturnNode(seed, base+1))
	gcHelper() // 结果槽已写、首读前窗口
	wantA := nodeMagic(seed, base) + nodeMagic(seed, base+1)
	if x != wantA {
		failf("phase=v08.a inline=%d want=%d（内联参数/结果槽损坏）", x, wantA)
	}
	// 对照：noinline 版本同校验（结果一致）。
	xN := tinyN(tinyCtorN(seed, base), gcAndReturnNode(seed, base+1))
	gcHelper()
	if xN != wantA {
		failf("phase=v08.a noinline=%d want=%d（对照失配）", xN, wantA)
	}
	sum += x + xN

	// b) 内联分配结果跨 GC 活越（live-across-call spill 槽）。
	rp := tinyCtor(seed, base+2)
	gcHelper()
	checkNode(rp, seed, base+2, "v08.b.inline-result")
	rpN := tinyCtorN(seed, base+2)
	gcHelper()
	checkNode(rpN, seed, base+2, "v08.b.noinline-result")
	sum += rp.v + rpN.v

	// b2) 取址导出：强制结果临时槽留在栈上（&rp2 存入不逃逸 chan），经导出
	// 指针跨 GC 读回（y09 手法）。
	ch := make(chan **node, 1)
	rp2 := tinyCtor(seed, base+3)
	pp := &rp2
	ch <- pp
	gcHelper() // 窗口：栈图必须覆盖 rp2 槽（经 chan 缓冲区的导出指针）
	got := <-ch
	checkNode(*got, seed, base+3, "v08.b2.exported-slot")
	runtime.KeepAlive(got)

	// c) 链式 ctor + 中间 GC：
	// c1) 显式语句形式（tinyCtor/tiny 全部内联进本帧）：A 槽已写、B 槽未构造
	//     的中间 GC 落在调用方帧——内联链式临时槽边界；
	// c2) tinyChain 包装形式（cost 193 超预算不内联，gcHelper 落在自身帧的
	//     参数/结果槽边界）+ noinline 对照 tinyChainN。
	wantC := nodeMagic(seed, base+4) + nodeMagic(seed, base+5)
	pa := tinyCtor(seed, base+4)
	gcHelper() // 中间 GC：A 槽已写、B 槽未构造（内联链式边界）
	ch0 := tiny(pa, tinyCtor(seed, base+5))
	if ch0 != wantC {
		failf("phase=v08.c chain-inline=%d want=%d（内联链式槽损坏）", ch0, wantC)
	}
	ch1 := tinyChain(seed, base+4, base+5)
	chN := tinyChainN(seed, base+4, base+5)
	if ch1 != wantC || chN != wantC {
		failf("phase=v08.c chain=%d chainN=%d want=%d（链式参数/结果槽损坏）", ch1, chN, wantC)
	}
	// 纯链式表达式（无中间 GC）：参数与结果临时槽一次成型。
	pc := tiny(tinyCtor(seed, base+6), tinyCtor(seed, base+7))
	gcHelper()
	pcN := tinyN(tinyCtorN(seed, base+6), tinyCtorN(seed, base+7))
	wantPC := nodeMagic(seed, base+6) + nodeMagic(seed, base+7)
	if pc != wantPC || pcN != wantPC {
		failf("phase=v08.c pure=%d pureN=%d want=%d（纯链式槽损坏）", pc, pcN, wantPC)
	}
	sum += ch0 + ch1 + pc

	// d) 内联聚合参数：聚合字面量临时槽，元素构造中途 GC（元素用函数调用填充）。
	ag := tinyAgg([4]*node{tinyCtor(seed, base+8), gcAndReturnNode(seed, base+9), tinyCtor(seed, base+10), tinyCtor(seed, base+11)})
	gcHelper() // 聚合槽已构造、结果槽已写
	agN := tinyAggN([4]*node{tinyCtorN(seed, base+8), gcAndReturnNode(seed, base+9), tinyCtorN(seed, base+10), tinyCtorN(seed, base+11)})
	wantD := nodeMagic(seed, base+8) + nodeMagic(seed, base+9) + nodeMagic(seed, base+10) + nodeMagic(seed, base+11)
	if ag != wantD || agN != wantD {
		failf("phase=v08.d agg=%d aggN=%d want=%d（聚合临时槽损坏）", ag, agN, wantD)
	}
	// 元素逐一 canary：构造另一份聚合字面量后逐元素校验。
	arr := [4]*node{tinyCtor(seed, base+8), gcAndReturnNode(seed, base+9), tinyCtor(seed, base+10), tinyCtor(seed, base+11)}
	gcHelper()
	for i, p := range arr {
		checkNode(p, seed, base+8+int64(i), "v08.d.elem")
	}
	sum += ag

	// e) 内置 GC 点的可内联函数（tinyGated）：内联后 GC 落在调用方帧参数槽映射上。
	ga := tinyCtor(seed, base+12)
	gb := tinyCtor(seed, base+13)
	gt := tinyGated(ga, gb)
	gtN := tinyGatedN(ga, gb)
	wantE := nodeMagic(seed, base+12) + nodeMagic(seed, base+13)
	if gt != wantE || gtN != wantE {
		failf("phase=v08.e gated=%d gatedN=%d want=%d", gt, gtN, wantE)
	}
	sum += gt

	// f) 接口临时槽：装箱后 GC，再经 tinyIface（可内联）读回。
	iv := any(tinyCtor(seed, base+14))
	gcHelper()
	si := tinyIface(iv)
	siN := tinyIfaceN(iv)
	if si != nodeMagic(seed, base+14) || siN != si {
		failf("phase=v08.f iface=%d ifaceN=%d want=%d", si, siN, nodeMagic(seed, base+14))
	}
	// 调用点直接装箱的接口临时槽。
	si2 := tinyIface(any(gcAndReturnNode(seed, base+15)))
	if si2 != nodeMagic(seed, base+15) {
		failf("phase=v08.f inline-iface=%d want=%d", si2, nodeMagic(seed, base+15))
	}
	sum += si + si2

	// g) 同一调用点循环复用：每轮顶部 GC（上轮临时槽已死，同栈位反复）。
	var last int64
	for i := int64(0); i < hotCalls; i++ {
		gcHelper()
		last = tiny(tinyCtor(seed, base+100+i*2), gcAndReturnNode(seed, base+101+i*2))
	}
	wantG := nodeMagic(seed, base+100+(hotCalls-1)*2) + nodeMagic(seed, base+101+(hotCalls-1)*2)
	if last != wantG {
		failf("phase=v08.g hot last=%d want=%d（复用槽损坏）", last, wantG)
	}
	sum += last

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
	base := w.base0 + r*100_000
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

	if sz := reflect.TypeOf(node{}).Size(); sz != 32 {
		failf("phase=preflight: node size=%d want=32（探针结构退化）", sz)
	}
	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds depth_jitter=%d hot_calls=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, depthJit, hotCalls)
	fmt.Printf("scenario=%s phase=preflight note=inline_boundary_temp_slots; shapes=arg2_gc,ctor_result,chain,agg_literal,gated_body,iface,hot_reuse; twins=noinline\n", scenario)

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
