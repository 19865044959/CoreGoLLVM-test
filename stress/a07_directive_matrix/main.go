// A07: 指令形态矩阵（P0，covers L17/L11，requires: [asm, amd64]）。
// 现有场景只用过 uintptrescapes/nocheckptr/noinline 三条指令；本场景把
// noescape/nosplit/nocheckptr/registerparams 四条指令形态 × GC 时机（调用前/中/后）
// 矩阵化。官方 Go 1.24.1 linux/amd64 实测四条全部可编译（见 scenario.md），
// //go:notinheap（runtime 内部专用）不在矩阵内。
//
//   - formNoescape：声明为 //go:noescape 的 asm 实现函数带指针参数（p 由汇编帧
//     args map 保活）；若 noescape 声明被错误信任（调用方不保活 + callee args map
//     漏标），参数对象在调用内被回收/复用 → finalizer 提前触发 = FAIL。kept/dropped
//     两个变体（dropped：调用后调用方即丢引用，调用期间对象只由 callee 帧保活）。
//   - formAsmControl：同 asm 实现但无 noescape 指令的对照。
//   - formGoControl：纯 Go 对照函数。
//   - formNosplit：//go:nosplit 浅链 ns0→ns1→ns2→ns3→nsLeaf（非 nosplit），
//     指针参数活跨链内 GC（nosplit 帧不插栈检查，栈图必须完整）；递归 nosplit
//     会触发链接器 infinite cycle/792B 超限——刻意不用递归。
//   - formNocheckptr：//go:nocheckptr 的 unsafe.Pointer→uintptr→内部偏移往返 +
//     往返间 GC + 字段读取校验（-race 的 checkptr 插桩被该指令关闭）。
//   - formRegparams：//go:registerparams 四指针参数 + 函数内 GC（寄存器参数/
//     假栈对象存活）。
//
// 每形态 × GC 时机（调用前 gcGate/调用内 GC/调用后 gcGate）；校验 canary +
// finalizer 不提前（premature 计数恒 0）；收尾 dropped-probe 健全性（失活对象的
// finalizer 最终必然执行）。
//
// 官方 Go 恒 PASS；崩溃 = 编译器 bug（指令处理/栈图错）；premature>0 = noescape 误处理 UAF。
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
	scenario = "a07_directive_matrix"

	helperConst = int64(0xA077) // helperA07 固定返回常数
	nsDepth     = 3             // nosplit 链深度（浅链，禁递归）
)

type formKind int64

const (
	formNoescape formKind = iota
	formAsmControl
	formGoControl
	formNosplit
	formNocheckptr
	formRegparams
	formCount
)

var formNames = [int(formCount)]string{
	"noescape", "asm_control", "go_control", "nosplit", "nocheckptr", "registerparams",
}

// probeObj ~1KB（避开 tiny 分配器）；asm 只读 id(0)/v(8) 两个字段。
type probeObj struct {
	id  int64
	v   int64
	pad [120]int64
}

// flag：finalizer 探针——对象在 released 前被终结 = 提前终结（premature）。
type flag struct {
	released  int32
	premature int32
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

var (
	gSeed      uint64
	gBeats     int64
	gGates     int64
	gGcChurn   int64
	gStarted   int64
	gFinish    int64
	gCalls     [int(formCount)]int64
	gPremature int64 // 恒 0：任何提前终结 = FAIL
	gFinals    int64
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

// ---------------------------------------------------------------- 探针

func newProbe(seed uint64, id int64) (*probeObj, *flag) {
	p := &probeObj{id: id, v: nodeMagic(seed, id)}
	p.pad[0] = id ^ 0x5A07
	f := &flag{}
	runtime.SetFinalizer(p, func(*probeObj) {
		atomic.AddInt64(&gFinals, 1)
		if atomic.LoadInt32(&f.released) == 0 {
			atomic.AddInt32(&f.premature, 1)
			atomic.AddInt64(&gPremature, 1)
		}
	})
	return p, f
}

func release(f *flag) { atomic.StoreInt32(&f.released, 1) }

func checkPremature(f *flag, form, variant string, seed uint64, id int64) {
	if atomic.LoadInt32(&f.premature) != 0 {
		failf("phase=a07.%s.%s seed=%d id=%d: 参数对象在调用期间被提前终结（finalizer premature，noescape/栈图漏标 → UAF）",
			form, variant, seed, id)
	}
}

//go:noinline
func checkProbe(p *probeObj, seed uint64, id int64, phase string) {
	if p == nil {
		failf("phase=%s: nil probe id=%d", phase, id)
	}
	if p.id != id || p.v != nodeMagic(seed, id) || p.pad[0] != id^0x5A07 {
		failf("phase=%s: probe canary 损坏 id=%d v=%#x want=%#x pad0=%#x want=%#x",
			phase, p.id, p.v, nodeMagic(seed, id), p.pad[0], id^0x5A07)
	}
	runtime.KeepAlive(p)
}

// ---------------------------------------------------------------- asm 实现（见 asm_amd64.s）

//go:noescape
func asmNoescapeProbe(p *probeObj, x int64) int64

func asmControlProbe(p *probeObj, x int64) int64

// helperA07：被 asm 调用——GC × 2 + 同尺寸批量分配（迫使复用被误回收的槽）+ 返回常数。
//
//go:noinline
func helperA07() int64 {
	runtime.GC()
	for i := 0; i < 48; i++ {
		_ = &probeObj{id: 0xD077, v: int64(i)}
	}
	runtime.GC()
	return helperConst
}

// ---------------------------------------------------------------- 形态驱动（× GC 时机）

// kept 变体：调用前 gcGate + 调用内 GC + 调用后 gcGate + 内容校验。
//
//go:noinline
func noescapeKept(seed uint64, id, x int64) {
	p, f := newProbe(seed, id)
	gcGate() // GC 时机：调用前
	r := asmNoescapeProbe(p, x)
	gcGate() // GC 时机：调用后
	if want := helperConst + id + nodeMagic(seed, id) + x; r != want {
		failf("phase=a07.noescape.kept seed=%d id=%d: 返回值=%d want=%d（调用内读错）", seed, id, r, want)
	}
	checkProbe(p, seed, id, "a07.noescape.kept")
	checkPremature(f, "noescape", "kept", seed, id)
	release(f)
}

// dropped 变体：调用后调用方即丢引用——调用期间对象只由 callee 帧 args map 保活；
// 调用后不读对象内容（可能已失活），只信返回值 + premature 标志。
//
//go:noinline
func noescapeDropped(seed uint64, id, x int64) {
	p, f := newProbe(seed, id)
	r := asmNoescapeProbe(p, x) // p 调用后即死
	if want := helperConst + id + nodeMagic(seed, id) + x; r != want {
		failf("phase=a07.noescape.dropped seed=%d id=%d: 返回值=%d want=%d（noescape 误处理）", seed, id, r, want)
	}
	checkPremature(f, "noescape", "dropped", seed, id)
	release(f)
}

//go:noinline
func asmControlKept(seed uint64, id, x int64) {
	p, f := newProbe(seed, id)
	gcGate()
	r := asmControlProbe(p, x)
	gcGate()
	if want := helperConst + id + nodeMagic(seed, id) + x; r != want {
		failf("phase=a07.asm_control.kept seed=%d id=%d: 返回值=%d want=%d", seed, id, r, want)
	}
	checkProbe(p, seed, id, "a07.asm_control.kept")
	checkPremature(f, "asm_control", "kept", seed, id)
	release(f)
}

//go:noinline
func asmControlDropped(seed uint64, id, x int64) {
	p, f := newProbe(seed, id)
	r := asmControlProbe(p, x)
	if want := helperConst + id + nodeMagic(seed, id) + x; r != want {
		failf("phase=a07.asm_control.dropped seed=%d id=%d: 返回值=%d want=%d", seed, id, r, want)
	}
	checkPremature(f, "asm_control", "dropped", seed, id)
	release(f)
}

// goProbe：纯 Go 对照（函数内 GC + 指针参数）。
//
//go:noinline
func goProbe(p *probeObj, x int64) int64 {
	gcGate()
	return p.id + p.v + x
}

//go:noinline
func goKept(seed uint64, id, x int64) {
	p, f := newProbe(seed, id)
	gcGate()
	r := goProbe(p, x)
	gcGate()
	if want := id + nodeMagic(seed, id) + x; r != want {
		failf("phase=a07.go_control.kept seed=%d id=%d: 返回值=%d want=%d", seed, id, r, want)
	}
	checkProbe(p, seed, id, "a07.go_control.kept")
	checkPremature(f, "go_control", "kept", seed, id)
	release(f)
}

//go:noinline
func goDropped(seed uint64, id, x int64) {
	p, f := newProbe(seed, id)
	r := goProbe(p, x)
	if want := id + nodeMagic(seed, id) + x; r != want {
		failf("phase=a07.go_control.dropped seed=%d id=%d: 返回值=%d want=%d", seed, id, r, want)
	}
	checkPremature(f, "go_control", "dropped", seed, id)
	release(f)
}

// ---------------------------------------------------------------- nosplit 浅链

// ns0..ns3：//go:nosplit 浅链（递归 nosplit 会触发链接器 infinite cycle/792B 超限，
// 刻意用互不相同的符号）；nsLeaf 非 nosplit（链在此截断，GC 在链内发生）。
// 链上每层持有 *probeObj 参数并读 p.v；期望结果 = p.id + 3×p.v。

//go:nosplit
//go:noinline
func ns0(p *probeObj, d int) int64 {
	if d == 0 {
		return nsLeaf(p)
	}
	return ns1(p, d-1) + p.v
}

//go:nosplit
//go:noinline
func ns1(p *probeObj, d int) int64 {
	if d == 0 {
		return nsLeaf(p)
	}
	return ns2(p, d-1) + p.v
}

//go:nosplit
//go:noinline
func ns2(p *probeObj, d int) int64 {
	gcGate() // 链内 GC：p 只由 nosplit 帧持有
	if d == 0 {
		return nsLeaf(p)
	}
	return ns3(p, d-1) + p.v
}

//go:nosplit
//go:noinline
func ns3(p *probeObj, d int) int64 {
	if d == 0 {
		return nsLeaf(p)
	}
	return nsLeaf(p) + p.v
}

//go:noinline
func nsLeaf(p *probeObj) int64 {
	gcGate()
	return p.id
}

//go:noinline
func nsKept(seed uint64, id int64) {
	p, f := newProbe(seed, id)
	gcGate()
	r := ns0(p, nsDepth)
	gcGate()
	if want := id + 3*nodeMagic(seed, id); r != want {
		failf("phase=a07.nosplit.kept seed=%d id=%d: 链结果=%d want=%d", seed, id, r, want)
	}
	checkProbe(p, seed, id, "a07.nosplit.kept")
	checkPremature(f, "nosplit", "kept", seed, id)
	release(f)
}

//go:noinline
func nsDropped(seed uint64, id int64) {
	p, f := newProbe(seed, id)
	r := ns0(p, nsDepth) // p 调用后即死：链内 GC 时对象只由 nosplit 帧保活
	if want := id + 3*nodeMagic(seed, id); r != want {
		failf("phase=a07.nosplit.dropped seed=%d id=%d: 链结果=%d want=%d", seed, id, r, want)
	}
	checkPremature(f, "nosplit", "dropped", seed, id)
	release(f)
}

// ---------------------------------------------------------------- nocheckptr unsafe 往返

// ckRoundtrip：unsafe.Pointer→uintptr→内部偏移→指针往返 + 往返间 GC + 字段读取。
// //go:nocheckptr 关闭 -race 的 checkptr 插桩（本场景测运行时 GC 扫描而非 checkptr）。
//
//go:nocheckptr
//go:noinline
func ckRoundtrip(p *probeObj, off uintptr) int64 {
	u := uintptr(unsafe.Pointer(p)) + off
	gcGate() // unsafe 往返间 GC
	q := (*int64)(unsafe.Pointer(u))
	w := *q
	return w + p.id + p.v
}

//go:noinline
func ckOff(seed uint64, id int64, off uintptr) {
	p, f := newProbe(seed, id)
	gcGate()
	r := ckRoundtrip(p, off)
	gcGate()
	var want int64
	switch off {
	case 8: // v 字段
		want = 2*nodeMagic(seed, id) + id
	case 16: // pad[0] 内部指针
		want = (id ^ 0x5A07) + id + nodeMagic(seed, id)
	default:
		failf("phase=a07.nocheckptr seed=%d id=%d: 未知偏移 %d", seed, id, off)
	}
	if r != want {
		failf("phase=a07.nocheckptr seed=%d id=%d off=%d: 往返结果=%d want=%d", seed, id, off, r, want)
	}
	checkProbe(p, seed, id, "a07.nocheckptr")
	checkPremature(f, "nocheckptr", "rt", seed, id)
	release(f)
}

// ---------------------------------------------------------------- registerparams

// rpProbe：//go:registerparams 四指针参数 + 函数内 GC（参数在寄存器/假栈对象中）。
//
//go:registerparams
//go:noinline
func rpProbe(a, b, c, d *probeObj, x int64) int64 {
	gcGate()
	return a.id + b.v + c.id + d.v + x
}

//go:noinline
func rpKept(seed uint64, id int64) {
	pa, fa := newProbe(seed, id)
	pb, fb := newProbe(seed, id+1)
	pc, fc := newProbe(seed, id+2)
	pd, fd := newProbe(seed, id+3)
	gcGate()
	r := rpProbe(pa, pb, pc, pd, 7)
	gcGate()
	if want := id + nodeMagic(seed, id+1) + (id + 2) + nodeMagic(seed, id+3) + 7; r != want {
		failf("phase=a07.registerparams.kept seed=%d id=%d: 结果=%d want=%d", seed, id, r, want)
	}
	checkProbe(pa, seed, id, "a07.registerparams.kept.a")
	checkProbe(pb, seed, id+1, "a07.registerparams.kept.b")
	checkProbe(pc, seed, id+2, "a07.registerparams.kept.c")
	checkProbe(pd, seed, id+3, "a07.registerparams.kept.d")
	checkPremature(fa, "registerparams", "kept.a", seed, id)
	checkPremature(fb, "registerparams", "kept.b", seed, id+1)
	checkPremature(fc, "registerparams", "kept.c", seed, id+2)
	checkPremature(fd, "registerparams", "kept.d", seed, id+3)
	release(fa)
	release(fb)
	release(fc)
	release(fd)
}

//go:noinline
func rpDropped(seed uint64, id int64) {
	pa, fa := newProbe(seed, id+10)
	pb, fb := newProbe(seed, id+11)
	pc, fc := newProbe(seed, id+12)
	pd, fd := newProbe(seed, id+13)
	r := rpProbe(pa, pb, pc, pd, 9) // 调用后四对象即死
	if want := (id + 10) + nodeMagic(seed, id+11) + (id + 12) + nodeMagic(seed, id+13) + 9; r != want {
		failf("phase=a07.registerparams.dropped seed=%d id=%d: 结果=%d want=%d", seed, id, r, want)
	}
	checkPremature(fa, "registerparams", "dropped.a", seed, id+10)
	checkPremature(fb, "registerparams", "dropped.b", seed, id+11)
	checkPremature(fc, "registerparams", "dropped.c", seed, id+12)
	checkPremature(fd, "registerparams", "dropped.d", seed, id+13)
	release(fa)
	release(fb)
	release(fc)
	release(fd)
}

// ---------------------------------------------------------------- finalizer 健全性

// finalizerSanity：证明终结器机制实际运行——已失活且不 release 的探针最终必然执行
// （正向健全性检查；20s 仅为失败上限）。
func finalizerSanity(seed uint64) {
	const n = 4
	flags := make([]*flag, n)
	for i := range flags {
		_, f := newProbe(seed, int64(0xF000+i))
		flags[i] = f // 不 release：对象失活 → finalizer 必须执行
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		done := 0
		for _, f := range flags {
			if atomic.LoadInt32(&f.premature) != 0 {
				done++
			}
		}
		if done == n {
			return
		}
		if time.Now().After(deadline) {
			failf("phase=final: 已失活 probe 的 finalizer 未在 20s 内执行（终结器机制失效/饥饿）")
		}
		runtime.GC()
		atomic.AddInt64(&gGcChurn, 1)
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
}

// ---------------------------------------------------------------- worker

type worker struct {
	id     int64
	seed   uint64
	nextID int64
	rounds int64
}

func (w *worker) round(r int64) {
	id := w.nextID
	w.nextID += 16
	noescapeKept(w.seed, id, 1)
	noescapeDropped(w.seed, id+1, 2)
	asmControlKept(w.seed, id+2, 3)
	asmControlDropped(w.seed, id+3, 4)
	goKept(w.seed, id+4, 5)
	goDropped(w.seed, id+5, 6)
	nsKept(w.seed, id+6)
	nsDropped(w.seed, id+7)
	ckOff(w.seed, id+8, 8)
	ckOff(w.seed, id+9, 16)
	rpKept(w.seed, id+10)
	rpDropped(w.seed, id+14)
	for f := formNoescape; f < formCount; f++ {
		atomic.AddInt64(&gCalls[f], 2) // 每形态每轮 2 次调用
	}
	w.rounds++
	atomic.AddInt64(&gBeats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&gStarted, 1)
	defer atomic.AddInt64(&gFinish, 1)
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
	workers := envInt("STRESS_WORKERS", 4, 1, 8)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 20, 1, 1000000))
	gSeed = seed

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds directives=noescape,nosplit,nocheckptr,registerparams forms=%v probe_size=%d ns_depth=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, formNames[:], unsafe.Sizeof(probeObj{}), nsDepth)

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
			id:     int64(i),
			seed:   seed*1_000_003 + uint64(i+1)*7919,
			nextID: int64(i)*1_000_000_000 + 1_000_000,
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
	if s, f := atomic.LoadInt64(&gStarted), atomic.LoadInt64(&gFinish); s != int64(workers) || f != s {
		failf("phase=final: workers started=%d finished=%d want=%d", s, f, workers)
	}
	for f := formNoescape; f < formCount; f++ {
		if got := atomic.LoadInt64(&gCalls[f]); got != rounds*2 {
			failf("phase=final form=%s: 调用=%d want=%d", formNames[f], got, rounds*2)
		}
	}
	if p := atomic.LoadInt64(&gPremature); p != 0 {
		failf("phase=final: premature finalizer=%d（必须恒 0：参数对象在调用期间被回收 = 指令/栈图误处理）", p)
	}

	finalizerSanity(seed)

	runtime.GC()
	runtime.GC()
	ng := waitBaseline(baseGoroutines, 6, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final: goroutines baseline=%d after=%d: goroutine 泄漏", baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d gates=%d gc_churn=%d calls=%v premature=0 finals=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d\n",
		rounds, atomic.LoadInt64(&gGates), atomic.LoadInt64(&gGcChurn),
		gCalls[:], atomic.LoadInt64(&gFinals),
		m.NumGC, m.HeapAlloc, m.HeapObjects, baseGoroutines, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
