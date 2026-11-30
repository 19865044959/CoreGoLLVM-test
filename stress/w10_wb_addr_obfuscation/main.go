// W10: 写屏障 + GoRemoveStackWriteBarriers 地址判定的定向压力。
//
// 每个 worker 先构造并按两轮 runtime.GC() 晋升老年代：
//   - 一个 oldBig：f[1024] 个 obField，每元素 4 个指针字段（*node/[]*node/map/any），
//     共 4096 个指针字段（~57KB 大对象）；
//   - 一个 []*node slab（10000 项）。
//
// 每轮把年轻链（8 节点）经 8 条地址混淆路径写入老对象，每条路径写入后立即
// runtime.GC()，再经合法类型引用读回 young 链并校验：
//
//	a uintptr 绕一圈同址：uintptr(unsafe.Pointer(&old.f[idx].p)) + opaquelZero
//	b *[8]byte 视图 + 偏移：(**[8]byte)(unsafe.Pointer(&old.f[idx].p))，&b[0] 回转
//	c 嵌套 struct 字段指针算术：base := unsafe.Pointer(&old.inner); unsafe.Add(base, off)
//	d interface 拆装：var i any = old; i.(*oldBig).f[idx].p = young
//	e slice 别名：unsafe.Slice((*unsafe.Pointer)(unsafe.Pointer(&old.f[idx].p)), 1)[0] = young
//	f slab 元素别名：同上，目标为 w.slab[idx]
//	g 堆上 big 的局部指针别名：lb := old; lb.f[idx].i / lb.f[idx].s / lb.inner.g = young
//	h 栈上局部 big 的字段：noinline 函数向 *stackBig 直接写（允许删除屏障的形态）
//
// 若地址判定错误（把堆地址当栈地址而删除屏障）或写屏障漏发，young 链会被错误回收；
// GC 后读回 id/v/tag/pay 即失败。每轮另做老对象全量抽查。
// -race 下 uintptr 往返路径带 //go:nocheckptr（参考 z04）。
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
	scenario = "w10_wb_addr_obfuscation"

	oldFieldN = 1024 // obField × 4 = 4096 个指针字段
	oldNodeN  = 4096
	slabN     = 10000
	chainN    = 8

	oldTag   int64 = 0x0A10
	youngTag int64 = 0x7710
)

// addrZero 是运行时可变的 0 偏移：阻止编译器把 uintptr 往返折成直接指针运算。
var addrZero uintptr

type node struct {
	id   int64
	v    int64
	tag  int64
	pay  string
	next *node
}

func newOld(id int64) *node {
	return &node{id: id, v: id*5 + 1, tag: oldTag, pay: "old"}
}

func oldOK(n *node, id int64) bool {
	return n != nil && n.id == id && n.v == id*5+1 && n.tag == oldTag && n.pay == "old"
}

func youngStr(seed uint64, id int64) string {
	return fmt.Sprintf("w10-%d-%d", seed, id)
}

func newChain(base int64, seed uint64) *node {
	var head, tail *node
	for i := int64(0); i < chainN; i++ {
		n := &node{id: base + i, v: (base+i)*7 + 3, tag: youngTag, pay: youngStr(seed, base+i)}
		if tail == nil {
			head = n
		} else {
			tail.next = n
		}
		tail = n
	}
	return head
}

type obField struct {
	p *node
	s []*node
	m map[int64]*node
	i any
}

type innerBig struct {
	a *node
	b []*node
	c map[int64]*node
	d any
	e *node
	f *node
	g *node
	h *node
}

// oldBig: f 的 1024 个元素各含 4 个指针字段，合计 4096 个。
type oldBig struct {
	f     [oldFieldN]obField
	inner innerBig
	pad   [64]byte
}

type stackInner struct {
	p *node
	q *node
}

type stackBig struct {
	p      *node
	s      []*node
	m      map[int64]*node
	i      any
	nested stackInner
}

type worker struct {
	id   int64
	seed uint64

	nodes   []*node
	old     *oldBig
	slab    []*node
	sharedS [][]*node
	sharedM []map[int64]*node
	trash   []*node

	rounds  int64
	checks  int64
	gcCalls int64
}

func (w *worker) build() {
	w.nodes = make([]*node, oldNodeN)
	for i := range w.nodes {
		w.nodes[i] = newOld(int64(i))
	}
	w.sharedS = make([][]*node, 16)
	w.sharedM = make([]map[int64]*node, 16)
	for i := 0; i < 16; i++ {
		w.sharedS[i] = []*node{w.nodes[(i*37)%oldNodeN], w.nodes[(i*37+1)%oldNodeN]}
		w.sharedM[i] = map[int64]*node{
			int64(i):       w.nodes[(i*41)%oldNodeN],
			int64(i + 100): w.nodes[(i*43)%oldNodeN],
		}
	}

	w.old = &oldBig{}
	for i := 0; i < oldFieldN; i++ {
		f := &w.old.f[i]
		f.p = w.nodes[i%oldNodeN]
		f.s = w.sharedS[i%16]
		f.m = w.sharedM[i%16]
		f.i = w.nodes[(i*7+3)%oldNodeN]
	}
	w.old.inner.a = w.nodes[11]
	w.old.inner.b = w.sharedS[3]
	w.old.inner.c = w.sharedM[5]
	w.old.inner.d = w.nodes[17]
	w.old.inner.e = w.nodes[19]
	w.old.inner.f = w.nodes[23]
	w.old.inner.g = w.nodes[29]
	w.old.inner.h = w.nodes[31]

	w.slab = make([]*node, slabN)
	for i := range w.slab {
		w.slab[i] = w.nodes[(i*13)%oldNodeN]
	}

	// 两轮 GC：把老对象晋升。
	runtime.GC()
	gcYield()
	runtime.GC()
	gcYield()
}

// ---------- 地址混淆写入路径 ----------

// storeA: uintptr 绕一圈同址（偏移为运行时 0，编译器不可折叠）。
//
//go:noinline
//go:nocheckptr
func storeA(b *oldBig, idx int, base int64, seed uint64) {
	y := newChain(base, seed)
	pp := (**node)(unsafe.Pointer(uintptr(unsafe.Pointer(&b.f[idx].p)) + addrZero))
	*pp = y
}

// storeB: *[8]byte 视图 + 偏移后回转。
//
//go:noinline
func storeB(b *oldBig, idx int, base int64, seed uint64) {
	y := newChain(base, seed)
	raw := (*[8]byte)(unsafe.Pointer(&b.f[idx].p))
	pp := (**node)(unsafe.Pointer(&raw[0]))
	*pp = y
}

// storeC: 嵌套 struct 字段指针算术。
//
//go:noinline
func storeC(b *oldBig, sel int, base int64, seed uint64) {
	y := newChain(base, seed)
	basep := unsafe.Pointer(&b.inner)
	var off uintptr
	switch sel {
	case 0:
		off = unsafe.Offsetof(innerBig{}.a)
	case 1:
		off = unsafe.Offsetof(innerBig{}.e)
	case 2:
		off = unsafe.Offsetof(innerBig{}.f)
	default:
		off = unsafe.Offsetof(innerBig{}.h)
	}
	pp := (**node)(unsafe.Add(basep, off))
	*pp = y
}

// storeD: interface 拆装后写字段。
//
//go:noinline
func storeD(b *oldBig, idx int, base int64, seed uint64) {
	y := newChain(base, seed)
	var i any = b
	i.(*oldBig).f[idx].p = y
}

// storeE: slice 别名写字段。
//
//go:noinline
func storeE(b *oldBig, idx int, base int64, seed uint64) {
	y := newChain(base, seed)
	sl := unsafe.Slice((*unsafe.Pointer)(unsafe.Pointer(&b.f[idx].p)), 1)
	sl[0] = unsafe.Pointer(y)
}

// storeSlab: slab 元素别名的旧→新写。
//
//go:noinline
func storeSlab(slab []*node, idx int, base int64, seed uint64) {
	y := newChain(base, seed)
	sl := unsafe.Slice((*unsafe.Pointer)(unsafe.Pointer(&slab[idx])), 1)
	sl[0] = unsafe.Pointer(y)
}

// storeHeapAlias: 堆上 big 经局部指针别名写多个字段类型。
//
//go:noinline
func storeHeapAlias(b *oldBig, idx int, base int64, seed uint64) {
	y := newChain(base, seed)
	lb := b
	lb.f[idx].i = y
	lb.f[idx].s = []*node{y, y.next}
	lb.inner.g = y
}

// storeStack: 栈上局部 big 的字段写入（地址判定应允许删除屏障）。
// sb 只在调用内被写，不逃逸；调用方在 GC 后仍经栈槽读回 young。
//
//go:noinline
func storeStack(sb *stackBig, base int64, seed uint64) {
	y := newChain(base, seed)
	sb.p = y
	sb.s = []*node{y, y.next, y.next.next}
	sb.m = map[int64]*node{base: y.next}
	sb.i = y.next.next.next
	sb.nested.p = y.next.next.next.next
	sb.nested.q = y.next.next.next.next.next
}

// ---------- 目标/校验 ----------

type targets struct {
	a, b, d, e, g int
	cSel          int
	slab          int
}

type roundBases struct {
	a, b, c, d, e, slab, heapAlias, stack int64
}

func (w *worker) pickTargets(r int64) targets {
	h := mix64(w.seed ^ uint64(r)*0x9E3779B97F4A7C15)
	used := make(map[int]bool, 8)
	pick := func(k int) int {
		x := int((h ^ uint64(k)*0xBF58476D1CE4E5B9) % oldFieldN)
		for used[x] {
			x = (x + 1) % oldFieldN
		}
		used[x] = true
		return x
	}
	return targets{
		a:    pick(1),
		b:    pick(2),
		d:    pick(3),
		e:    pick(4),
		g:    pick(5),
		cSel: int(h % 4),
		slab: int((h >> 7) % slabN),
	}
}

func (w *worker) baseFor(r int64, path int64) int64 {
	return w.id*1_000_000_000 + r*100_000 + path*1_000
}

func (w *worker) innerPtr(sel int) **node {
	switch sel {
	case 0:
		return &w.old.inner.a
	case 1:
		return &w.old.inner.e
	case 2:
		return &w.old.inner.f
	default:
		return &w.old.inner.h
	}
}

func (w *worker) verifyChainAt(head *node, base int64, path string, r int64) {
	n := head
	for i := int64(0); i < chainN; i++ {
		wantID := base + i
		if n == nil {
			failf("path=%s worker=%d round=%d: young chain nil at [%d] (head=%p)", path, w.id, r, i, head)
		}
		if n.id != wantID || n.v != wantID*7+3 || n.tag != youngTag || n.pay != youngStr(w.seed, wantID) {
			failf("path=%s worker=%d round=%d: young[%d] corrupted (id=%d v=%d tag=%#x pay=%q want id=%d)",
				path, w.id, r, i, n.id, n.v, n.tag, n.pay, wantID)
		}
		n = n.next
	}
	if n != nil {
		failf("path=%s worker=%d round=%d: young chain longer than %d", path, w.id, r, chainN)
	}
	w.checks++
}

func (w *worker) checkYoungNode(n *node, wantID int64, path string, r int64) {
	if n == nil || n.id != wantID || n.v != wantID*7+3 || n.tag != youngTag || n.pay != youngStr(w.seed, wantID) {
		failf("path=%s worker=%d round=%d: young node id=%d corrupted/lost", path, w.id, r, wantID)
	}
	w.checks++
}

// verifyWritten 校验本轮到目前为止写过的所有路径（只经合法类型引用读回）。
func (w *worker) verifyWritten(t *targets, bs *roundBases, sb *stackBig, upto int, r int64) {
	if upto >= 1 {
		w.verifyChainAt(w.old.f[t.a].p, bs.a, "a-uintptr", r)
	}
	if upto >= 2 {
		w.verifyChainAt(w.old.f[t.b].p, bs.b, "b-byteview", r)
	}
	if upto >= 3 {
		w.verifyChainAt(*w.innerPtr(t.cSel), bs.c, "c-nested-arith", r)
	}
	if upto >= 4 {
		w.verifyChainAt(w.old.f[t.d].p, bs.d, "d-interface", r)
	}
	if upto >= 5 {
		w.verifyChainAt(w.old.f[t.e].p, bs.e, "e-slice-alias", r)
	}
	if upto >= 6 {
		w.verifyChainAt(w.slab[t.slab], bs.slab, "f-slab-alias", r)
	}
	if upto >= 7 {
		n, ok := w.old.f[t.g].i.(*node)
		if !ok {
			failf("path=g-heap-alias worker=%d round=%d: interface field lost", w.id, r)
		}
		w.verifyChainAt(n, bs.heapAlias, "g-interface-alias", r)
		s := w.old.f[t.g].s
		if len(s) != 2 {
			failf("path=g-heap-alias worker=%d round=%d: slice field len=%d want=2", w.id, r, len(s))
		}
		w.verifyChainAt(s[0], bs.heapAlias, "g-slice-alias", r)
		if s[1] != s[0].next {
			failf("path=g-heap-alias worker=%d round=%d: slice[1] mismatch", w.id, r)
		}
		w.verifyChainAt(w.old.inner.g, bs.heapAlias, "g-inner-alias", r)
	}
	if upto >= 8 {
		w.verifyChainAt(sb.p, bs.stack, "h-stack-write", r)
		if len(sb.s) != 3 {
			failf("path=h-stack-write worker=%d round=%d: stack slice len=%d want=3", w.id, r, len(sb.s))
		}
		w.verifyChainAt(sb.s[0], bs.stack, "h-stack-slice", r)
		if sb.s[1] != sb.s[0].next || sb.s[2] != sb.s[0].next.next {
			failf("path=h-stack-write worker=%d round=%d: stack slice contents wrong", w.id, r)
		}
		mv, ok := sb.m[bs.stack]
		if !ok {
			failf("path=h-stack-write worker=%d round=%d: stack map entry lost", w.id, r)
		}
		w.checkYoungNode(mv, bs.stack+1, "h-stack-map", r)
		iv, ok := sb.i.(*node)
		if !ok {
			failf("path=h-stack-write worker=%d round=%d: stack interface lost", w.id, r)
		}
		w.checkYoungNode(iv, bs.stack+3, "h-stack-iface", r)
		w.checkYoungNode(sb.nested.p, bs.stack+4, "h-stack-nested-p", r)
		w.checkYoungNode(sb.nested.q, bs.stack+5, "h-stack-nested-q", r)
	}
}

func (w *worker) verifyOld(phase string, r int64) {
	for i := 0; i < oldFieldN; i++ {
		f := &w.old.f[i]
		j := i % 16
		wantP := int64(i % oldNodeN)
		wantI := int64((i*7 + 3) % oldNodeN)
		if !oldOK(f.p, wantP) {
			failf("phase=%s worker=%d round=%d: old.f[%d].p corrupted (want id=%d)", phase, w.id, r, i, wantP)
		}
		in, ok := f.i.(*node)
		if !ok || !oldOK(in, wantI) {
			failf("phase=%s worker=%d round=%d: old.f[%d].i corrupted (want id=%d)", phase, w.id, r, i, wantI)
		}
		if len(f.s) != 2 || !oldOK(f.s[0], int64((j*37)%oldNodeN)) || !oldOK(f.s[1], int64((j*37+1)%oldNodeN)) {
			failf("phase=%s worker=%d round=%d: old.f[%d].s corrupted", phase, w.id, r, i)
		}
		if len(f.m) != 2 || !oldOK(f.m[int64(j)], int64((j*41)%oldNodeN)) ||
			!oldOK(f.m[int64(j+100)], int64((j*43)%oldNodeN)) {
			failf("phase=%s worker=%d round=%d: old.f[%d].m corrupted", phase, w.id, r, i)
		}
	}
	if !oldOK(w.old.inner.a, 11) || !oldOK(w.old.inner.e, 19) || !oldOK(w.old.inner.f, 23) ||
		!oldOK(w.old.inner.g, 29) || !oldOK(w.old.inner.h, 31) {
		failf("phase=%s worker=%d round=%d: old.inner *node fields corrupted", phase, w.id, r)
	}
	if len(w.old.inner.b) != 2 || !oldOK(w.old.inner.b[0], int64((3*37)%oldNodeN)) ||
		!oldOK(w.old.inner.b[1], int64((3*37+1)%oldNodeN)) {
		failf("phase=%s worker=%d round=%d: old.inner.b corrupted", phase, w.id, r)
	}
	if len(w.old.inner.c) != 2 || !oldOK(w.old.inner.c[5], int64((5*41)%oldNodeN)) ||
		!oldOK(w.old.inner.c[105], int64((5*43)%oldNodeN)) {
		failf("phase=%s worker=%d round=%d: old.inner.c corrupted", phase, w.id, r)
	}
	if dn, ok := w.old.inner.d.(*node); !ok || !oldOK(dn, 17) {
		failf("phase=%s worker=%d round=%d: old.inner.d corrupted", phase, w.id, r)
	}
	for i := 0; i < slabN; i += 37 {
		if !oldOK(w.slab[i], int64((i*13)%oldNodeN)) {
			failf("phase=%s worker=%d round=%d: slab[%d] corrupted", phase, w.id, r, i)
		}
	}
	if !oldOK(w.slab[slabN-1], int64(((slabN-1)*13)%oldNodeN)) {
		failf("phase=%s worker=%d round=%d: slab tail corrupted", phase, w.id, r)
	}
	w.checks++
}

func (w *worker) restoreField(i int) {
	f := &w.old.f[i]
	j := i % 16
	f.p = w.nodes[i%oldNodeN]
	f.s = w.sharedS[j]
	f.m = w.sharedM[j]
	f.i = w.nodes[(i*7+3)%oldNodeN]
}

func (w *worker) restoreInner(sel int) {
	switch sel {
	case 0:
		w.old.inner.a = w.nodes[11]
	case 1:
		w.old.inner.e = w.nodes[19]
	case 2:
		w.old.inner.f = w.nodes[23]
	default:
		w.old.inner.h = w.nodes[31]
	}
}

func (w *worker) restoreTargets(t *targets) {
	w.restoreField(t.a)
	w.restoreField(t.b)
	w.restoreField(t.d)
	w.restoreField(t.e)
	w.restoreField(t.g)
	w.restoreInner(t.cSel)
	w.old.inner.g = w.nodes[29]
	w.slab[t.slab] = w.nodes[(t.slab*13)%oldNodeN]
}

// gcAndChurn: 显式 GC 后分配一批新 young 垃圾，促使被误回收的槽位被复用/覆写。
func (w *worker) gcAndChurn() {
	runtime.GC()
	w.gcCalls++
	gcYield()
	trash := make([]*node, 64)
	for i := range trash {
		trash[i] = &node{id: -int64(i) - 1, v: 0xDEAD, tag: 0xDEAD, pay: "trash"}
	}
	w.trash = trash
	atomic.AddInt64(&beats, 1)
}

func (w *worker) round(r int64) {
	w.verifyOld("round-start", r)
	t := w.pickTargets(r)
	var bs roundBases
	bs.a = w.baseFor(r, 1)
	bs.b = w.baseFor(r, 2)
	bs.c = w.baseFor(r, 3)
	bs.d = w.baseFor(r, 4)
	bs.e = w.baseFor(r, 5)
	bs.slab = w.baseFor(r, 6)
	bs.heapAlias = w.baseFor(r, 7)
	bs.stack = w.baseFor(r, 8)

	storeA(w.old, t.a, bs.a, w.seed)
	w.gcAndChurn()
	w.verifyWritten(&t, &bs, nil, 1, r)

	storeB(w.old, t.b, bs.b, w.seed)
	w.gcAndChurn()
	w.verifyWritten(&t, &bs, nil, 2, r)

	storeC(w.old, t.cSel, bs.c, w.seed)
	w.gcAndChurn()
	w.verifyWritten(&t, &bs, nil, 3, r)

	storeD(w.old, t.d, bs.d, w.seed)
	w.gcAndChurn()
	w.verifyWritten(&t, &bs, nil, 4, r)

	storeE(w.old, t.e, bs.e, w.seed)
	w.gcAndChurn()
	w.verifyWritten(&t, &bs, nil, 5, r)

	storeSlab(w.slab, t.slab, bs.slab, w.seed)
	w.gcAndChurn()
	w.verifyWritten(&t, &bs, nil, 6, r)

	storeHeapAlias(w.old, t.g, bs.heapAlias, w.seed)
	w.gcAndChurn()
	w.verifyWritten(&t, &bs, nil, 7, r)

	var sb stackBig
	storeStack(&sb, bs.stack, w.seed)
	w.gcAndChurn()
	w.verifyWritten(&t, &bs, &sb, 8, r)
	runtime.KeepAlive(&sb)

	w.restoreTargets(&t)
	w.verifyOld("round-end", r)
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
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
		r++
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	if w.checks == 0 {
		failf("worker=%d seed=%d: no checks executed", w.id, w.seed)
	}
	w.verifyOld("final", r)
}

var (
	beats    int64
	gcCycles int64
	started  int64
	finished int64
	gSeed    uint64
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

func mix64(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	x ^= x >> 31
	return x
}

// gcYield: GOMAXPROCS=1（window）时在显式 GC 后让出 P，避免多 worker 与 gcChurn
// 在单 P 上排队饿死 watchdog。
func gcYield() {
	if runtime.GOMAXPROCS(0) == 1 {
		runtime.Gosched()
		time.Sleep(time.Millisecond)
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
				failf("phase=watchdog seed=%d: 无 worker 进展 %s (beats=%d)", gSeed, time.Since(lastChange), cur)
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

// 把 fatal/panic 的 crash 文本写到 runner 指定的文件（core 不可用的环境用）。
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
	workers := envInt("STRESS_WORKERS", 4, 1, 32)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 12, 1, 1000000))
	gSeed = seed

	if unsafe.Sizeof(uintptr(0)) != 8 {
		failf("phase=preflight: uintptr size=%d, 本场景的 *[8]byte 视图要求 64 位", unsafe.Sizeof(uintptr(0)))
	}
	if unsafe.Sizeof(oldBig{}) < 4096*8 {
		failf("phase=preflight: oldBig size=%d want>=%d", unsafe.Sizeof(oldBig{}), 4096*8)
	}
	addrZero = 0

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds old_fields=%d old_size=%d slab=%d chain=%d paths=8\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		oldFieldN*4, unsafe.Sizeof(oldBig{}), slabN, chainN)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: int64(i), seed: seed*1000 + uint64(i) + 1}
	}

	var wg sync.WaitGroup
	for _, w := range ws {
		wg.Add(1)
		go func(w *worker) {
			defer wg.Done()
			w.run(seconds, deadline, fixed)
		}(w)
	}
	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	wg.Wait()
	close(stop)
	aux.Wait()

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("phase=final seed=%d: started=%d finished=%d workers=%d", seed, s, f, workers)
	}

	var rounds, checks, gcs int64
	for _, w := range ws {
		rounds += w.rounds
		checks += w.checks
		gcs += w.gcCalls
		if seconds == 0 && w.rounds != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.rounds, fixed)
		}
	}
	if rounds == 0 || checks == 0 {
		failf("phase=final seed=%d: no rounds/checks completed (rounds=%d checks=%d)", seed, rounds, checks)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d checks=%d explicit_gc=%d gc_churn=%d workers=%d old_fields=%d old_size=%d slab=%d chain=%d paths=8 heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		rounds, checks, gcs, atomic.LoadInt64(&gcCycles), workers, oldFieldN*4, unsafe.Sizeof(oldBig{}),
		slabN, chainN, m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
