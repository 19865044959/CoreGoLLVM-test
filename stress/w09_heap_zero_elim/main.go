// W09: 堆对象零初始化消除（GoHeapObjAccess + GoCallocize + GoReplaceZeroAllocs）。
//
// 每个 worker 每轮按 seed/轮次轮换顺序执行 5 种形态：
//
//	A 条件部分初始化：newBig() 后只按 seed 写部分字段组，立即 runtime.GC()；
//	  未写字段必须仍为零（GC 扫描不得读到垃圾），再补齐其余字段并 GC 全量校验；
//	B 大 makeslice 立即 GC：make([]*node, 4096..65536) 不写任何元素就 GC
//	  （calloc 化后必须全零），全量校验 nil 后再填充、再 GC 校验；
//	C 大结构体数组：make([]Kv, N)（含 string/*node/[]byte/any）分配后立即 GC 全零；
//	  填充 → 删除窗口显式置零 → GC → 重填 → 校验；另做 reslice 截断/恢复校验；
//	D zero-size/zerobase：new(struct{})、make([]struct{}, N)、make([]*node,0,16)
//	  的 cap 区域；分配后 GC，cap 区必须全零，随后 append 使用并校验；
//	E 条件互斥分支：两支初始化不同字段组，seed 决定走哪支，另一支字段必须保持零。
//
// 每轮包含多次“分配后立即 GC”的窗口；gcChurn 并行持续分配 + GC。
// 若 pass 错误消除零初始化、或把未初始化内存 calloc 化，脏槽复用与 clobberfree 会以
// 非零指针字段、canary 损坏或 GC 崩溃的形式暴露。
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
	scenario = "w09_heap_zero_elim"

	bigGroupN = 5

	kvArrMin = 4096
	kvArrMax = 16384
	slabMin  = 4096
	slabMax  = 65536

	nodeTag int64 = 0x7709
)

type node struct {
	id  int64
	v   int64
	tag int64
}

func newNode(id int64) *node { return &node{id: id, v: id*3 + 1, tag: nodeTag} }

func (n *node) is(id int64) bool {
	return n != nil && n.id == id && n.v == id*3+1 && n.tag == nodeTag
}

// Big 是 GoHeapObjAccess/GoCallocize 的目标：26 个指针字段、400B。
// 字段按 5 组组织，条件初始化以组为单位，组内字段可单独校验。
type Big struct {
	p0, p1, p2, p3, p4, p5, p6, p7 *node
	s0, s1, s2, s3                   []*node
	m0, m1                           map[int64]*node
	t0, t1                           string
	b0, b1                           []byte
	a0, a1                           any
	f0, f1                           func() int64
	q0, q1                           *int64
	r0, r1                           *[8]byte
	pad                              [64]byte
}

//go:noinline
func newBig() *Big { return &Big{} }

type Kv struct {
	k string
	p *node
	b []byte
	a any
	n int64
}

func mix64(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	x ^= x >> 31
	return x
}

func strWant(seed uint64, id int64) string {
	return fmt.Sprintf("w09-%d-%d", seed, id)
}

func byteWant(seed uint64, id int64, i int) byte {
	return byte(mix64(seed^uint64(id)*0x9E3779B97F4A7C15^uint64(i)*0x27D4EB2F165667C5) >> 13)
}

func intWant(seed uint64, id int64) int64 {
	v := int64(mix64(seed^uint64(id)*0xD1B54A32D192ED03^0xA5A5A5A5) & 0x7FFFFFFFFFFFFFFF)
	if v == 0 {
		v = 0x5DEECE66D
	}
	return v
}

func arrWant(seed uint64, id int64) [8]byte {
	var a [8]byte
	for i := range a {
		a[i] = byteWant(seed, id, i)
	}
	return a
}

func bytesWant(b []byte, seed uint64, id int64) bool {
	for i := range b {
		if b[i] != byteWant(seed, id, i) {
			return false
		}
	}
	return true
}

type worker struct {
	id   int64
	seed uint64

	bigKeep  *Big
	prevBig  *Big
	slabKeep []*node
	prevSlab []*node
	kvKeep   []Kv

	rounds  int64
	checks  int64
	gcCalls int64
}

func (w *worker) baseID(r int64, form int64) int64 {
	return w.id*1_000_000_000 + r*1_000_000 + form*100_000
}

// partialMask 返回本轮要初始化的字段组集合；保证至少 1 组写、至少 1 组不写。
func (w *worker) partialMask(r int64) uint32 {
	h := mix64(w.seed ^ uint64(r)*0x9E3779B97F4A7C15)
	n := 1 + int(h%4) // 1..4 组
	start := int((h >> 8) % bigGroupN)
	var mask uint32
	for i := 0; i < n; i++ {
		mask |= 1 << uint((start+i)%bigGroupN)
	}
	return mask
}

func (w *worker) fillGroup(b *Big, g int, base int64) {
	switch g {
	case 0:
		b.p0 = newNode(base + 0)
		b.p1 = newNode(base + 1)
		b.p2 = newNode(base + 2)
		b.p3 = newNode(base + 3)
		b.p4 = newNode(base + 4)
		b.p5 = newNode(base + 5)
		b.p6 = newNode(base + 6)
		b.p7 = newNode(base + 7)
	case 1:
		b.s0 = []*node{newNode(base + 10), newNode(base + 11)}
		b.s1 = []*node{newNode(base + 12), newNode(base + 13)}
		b.s2 = []*node{newNode(base + 14)}
		b.s3 = []*node{newNode(base + 15), newNode(base + 16)}
		b.m0 = map[int64]*node{base + 100: newNode(base + 101)}
		b.m1 = map[int64]*node{base + 102: newNode(base + 103), base + 104: newNode(base + 105)}
	case 2:
		b.t0 = strWant(w.seed, base+200)
		b.t1 = strWant(w.seed, base+201)
		b.b0 = make([]byte, 16)
		for i := range b.b0 {
			b.b0[i] = byteWant(w.seed, base+202, i)
		}
		b.b1 = make([]byte, 24)
		for i := range b.b1 {
			b.b1[i] = byteWant(w.seed, base+203, i)
		}
	case 3:
		b.a0 = newNode(base + 300)
		b.a1 = strWant(w.seed, base+301)
		b.f0 = func() int64 { return intWant(w.seed, base+400) }
		b.f1 = func() int64 { return intWant(w.seed, base+401) }
	case 4:
		q0 := intWant(w.seed, base+500)
		b.q0 = &q0
		q1 := intWant(w.seed, base+501)
		b.q1 = &q1
		r0 := arrWant(w.seed, base+502)
		b.r0 = &r0
		r1 := arrWant(w.seed, base+503)
		b.r1 = &r1
	}
}

func (w *worker) checkPad(b *Big, form string, r int64) {
	for i, c := range b.pad {
		if c != 0 {
			failf("form=%s worker=%d round=%d: Big.pad[%d]=%#x not zero", form, w.id, r, i, c)
		}
	}
}

// checkGroup 校验一组字段：filled=true 校验 canary，false 校验严格零值。
func (w *worker) checkGroup(b *Big, g int, filled bool, base int64, form string, r int64) {
	switch g {
	case 0:
		ps := []*node{b.p0, b.p1, b.p2, b.p3, b.p4, b.p5, b.p6, b.p7}
		for i, p := range ps {
			if filled {
				if !p.is(base + int64(i)) {
					failf("form=%s worker=%d round=%d: group0 p%d lost/corrupted (want id=%d)", form, w.id, r, i, base+int64(i))
				}
			} else if p != nil {
				failf("form=%s worker=%d round=%d: group0 p%d not zero after immediate GC (zero-init eliminated/dirty slot)", form, w.id, r, i)
			}
		}
	case 1:
		ss := [4][]*node{b.s0, b.s1, b.s2, b.s3}
		if filled {
			wantLen := [4]int{2, 2, 1, 2}
			wantID := [4][2]int64{{base + 10, base + 11}, {base + 12, base + 13}, {base + 14, 0}, {base + 15, base + 16}}
			for i := range ss {
				if len(ss[i]) != wantLen[i] {
					failf("form=%s worker=%d round=%d: group1 s%d len=%d want=%d", form, w.id, r, i, len(ss[i]), wantLen[i])
				}
				for j := 0; j < wantLen[i]; j++ {
					if !ss[i][j].is(wantID[i][j]) {
						failf("form=%s worker=%d round=%d: group1 s%d[%d] corrupted (want id=%d)", form, w.id, r, i, j, wantID[i][j])
					}
				}
			}
			if b.m0 == nil || len(b.m0) != 1 || !b.m0[base+100].is(base+101) {
				failf("form=%s worker=%d round=%d: group1 m0 lost/corrupted", form, w.id, r)
			}
			if b.m1 == nil || len(b.m1) != 2 || !b.m1[base+102].is(base+103) || !b.m1[base+104].is(base+105) {
				failf("form=%s worker=%d round=%d: group1 m1 lost/corrupted", form, w.id, r)
			}
		} else {
			for i := range ss {
				if ss[i] != nil {
					failf("form=%s worker=%d round=%d: group1 s%d not nil after immediate GC", form, w.id, r, i)
				}
			}
			if b.m0 != nil || b.m1 != nil {
				failf("form=%s worker=%d round=%d: group1 map not nil after immediate GC", form, w.id, r)
			}
		}
	case 2:
		if filled {
			if b.t0 != strWant(w.seed, base+200) || b.t1 != strWant(w.seed, base+201) {
				failf("form=%s worker=%d round=%d: group2 string corrupted", form, w.id, r)
			}
			if len(b.b0) != 16 || !bytesWant(b.b0, w.seed, base+202) ||
				len(b.b1) != 24 || !bytesWant(b.b1, w.seed, base+203) {
				failf("form=%s worker=%d round=%d: group2 []byte corrupted", form, w.id, r)
			}
		} else {
			if b.t0 != "" || b.t1 != "" {
				failf("form=%s worker=%d round=%d: group2 string not empty after immediate GC", form, w.id, r)
			}
			if b.b0 != nil || b.b1 != nil {
				failf("form=%s worker=%d round=%d: group2 []byte not nil after immediate GC", form, w.id, r)
			}
		}
	case 3:
		if filled {
			n, ok := b.a0.(*node)
			if !ok || !n.is(base+300) {
				failf("form=%s worker=%d round=%d: group3 interface *node lost/corrupted", form, w.id, r)
			}
			s, ok := b.a1.(string)
			if !ok || s != strWant(w.seed, base+301) {
				failf("form=%s worker=%d round=%d: group3 interface string corrupted", form, w.id, r)
			}
			if b.f0 == nil || b.f1 == nil || b.f0() != intWant(w.seed, base+400) || b.f1() != intWant(w.seed, base+401) {
				failf("form=%s worker=%d round=%d: group3 func field lost/corrupted", form, w.id, r)
			}
		} else {
			if b.a0 != nil || b.a1 != nil {
				failf("form=%s worker=%d round=%d: group3 interface not nil after immediate GC", form, w.id, r)
			}
			if b.f0 != nil || b.f1 != nil {
				failf("form=%s worker=%d round=%d: group3 func not nil after immediate GC", form, w.id, r)
			}
		}
	case 4:
		if filled {
			if b.q0 == nil || *b.q0 != intWant(w.seed, base+500) ||
				b.q1 == nil || *b.q1 != intWant(w.seed, base+501) {
				failf("form=%s worker=%d round=%d: group4 *int64 corrupted", form, w.id, r)
			}
			if b.r0 == nil || *b.r0 != arrWant(w.seed, base+502) ||
				b.r1 == nil || *b.r1 != arrWant(w.seed, base+503) {
				failf("form=%s worker=%d round=%d: group4 *[8]byte corrupted", form, w.id, r)
			}
		} else {
			if b.q0 != nil || b.q1 != nil || b.r0 != nil || b.r1 != nil {
				failf("form=%s worker=%d round=%d: group4 pointer not nil after immediate GC", form, w.id, r)
			}
		}
	}
	w.checks++
}

// formPartial: A 条件部分初始化 → 立即 GC → 校验零值 → 补齐 → GC → 全量校验。
func (w *worker) formPartial(r int64) {
	base := w.baseID(r, 0)
	w.prevBig = nil
	w.bigKeep = nil
	if r%2 == 1 {
		// 先回收上一轮 Big，增加本轮分配复用脏内存的概率。
		runtime.GC()
		w.gcCalls++
		gcYield()
	}
	b := newBig()
	w.bigKeep = b

	// 显式零写（GoReplaceZeroAllocs 形态）：这些字段可能在下面再被覆盖。
	b.m0 = nil
	b.t0 = ""
	b.b0 = nil

	mask := w.partialMask(r)
	for g := 0; g < bigGroupN; g++ {
		if mask&(1<<uint(g)) != 0 {
			w.fillGroup(b, g, base)
		}
	}

	// 分配后立即 GC：未写字段必须为零，GC 扫描不得读到垃圾。
	runtime.GC()
	w.gcCalls++
	gcYield()
	w.checkPad(b, "partial-post-gc", r)
	for g := 0; g < bigGroupN; g++ {
		w.checkGroup(b, g, mask&(1<<uint(g)) != 0, base, "partial-post-gc", r)
	}

	for g := 0; g < bigGroupN; g++ {
		if mask&(1<<uint(g)) == 0 {
			w.fillGroup(b, g, base)
		}
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	w.checkPad(b, "partial-full-post-gc", r)
	for g := 0; g < bigGroupN; g++ {
		w.checkGroup(b, g, true, base, "partial-full-post-gc", r)
	}
	runtime.KeepAlive(b)
	w.prevBig = b
}

// formSlab: B 大 makeslice 不写元素 → 立即 GC → 全零校验 → 填充 → GC 校验。
func (w *worker) formSlab(r int64) {
	base := w.baseID(r, 1)
	w.prevSlab = nil
	w.slabKeep = nil
	if r%2 == 1 {
		// 让上一轮 slab 可被回收/复用，本轮 make 可能拿到脏 span。
		runtime.GC()
		w.gcCalls++
		gcYield()
	}
	n := slabMin + int(mix64(w.seed^uint64(r)*0xBF58476D1CE4E5B9)%uint64(slabMax-slabMin+1))
	s := make([]*node, n)
	w.slabKeep = s

	// 分配后立即 GC（不写任何元素）：calloc 化后必须全零。
	runtime.GC()
	w.gcCalls++
	gcYield()
	for i := 0; i < n; i++ {
		if s[i] != nil {
			failf("form=slab worker=%d round=%d: make([]*node,%d)[%d] non-nil after immediate GC (calloc/zero-init broken)", w.id, r, n, i)
		}
	}

	for i := range s {
		s[i] = newNode(base + int64(i))
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	for i := 0; i < n; i += 97 {
		if !s[i].is(base + int64(i)) {
			failf("form=slab worker=%d round=%d: filled slab[%d] corrupted", w.id, r, i)
		}
		w.checks++
	}
	if n > 0 && (!s[n-1].is(base+int64(n-1)) || !s[0].is(base)) {
		failf("form=slab worker=%d round=%d: filled slab endpoints corrupted", w.id, r)
	}
	w.checks++
	w.prevSlab = s
	w.slabKeep = nil
}

// kvFill 写入/校验 Kv 元素；mode=0 初次填充，mode=1 删除后重填。
func (w *worker) kvFill(arr []Kv, i int, base int64, mode int) {
	id := base + int64(i)
	off := int64(0)
	if mode == 1 {
		off = 500_000
	}
	arr[i] = Kv{
		k: strWant(w.seed, id+off),
		p: newNode(id + 100_000 + off),
		b: []byte{byteWant(w.seed, id+off+200_000, 0), byteWant(w.seed, id+off+200_000, 1), byteWant(w.seed, id+off+200_000, 2)},
	}
	if i%2 == 0 {
		arr[i].a = newNode(id + 300_000 + off)
	} else {
		arr[i].a = strWant(w.seed, id+400_000+off)
	}
	arr[i].n = id + 500_000 + off
}

func (w *worker) kvCheckAt(arr []Kv, i int, base int64, mode int, form string, r int64) {
	v := &arr[i]
	id := base + int64(i)
	off := int64(0)
	if mode == 1 {
		off = 500_000
	}
	if v.k != strWant(w.seed, id+off) {
		failf("form=%s worker=%d round=%d: kv[%d] string corrupted", form, w.id, r, i)
	}
	if !v.p.is(id + 100_000 + off) {
		failf("form=%s worker=%d round=%d: kv[%d] *node corrupted", form, w.id, r, i)
	}
	if len(v.b) != 3 || v.b[0] != byteWant(w.seed, id+off+200_000, 0) ||
		v.b[1] != byteWant(w.seed, id+off+200_000, 1) || v.b[2] != byteWant(w.seed, id+off+200_000, 2) {
		failf("form=%s worker=%d round=%d: kv[%d] []byte corrupted", form, w.id, r, i)
	}
	if i%2 == 0 {
		n, ok := v.a.(*node)
		if !ok || !n.is(id+300_000+off) {
			failf("form=%s worker=%d round=%d: kv[%d] interface *node corrupted", form, w.id, r, i)
		}
	} else {
		s, ok := v.a.(string)
		if !ok || s != strWant(w.seed, id+400_000+off) {
			failf("form=%s worker=%d round=%d: kv[%d] interface string corrupted", form, w.id, r, i)
		}
	}
	if v.n != id+500_000+off {
		failf("form=%s worker=%d round=%d: kv[%d] int64 corrupted", form, w.id, r, i)
	}
	w.checks++
}

func (w *worker) kvCheckZero(arr []Kv, lo, hi int, form string, r int64) {
	for i := lo; i < hi; i++ {
		v := &arr[i]
		if v.k != "" || v.p != nil || v.b != nil || v.a != nil || v.n != 0 {
			failf("form=%s worker=%d round=%d: kv[%d] not zero after immediate GC (k=%q p=%v b=%v a=%v n=%d)",
				form, w.id, r, i, v.k, v.p, v.b, v.a, v.n)
		}
	}
	w.checks++
}

// formKv: C 大结构体数组 → 立即 GC 全零 → 填充 → 删除置零 → 重填。
func (w *worker) formKv(r int64) {
	base := w.baseID(r, 2)
	n := kvArrMin + int(mix64(w.seed^uint64(r)*0x94D049BB133111EB)%uint64(kvArrMax-kvArrMin+1))
	arr := make([]Kv, n)
	w.kvKeep = arr

	runtime.GC()
	w.gcCalls++
	gcYield()
	w.kvCheckZero(arr, 0, n, "kv-post-alloc-gc", r)

	for i := 0; i < n; i++ {
		w.kvFill(arr, i, base, 0)
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	for i := 0; i < n; i += 13 {
		w.kvCheckAt(arr, i, base, 0, "kv-filled-post-gc", r)
	}
	w.kvCheckAt(arr, n-1, base, 0, "kv-filled-post-gc", r)

	// 截断到 n/2 后 GC，再恢复长度：底层数组仍被完整扫描，尾部元素必须保留。
	arr = arr[:n/2]
	runtime.GC()
	w.gcCalls++
	gcYield()
	arr = arr[:n]
	for i := n - 1; i > n/2; i -= 97 {
		w.kvCheckAt(arr, i, base, 0, "kv-reslice-restore", r)
	}
	w.kvCheckAt(arr, n-1, base, 0, "kv-reslice-restore", r)

	// 删除窗口：显式写 Kv{}，GC 后窗口必须为零；重填后校验覆盖。
	win := n / 8
	lo := int(mix64(w.seed^uint64(r)*0x2545F4914F6CDD1D) % uint64(n-win))
	hi := lo + win
	for i := lo; i < hi; i++ {
		arr[i] = Kv{}
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	w.kvCheckZero(arr, lo, hi, "kv-deleted-gc", r)
	if lo > 0 {
		w.kvCheckAt(arr, lo-1, base, 0, "kv-deleted-gc", r)
	}
	if hi < n {
		w.kvCheckAt(arr, hi, base, 0, "kv-deleted-gc", r)
	}

	for i := lo; i < hi; i++ {
		w.kvFill(arr, i, base, 1)
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	for i := lo; i < hi; i += 11 {
		w.kvCheckAt(arr, i, base, 1, "kv-refilled-post-gc", r)
	}
	w.kvCheckAt(arr, hi-1, base, 1, "kv-refilled-post-gc", r)
	if lo > 0 {
		w.kvCheckAt(arr, lo-1, base, 0, "kv-refilled-post-gc", r)
	}
}

// formZeroSize: D zero-size/zerobase 与 make cap 区域。
func (w *worker) formZeroSize(r int64) {
	base := w.baseID(r, 3)

	// new(struct{})：GC 后指针必须仍可解引用。
	zs := make([]*struct{}, 32)
	for i := range zs {
		zs[i] = new(struct{})
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	for i, p := range zs {
		if p == nil {
			failf("form=zerobase worker=%d round=%d: new(struct{})[%d] nil", w.id, r, i)
		}
		_ = *p
	}
	w.checks++

	// make([]struct{}, N)：零尺寸元素，GC 后长度/索引/append 均可用。
	n := 4096 + int(mix64(w.seed^uint64(r)*0x9E3779B97F4A7C15)%61441)
	ss := make([]struct{}, n)
	runtime.GC()
	w.gcCalls++
	gcYield()
	if len(ss) != n {
		failf("form=zerobase worker=%d round=%d: make([]struct{},%d) len=%d", w.id, r, n, len(ss))
	}
	ss[0] = struct{}{}
	ss[n-1] = struct{}{}
	if len(append(ss, struct{}{})) != n+1 {
		failf("form=zerobase worker=%d round=%d: append([]struct{}) len wrong", w.id, r)
	}
	w.checks++

	// make([]*node, 0, 16)：cap 区域分配后立即 GC，16 个指针槽必须全为 nil。
	const capN = 16
	s := make([]*node, 0, capN)
	full := s[:cap(s)]
	if len(full) != capN {
		failf("form=zerobase worker=%d round=%d: s[:cap] len=%d", w.id, r, len(full))
	}
	for i := range full {
		if full[i] != nil {
			failf("form=zerobase worker=%d round=%d: cap[%d] non-nil before GC", w.id, r, i)
		}
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	for i := range full {
		if full[i] != nil {
			failf("form=zerobase worker=%d round=%d: cap[%d] non-nil after immediate GC", w.id, r, i)
		}
	}
	w.checks++

	for i := 0; i < capN; i++ {
		s = append(s, newNode(base+int64(i)))
	}
	if len(s) != capN {
		failf("form=zerobase worker=%d round=%d: append len=%d want=%d", w.id, r, len(s), capN)
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	for i := 0; i < capN; i++ {
		if !s[i].is(base + int64(i)) {
			failf("form=zerobase worker=%d round=%d: cap slot[%d] lost after GC", w.id, r, i)
		}
		w.checks++
	}

	// 槽位复用：截断后重 append，旧槽位被新值覆盖。
	s = s[:8]
	s = append(s, newNode(base+1000))
	runtime.GC()
	w.gcCalls++
	gcYield()
	for i := 0; i < 8; i++ {
		if !s[i].is(base + int64(i)) {
			failf("form=zerobase worker=%d round=%d: reused slot[%d] corrupted", w.id, r, i)
		}
	}
	if !s[8].is(base + 1000) {
		failf("form=zerobase worker=%d round=%d: reused slot[8] corrupted", w.id, r)
	}
	w.checks++
}

// formBranch: E 条件互斥分支，未走分支的字段组必须保持零。
func (w *worker) formBranch(r int64) {
	base := w.baseID(r, 4)
	b := newBig()
	w.bigKeep = b

	var mask uint32
	switch int(mix64(w.seed^uint64(r)*0xD1B54A32D192ED03) % 2) {
	case 0:
		mask = 1<<0 | 1<<1 // p 组 + slice/map 组
	default:
		mask = 1<<2 | 1<<3 | 1<<4 // string/bytes + interface/func + int64/array 组
	}
	for g := 0; g < bigGroupN; g++ {
		if mask&(1<<uint(g)) != 0 {
			w.fillGroup(b, g, base)
		}
	}

	runtime.GC()
	w.gcCalls++
	gcYield()
	w.checkPad(b, "branch-post-gc", r)
	for g := 0; g < bigGroupN; g++ {
		w.checkGroup(b, g, mask&(1<<uint(g)) != 0, base, "branch-post-gc", r)
	}

	for g := 0; g < bigGroupN; g++ {
		if mask&(1<<uint(g)) == 0 {
			w.fillGroup(b, g, base)
		}
	}
	runtime.GC()
	w.gcCalls++
	gcYield()
	for g := 0; g < bigGroupN; g++ {
		w.checkGroup(b, g, true, base, "branch-full-post-gc", r)
	}
	runtime.KeepAlive(b)
}

func (w *worker) round(r int64) {
	order := int((uint64(r) + uint64(w.id)) % 5)
	for k := 0; k < 5; k++ {
		switch (order + k) % 5 {
		case 0:
			w.formPartial(r)
		case 1:
			w.formSlab(r)
		case 2:
			w.formKv(r)
		case 3:
			w.formZeroSize(r)
		case 4:
			w.formBranch(r)
		}
	}
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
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
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 8, 1, 1000000))
	gSeed = seed

	if unsafe.Sizeof(Big{}) < 384 {
		failf("phase=preflight: Big size=%d want>=384", unsafe.Sizeof(Big{}))
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds big_size=%d big_groups=%d slab=%d..%d kv=%d..%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		unsafe.Sizeof(Big{}), bigGroupN, slabMin, slabMax, kvArrMin, kvArrMax)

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
	fmt.Printf("metrics: rounds=%d checks=%d explicit_gc=%d gc_churn=%d workers=%d big_size=%d big_groups=%d slab_max=%d kv_max=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		rounds, checks, gcs, atomic.LoadInt64(&gcCycles), workers, unsafe.Sizeof(Big{}), bigGroupN,
		slabMax, kvArrMax, m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
