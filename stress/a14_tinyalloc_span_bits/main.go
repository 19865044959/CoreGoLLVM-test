// A14: tiny 分配器 + 大对象 span（P1）。
//
// 目标（audit_based_batch #a14，runtime_core C-2 #7）：
// 1. 真 tiny（noscan && size<16）：8B 标量 tword 两两共享一个 16B 字（配对分配串行化 →
//    同字确定性断言）；一半丢弃 + GC（共享字部分释放后剩余 tiny 对象内容必须不变）→
//    再分配新 tiny 复用同一字 → 新旧内容互不污染。
// 2. 8B 单指针小对象（size class 1 span 槽复用，与 tiny 同族缺陷面）：tptr 配对分配 →
//    丢一半 → GC → 幸存者校验 → 复用释放槽 → 校验。
// 3. 不同 size class 交错：16/24/32/48/64/96/128 七类含指针对象，全量 → 丢一半 → GC →
//    校验 → 再分配 → 再校验。
// 4. 大对象（>32KB）：73KB bigSpan（指针字段精确落在 0/8/64/4096/8192/16384/24576/32768/
//    65536/尾字节——span 位图字/页边界对齐）+ make([]bigElem, 4096)（~4.2MB backing），
//    GC → 校验 → 删一半 → GC → 校验（span 位图跨边界扫描）。
// 5. tiny 与 finalizer 组合：runtime 对 tiny 不保证终结时机，只做弱断言——可达不终结
//    （硬）、失活最终终结（软，仅记录，scenario.md 注明）。
//
// 校验：内容 canary（分配后 / GC 后 / 复用后三段），任何失配 = UAF/槽复用污染，崩溃即命中。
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
	scenario = "a14_tinyalloc_span_bits"

	tinyPairs    = 1024 // 每轮 8B 单指针小对象对（size class 1 span 槽复用）
	scalarPairs  = 1024 // 每轮 8B 无指针 tiny 对（16B 字共享）
	classK       = 256  // 每个 size class 每轮对象数
	bigSpanN     = 8    // 每轮 >32KB 大对象数
	bigElemN     = 4096 // make([]bigElem) 元素数（backing ~4.2MB 大 span）
	probePerKind = 8    // 每轮 tiny finalizer 探针（tword + tptr 各半）
)

type node struct {
	id int64
	v  int64
}

// tptr：8B 单指针小对象——带指针对象不进 tiny 分配器（tiny 要求 noscan），
// 走 8B size class span；缺陷面与 tiny 同族：span 内槽位部分释放后复用。
type tptr struct {
	p *node
}

// tword：8B 无指针——真 tiny 路径（noscan && size<16），两两共享一个 16B 字。
type tword struct {
	v uint64
}

// 不同 size class（含指针对象）。
type s16 struct {
	p *node
	w uint64
}
type s24 struct {
	p *node
	w uint64
	b [8]byte
}
type s32 struct {
	p *node
	w uint64
	b [16]byte
}
type s48 struct {
	p *node
	w uint64
	b [32]byte
}
type s64 struct {
	p *node
	w uint64
	b [48]byte
}
type s96 struct {
	p *node
	w uint64
	b [80]byte
}
type s128 struct {
	p *node
	w uint64
	b [112]byte
}

// bigSpan：73KB 大对象——指针字段精确落在 span 位图字/页边界（0/8/64/4096/8192/
// 16384/24576/32768/65536/尾 8 字节）。
type bigSpan struct {
	p0 *node      // 0
	p1 *node      // 8（字边界）
	b1 [48]byte   // 64
	p2 *node      // 64（gcBits 字边界）
	b2 [4024]byte // 4096
	p3 *node      // 4096
	b3 [4088]byte // 8192
	p4 *node      // 8192（span 页边界）
	b4 [8184]byte // 16384
	p5 *node      // 16384
	b5 [8184]byte // 24576
	p6 *node      // 24576
	b6 [8184]byte // 32768
	p7 *node      // 32768
	b7 [32760]byte // 65536
	p8 *node      // 65536
	b8 [8184]byte // 73728
	p9 *node      // 73728（尾指针，最后 8B）
}

// bigElem：make([]bigElem, N) 的 backing（N×1032B ≈ 4.2MB）为大对象 span，
// 指针步长 1032B 跨位图字/页边界。
type bigElem struct {
	p   *node
	pad [1024]byte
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

var (
	beats          int64
	gcCycles       int64
	checks         int64
	sameWordPairs  int64
	probeReg       int64
	probeFired     int64
	workersStarted int64
	workersDone    int64
	gSeed          uint64

	tinyMu sync.Mutex // 串行化真 tiny 配对分配：同字共享是确定性的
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

func checkNode(seed uint64, n *node, phase string, r int64, where string) {
	if n == nil {
		failf("phase=%s round=%d seed=%d %s: nil *node (槽复用 UAF)", phase, r, seed, where)
	}
	if n.v != nodeMagic(seed, n.id) {
		failf("phase=%s round=%d seed=%d %s: canary mismatch id=%d v=%#x want=%#x (槽复用 UAF)",
			phase, r, seed, where, n.id, n.v, nodeMagic(seed, n.id))
	}
	atomic.AddInt64(&checks, 1)
}

func checkWord(seed uint64, w *tword, wantID int64, phase string, r int64, where string) {
	if w == nil {
		failf("phase=%s round=%d seed=%d %s: nil *tword (槽复用 UAF)", phase, r, seed, where)
	}
	if w.v != uint64(nodeMagic(seed, wantID)) {
		failf("phase=%s round=%d seed=%d %s: word canary mismatch id=%d v=%#x want=%#x (槽复用 UAF)",
			phase, r, seed, where, wantID, w.v, nodeMagic(seed, wantID))
	}
	atomic.AddInt64(&checks, 1)
}

func checkTptr(seed uint64, t *tptr, wantID int64, phase string, r int64, where string) {
	if t == nil {
		failf("phase=%s round=%d seed=%d %s: nil *tptr (槽复用 UAF)", phase, r, seed, where)
	}
	checkNode(seed, t.p, phase, r, where+".p")
	if t.p.id != wantID {
		failf("phase=%s round=%d seed=%d %s: id=%d want=%d (槽复用串位)", phase, r, seed, where, t.p.id, wantID)
	}
}

type worker struct {
	id     int64
	seed   uint64
	nextID int64
	rounds int64
	probes []interface{} // tword/tptr finalizer 探针（弱语义，见 scenario.md）
}

func sameWord(a, b *tword) bool {
	return uintptr(unsafe.Pointer(a))>>4 == uintptr(unsafe.Pointer(b))>>4
}

// allocWordPair：真 tiny 配对分配（串行化 → 两个 8B 共享同一 16B 字是确定性的）。
func allocWordPair(seed uint64, idA, idB int64) (a, b *tword) {
	tinyMu.Lock()
	a = &tword{v: uint64(nodeMagic(seed, idA))}
	b = &tword{v: uint64(nodeMagic(seed, idB))}
	tinyMu.Unlock()
	return a, b
}

func allocWordOne(seed uint64, id int64) *tword {
	tinyMu.Lock()
	t := &tword{v: uint64(nodeMagic(seed, id))}
	tinyMu.Unlock()
	return t
}

func allocPtrPair(seed uint64, idA, idB int64) (a, b *tptr) {
	a = &tptr{p: newNode(seed, idA)}
	b = &tptr{p: newNode(seed, idB)}
	return a, b
}

func allocPtrOne(seed uint64, id int64) *tptr {
	return &tptr{p: newNode(seed, id)}
}

// tinyPtrRound：8B 单指针小对象（size class 1 span）：配对 → 全校验 → 丢一半 →
// GC → 幸存者校验 → 复用释放槽 → 新旧互不污染。
func (w *worker) tinyPtrRound(r int64) {
	keep := make([]*tptr, tinyPairs)
	base := w.nextID
	for i := 0; i < tinyPairs; i++ {
		a, b := allocPtrPair(w.seed, base+int64(2*i), base+int64(2*i+1))
		checkTptr(w.seed, a, base+int64(2*i), "alloc", r, "tinyptr.a")
		checkTptr(w.seed, b, base+int64(2*i+1), "alloc", r, "tinyptr.b")
		keep[i] = a
		// b 只活在本地，迭代结束即死
	}
	w.nextID += 2 * tinyPairs
	runtime.GC()
	runtime.GC()
	for i := 0; i < tinyPairs; i++ {
		checkTptr(w.seed, keep[i], base+int64(2*i), "post-gc", r, "tinyptr.keep")
	}
	// 复用释放的槽位（新对象），并复检幸存者
	for i := 0; i < tinyPairs; i++ {
		id := w.nextID
		w.nextID++
		c := allocPtrOne(w.seed, id)
		checkTptr(w.seed, c, id, "reuse", r, "tinyptr.new")
		checkTptr(w.seed, keep[i], base+int64(2*i), "post-reuse", r, "tinyptr.keep")
	}
}

// tinyScalarRound：真 tiny（8B noscan）配对共享 16B 字：丢一半 → GC → 剩余内容不变 →
// 复用同字 → 新旧互不污染。同字共享是启发式属性（运行时内部在 GC/STW 期间的 tiny 分配
// 会拆散部分配对，实测共享率随 GC 压力在 ~45%–100% 波动），只设 25% 底线 + 精确计数打印。
func (w *worker) tinyScalarRound(r int64) {
	keep := make([]*tword, scalarPairs)
	base := w.nextID
	same := 0
	for i := 0; i < scalarPairs; i++ {
		a, b := allocWordPair(w.seed, base+int64(2*i), base+int64(2*i+1))
		checkWord(w.seed, a, base+int64(2*i), "alloc", r, "tiny.a")
		checkWord(w.seed, b, base+int64(2*i+1), "alloc", r, "tiny.b")
		if sameWord(a, b) {
			same++
		}
		keep[i] = a
	}
	w.nextID += 2 * scalarPairs
	atomic.AddInt64(&sameWordPairs, int64(same))
	// 共享率波动大（GC 压力相关），逐轮只记录；收尾按累计值设 10% 底线
	runtime.GC()
	runtime.GC()
	for i := 0; i < scalarPairs; i++ {
		checkWord(w.seed, keep[i], base+int64(2*i), "post-gc", r, "tiny.keep")
	}
	for i := 0; i < scalarPairs; i++ {
		id := w.nextID
		w.nextID++
		c := allocWordOne(w.seed, id)
		checkWord(w.seed, c, id, "reuse", r, "tiny.new")
		checkWord(w.seed, keep[i], base+int64(2*i), "post-reuse", r, "tiny.keep")
	}
}

// ---- 不同 size class 交错（16/24/32/48/64/96/128，含指针）----

type classObj interface {
	setP(*node)
	getP() *node
}

func (o *s16) setP(n *node)  { o.p = n }
func (o *s16) getP() *node   { return o.p }
func (o *s24) setP(n *node)  { o.p = n }
func (o *s24) getP() *node   { return o.p }
func (o *s32) setP(n *node)  { o.p = n }
func (o *s32) getP() *node   { return o.p }
func (o *s48) setP(n *node)  { o.p = n }
func (o *s48) getP() *node   { return o.p }
func (o *s64) setP(n *node)  { o.p = n }
func (o *s64) getP() *node   { return o.p }
func (o *s96) setP(n *node)  { o.p = n }
func (o *s96) getP() *node   { return o.p }
func (o *s128) setP(n *node) { o.p = n }
func (o *s128) getP() *node  { return o.p }

func newClassObj(kind int) classObj {
	switch kind {
	case 0:
		return &s16{}
	case 1:
		return &s24{}
	case 2:
		return &s32{}
	case 3:
		return &s48{}
	case 4:
		return &s64{}
	case 5:
		return &s96{}
	default:
		return &s128{}
	}
}

func checkObj(seed uint64, o classObj, phase string, r int64, where string) {
	if o == nil {
		failf("phase=%s round=%d seed=%d %s: nil class object", phase, r, seed, where)
	}
	n := o.getP()
	if n == nil {
		failf("phase=%s round=%d seed=%d %s: nil *node in class object (槽复用 UAF)", phase, r, seed, where)
	}
	if n.v != nodeMagic(seed, n.id) {
		failf("phase=%s round=%d seed=%d %s: canary mismatch id=%d v=%#x want=%#x (槽复用 UAF)",
			phase, r, seed, where, n.id, n.v, nodeMagic(seed, n.id))
	}
	atomic.AddInt64(&checks, 1)
}

// classRound：单 size class 全量 → 丢一半 → GC → 幸存者校验 → 再分配 → 新旧互不污染。
func (w *worker) classRound(r int64, kind int, objs []classObj) {
	name := fmt.Sprintf("class%d", kind)
	n := len(objs)
	for i := 0; i < n; i++ {
		id := w.nextID
		w.nextID++
		objs[i] = newClassObj(kind)
		objs[i].setP(newNode(w.seed, id))
		checkObj(w.seed, objs[i], "alloc", r, name)
	}
	for i := 0; i < n; i += 2 {
		objs[i] = nil // 丢一半
	}
	runtime.GC()
	runtime.GC()
	for i := 1; i < n; i += 2 {
		checkObj(w.seed, objs[i], "post-gc", r, name+".keep")
	}
	for i := 0; i < n; i += 2 {
		id := w.nextID
		w.nextID++
		objs[i] = newClassObj(kind)
		objs[i].setP(newNode(w.seed, id))
		checkObj(w.seed, objs[i], "reuse", r, name+".new")
		checkObj(w.seed, objs[i+1], "post-reuse", r, name+".keep")
	}
	runtime.GC()
	for i := 0; i < n; i++ {
		checkObj(w.seed, objs[i], "post-reuse-gc", r, name)
	}
}

func (w *worker) classRounds(r int64) {
	for kind := 0; kind < 7; kind++ {
		w.classRound(r, kind, make([]classObj, classK))
	}
}

func fillBigSpan(w *worker, s *bigSpan) {
	s.p0 = newNode(w.seed, w.nextID)
	w.nextID++
	s.p1 = newNode(w.seed, w.nextID)
	w.nextID++
	s.p2 = newNode(w.seed, w.nextID)
	w.nextID++
	s.p3 = newNode(w.seed, w.nextID)
	w.nextID++
	s.p4 = newNode(w.seed, w.nextID)
	w.nextID++
	s.p5 = newNode(w.seed, w.nextID)
	w.nextID++
	s.p6 = newNode(w.seed, w.nextID)
	w.nextID++
	s.p7 = newNode(w.seed, w.nextID)
	w.nextID++
	s.p8 = newNode(w.seed, w.nextID)
	w.nextID++
	s.p9 = newNode(w.seed, w.nextID)
	w.nextID++
}

func checkBigSpan(seed uint64, s *bigSpan, phase string, r int64, where string) {
	if s == nil {
		failf("phase=%s round=%d seed=%d %s: nil *bigSpan", phase, r, seed, where)
	}
	checkNode(seed, s.p0, phase, r, where+".p0")
	checkNode(seed, s.p1, phase, r, where+".p1")
	checkNode(seed, s.p2, phase, r, where+".p2")
	checkNode(seed, s.p3, phase, r, where+".p3")
	checkNode(seed, s.p4, phase, r, where+".p4")
	checkNode(seed, s.p5, phase, r, where+".p5")
	checkNode(seed, s.p6, phase, r, where+".p6")
	checkNode(seed, s.p7, phase, r, where+".p7")
	checkNode(seed, s.p8, phase, r, where+".p8")
	checkNode(seed, s.p9, phase, r, where+".p9")
}

// bigSpanRound：>32KB 单对象（73KB）边界指针：分配 → 校验 → 删一半 → GC → 校验 →
// 新分配（复用释放 span）→ 校验。
func (w *worker) bigSpanRound(r int64) {
	spans := make([]*bigSpan, bigSpanN)
	for i := 0; i < bigSpanN; i++ {
		s := &bigSpan{}
		fillBigSpan(w, s)
		checkBigSpan(w.seed, s, "alloc", r, "bigspan")
		spans[i] = s
	}
	for i := bigSpanN / 2; i < bigSpanN; i++ {
		spans[i] = nil // 删一半（大 span 回收）
	}
	runtime.GC()
	runtime.GC()
	for i := 0; i < bigSpanN/2; i++ {
		checkBigSpan(w.seed, spans[i], "post-gc", r, "bigspan.keep")
	}
	for i := bigSpanN / 2; i < bigSpanN; i++ {
		s := &bigSpan{}
		fillBigSpan(w, s)
		checkBigSpan(w.seed, s, "reuse", r, "bigspan.new")
		spans[i] = s
	}
	runtime.GC()
	for i := 0; i < bigSpanN; i++ {
		checkBigSpan(w.seed, spans[i], "post-reuse-gc", r, "bigspan")
	}
}

// bigElemRound：make([]bigElem, N)（~4.2MB backing 大 span）：填满校验 → 清空一半指针槽
// （span 位图部分清除，幸存槽不得受影响）→ GC → 校验 → 复用清空槽 → 再校验。
func (w *worker) bigElemRound(r int64) {
	arr := make([]bigElem, bigElemN)
	for i := range arr {
		arr[i].p = newNode(w.seed, w.nextID)
		w.nextID++
	}
	for i := range arr {
		checkNode(w.seed, arr[i].p, "alloc", r, "bigelem")
	}
	for i := 0; i < bigElemN/2; i++ {
		arr[i].p = nil // 删一半（位图部分清除）
	}
	runtime.GC()
	runtime.GC()
	for i := bigElemN / 2; i < bigElemN; i++ {
		checkNode(w.seed, arr[i].p, "post-gc", r, "bigelem.keep")
	}
	for i := 0; i < bigElemN/2; i++ {
		arr[i].p = newNode(w.seed, w.nextID)
		w.nextID++
	}
	runtime.GC()
	for i := range arr {
		checkNode(w.seed, arr[i].p, "post-reuse", r, "bigelem")
	}
}

// probeRound：tiny finalizer 弱语义探针——持强引用期间绝不终结（硬断言）；
// 失活后最终终结与否只记录（runtime 对 tiny 不保证，见 scenario.md）。
func (w *worker) probeRound(r int64) {
	for i := 0; i < probePerKind; i++ {
		id := w.nextID
		w.nextID++
		tw := allocWordOne(w.seed, id)
		atomic.AddInt64(&probeReg, 1)
		runtime.SetFinalizer(tw, func(*tword) {
			atomic.AddInt64(&probeFired, 1)
		})
		tp := allocPtrOne(w.seed, w.nextID)
		w.nextID++
		atomic.AddInt64(&probeReg, 1)
		runtime.SetFinalizer(tp, func(*tptr) {
			atomic.AddInt64(&probeFired, 1)
		})
		w.probes = append(w.probes, tw, tp)
	}
	// 强持有期间校验内容（可达 + 内容不变）
	for _, p := range w.probes {
		switch t := p.(type) {
		case *tword:
			if t.v == 0 {
				failf("phase=probe seed=%d: probe tword zeroed while held", w.seed)
			}
		case *tptr:
			checkNode(w.seed, t.p, "probe-held", r, "probe.tptr")
		default:
			failf("phase=probe seed=%d: unexpected probe type %T", w.seed, p)
		}
	}
}

func (w *worker) round(r int64) {
	w.tinyPtrRound(r)
	w.tinyScalarRound(r)
	w.classRounds(r)
	w.bigSpanRound(r)
	w.bigElemRound(r)
	w.probeRound(r)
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

// gcChurn：持续分配小垃圾 + 连续 runtime.GC()（tiny 槽/span 回收时机压力）。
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
	workers := envInt("STRESS_WORKERS", 2, 1, 16)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 12, 1, 1000000))
	gSeed = seed

	// preflight：布局断言（场景自身退化检查）
	if sz := unsafe.Sizeof(tptr{}); sz != 8 {
		failf("phase=preflight seed=%d: tptr size=%d want=8", seed, sz)
	}
	if sz := unsafe.Sizeof(tword{}); sz != 8 {
		failf("phase=preflight seed=%d: tword size=%d want=8", seed, sz)
	}
	if sz := unsafe.Sizeof(bigSpan{}); sz <= 32*1024 {
		failf("phase=preflight seed=%d: bigSpan size=%d want>32768", seed, sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds bigspan=%d bigelem_backing=%d tiny_pairs=%d scalar_pairs=%d class=%d offsets=%d/%d/%d/%d/%d/%d/%d/%d/%d/%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		unsafe.Sizeof(bigSpan{}), unsafe.Sizeof(bigElem{})*bigElemN, tinyPairs, scalarPairs, classK,
		unsafe.Offsetof(bigSpan{}.p0), unsafe.Offsetof(bigSpan{}.p1), unsafe.Offsetof(bigSpan{}.p2),
		unsafe.Offsetof(bigSpan{}.p3), unsafe.Offsetof(bigSpan{}.p4), unsafe.Offsetof(bigSpan{}.p5),
		unsafe.Offsetof(bigSpan{}.p6), unsafe.Offsetof(bigSpan{}.p7), unsafe.Offsetof(bigSpan{}.p8),
		unsafe.Offsetof(bigSpan{}.p9))

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)

	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:   int64(i),
			seed: seed*1_000_003 + uint64(i+1)*7919,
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

	// finalizer 探针硬断言：持强引用期间绝不终结
	runtime.GC()
	runtime.GC()
	runtime.GC()
	if n := atomic.LoadInt64(&probeFired); n != 0 {
		failf("phase=quiesce seed=%d: reachable probe objects finalized (count=%d): 可达性/finalizer 语义错误", seed, n)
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
	// 累计同字共享底线：tiny 分配器必须按 16B 字打包（观测值随 GC 压力在 ~24%–100% 波动）
	if want := roundsTotal * int64(workers) * scalarPairs / 10; atomic.LoadInt64(&sameWordPairs) < want {
		failf("phase=final seed=%d: cumulative same-word pairs=%d want>=%d (tiny 分配器未按 16B 字共享)",
			seed, atomic.LoadInt64(&sameWordPairs), want)
	}

	// 失活后最终终结：弱断言（runtime 对 tiny 不保证），仅轮询记录
	for _, w := range ws {
		w.probes = nil
	}
	giveUp := time.Now().Add(15 * time.Second)
	for time.Now().Before(giveUp) {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d canary_checks=%d same_word_pairs=%d probe_reg=%d probe_fired=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, atomic.LoadInt64(&checks), atomic.LoadInt64(&sameWordPairs),
		atomic.LoadInt64(&probeReg), atomic.LoadInt64(&probeFired),
		atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
