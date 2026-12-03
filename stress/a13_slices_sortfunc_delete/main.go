// A13: slices 泛型函数（P2，stdlib 审计 G5）。
// 目标：把 slices 包的泛型实例化 + 内部 unsafe 指针算术（pdqsort/Delete/Insert/Clone）逼到 GC 注入压力下——
// slices.SortFunc([]*Big, cmp) 比较器闭包捕获全局/局部对象且比较器内触发 runtime.GC()（pdqsort 进行中），
// 排序后校验严格有序 + 元素指针集合不变 + canary；值排序 []Big（272B 大值搬移）；
// BinarySearchFunc 命中/缺失/边界；Delete 重叠与边界区间 + 尾部清零；Compact/CompactFunc 指针相等语义；
// Insert 头/中/尾/扩容/空插入；Clone 浅拷贝共享身份语义 + GC 后双份有效。
package main

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenario = "a13_slices_sortfunc_delete"

	sortN      = 512 // []*Big 排序规模（含约 8% nil 元素）
	valN       = 256 // []Big 值排序规模
	keyMod     = 1024
	delN       = 64  // Delete 矩阵基底
	gcEveryPtr = 512 // 指针排序比较器每 N 次调用触发一次 GC
	gcEveryVal = 256 // 值排序比较器每 N 次调用触发一次 GC
)

// Big：>264B 含指针的排序元素（reflect preflight 校验尺寸）。
type Big struct {
	key  int64
	id   int64
	v    int64
	tag  int32
	_    int32
	next *Big
	data []byte
	str  string
	pad  [24]uint64
}

// capture：比较器闭包捕获的局部对象（转义到堆），排序后校验未被 GC 破坏。
type capture struct {
	off   int64
	magic [8]int64
}

var (
	beats     int64
	cmpCalls  int64
	gcInjects int64
	started   int64
	finished  int64
	gSeed     uint64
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

type rng64 struct{ s uint64 }

func (r *rng64) next() uint64 {
	x := r.s
	x ^= x << 13
	x ^= x >> 7
	x ^= x << 17
	r.s = x
	return x
}

func nodeMagic(seed uint64, id int64) int64 {
	return int64(seed*0x9E3779B97F4A7C15 ^ uint64(id)*0xBF58476D1CE4E5B9)
}

func intCmp(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// keyPrime：排序键的确定性派生（与比较器内一致，用于独立校验有序性）。
func keyPrime(key, off int64) int64 {
	return (key + off) % keyMod
}

func newBig(key, id int64, seed uint64) *Big {
	b := &Big{
		key:  key,
		id:   id,
		v:    nodeMagic(seed, id),
		data: make([]byte, 8),
		str:  "b" + strconv.FormatInt(id, 36),
	}
	for i := range b.data {
		b.data[i] = byte(id*31 + int64(i))
	}
	return b
}

func makeCapture(off int64) *capture {
	c := &capture{off: off}
	for i := range c.magic {
		c.magic[i] = off*31 + int64(i)*7919
	}
	return c
}

func checkCapture(c *capture) bool {
	for i := range c.magic {
		if c.magic[i] != c.off*31+int64(i)*7919 {
			return false
		}
	}
	return true
}

type worker struct {
	id          int64
	seed        uint64
	rounds      int64
	next        int64
	checks      int64
	lastR       int64
	lastOff     int64
	lastSorted  []*Big // 上一轮排序结果（堆保留，final 复核）
	lastVals    []Big
	lastValsOff int64
	lastCloned  []*Big
}

func (w *worker) baseID() int64 { return w.id * 1_000_000_000 }

func (w *worker) checkBig(b *Big, wantKey, wantID int64, tag string) {
	if b == nil {
		failf("phase=%s worker=%d seed=%d: nil *Big (元素丢失/UAF)", tag, w.id, w.seed)
	}
	if b.v != nodeMagic(w.seed, b.id) {
		failf("phase=%s worker=%d seed=%d: canary mismatch id=%d v=%#x want=%#x (元素内容损坏)",
			tag, w.id, w.seed, b.id, b.v, nodeMagic(w.seed, b.id))
	}
	if wantKey >= 0 && b.key != wantKey {
		failf("phase=%s worker=%d seed=%d: key=%d want=%d", tag, w.id, w.seed, b.key, wantKey)
	}
	if wantID >= 0 && b.id != wantID {
		failf("phase=%s worker=%d seed=%d: id=%d want=%d", tag, w.id, w.seed, b.id, wantID)
	}
	if b.str != "b"+strconv.FormatInt(b.id, 36) {
		failf("phase=%s worker=%d seed=%d: str corrupted id=%d", tag, w.id, w.seed, b.id)
	}
	w.checks++
	atomic.AddInt64(&beats, 1)
}

// gcInject：显式 GC 窗口（slices 操作之间 / 操作之后）。
//
//go:noinline
func (w *worker) gcInject(tag string) {
	tmp := make([]*Big, 16)
	for i := range tmp {
		tmp[i] = newBig(int64(i), w.baseID()+int64(i)+1<<50, w.seed)
	}
	runtime.GC()
	atomic.AddInt64(&gcInjects, 1)
	atomic.AddInt64(&beats, 1)
	runtime.KeepAlive(tmp)
	_ = tag
}

// identityMultiset：指针多重集（nil 也计）。
func identityMultiset(s []*Big) map[*Big]int {
	m := make(map[*Big]int, len(s))
	for _, p := range s {
		m[p]++
	}
	return m
}

// sortPhase：slices.SortFunc([]*Big, cmp)——比较器捕获全局计数 + 局部 cap 对象，比较器内触发 GC。
func (w *worker) sortPhase(r int64, rng *rng64) []*Big {
	off := int64(rng.next() % keyMod)
	w.lastOff = off
	sl := make([]*Big, sortN)
	for i := 0; i < sortN; i++ {
		if i%13 == 5 {
			sl[i] = nil // 约 8% nil 元素：pdqsort 含 nil 指针的排序面
			continue
		}
		key := int64((i*377 + int(r)*131) % keyMod) // gcd(377,1024)==1 → 互异
		sl[i] = newBig(key, w.baseID()+int64(i), w.seed)
	}
	before := identityMultiset(sl)
	capObj := makeCapture(off)
	cmp := func(x, y *Big) int {
		if atomic.AddInt64(&cmpCalls, 1)%gcEveryPtr == 0 {
			// pdqsort 内部 unsafe 指针算术进行中触发 GC：元素只应在 slice backing 内。
			runtime.GC()
			atomic.AddInt64(&gcInjects, 1)
		}
		if x == nil && y == nil {
			return 0
		}
		if x == nil {
			return -1
		}
		if y == nil {
			return 1
		}
		return intCmp(keyPrime(x.key, capObj.off), keyPrime(y.key, capObj.off))
	}
	slices.SortFunc(sl, cmp)
	w.gcInject("sort.after")

	if len(sl) != sortN {
		failf("phase=sort worker=%d round=%d seed=%d: len=%d want=%d", w.id, r, w.seed, len(sl), sortN)
	}
	if !checkCapture(capObj) {
		failf("phase=sort worker=%d round=%d seed=%d: 比较器闭包捕获对象被 GC 破坏", w.id, r, w.seed)
	}
	// 有序性（独立公式复核）：nil 全在前，其后 keyPrime 严格递增（key 互异）。
	seenNonNil := false
	for i := 0; i < sortN; i++ {
		if sl[i] == nil {
			if seenNonNil {
				failf("phase=sort worker=%d round=%d seed=%d: nil 出现在非 nil 之后 (idx=%d)", w.id, r, w.seed, i)
			}
			continue
		}
		seenNonNil = true
		w.checkBig(sl[i], -1, -1, "sort.elem")
		if i > 0 && sl[i-1] != nil && keyPrime(sl[i-1].key, off) >= keyPrime(sl[i].key, off) {
			failf("phase=sort worker=%d round=%d seed=%d: 非严格递增 idx=%d", w.id, r, w.seed, i)
		}
	}
	// 元素集合等价：排序不增不减、不改元素身份。
	after := identityMultiset(sl)
	if len(after) != len(before) {
		failf("phase=sort worker=%d round=%d seed=%d: 元素多重集基数 %d -> %d", w.id, r, w.seed, len(before), len(after))
	}
	for p, n := range before {
		if after[p] != n {
			failf("phase=sort worker=%d round=%d seed=%d: 元素身份/计数改变 (排序丢失或复制元素)", w.id, r, w.seed)
		}
	}
	return sl
}

// searchPhase：slices.BinarySearchFunc 命中 / 缺失 / 边界。
func (w *worker) searchPhase(r int64, rng *rng64, off int64) {
	sn := make([]*Big, valN)
	for i := 0; i < valN; i++ {
		key := int64((i*257 + int(r)*7) % keyMod) // gcd(257,1024)==1 → 互异
		sn[i] = newBig(key, w.baseID()+int64(i)+50000, w.seed)
	}
	searchCmp := func(x *Big, t int64) int { return intCmp(keyPrime(x.key, off), t) }
	slices.SortFunc(sn, func(a, b *Big) int { return intCmp(keyPrime(a.key, off), keyPrime(b.key, off)) })
	w.gcInject("search.sort")

	// 每元素可命中且位置等于下标。
	for i, e := range sn {
		t := keyPrime(e.key, off)
		idx, found := slices.BinarySearchFunc(sn, t, searchCmp)
		if !found || idx != i || sn[idx] != e {
			failf("phase=search worker=%d round=%d seed=%d: elem %d miss idx=%d found=%v", w.id, r, w.seed, i, idx, found)
		}
	}
	// 缺失目标：插入位置 == 小于 t 的元素个数（独立线性推断）。
	gaps := 0
	for i := 0; i < valN && gaps < 8; i++ {
		var t int64
		if i == 0 {
			t = keyPrime(sn[0].key, off) - 1
		} else {
			t = keyPrime(sn[i-1].key, off) + 1
			if t >= keyPrime(sn[i].key, off) {
				continue
			}
		}
		if t < -1 {
			continue
		}
		idx, found := slices.BinarySearchFunc(sn, t, searchCmp)
		if found {
			failf("phase=search worker=%d round=%d seed=%d: 缺失目标 %d 被命中", w.id, r, w.seed, t)
		}
		want := i
		if t < keyPrime(sn[0].key, off) {
			want = 0
		}
		if idx != want {
			failf("phase=search worker=%d round=%d seed=%d: 缺失目标 %d 插入位置 %d want %d", w.id, r, w.seed, t, idx, want)
		}
		gaps++
	}
	// 边界：左越界与右越界。
	if idx, found := slices.BinarySearchFunc(sn, int64(-5), searchCmp); found || idx != 0 {
		failf("phase=search worker=%d round=%d seed=%d: 左边界 idx=%d found=%v", w.id, r, w.seed, idx, found)
	}
	if idx, found := slices.BinarySearchFunc(sn, int64(keyMod+5), searchCmp); found || idx != len(sn) {
		failf("phase=search worker=%d round=%d seed=%d: 右边界 idx=%d found=%v", w.id, r, w.seed, idx, found)
	}
	w.gcInject("search.absent")
}

// valueSortPhase：slices.SortFunc([]Big, cmp)——272B 大值搬移（typedmemmove 面），key 有重复。
func (w *worker) valueSortPhase(r int64, rng *rng64) []Big {
	off := int64(rng.next() % keyMod)
	w.lastValsOff = off
	vals := make([]Big, valN)
	keyCounts := map[int64]int{}
	for i := 0; i < valN; i++ {
		key := int64((i * 3) % 64) // 只有 64 个键 → 大量重复，验证非严格有序
		vals[i] = *newBig(key, w.baseID()+int64(i)+100000, w.seed)
		keyCounts[key]++
	}
	cmp := func(a, b Big) int {
		if atomic.AddInt64(&cmpCalls, 1)%gcEveryVal == 0 {
			runtime.GC()
			atomic.AddInt64(&gcInjects, 1)
		}
		return intCmp(keyPrime(a.key, off), keyPrime(b.key, off))
	}
	slices.SortFunc(vals, cmp)
	w.gcInject("valsort.after")

	if len(vals) != valN {
		failf("phase=valsort worker=%d round=%d seed=%d: len=%d", w.id, r, w.seed, len(vals))
	}
	for i := 0; i < valN; i++ {
		w.checkBig(&vals[i], -1, -1, "valsort.elem")
		if i > 0 && keyPrime(vals[i-1].key, off) > keyPrime(vals[i].key, off) {
			failf("phase=valsort worker=%d round=%d seed=%d: 非单调 idx=%d", w.id, r, w.seed, i)
		}
	}
	after := map[int64]int{}
	for i := range vals {
		after[vals[i].key]++
	}
	for k, n := range keyCounts {
		if after[k] != n {
			failf("phase=valsort worker=%d round=%d seed=%d: key=%d 计数 %d -> %d", w.id, r, w.seed, k, n, after[k])
		}
	}
	return vals
}

// deletePhase：slices.Delete 重叠/边界区间 + GC + 尾部清零。
func (w *worker) deletePhase(r int64) {
	base := make([]*Big, delN)
	for i := 0; i < delN; i++ {
		base[i] = newBig(int64(i), w.baseID()+int64(i)+200000, w.seed)
	}
	pairs := [][2]int{
		{0, 0}, {delN, delN}, {0, delN}, {1, 1}, {0, 1}, {delN - 1, delN},
		{16, 32}, {8, 48}, {5, 5}, {3, 60}, {0, 32}, {32, delN}, {16, 17}, {40, 41},
	}
	for _, pr := range pairs {
		i, j := pr[0], pr[1]
		s := slices.Clone(base)
		d := slices.Delete(s, i, j)
		w.gcInject("delete.op")
		wantLen := delN - (j - i)
		if len(d) != wantLen {
			failf("phase=delete worker=%d round=%d seed=%d: [%d,%d) len=%d want=%d", w.id, r, w.seed, i, j, len(d), wantLen)
		}
		for k := 0; k < i; k++ {
			if d[k] != base[k] {
				failf("phase=delete worker=%d round=%d seed=%d: 前缀元素身份改变 idx=%d", w.id, r, w.seed, k)
			}
		}
		for k := i; k < wantLen; k++ {
			if d[k] != base[k+(j-i)] {
				failf("phase=delete worker=%d round=%d seed=%d: 移动元素身份改变 idx=%d", w.id, r, w.seed, k)
			}
		}
		// 原 header 仍可见：尾部被零化（写屏障 + typedmemclr）。
		for k := wantLen; k < delN; k++ {
			if s[k] != nil {
				failf("phase=delete worker=%d round=%d seed=%d: 尾部未零化 idx=%d", w.id, r, w.seed, k)
			}
		}
		for k := 0; k < wantLen; k++ {
			w.checkBig(d[k], -1, -1, "delete.elem")
		}
	}
	// 同一 backing 上重叠两次 Delete。
	s2 := slices.Clone(base)
	d1 := slices.Delete(s2, 2, 5)
	d2 := slices.Delete(d1, 1, 3)
	w.gcInject("delete.overlap")
	if len(d2) != delN-3-2 {
		failf("phase=delete worker=%d round=%d seed=%d: 重叠 len=%d", w.id, r, w.seed, len(d2))
	}
	if d2[0] != base[0] || d2[1] != base[6] || d2[len(d2)-1] != base[delN-1] {
		failf("phase=delete worker=%d round=%d seed=%d: 重叠区间内容错误", w.id, r, w.seed)
	}
	// 中间 GC 后继续对同一 backing Delete。
	s3 := slices.Clone(base)
	d3 := slices.Delete(s3, 10, 20)
	runtime.GC()
	atomic.AddInt64(&gcInjects, 1)
	d4 := slices.Delete(d3, 0, 2)
	if d4[0] != base[2] || d4[7] != base[9] || d4[8] != base[20] || len(d4) != delN-10-2 {
		failf("phase=delete worker=%d round=%d seed=%d: GC 间 Delete 内容错误", w.id, r, w.seed)
	}
	// 边界：i==j 返回同一切片、全删返回空。
	if d := slices.Delete(slices.Clone(base), 3, 3); len(d) != delN || d[3] != base[3] {
		failf("phase=delete worker=%d round=%d seed=%d: 空区间边界", w.id, r, w.seed)
	}
	if d := slices.Delete(slices.Clone(base), 0, delN); len(d) != 0 {
		failf("phase=delete worker=%d round=%d seed=%d: 全删边界", w.id, r, w.seed)
	}
}

// compactPhase：slices.Compact（指针相等语义）+ CompactFunc（值类型自定义相等）。
func (w *worker) compactPhase(r int64) {
	pool := make([]*Big, 6)
	for i := range pool {
		pool[i] = newBig(int64(i), w.baseID()+int64(i)+300000, w.seed)
	}
	runs := []*Big{pool[0], pool[0], pool[0], pool[1], pool[1], pool[2], pool[3], pool[3], pool[3], pool[3], nil, nil, pool[4], pool[5], pool[5]}
	c := slices.Compact(runs)
	w.gcInject("compact.ptr")
	want := []*Big{pool[0], pool[1], pool[2], pool[3], nil, pool[4], pool[5]}
	if len(c) != len(want) {
		failf("phase=compact worker=%d round=%d seed=%d: len=%d want=%d", w.id, r, w.seed, len(c), len(want))
	}
	for i := range want {
		if c[i] != want[i] {
			failf("phase=compact worker=%d round=%d seed=%d: idx=%d 指针不相等语义破坏", w.id, r, w.seed, i)
		}
	}
	// 原 backing 尾部被零化。
	for i := len(c); i < len(runs); i++ {
		if runs[i] != nil {
			failf("phase=compact worker=%d round=%d seed=%d: 尾部未零化 idx=%d", w.id, r, w.seed, i)
		}
	}
	// 边界：全相同 / 全不同。
	if cc := slices.Compact([]*Big{pool[0], pool[0], pool[0]}); len(cc) != 1 || cc[0] != pool[0] {
		failf("phase=compact worker=%d round=%d seed=%d: 全相同边界", w.id, r, w.seed)
	}
	if cc := slices.Compact([]*Big{pool[1], pool[2], pool[3]}); len(cc) != 3 {
		failf("phase=compact worker=%d round=%d seed=%d: 全不同边界", w.id, r, w.seed)
	}

	// CompactFunc：值类型 []Big 按 key 相等折叠。
	keys := []int64{3, 3, 3, 7, 7, 9, 9, 9}
	vals := make([]Big, len(keys))
	for i := range vals {
		vals[i] = *newBig(keys[i], w.baseID()+int64(i)+310000, w.seed)
	}
	cv := slices.CompactFunc(vals, func(a, b Big) bool { return a.key == b.key })
	w.gcInject("compact.func")
	if len(cv) != 3 {
		failf("phase=compact worker=%d round=%d seed=%d: func len=%d want=3", w.id, r, w.seed, len(cv))
	}
	for i := range cv {
		w.checkBig(&cv[i], -1, -1, "compact.func.elem")
	}
	if cv[0].key != 3 || cv[1].key != 7 || cv[2].key != 9 {
		failf("phase=compact worker=%d round=%d seed=%d: func 折叠结果错误", w.id, r, w.seed)
	}
}

// insertPhase：slices.Insert 头/中/尾/扩容/空插入。
func (w *worker) insertPhase(r int64) {
	base := make([]*Big, 4, 16)
	for i := 0; i < 4; i++ {
		base[i] = newBig(int64(i), w.baseID()+int64(i)+320000, w.seed)
	}
	px := newBig(100, w.baseID()+321000, w.seed)
	py := newBig(101, w.baseID()+321001, w.seed)
	pz := newBig(102, w.baseID()+321002, w.seed)

	// Insert 可能在 base 的底层数组内右移元素：原 base[2]/base[3] 槽会被覆盖，
	// 必须在 Insert 前捕获原始指针作为期望顺序。
	orig2, orig3 := base[2], base[3]
	ins := slices.Insert(base, 2, px, py, pz)
	w.gcInject("insert.mid")
	order := []*Big{base[0], base[1], px, py, pz, orig2, orig3}
	if len(ins) != 7 {
		failf("phase=insert worker=%d round=%d seed=%d: len=%d want=7", w.id, r, w.seed, len(ins))
	}
	for i := range order {
		if ins[i] != order[i] {
			failf("phase=insert worker=%d round=%d seed=%d: 中间插入 idx=%d 身份错误", w.id, r, w.seed, i)
		}
	}
	ins = slices.Insert(ins, 0, px)        // 头
	ins = slices.Insert(ins, len(ins), py) // 尾
	if ins[0] != px || ins[len(ins)-1] != py || len(ins) != 9 {
		failf("phase=insert worker=%d round=%d seed=%d: 头/尾插入错误", w.id, r, w.seed)
	}
	ins = slices.Insert(ins, len(ins)) // 空插入不变
	if len(ins) != 9 {
		failf("phase=insert worker=%d round=%d seed=%d: 空插入改变长度", w.id, r, w.seed)
	}
	for i := 0; i < len(ins); i++ {
		w.checkBig(ins[i], -1, -1, "insert.elem")
	}

	// 扩容路径（cap==len → 新 backing，元素指针保留、旧 backing 内容仍在）。
	grow := make([]*Big, 8)
	for i := 0; i < 8; i++ {
		grow[i] = newBig(int64(i), w.baseID()+int64(i)+330000, w.seed)
	}
	gi := slices.Insert(grow, 4, px, py)
	w.gcInject("insert.grow")
	if len(gi) != 10 {
		failf("phase=insert worker=%d round=%d seed=%d: grow len=%d want=10", w.id, r, w.seed, len(gi))
	}
	for i := 0; i < 4; i++ {
		if gi[i] != grow[i] {
			failf("phase=insert worker=%d round=%d seed=%d: grow 前缀身份错误 idx=%d", w.id, r, w.seed, i)
		}
	}
	for i := 6; i < 10; i++ {
		if gi[i] != grow[i-2] {
			failf("phase=insert worker=%d round=%d seed=%d: grow 后缀身份错误 idx=%d", w.id, r, w.seed, i)
		}
	}
	if gi[4] != px || gi[5] != py {
		failf("phase=insert worker=%d round=%d seed=%d: grow 插入元素身份错误", w.id, r, w.seed)
	}
	// GC 后旧 backing 的元素仍有效（Insert 不破坏源）。
	for i := 0; i < 8; i++ {
		w.checkBig(grow[i], int64(i), w.baseID()+int64(i)+330000, "insert.grow.src")
	}
}

// clonePhase：slices.Clone 浅拷贝——元素指针共享身份 + GC 后双份有效。
func (w *worker) clonePhase(r int64) []*Big {
	src := make([]*Big, 6)
	for i := 0; i < 6; i++ {
		src[i] = newBig(int64(i), w.baseID()+int64(i)+340000, w.seed)
	}
	src[0].next = src[1]
	src[2].next = src[3]
	src[4].next = src[5]

	cl := slices.Clone(src)
	w.gcInject("clone.ptr")
	if len(cl) != len(src) {
		failf("phase=clone worker=%d round=%d seed=%d: len=%d want=%d", w.id, r, w.seed, len(cl), len(src))
	}
	for i := range src {
		if cl[i] != src[i] {
			failf("phase=clone worker=%d round=%d seed=%d: 浅拷贝应共享元素指针 idx=%d", w.id, r, w.seed, i)
		}
		w.checkBig(cl[i], int64(i), w.baseID()+int64(i)+340000, "clone.ptr.elem")
	}
	// 修改副本不影响原切片（切片头独立）。
	cl[0] = newBig(999, w.baseID()+999, w.seed)
	if src[0] == cl[0] {
		failf("phase=clone worker=%d round=%d seed=%d: 副本写入影响原切片", w.id, r, w.seed)
	}
	w.checkBig(src[0], 0, w.baseID()+340000, "clone.src.after")

	// 值切片 Clone：backing 独立但内部指针（next/data）共享。
	vals := make([]Big, 4)
	for i := 0; i < 4; i++ {
		vals[i] = *newBig(int64(i*7), w.baseID()+int64(i)+350000, w.seed)
		vals[i].next = src[i]
	}
	cv := slices.Clone(vals)
	w.gcInject("clone.val")
	for i := range vals {
		if &cv[i] == &vals[i] {
			failf("phase=clone worker=%d round=%d seed=%d: 值 Clone backing 未独立", w.id, r, w.seed)
		}
		if cv[i].next != vals[i].next {
			failf("phase=clone worker=%d round=%d seed=%d: 值 Clone 内部指针未共享 idx=%d", w.id, r, w.seed, i)
		}
		// data 是 []byte：header 复制、backing 共享——改副本内容影响原元素。
		cv[i].data[0] = byte(i + 7)
		if vals[i].data[0] != byte(i+7) {
			failf("phase=clone worker=%d round=%d seed=%d: data backing 未共享 idx=%d", w.id, r, w.seed, i)
		}
		w.checkBig(&vals[i], -1, -1, "clone.val.elem")
	}
	// 边界：nil → nil，空 → 空。
	if c0 := slices.Clone([]*Big(nil)); c0 != nil {
		failf("phase=clone worker=%d round=%d seed=%d: Clone(nil) != nil", w.id, r, w.seed)
	}
	if c1 := slices.Clone([]*Big{}); len(c1) != 0 {
		failf("phase=clone worker=%d round=%d seed=%d: Clone(empty) len=%d", w.id, r, w.seed, len(c1))
	}
	return cl
}

// smallSort：0/1/2 元素排序边界。
func (w *worker) smallSort(r int64) {
	for _, n := range []int{0, 1, 2} {
		sl := make([]*Big, n)
		for i := range sl {
			sl[i] = newBig(int64(n-i), w.baseID()+int64(i)+360000, w.seed)
		}
		slices.SortFunc(sl, func(a, b *Big) int { return intCmp(a.key, b.key) })
		for i := 1; i < n; i++ {
			if sl[i-1].key > sl[i].key {
				failf("phase=smallsort worker=%d round=%d seed=%d: n=%d 无序", w.id, r, w.seed, n)
			}
		}
	}
	w.gcInject("small.sort")
}

func (w *worker) round(r int64) {
	rng := &rng64{s: w.seed ^ (uint64(r)+1)*0x9E3779B97F4A7C15}
	w.lastSorted = w.sortPhase(r, rng) // 内部记录 lastOff
	w.searchPhase(r, rng, w.lastOff)
	w.lastVals = w.valueSortPhase(r, rng)
	w.deletePhase(r)
	w.compactPhase(r)
	w.insertPhase(r)
	w.lastCloned = w.clonePhase(r)
	w.smallSort(r)
	w.lastR = r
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
		w.next = r + 1
		r++
	}
}

// finalVerify：主 goroutine 收尾——GC 后复核上轮排序/克隆结果。
func (w *worker) finalVerify() {
	if w.rounds == 0 {
		failf("phase=final worker=%d seed=%d: no rounds completed", w.id, w.seed)
	}
	runtime.GC()
	off := w.lastOff
	seenNonNil := false
	for i := 0; i < len(w.lastSorted); i++ {
		if w.lastSorted[i] == nil {
			if seenNonNil {
				failf("phase=final worker=%d seed=%d: 排序结果 nil 顺序破坏", w.id, w.seed)
			}
			continue
		}
		seenNonNil = true
		w.checkBig(w.lastSorted[i], -1, -1, "final.sorted")
		if i > 0 && w.lastSorted[i-1] != nil && keyPrime(w.lastSorted[i-1].key, off) >= keyPrime(w.lastSorted[i].key, off) {
			failf("phase=final worker=%d seed=%d: 排序结果跨 GC 失序 idx=%d", w.id, w.seed, i)
		}
	}
	for i := 0; i < len(w.lastVals); i++ {
		w.checkBig(&w.lastVals[i], -1, -1, "final.vals")
		if i > 0 && keyPrime(w.lastVals[i-1].key, w.lastValsOff) > keyPrime(w.lastVals[i].key, w.lastValsOff) {
			failf("phase=final worker=%d seed=%d: 值排序跨 GC 失序 idx=%d", w.id, w.seed, i)
		}
	}
	for i := 0; i < len(w.lastCloned); i++ {
		w.checkBig(w.lastCloned[i], -1, -1, "final.cloned")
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
			sink = append(sink, b)
		}
		for i := range sink {
			sink[i] = nil
		}
		sink = sink[:0]
		runtime.GC()
		atomic.AddInt64(&gcInjects, 1)
		atomic.AddInt64(&beats, 1)
		// GOMAXPROCS=1（window profile）下也必须让出：Gosched + Sleep。
		runtime.Gosched()
		time.Sleep(time.Millisecond)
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
				failf("phase=watchdog seed=%d: no worker progress for %s (beats=%d)", gSeed, time.Since(lastChange), cur)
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
	workers := envInt("STRESS_WORKERS", 4, 1, 8)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 16, 1, 1000000))
	gSeed = seed

	if sz := reflect.TypeOf(Big{}).Size(); sz < 264 {
		failf("phase=preflight seed=%d: Big size=%d want >=264", seed, sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds sort_n=%d val_n=%d del_n=%d elem_size=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, sortN, valN, delN, reflect.TypeOf(Big{}).Size())

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: int64(i), seed: seed*1_000_003 + uint64(i+1)*7919}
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

	for _, w := range ws {
		w.finalVerify()
	}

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

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d checks=%d comparisons=%d gc_injects=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, checksTotal, atomic.LoadInt64(&cmpCalls), atomic.LoadInt64(&gcInjects),
		m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
