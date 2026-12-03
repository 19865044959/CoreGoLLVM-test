// A01: runtime.Pinner 生命周期全覆盖（P0，covers [L18,L07]）。
// 全 stress 层此前零覆盖 runtime.Pinner。每轮构造含指针字段的大对象（Big），Pin 后把
// unsafe.Pointer 存入 C 风格容器（[]unsafe.Pointer 模拟 C 持有原始指针），多轮 GC 期间
// 对象必须不移动、不回收、内容恒定（经 unsafe.Pointer 读 canary）；Unpin 并释放容器引用后
// 再 GC，finalizer 必须在轮询上限内执行（Unpin 后对象可回收），weak.Make 交叉验证存活/回收。
//
// 变体矩阵：
//   - whole：Pin 整个对象；interior：Pin 对象内部字段（钉住整个对象）；
//   - arrayElem / sliceElem：Pin 大数组/切片元素（interior 钉住背衬对象）；
//   - ifaceBox：Pin 接口装箱值（取 iface 2 字的数据字）；
//   - multiPinner：两个 Pinner 钉同一对象，逐个 Unpin 的存活矩阵；
//   - stackHeapRef：Pin 期间对象同时被栈/堆引用，Pin 解绑后普通引用仍保活；
//   - uintptrHold：容器换 uintptr（GC 不可见），pin 是唯一保活者（//go:nocheckptr 读取）；
//   - nonHeap：Pin 栈地址/全局地址/func 值/nil（runtime 允许的 no-op 路径，不得 panic，
//     也不得影响其他对象的正常回收）；
//   - Unpin 时机矩阵：GC 后 Unpin（timing=0）vs GC 前 Unpin（timing=1，含 Pinner 复用再 Pin）。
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
	"weak"
)

const (
	scenarioName = "a01_pinner_lifecycle"
	bigNodes     = 8   // Big 内指针槽数
	bigArrLen    = 256 // 大数组变体长度（*node 数组，2KB）
	slabLen      = 128 // 切片变体长度
	pinGCs       = 2   // Pin 期间 GC 次数
	finalizePoll = 400 // finalizer/weak 等待轮询上限（每轮 1 次 GC + 10ms 休眠）
)

type node struct {
	id  int64
	v   int64
	tag int64
}

// Big 是含指针字段的大对象：p + arr[8] 指针槽 + words 标量槽。
type Big struct {
	magic int64
	seq   int64
	p     *node
	arr   [bigNodes]*node
	words [bigNodes]uint64
}

var (
	beats    int64
	gcCycles int64
	started  int64
	finished int64
	gSeed    uint64

	// 非堆 no-op Pin 的目标：全局对象。
	gGlobalTarget = &node{id: -1, v: 0x5EED, tag: -1}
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

// magicFor 是确定性 canary：同一 seed/id 恒得同一 magic，零值被替换。
func magicFor(seed uint64, id int64) int64 {
	x := seed*0x9E3779B97F4A7C15 + uint64(id)*0x2545F4914F6CDD1D + 0x5EED5EED
	x ^= x >> 31
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 27
	if x == 0 {
		x = 1
	}
	return int64(x)
}

func nodeFor(seed uint64, id int64) *node {
	return &node{id: id, v: magicFor(seed, id), tag: id*7 + 3}
}

// checkNode 做全字段校验：任何 UAF/覆盖当场失败。
func checkNode(where string, seed uint64, n *node) {
	if n == nil {
		failf("phase=pinner where=%s seed=%d gomaxprocs=%d: nil node", where, gSeed, runtime.GOMAXPROCS(0))
	}
	if n.v != magicFor(seed, n.id) || n.tag != n.id*7+3 {
		failf("phase=pinner where=%s seed=%d gomaxprocs=%d: node corrupted id=%d v=%d tag=%d (pin 被忽略→对象被回收/复用)",
			where, gSeed, runtime.GOMAXPROCS(0), n.id, n.v, n.tag)
	}
}

func fillBig(b *Big, seed uint64, seq int64) {
	b.magic = magicFor(seed, seq*1000+1)
	b.seq = seq
	for i := 0; i < bigNodes; i++ {
		b.arr[i] = nodeFor(seed, seq*100+int64(i))
		b.words[i] = uint64(seq)*0x100 + uint64(i)*17 + 3
	}
	b.p = nodeFor(seed, seq*100+bigNodes)
}

// verifyBigRaw 经原始 unsafe.Pointer 重建 *Big 后做全字段校验：返回校验项数。
func verifyBigRaw(where string, seed uint64, seq int64, raw *Big) int64 {
	if raw == nil {
		failf("phase=pinner where=%s seed=%d gomaxprocs=%d: nil raw *Big", where, gSeed, runtime.GOMAXPROCS(0))
	}
	if raw.magic != magicFor(seed, seq*1000+1) || raw.seq != seq {
		failf("phase=pinner where=%s seed=%d gomaxprocs=%d: Big corrupted magic=%d seq=%d want=(%d,%d)",
			where, gSeed, runtime.GOMAXPROCS(0), raw.magic, raw.seq, magicFor(seed, seq*1000+1), seq)
	}
	checkNode(where+".p", seed, raw.p)
	for i := 0; i < bigNodes; i++ {
		checkNode(where+".arr", seed, raw.arr[i])
		if raw.words[i] != uint64(seq)*0x100+uint64(i)*17+3 {
			failf("phase=pinner where=%s seed=%d gomaxprocs=%d: Big.words[%d]=%d want=%d",
				where, gSeed, runtime.GOMAXPROCS(0), i, raw.words[i], uint64(seq)*0x100+uint64(i)*17+3)
		}
	}
	return 2 + 2*bigNodes
}

// readBigRaw 把 GC 不可见的 uintptr 句柄重建为 *Big；仅允许在对象被 Pin 期间调用。
// 注：vet unsafeptr 会对 uintptr→Pointer 报"possible misuse"（该转换是 GC 不可见句柄
// 形态的固有组成，与 z04 同族的刻意 unsafe 路径；-race 的 checkptr 已由 //go:nocheckptr
// 抑制）。
//
//go:nocheckptr
func readBigRaw(addr uintptr) *Big {
	return (*Big)(unsafe.Pointer(addr))
}

// readNodeSlot 读取 []*node 背衬数组的第 i 个指针槽并解引用（仅 Pin 期间合法）。
//
//go:nocheckptr
func readNodeSlot(base unsafe.Pointer, i int) *node {
	return *(**node)(unsafe.Pointer(uintptr(base) + uintptr(i)*unsafe.Sizeof(unsafe.Pointer(nil))))
}

// holdPtr 把原始指针存入 C 风格容器（模拟 C 持有）：返回容器中的 unsafe.Pointer。
// 调用方负责在释放时置 nil。指针→unsafe.Pointer 的转换只在调用点发生一次。
//
//go:nocheckptr
func holdPtr(c *[]unsafe.Pointer, p unsafe.Pointer) unsafe.Pointer {
	*c = (*c)[:0]
	*c = append(*c, p)
	return (*c)[0]
}

// ptrAddr 取原始指针的地址值（用于 Pin 期间"不移动"断言）。
//
//go:nocheckptr
func ptrAddr(p unsafe.Pointer) uintptr {
	return uintptr(p)
}

// readBackBig 经容器中的原始指针重建 *Big（仅 Pin 期间合法）。
//
//go:nocheckptr
func readBackBig(p unsafe.Pointer) *Big {
	return (*Big)(p)
}

// readBackNode 经容器中的原始指针重建 *node（仅 Pin 期间合法）。
//
//go:nocheckptr
func readBackNode(p unsafe.Pointer) *node {
	return (*node)(p)
}

// timingOf 是 Unpin 时机矩阵：0=GC 后 Unpin，1=GC 前 Unpin（含 Pinner 复用）。
func timingOf(r, id int64) int {
	return int((r + id) % 2)
}

type worker struct {
	id     int64
	seed   uint64
	next   int64
	rounds int64
	checks int64
	fin    atomic.Int64 // finalizer 执行计数（本轮对象）
	cHold  []unsafe.Pointer
	uHold  []uintptr
	heapRef []*Big    // stackHeapRef 变体的堆引用
	stashSlice []*node // vSliceElem 强制背衬数组堆分配的中转
}

// finBig 是 Big 的 finalizer：只校验 Big 自身的标量字段（其指针指向的 node 可能已被回收）。
func (w *worker) finBig(seq int64) func(*Big) {
	return func(b *Big) {
		if b.magic != magicFor(w.seed, seq*1000+1) || b.seq != seq {
			failf("phase=finalizer kind=Big worker=%d seed=%d seq=%d gomaxprocs=%d: object corrupted at finalization magic=%d",
				w.id, gSeed, seq, runtime.GOMAXPROCS(0), b.magic)
		}
		for i := 0; i < bigNodes; i++ {
			if b.words[i] != uint64(seq)*0x100+uint64(i)*17+3 {
				failf("phase=finalizer kind=Big worker=%d seed=%d seq=%d: words[%d] corrupted", w.id, gSeed, seq, i)
			}
		}
		w.fin.Add(1)
	}
}

// finNode 是 node 的 finalizer：校验 node 自身标量（ifaceBox/sliceElem/nonHeap 哨兵用）。
func (w *worker) finNode(seq int64) func(*node) {
	return func(n *node) {
		if n.v != magicFor(w.seed, n.id) || n.tag != n.id*7+3 {
			failf("phase=finalizer kind=node worker=%d seed=%d seq=%d: node corrupted at finalization id=%d v=%d",
				w.id, gSeed, seq, n.id, n.v)
		}
		w.fin.Add(1)
	}
}

// finArr 是数组的 finalizer：数组对象自身无可安全解引用的标量字段，仅计数（回收判据）。
func (w *worker) finArr(seq int64) func(*[bigArrLen]*node) {
	return func(a *[bigArrLen]*node) {
		_ = a
		w.fin.Add(1)
	}
}

// waitFinalizer 轮询 GC 直至本轮 finalizer 执行（finalizer 是"Unpin 后可回收"的判据）。
func (w *worker) waitFinalizer(before int64, what string, r int64) {
	for i := 0; i < finalizePoll; i++ {
		if w.fin.Load() > before {
			return
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	failf("phase=pinner worker=%d round=%d seed=%d gomaxprocs=%d: %s finalizer did not run within poll limit (fin=%d before=%d)",
		w.id, r, gSeed, runtime.GOMAXPROCS(0), what, w.fin.Load(), before)
}

// waitWeakNil 轮询 GC 直至 weak 句柄变 nil（对象被回收）。
func waitWeakNil[T any](w *worker, r int64, what string, wk weak.Pointer[T]) {
	for i := 0; i < finalizePoll; i++ {
		if wk.Value() == nil {
			return
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	failf("phase=pinner worker=%d round=%d seed=%d gomaxprocs=%d: %s weak pointer still alive after unpin+release",
		w.id, r, gSeed, runtime.GOMAXPROCS(0), what)
}

// ---------- 变体 ----------

// vWhole: Pin 整个 Big；容器持 unsafe.Pointer（模拟 C 持有）；Pin 期间不移动不回收；
// Unpin + 释放后 finalizer 必须执行、weak 必须变 nil。
func (w *worker) vWhole(r int64) int64 {
	seed := w.seed
	seq := r*100 + 1
	before := w.fin.Load()

	big := &Big{}
	fillBig(big, seed, seq)
	runtime.SetFinalizer(big, w.finBig(seq))
	wk := weak.Make(big)

	var p runtime.Pinner
	p.Pin(unsafe.Pointer(big))
	held := holdPtr(&w.cHold, unsafe.Pointer(big))
	addr := ptrAddr(held)
	big = nil // 丢弃类型化引用：存活只能靠容器 + pin

	if timingOf(r, w.id) == 1 {
		// 时机矩阵：GC 前 Unpin（对象立即可回收），随后复用同一 Pinner 钉第二个对象。
		p.Unpin()
		w.cHold[0] = nil
		runtime.GC()
		w.waitFinalizer(before, "whole(unpin-before-gc)", r)
		waitWeakNil(w, r, "whole(unpin-before-gc)", wk)

		seq2 := seq + 50
		big2 := &Big{}
		fillBig(big2, seed, seq2)
		before2 := w.fin.Load()
		runtime.SetFinalizer(big2, w.finBig(seq2))
		wk2 := weak.Make(big2)
		p.Pin(unsafe.Pointer(big2)) // Pinner 复用再 Pin
		held2 := holdPtr(&w.cHold, unsafe.Pointer(big2))
		addr2 := ptrAddr(held2)
		big2 = nil
		for i := 0; i < pinGCs; i++ {
			runtime.GC()
		}
		raw2 := readBackBig(w.cHold[0])
		if uintptr(unsafe.Pointer(raw2)) != addr2 {
			failf("phase=pinner worker=%d round=%d seed=%d variant=whole-reuse: pinned object MOVED addr=%x want=%x",
				w.id, r, gSeed, uintptr(unsafe.Pointer(raw2)), addr2)
		}
		checks := verifyBigRaw("whole-reuse-pinned", seed, seq2, raw2)
		if wk2.Value() != raw2 {
			failf("phase=pinner worker=%d round=%d seed=%d variant=whole-reuse: weak lost while pinned", w.id, r, gSeed)
		}
		if w.fin.Load() != before2 {
			failf("phase=pinner worker=%d round=%d seed=%d variant=whole-reuse: finalizer ran while pinned", w.id, r, gSeed)
		}
		atomic.AddInt64(&beats, 1)
		p.Unpin()
		w.cHold[0] = nil
		raw2 = nil
		runtime.GC()
		runtime.GC()
		w.waitFinalizer(before2, "whole-reuse", r)
		waitWeakNil(w, r, "whole-reuse", wk2)
		return checks
	}

	var checks int64
	for i := 0; i < pinGCs; i++ {
		runtime.GC()
	}
	raw := readBackBig(w.cHold[0])
	if uintptr(unsafe.Pointer(raw)) != addr {
		failf("phase=pinner worker=%d round=%d seed=%d variant=whole: pinned object MOVED addr=%x want=%x",
			w.id, r, gSeed, uintptr(unsafe.Pointer(raw)), addr)
	}
	checks += verifyBigRaw("whole-pinned", seed, seq, raw)
	if wk.Value() != raw {
		failf("phase=pinner worker=%d round=%d seed=%d variant=whole: weak lost while pinned", w.id, r, gSeed)
	}
	if w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=whole: finalizer ran while pinned", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)

	p.Unpin() // 时机矩阵：GC 后 Unpin
	w.cHold[0] = nil
	raw = nil
	runtime.GC()
	runtime.GC()
	w.waitFinalizer(before, "whole", r)
	waitWeakNil(w, r, "whole", wk)
	return checks
}

// vInterior: Pin 对象内部字段地址（interior pointer，钉住整个对象）。
func (w *worker) vInterior(r int64) int64 {
	seed := w.seed
	seq := r*100 + 2
	before := w.fin.Load()

	big := &Big{}
	fillBig(big, seed, seq)
	runtime.SetFinalizer(big, w.finBig(seq))
	wk := weak.Make(big)

	var p runtime.Pinner
	p.Pin(unsafe.Pointer(&big.arr[3])) // interior：钉住包含对象
	held := holdPtr(&w.cHold, unsafe.Pointer(big))
	addr := ptrAddr(held)
	big = nil

	for i := 0; i < pinGCs; i++ {
		runtime.GC()
	}
	raw := readBackBig(w.cHold[0])
	if uintptr(unsafe.Pointer(raw)) != addr {
		failf("phase=pinner worker=%d round=%d seed=%d variant=interior: pinned object MOVED addr=%x want=%x",
			w.id, r, gSeed, uintptr(unsafe.Pointer(raw)), addr)
	}
	checks := verifyBigRaw("interior-pinned", seed, seq, raw)
	if wk.Value() != raw {
		failf("phase=pinner worker=%d round=%d seed=%d variant=interior: weak lost while pinned", w.id, r, gSeed)
	}
	if w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=interior: finalizer ran while pinned", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)
	p.Unpin()
	w.cHold[0] = nil
	raw = nil
	runtime.GC()
	runtime.GC()
	w.waitFinalizer(before, "interior", r)
	waitWeakNil(w, r, "interior", wk)
	return checks
}

// vArrayElem: Pin 大数组元素（[256]*node 的 interior），钉住整个数组对象。
func (w *worker) vArrayElem(r int64) int64 {
	seed := w.seed
	seq := r*100 + 3
	before := w.fin.Load()

	arr := new([bigArrLen]*node)
	for i := 0; i < bigArrLen; i++ {
		arr[i] = nodeFor(seed, seq*1000+int64(i))
	}
	runtime.SetFinalizer(arr, w.finArr(seq))
	wk := weak.Make(arr)

	idx := int(r*7+3) % bigArrLen
	var p runtime.Pinner
	p.Pin(unsafe.Pointer(&arr[idx])) // interior：钉住整个数组对象
	held := holdPtr(&w.cHold, unsafe.Pointer(arr))
	addr := ptrAddr(held)
	arr = nil

	for i := 0; i < pinGCs; i++ {
		runtime.GC()
	}
	raw := (*[bigArrLen]*node)(w.cHold[0])
	if uintptr(unsafe.Pointer(raw)) != addr {
		failf("phase=pinner worker=%d round=%d seed=%d variant=arrayElem: pinned array MOVED addr=%x want=%x",
			w.id, r, gSeed, uintptr(unsafe.Pointer(raw)), addr)
	}
	var checks int64
	// 经容器验证被 Pin 元素与相邻/两端元素（全部经原始指针读取）。
	for _, i := range []int{idx, (idx + 1) % bigArrLen, (idx + 127) % bigArrLen, 0, bigArrLen - 1} {
		checkNode("arrayElem-pinned", seed, raw[i])
		checks++
	}
	if wk.Value() != raw {
		failf("phase=pinner worker=%d round=%d seed=%d variant=arrayElem: weak lost while pinned", w.id, r, gSeed)
	}
	if w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=arrayElem: finalizer ran while pinned", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)
	p.Unpin()
	w.cHold[0] = nil
	runtime.GC()
	runtime.GC()
	w.waitFinalizer(before, "arrayElem", r)
	waitWeakNil(w, r, "arrayElem", wk)
	return checks
}

// vSliceElem: Pin 切片元素（interior 钉住背衬数组）；finalizer/weak 挂在首元素 node 上。
func (w *worker) vSliceElem(r int64) int64 {
	seed := w.seed
	seq := r*100 + 4
	before := w.fin.Load()

	s := make([]*node, slabLen)
	for i := 0; i < slabLen; i++ {
		s[i] = nodeFor(seed, seq*1000+int64(i))
	}
	// 强制背衬数组堆分配（经 worker 堆槽中转）：栈上背衬数组的 Pin 是 no-op，且
	// s=nil 后栈槽可被复用——本变体的存活必须只靠 pin + 容器。
	w.stashSlice = s
	s = w.stashSlice
	w.stashSlice = nil
	first := s[0]
	runtime.SetFinalizer(first, w.finNode(seq))
	wk := weak.Make(first)

	idx := int(r*11+5) % slabLen
	baseP := unsafe.Pointer(&s[0]) // 背衬数组首指针槽地址（s 释放后仍经容器/算术可达，仅 Pin 期间解引用）
	var p runtime.Pinner
	p.Pin(unsafe.Pointer(&s[idx])) // interior：钉住背衬数组（元素是 *node 槽，钉槽位即钉整个背衬对象）
	held := holdPtr(&w.cHold, unsafe.Pointer(&s[idx]))
	slotAddr := ptrAddr(held) // uintptr 快照（移动检测基准）
	s = nil
	first = nil

	for i := 0; i < pinGCs; i++ {
		runtime.GC()
	}
	// 容器槽是 GC 可见的 unsafe.Pointer：背衬数组若被移动，槽值会被 GC 更新 → 与快照失配。
	if ptrAddr(w.cHold[0]) != slotAddr {
		failf("phase=pinner worker=%d round=%d seed=%d variant=sliceElem: pinned backing array MOVED addr=%x want=%x",
			w.id, r, gSeed, ptrAddr(w.cHold[0]), slotAddr)
	}
	var checks int64
	raw := readNodeSlot(baseP, idx)
	checkNode("sliceElem-pinned", seed, raw)
	checks++
	// 相邻元素经基址算术读取（nocheckptr 助手；仅在 Pin 期间合法）。
	base := readNodeSlot(baseP, 0)
	checkNode("sliceElem-adjacent", seed, base)
	checks++
	if wk.Value() != base {
		failf("phase=pinner worker=%d round=%d seed=%d variant=sliceElem: weak lost while pinned (pin 未保活?)", w.id, r, gSeed)
	}
	if w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=sliceElem: finalizer ran while pinned", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)
	p.Unpin()
	w.cHold[0] = nil
	runtime.GC()
	runtime.GC()
	w.waitFinalizer(before, "sliceElem", r)
	waitWeakNil(w, r, "sliceElem", wk)
	return checks
}

// vIfaceBox: Pin 接口装箱值——取 iface 2 字的数据字，钉住装箱的 node。
func (w *worker) vIfaceBox(r int64) int64 {
	seed := w.seed
	seq := r*100 + 5
	before := w.fin.Load()

	n := nodeFor(seed, seq*1000)
	runtime.SetFinalizer(n, w.finNode(seq))
	wk := weak.Make(n)

	var box interface{} = n
	words := (*[2]unsafe.Pointer)(unsafe.Pointer(&box)) // iface 2 字：itab 字 + 数据字
	var p runtime.Pinner
	p.Pin(words[1]) // 钉装箱值的数据字
	held := holdPtr(&w.cHold, words[1])
	addr := ptrAddr(held)
	box = nil
	n = nil

	for i := 0; i < pinGCs; i++ {
		runtime.GC()
	}
	raw := readBackNode(w.cHold[0])
	if uintptr(unsafe.Pointer(raw)) != addr {
		failf("phase=pinner worker=%d round=%d seed=%d variant=ifaceBox: pinned box MOVED addr=%x want=%x",
			w.id, r, gSeed, uintptr(unsafe.Pointer(raw)), addr)
	}
	var checks int64
	checkNode("ifaceBox-pinned", seed, raw)
	checks++
	if wk.Value() != raw {
		failf("phase=pinner worker=%d round=%d seed=%d variant=ifaceBox: weak lost while pinned", w.id, r, gSeed)
	}
	if w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=ifaceBox: finalizer ran while pinned", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)
	p.Unpin()
	w.cHold[0] = nil
	raw = nil
	runtime.GC()
	runtime.GC()
	w.waitFinalizer(before, "ifaceBox", r)
	waitWeakNil(w, r, "ifaceBox", wk)
	return checks
}

// vMultiPinner: 两个 Pinner 钉同一对象；解一个仍存活，全解 + 释放后才可回收。
func (w *worker) vMultiPinner(r int64) int64 {
	seed := w.seed
	seq := r*100 + 6
	before := w.fin.Load()

	big := &Big{}
	fillBig(big, seed, seq)
	runtime.SetFinalizer(big, w.finBig(seq))
	wk := weak.Make(big)

	var p1, p2 runtime.Pinner
	p1.Pin(unsafe.Pointer(big))
	p2.Pin(unsafe.Pointer(big))
	held := holdPtr(&w.cHold, unsafe.Pointer(big))
	addr := ptrAddr(held)
	big = nil

	for i := 0; i < pinGCs; i++ {
		runtime.GC()
	}
	raw := readBackBig(w.cHold[0])
	if uintptr(unsafe.Pointer(raw)) != addr {
		failf("phase=pinner worker=%d round=%d seed=%d variant=multiPinner: pinned object MOVED addr=%x want=%x",
			w.id, r, gSeed, uintptr(unsafe.Pointer(raw)), addr)
	}
	checks := verifyBigRaw("multi-pinned", seed, seq, raw)
	if wk.Value() != raw {
		failf("phase=pinner worker=%d round=%d seed=%d variant=multiPinner: weak lost while pinned", w.id, r, gSeed)
	}
	if w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=multiPinner: finalizer ran while pinned", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)

	p1.Unpin() // 仅解一个：对象仍被 p2 钉住
	runtime.GC()
	raw = readBackBig(w.cHold[0])
	if uintptr(unsafe.Pointer(raw)) != addr {
		failf("phase=pinner worker=%d round=%d seed=%d variant=multiPinner: object MOVED after single Unpin", w.id, r, gSeed)
	}
	checks += verifyBigRaw("multi-after-one-unpin", seed, seq, raw)
	if wk.Value() != raw {
		failf("phase=pinner worker=%d round=%d seed=%d variant=multiPinner: weak lost after single Unpin", w.id, r, gSeed)
	}
	if w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=multiPinner: finalizer ran after single Unpin", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)

	p2.Unpin()
	w.cHold[0] = nil
	raw = nil
	runtime.GC()
	runtime.GC()
	w.waitFinalizer(before, "multiPinner", r)
	waitWeakNil(w, r, "multiPinner", wk)
	return checks
}

// vStackHeapRef: Pin 期间对象同时被栈/堆引用；Pin 解绑后普通引用仍保活；全释放后回收。
func (w *worker) vStackHeapRef(r int64) int64 {
	seed := w.seed
	seq := r*100 + 7
	before := w.fin.Load()

	big := &Big{}
	fillBig(big, seed, seq)
	runtime.SetFinalizer(big, w.finBig(seq))
	wk := weak.Make(big)

	var p runtime.Pinner
	p.Pin(unsafe.Pointer(big))
	held := holdPtr(&w.cHold, unsafe.Pointer(big))
	addr := ptrAddr(held)
	stackRef := big                 // 栈引用，跨 GC 后仍使用
	w.heapRef = append(w.heapRef, big) // 堆引用（worker 字段）

	for i := 0; i < pinGCs; i++ {
		runtime.GC()
	}
	raw := readBackBig(w.cHold[0])
	if uintptr(unsafe.Pointer(raw)) != addr {
		failf("phase=pinner worker=%d round=%d seed=%d variant=stackHeapRef: pinned object MOVED", w.id, r, gSeed)
	}
	if stackRef != raw {
		failf("phase=pinner worker=%d round=%d seed=%d variant=stackHeapRef: stack ref diverged from container", w.id, r, gSeed)
	}
	checks := verifyBigRaw("stackHeapRef-pinned", seed, seq, raw)
	if wk.Value() != raw || w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=stackHeapRef: weak/finalizer anomaly while pinned", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)

	p.Unpin()
	w.cHold[0] = nil
	raw = nil
	runtime.GC() // 栈/堆引用仍在：对象必须继续存活
	checks += verifyBigRaw("stackHeapRef-after-unpin", seed, seq, stackRef)
	if wk.Value() != stackRef {
		failf("phase=pinner worker=%d round=%d seed=%d variant=stackHeapRef: weak lost while heap/stack refs alive", w.id, r, gSeed)
	}
	if w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=stackHeapRef: finalizer ran while refs alive", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)

	// 释放全部引用 → 回收。
	stackRef = nil
	w.heapRef[len(w.heapRef)-1] = nil
	w.heapRef = w.heapRef[:len(w.heapRef)-1]
	runtime.GC()
	runtime.GC()
	w.waitFinalizer(before, "stackHeapRef", r)
	waitWeakNil(w, r, "stackHeapRef", wk)
	return checks
}

// vUintptrHold: 容器换 uintptr（GC 不可见），pin 是唯一保活者——最接近真实 C 持有形态。
func (w *worker) vUintptrHold(r int64) int64 {
	seed := w.seed
	seq := r*100 + 8
	before := w.fin.Load()

	big := &Big{}
	fillBig(big, seed, seq)
	runtime.SetFinalizer(big, w.finBig(seq))
	wk := weak.Make(big)

	var p runtime.Pinner
	p.Pin(unsafe.Pointer(big))
	addr := ptrAddr(unsafe.Pointer(big))
	w.uHold = w.uHold[:0]
	w.uHold = append(w.uHold, addr)
	big = nil // 全部类型化引用已释放：pin 是唯一保活者（容器对 GC 不可见）

	for i := 0; i < pinGCs+1; i++ {
		runtime.GC()
	}
	raw := readBigRaw(w.uHold[0])
	if uintptr(unsafe.Pointer(raw)) != addr {
		failf("phase=pinner worker=%d round=%d seed=%d variant=uintptrHold: pinned object MOVED addr=%x want=%x",
			w.id, r, gSeed, uintptr(unsafe.Pointer(raw)), addr)
	}
	checks := verifyBigRaw("uintptrHold-pinned", seed, seq, raw)
	if wk.Value() != raw {
		failf("phase=pinner worker=%d round=%d seed=%d variant=uintptrHold: weak lost while pinned (pin 未保活?)", w.id, r, gSeed)
	}
	if w.fin.Load() != before {
		failf("phase=pinner worker=%d round=%d seed=%d variant=uintptrHold: finalizer ran while pinned", w.id, r, gSeed)
	}
	atomic.AddInt64(&beats, 1)
	p.Unpin()
	w.uHold[0] = 0
	raw = nil
	runtime.GC()
	runtime.GC()
	w.waitFinalizer(before, "uintptrHold", r)
	waitWeakNil(w, r, "uintptrHold", wk)
	return checks
}

// vNonHeap: Pin 栈地址/全局地址/func 值/nil——runtime 允许的 no-op 路径，不得 panic，
// 也不得影响其他对象的正常回收（哨兵对象照常被终结）。
func (w *worker) vNonHeap(r int64) int64 {
	seed := w.seed
	seq := r*100 + 9
	before := w.fin.Load()

	local := int64(0x1234)
	f := func() int { return 1 }
	var p runtime.Pinner
	p.Pin(unsafe.Pointer(&local))       // 栈地址：no-op
	p.Pin(unsafe.Pointer(gGlobalTarget)) // 全局地址：no-op
	p.Pin(unsafe.Pointer(&f))           // func 值地址：no-op
	// 注：Pin(nil)（无类型 nil）按 runtime 设计 panic（"argument is nil"）；
	// 类型化的 unsafe.Pointer(nil) 才是允许的 no-op 路径。
	p.Pin(unsafe.Pointer(nil))

	// 非堆 pin 不阻塞正常回收：哨兵对象应被正常终结。
	sentry := nodeFor(seed, seq*1000+77)
	runtime.SetFinalizer(sentry, w.finNode(seq))
	wk := weak.Make(sentry)
	sentry = nil
	runtime.GC()
	runtime.GC()
	w.waitFinalizer(before, "nonHeap-sentry", r)
	waitWeakNil(w, r, "nonHeap-sentry", wk)

	p.Unpin()
	if local != 0x1234 {
		failf("phase=pinner worker=%d round=%d seed=%d variant=nonHeap: stack local corrupted", w.id, r, gSeed)
	}
	if gGlobalTarget.v != 0x5EED || gGlobalTarget.id != -1 {
		failf("phase=pinner worker=%d round=%d seed=%d variant=nonHeap: global target corrupted", w.id, r, gSeed)
	}
	_ = f()
	atomic.AddInt64(&beats, 1)
	return 3
}

type variant struct {
	name string
	run  func(w *worker, r int64) int64
}

var variants = []variant{
	{"whole", (*worker).vWhole},
	{"interior", (*worker).vInterior},
	{"arrayElem", (*worker).vArrayElem},
	{"sliceElem", (*worker).vSliceElem},
	{"ifaceBox", (*worker).vIfaceBox},
	{"multiPinner", (*worker).vMultiPinner},
	{"stackHeapRef", (*worker).vStackHeapRef},
	{"uintptrHold", (*worker).vUintptrHold},
	{"nonHeap", (*worker).vNonHeap},
}

func (w *worker) round(r int64) {
	v := int((r + w.id*3) % int64(len(variants)))
	sh := variants[v]
	checks := sh.run(w, r)
	w.checks += checks
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
	r := int64(0)
	for {
		if seconds > 0 {
			if !time.Now().Before(deadline) {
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

// gcChurn 后台 GC 压力；GOMAXPROCS=1（window/soak-single）时让出。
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
				failf("phase=watchdog seed=%d gomaxprocs=%d: no worker progress for %s (beats=%d)",
					gSeed, runtime.GOMAXPROCS(0), time.Since(lastChange), cur)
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

// preflightPinner 先验证 Pinner 基本路径（钉住→GC→校验→解绑），失败带明确上下文。
func preflightPinner(seed uint64) {
	n := nodeFor(seed, -100)
	wantV := n.v
	var p runtime.Pinner
	p.Pin(unsafe.Pointer(n))
	runtime.GC()
	if n.v != wantV {
		failf("phase=preflight seed=%d: node corrupted across GC while pinned (pin 基本路径失败)", seed)
	}
	p.Unpin()
	runtime.KeepAlive(n)
}

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 32)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed

	preflightPinner(seed)
	runtime.GC()
	startBase := runtime.NumGoroutine()

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d heartbeat=%ds fixed_rounds=%d variants=%d pin_gcs=%d big_bytes=%d array_bytes=%d\n",
		scenarioName, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed,
		seconds, workers, hb, fixed, len(variants), pinGCs, unsafe.Sizeof(Big{}), bigArrLen*8)

	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: int64(i), seed: seed*1000 + uint64(i)*7919 + 1}
	}

	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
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
	var roundsTotal, checksTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		checksTotal += w.checks
		if seconds == 0 && w.next != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}
	if atomic.LoadInt64(&beats) == 0 {
		failf("phase=final seed=%d: no progress beats", seed)
	}

	// quiesce + goroutine 基线。
	ng := waitGoroutines(startBase, 5*time.Second)
	if ng > startBase+8 {
		failf("phase=final seed=%d: goroutine baseline exceeded: final=%d start=%d", seed, ng, startBase)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d variants=%d checks=%d finalizers=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d gomaxprocs=%d\n",
		roundsTotal, len(variants), checksTotal, sumFin(ws), atomic.LoadInt64(&gcCycles),
		m.NumGC, m.HeapAlloc, m.HeapObjects, startBase, ng, runtime.GOMAXPROCS(0))
	fmt.Printf("STRESS PASS %s\n", scenarioName)
}

func sumFin(ws []*worker) int64 {
	var s int64
	for _, w := range ws {
		s += w.fin.Load()
	}
	return s
}
