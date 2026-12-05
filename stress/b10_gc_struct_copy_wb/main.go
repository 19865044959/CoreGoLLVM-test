// B10: 整 struct 拷贝漏写屏障（P0）。
//
// go#71228（1.22/1.23 backport 71229/71230）：`_ = *dst`（提前 nil check）后 `*dst = *sp`
// 的整结构拷贝（栈→堆）编译器漏插 dst.ptr 槽的写屏障 → 老对象持年轻指针无屏障 → 年轻
// 对象被回收（zombie report，"found pointer to free object"，GOMAXPROCS=2 约 5% 复现）。
//
// 本场景四变体：
//
//	a) dst 为已晋升老对象、src 为年轻对象（漏屏障 → 老对象扫不到年轻对象 → 被回收）；
//	b) 拷贝在 noinline 函数内、GC 在调用前后；
//	c) src/dst 是 []bigS 元素（元素级整拷，typedmemmove 面——区别于 y07 的 copy/append 内建）；
//	d) 拷贝后把 dst 挂到全局再 GC。
//
// 校验：拷贝后 dst 字段 == src（身份/canary）；GC 后仍一致（年轻 T 只经 dst 可达——
// 漏屏障即被回收 → canary 失配或 zombie 崩溃 = 命中）；window（gccheckmark）下 zombie 检查。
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
	scenario = "b10_gc_struct_copy_wb"

	allocA   = 100 // 每 worker 年轻 T 轮转槽数（71228 的 allocbuf）
	copyReps = 64  // 每轮 smallS 整拷次数
	elemReps = 32  // 每轮 bigS 元素级整拷次数
	slabN    = 128 // bigS slab 元素数
	maxWork  = 32
)

// T：512B canary 对象（64 字：id/v + 62 指针槽，对齐 71228 的 512B T）。
type T struct {
	id int64
	v  int64
	x  [62]*byte
}

// smallS：3 指针槽小 struct——整拷走编译期逐字段拷贝路径（71228 的漏屏障面）。
type smallS struct {
	a, b string
	ptr  *T
}

// bigS：多指针字段大 struct——整拷走 typedmemmove 面。
type bigS struct {
	a, b           string
	p0, p1, p2, p3 *T
	s0             []*T
	m0             map[int]*T
	i0             interface{}
	q0, q1, q2     *T
	pad            [2]uint64
}

func tMagic(seed uint64, id int64) int64 {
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

func newT(seed uint64, id int64, blob []byte) *T {
	t := &T{id: id, v: tMagic(seed, id)}
	if len(blob) > 1 {
		t.x[0] = &blob[0]
		t.x[1] = &blob[1]
	}
	return t
}

var (
	gWbStore atomic.Pointer[byte] // 简单写屏障路径（71228 的 `g = nil`，原子化保证 -race 干净）

	gDsts [maxWork]*smallS // 变体 d：拷贝后挂全局（每 worker 独占槽）
	gBigs [maxWork]*bigS

	beats           int64
	gcCycles        int64
	checks          int64
	copies          int64
	elemCopies      int64
	anchorFinalized int64
	workersStarted  int64
	workersDone     int64
	gSeed           uint64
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

func checkT(t *T, seed uint64, phase string, r, i int64, where string) {
	if t == nil {
		failf("phase=%s round=%d seed=%d i=%d %s: nil *T (漏写屏障/UAF)", phase, r, seed, i, where)
	}
	if t.v != tMagic(seed, t.id) {
		failf("phase=%s round=%d seed=%d i=%d %s: T canary mismatch id=%d v=%#x want=%#x (漏写屏障/UAF)",
			phase, r, seed, i, where, t.id, t.v, tMagic(seed, t.id))
	}
	if t.x[0] == nil || t.x[1] == nil || *t.x[0] != byte(seed) || *t.x[1] != byte(seed+1) {
		failf("phase=%s round=%d seed=%d i=%d %s: T blob 指针损坏", phase, r, seed, i, where)
	}
	atomic.AddInt64(&checks, 1)
}

func checkSmallDst(dst *smallS, wantID int64, wantA, wantB string, seed uint64, phase string, r, i int64) {
	if dst == nil {
		failf("phase=%s round=%d seed=%d i=%d: nil *smallS (dst 被回收)", phase, r, seed, i)
	}
	if dst.a != wantA || dst.b != wantB {
		failf("phase=%s round=%d seed=%d i=%d: dst strings (%q,%q) want (%q,%q) (整拷漏字段)",
			phase, r, seed, i, dst.a, dst.b, wantA, wantB)
	}
	if dst.ptr == nil {
		failf("phase=%s round=%d seed=%d i=%d: dst.ptr nil (young 被回收/漏写屏障)", phase, r, seed, i)
	}
	if dst.ptr.id != wantID {
		failf("phase=%s round=%d seed=%d i=%d: dst.ptr.id=%d want=%d (指向复用对象/UAF)",
			phase, r, seed, i, dst.ptr.id, wantID)
	}
	checkT(dst.ptr, seed, phase, r, i, "dst.ptr")
}

// bigExpect：bigS 期望值（只记 id 不记指针——校验时不得经其他路径保活 young T）。
type bigExpect struct {
	a, b           string
	p0, p1, p2, p3 int64
	q0, q1, q2     int64
	s0             [2]int64
	m0             [2]int64
	i0             int64
}

func checkBigElem(e *bigS, exp bigExpect, seed uint64, phase string, r, i int64) {
	if e == nil {
		failf("phase=%s round=%d seed=%d i=%d: nil *bigS", phase, r, seed, i)
	}
	if e.a != exp.a || e.b != exp.b {
		failf("phase=%s round=%d seed=%d i=%d: big strings (%q,%q) want (%q,%q)", phase, r, seed, i, e.a, e.b, exp.a, exp.b)
	}
	fields := []struct {
		t    *T
		want int64
		name string
	}{
		{e.p0, exp.p0, "p0"}, {e.p1, exp.p1, "p1"}, {e.p2, exp.p2, "p2"}, {e.p3, exp.p3, "p3"},
		{e.q0, exp.q0, "q0"}, {e.q1, exp.q1, "q1"}, {e.q2, exp.q2, "q2"},
	}
	for _, f := range fields {
		if f.t == nil {
			failf("phase=%s round=%d seed=%d i=%d: big.%s nil (young 被回收/漏写屏障)", phase, r, seed, i, f.name)
		}
		if f.t.id != f.want {
			failf("phase=%s round=%d seed=%d i=%d: big.%s id=%d want=%d (错字段/UAF)", phase, r, seed, i, f.name, f.t.id, f.want)
		}
		checkT(f.t, seed, phase, r, i, "big."+f.name)
	}
	if len(e.s0) != 2 {
		failf("phase=%s round=%d seed=%d i=%d: big.s0 len=%d want=2", phase, r, seed, i, len(e.s0))
	}
	for k := 0; k < 2; k++ {
		if e.s0[k] == nil {
			failf("phase=%s round=%d seed=%d i=%d: big.s0[%d] nil", phase, r, seed, i, k)
		}
		if e.s0[k].id != exp.s0[k] {
			failf("phase=%s round=%d seed=%d i=%d: big.s0[%d] id=%d want=%d", phase, r, seed, i, k, e.s0[k].id, exp.s0[k])
		}
		checkT(e.s0[k], seed, phase, r, i, "big.s0")
	}
	if len(e.m0) != 2 {
		failf("phase=%s round=%d seed=%d i=%d: big.m0 len=%d want=2", phase, r, seed, i, len(e.m0))
	}
	for k := 0; k < 2; k++ {
		mt := e.m0[k]
		if mt == nil {
			failf("phase=%s round=%d seed=%d i=%d: big.m0[%d] nil", phase, r, seed, i, k)
		}
		if mt.id != exp.m0[k] {
			failf("phase=%s round=%d seed=%d i=%d: big.m0[%d] id=%d want=%d", phase, r, seed, i, k, mt.id, exp.m0[k])
		}
		checkT(mt, seed, phase, r, i, "big.m0")
	}
	ib, ok := e.i0.(*T)
	if !ok {
		failf("phase=%s round=%d seed=%d i=%d: big.i0 type %T", phase, r, seed, i, e.i0)
	}
	if ib.id != exp.i0 {
		failf("phase=%s round=%d seed=%d i=%d: big.i0 id=%d want=%d", phase, r, seed, i, ib.id, exp.i0)
	}
	checkT(ib, seed, phase, r, i, "big.i0")
}

// copySmall：71228 复刻——提前 nil check + 整结构拷贝（栈→堆）。
//
//go:noinline
func copySmall(dst, src *smallS) {
	_ = *dst // 提前 nil check（71228 形态）
	var s smallS
	sp := &s
	gWbStore.Store(nil) // 简单写屏障路径（71228 的 `g = nil`；原子化保证 -race 干净）
	sp.ptr = src.ptr
	sp.a = src.a
	sp.b = src.b
	*dst = *sp // 整结构拷贝——dst.ptr 必须挂写屏障
}

// copyIntoDst：变体 b——拷贝在 noinline 函数内；src 随帧返回而死。
//
//go:noinline
func copyIntoDst(dst *smallS, young *T, a, b string) {
	src := &smallS{a: a, b: b, ptr: young}
	copySmall(dst, src)
	// src 随本帧返回而死；young 唯一引用已入 dst.ptr（依赖写屏障）
}

// copyBigElem：变体 c——元素级整拷（多指针大 struct → typedmemmove 面）。
//
//go:noinline
func copyBigElem(dst, src *bigS) {
	_ = *dst
	*dst = *src // 元素级整拷——全部指针槽必须挂写屏障（typedmemmove 面）
}

func anchorFinalizerCB(a *smallS) {
	atomic.AddInt64(&anchorFinalized, 1)
}

type worker struct {
	id      int
	seed    uint64
	rounds  int64
	dst     *smallS    // 已晋升老对象（smallS 整拷目标）
	slab    []bigS     // 已晋升老 slab（bigS 元素整拷面）
	buf     [allocA]*T // 年轻 T 轮转槽（71228 的 allocbuf）
	blob    []byte     // T 内部指针目标（私有，不可变）
	anchor  *smallS    // 晋升锚（finalizer：可达被终结 = FAIL）
	nextT   int64      // T id 序列
	lastJID int64      // 最后一拷的 young id（全局复核用）
	lastA   string
	lastB   string
	lastDI  int       // 最后一拷的 bigS 目标元素
	lastExp bigExpect // 最后一拷的 bigS 期望
}

func (w *worker) nextTID() int64 {
	id := int64(w.id)*100_000_000_000 + w.nextT
	w.nextT++
	return id
}

// writeYoungElem：给 slab[si] 填全新年轻字段，返回期望 id 集。
func (w *worker) writeYoungElem(e *bigS, seed uint64, r, i int64) bigExpect {
	exp := bigExpect{
		a:  strconv.FormatInt(r*3+i, 36) + "-a",
		b:  strconv.FormatInt(r*3+i+1, 36) + "-b",
		p0: w.nextTID(), p1: w.nextTID(), p2: w.nextTID(), p3: w.nextTID(),
		q0: w.nextTID(), q1: w.nextTID(), q2: w.nextTID(),
		s0: [2]int64{w.nextTID(), w.nextTID()},
		m0: [2]int64{w.nextTID(), w.nextTID()},
		i0: w.nextTID(),
	}
	e.a = exp.a
	e.b = exp.b
	e.p0 = newT(seed, exp.p0, w.blob)
	e.p1 = newT(seed, exp.p1, w.blob)
	e.p2 = newT(seed, exp.p2, w.blob)
	e.p3 = newT(seed, exp.p3, w.blob)
	e.q0 = newT(seed, exp.q0, w.blob)
	e.q1 = newT(seed, exp.q1, w.blob)
	e.q2 = newT(seed, exp.q2, w.blob)
	e.s0 = []*T{newT(seed, exp.s0[0], w.blob), newT(seed, exp.s0[1], w.blob)}
	e.m0 = map[int]*T{0: newT(seed, exp.m0[0], w.blob), 1: newT(seed, exp.m0[1], w.blob)}
	e.i0 = newT(seed, exp.i0, w.blob)
	return exp
}

// clobberElem：清掉源元素全部指针字段——young T 此后只经拷贝目标元素可达。
func (w *worker) clobberElem(e *bigS) {
	e.a, e.b = "", ""
	e.p0, e.p1, e.p2, e.p3 = nil, nil, nil, nil
	e.s0 = nil
	e.m0 = nil
	e.i0 = nil
	e.q0, e.q1, e.q2 = nil, nil, nil
}

// build：构造老年代（smallS dst + bigS slab + anchor），两轮 GC 晋升。
func (w *worker) build() {
	w.blob = make([]byte, 16)
	for i := range w.blob {
		w.blob[i] = byte(w.seed) + byte(i)
	}
	w.dst = &smallS{a: "old-a", b: "old-b", ptr: newT(w.seed, w.nextTID(), w.blob)}
	w.slab = make([]bigS, slabN)
	for i := range w.slab {
		exp := w.writeYoungElem(&w.slab[i], w.seed, -1, int64(i))
		if i == 0 {
			w.lastExp = exp
		}
	}
	w.anchor = &smallS{a: "anchor", b: "anchor", ptr: newT(w.seed, w.nextTID(), w.blob)}
	runtime.SetFinalizer(w.anchor, anchorFinalizerCB)
	for j := range w.buf {
		w.buf[j] = newT(w.seed, w.nextTID(), w.blob)
	}
	// 终态复核的初始期望（0 轮也成立，避免秒数极短时的假失败）。
	w.lastJID = w.dst.ptr.id
	w.lastA, w.lastB = "old-a", "old-b"
	w.lastDI = 0
	gDsts[w.id] = w.dst
	gBigs[w.id] = &w.slab[0]
	runtime.GC()
	runtime.GC() // 两轮晋升老年代
}

func (w *worker) round(r int64) {
	seed := w.seed

	// 变体 a/b：dst 老对象 ← src 年轻对象；拷贝在 noinline 内，GC 在调用前后。
	for i := 0; i < copyReps; i++ {
		j := (int(r)*7 + i) % allocA
		young := w.buf[j]
		w.buf[j] = nil // young 唯一引用进入下方 src
		jid := young.id
		sa := strconv.FormatInt(r*1000+int64(i), 36)
		sb := strconv.FormatInt(r*1000+int64(i)+1, 36)
		runtime.GC() // 拷贝前 GC（dst 老对象稳定）
		copyIntoDst(w.dst, young, sa, sb)
		runtime.GC() // young 只经 dst.ptr 可达（若写屏障正确）
		checkSmallDst(w.dst, jid, sa, sb, seed, "post.copy", r, int64(i))
		w.buf[j] = newT(seed, w.nextTID(), w.blob) // 新年轻 T 补位（71228 轮转）
		atomic.AddInt64(&copies, 1)
		w.lastJID = jid
		w.lastA, w.lastB = sa, sb
	}

	// 变体 d：拷贝后把 dst 挂到全局再 GC。
	gDsts[w.id] = w.dst
	runtime.GC()
	checkSmallDst(gDsts[w.id], w.lastJID, w.lastA, w.lastB, seed, "global.small", r, -1)

	// 变体 c：src/dst 是 []bigS 元素（元素级整拷，typedmemmove 面）。
	for i := 0; i < elemReps; i++ {
		si := (int(r)*5 + i*2) % slabN
		di := (si + slabN/2) % slabN // 目标老元素（与源错开）
		exp := w.writeYoungElem(&w.slab[si], seed, r, int64(i))
		runtime.GC() // 年轻字段只经 slab[si] 可达
		copyBigElem(&w.slab[di], &w.slab[si])
		if !reflect.DeepEqual(&w.slab[di], &w.slab[si]) {
			failf("phase=slab.elem round=%d seed=%d i=%d: element copy deep-equal failed (整拷漏字段)",
				r, seed, i)
		}
		w.clobberElem(&w.slab[si]) // 源元素引用清掉——young 只经 di 元素可达
		runtime.GC()
		checkBigElem(&w.slab[di], exp, seed, "slab.elem", r, int64(i))
		atomic.AddInt64(&elemCopies, 1)
		w.lastDI = di
		w.lastExp = exp
	}

	// 变体 d：bigS 元素挂全局再 GC。
	gBigs[w.id] = &w.slab[w.lastDI]
	runtime.GC()
	checkBigElem(gBigs[w.id], w.lastExp, seed, "global.big", r, -1)

	// 晋升锚：可达老对象被终结 = FAIL（锚内含 T 指针）。
	if atomic.LoadInt64(&anchorFinalized) != 0 {
		failf("phase=anchor round=%d seed=%d worker=%d: reachable anchor was finalized", r, seed, w.id)
	}
	_ = w.anchor.a // 锚字段保持活性引用

	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&workersStarted, 1)
	defer atomic.AddInt64(&workersDone, 1)

	w.build()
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

// gcChurn：持续分配小垃圾 + 连续 runtime.GC()（拷贝窗口之外再叠加 GC 压力）。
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

	// preflight：struct 形状自检（防场景自身退化）。
	if n := reflect.TypeOf((*smallS)(nil)).Elem().NumField(); n != 3 {
		failf("phase=preflight seed=%d: smallS fields=%d want=3", seed, n)
	}
	if n := reflect.TypeOf((*bigS)(nil)).Elem().NumField(); n != 13 {
		failf("phase=preflight seed=%d: bigS fields=%d want=13", seed, n)
	}
	if sz := int(reflect.TypeOf((*T)(nil)).Elem().Size()); sz != 512 {
		failf("phase=preflight seed=%d: T size=%d want=512", seed, sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds copies=%d elem=%d slab=%d allocbuf=%d tsize=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		copyReps, elemReps, slabN, allocA, int(reflect.TypeOf((*T)(nil)).Elem().Size()))

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)

	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: i, seed: seed*1_000_003 + uint64(i+1)*7919}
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

	// 终态：final GC 后经全局槽/worker 字段复核。
	runtime.GC()
	for _, w := range ws {
		checkSmallDst(gDsts[w.id], w.lastJID, w.lastA, w.lastB, w.seed, "final.global", -1, -1)
		checkBigElem(gBigs[w.id], w.lastExp, w.seed, "final.global", -1, -1)
		checkSmallDst(w.dst, w.lastJID, w.lastA, w.lastB, w.seed, "final.dst", -1, -1)
		checkBigElem(&w.slab[w.lastDI], w.lastExp, w.seed, "final.elem", -1, -1)
		if w.anchor == nil || w.anchor.a != "anchor" || w.anchor.ptr == nil {
			failf("phase=final seed=%d worker=%d: anchor broken", seed, w.id)
		}
	}
	if atomic.LoadInt64(&anchorFinalized) != 0 {
		failf("phase=final seed=%d: reachable anchor was finalized (count=%d)", seed, atomic.LoadInt64(&anchorFinalized))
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
		if want := int64(copyReps) * fixed * int64(workers); atomic.LoadInt64(&copies) != want {
			failf("phase=final seed=%d: copies=%d want=%d", seed, atomic.LoadInt64(&copies), want)
		}
		if want := int64(elemReps) * fixed * int64(workers); atomic.LoadInt64(&elemCopies) != want {
			failf("phase=final seed=%d: elem copies=%d want=%d", seed, atomic.LoadInt64(&elemCopies), want)
		}
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d copies=%d elem_copies=%d canary_checks=%d anchor_finalized=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, atomic.LoadInt64(&copies), atomic.LoadInt64(&elemCopies), atomic.LoadInt64(&checks),
		atomic.LoadInt64(&anchorFinalized), atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
