// A05: 泛型深层形态（P0，covers L01/L17，requires: [generics]）。
// 现有泛型场景几乎全是 `[T any]` 单参数/值接收者；本场景打形状字典机制的最深点：
//   - 泛型方法/函数带独立类型参数 + 指针接收者：官方 Go 1.24.1 parser 拒绝方法
//     自身独立类型参数（golang/go#49085 未实现），故用等价自由函数
//     mapBox[T,U](*Box[T], func(T) U) *Box[U] 覆盖同一双类型参数字典路径
//     （(int,*node)/(*node,string)/(string,[]*node)/(rec,*node) 四对）+ chainBox[T,U,V]
//     三类型参数链 + 指针接收者泛型方法 (*Box[T]).Ref()（新盒身份校验）；
//   - 泛型闭包捕获字典：泛型函数内创建闭包捕获 T 类型值，闭包逃逸到全局槽后
//     跨 GC 调用（T=*node/rec/string 三实例化；旧闭包裁剪成垃圾施压）；
//   - 递归泛型类型 Tree[T]（v T + kids []*Tree[T]）深树 × GC × 摘除子树再校验；
//   - 泛型 struct 的 chan/map 字段：ChanBox[T]{ch chan T; m map[string]T}
//     （T=*node/string）跨 GC put/get/take/delete；
//   - 类型参数断言：asPtr[T](x any) *T（x.(*T)）与 asVal[T](x any) (T, bool)
//     （x.(T)）ok/失败路径 + 身份校验（shape 字典里的断言）；
//   - 联合近似约束 sumBytes[T ~[]byte|~string]（myBytes/[]byte/myString/string
//     四实例化）；
//   - slices.SortFunc 泛型排序（比较器内 GC）+ BinarySearchFunc 身份校验。
//
// 每形态每轮 gcGate 边界注入（调用/构造前中后），独立 GC churn 并发施压。
//
// 官方 Go 恒 PASS；崩溃 = 编译器 bug（字典/形状实例化栈图漏标）；FAIL canary = 确定性 UAF。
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
	"weak"
)

const (
	scenario = "a05_generic_deep_shapes"

	roundStride   = 50_000
	closureWindow = 96 // 全局闭包保留窗口（超出丢弃最旧，被捕获值成垃圾）
	treeFan       = 2
	treeMaxDepth  = 10
	treeOff       = 1_000_000 // 子树 base 偏移（保证 id 唯一）
	sortBase      = 2048
)

// ---------------------------------------------------------------- 基础 canary

type node struct {
	id  int64
	v   int64
	pad [2]uint64
}

// rec：含 4 指针 + 标量的中号结构（闭包捕获/树/泛型方法的实参 T）。
type rec struct {
	id  int64
	v   int64
	ps  [4]*node
	seq int64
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

func fillRec(seed uint64, id int64) rec {
	r := rec{id: id, v: nodeMagic(seed, id), seq: id + 7}
	for i := range r.ps {
		r.ps[i] = newNode(seed, id+100+int64(i))
	}
	return r
}

//go:noinline
func checkRec(r *rec, seed uint64, id int64, phase string) {
	if r == nil {
		failf("phase=%s: nil *rec want id=%d", phase, id)
	}
	if r.id != id || r.v != nodeMagic(seed, id) || r.seq != id+7 {
		failf("phase=%s: rec canary mismatch id=%d want=%d v=%#x want=%#x seq=%d want=%d",
			phase, r.id, id, r.v, nodeMagic(seed, id), r.seq, id+7)
	}
	for i := range r.ps {
		checkNode(r.ps[i], seed, id+100+int64(i), phase+".ps")
	}
	atomic.AddInt64(&gChecks, 1)
	runtime.KeepAlive(r)
}

// ---------------------------------------------------------------- 全局状态

type formKind int64

const (
	formMap formKind = iota
	formClosure
	formTree
	formChanMap
	formAssert
	formUnion
	formSort
	formCount
)

var formNames = [int(formCount)]string{
	"map_method", "closure_dict", "recursive_tree", "chan_map_fields",
	"typeparam_assert", "union_approx", "sort_binarysearch",
}

var (
	gSeed        uint64
	gBeats       int64
	gChecks      int64
	gGates       int64
	gGcChurn     int64
	gWeak        int64
	gStarted     int64
	gFinish      int64
	gForms       [int(formCount)]int64
	gAssertOks   int64
	gAssertFails int64
	gSortCmps    int64
)

// 全局逃逸槽：泛型闭包捕获 T 值 + 类型字典后逃逸到这里。
var (
	fnMu sync.Mutex
	gFns []func() int64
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
			// GOMAXPROCS=1（window profile）：Gosched+1ms sleep，否则 churn 抢占
			// P 饿死 worker/watchdog。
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

// ---------------------------------------------------------------- 形态 1：泛型方法/函数（独立类型参数 + 指针接收者）

type Box[T any] struct {
	v T
}

//go:noinline
func (b *Box[T]) Get() T { return b.v }

// wrap：Ref 的返回载体（避免 Box[*Box[T]] 触发实例化环）。
type wrap[T any] struct {
	b *Box[T]
}

// Ref：指针接收者泛型方法（只使用接收者类型参数），返回持新 Box 的泛型载体。
//
//go:noinline
func (b *Box[T]) Ref() *wrap[T] {
	return &wrap[T]{b: &Box[T]{v: b.v}}
}

// mapBox：`func (b *Box[T]) Map[U any](f func(T) U) *Box[U]` 的等价自由函数形态。
// 方法自身独立类型参数在官方 Go 1.24.1 被 parser 直接拒绝（golang/go#49085 未实现，
// 见 scenario.md），以自由函数覆盖同一字典/形状实例化路径（双独立类型参数 +
// 泛型指针参数 + 泛型函数值参数）。
//
//go:noinline
func mapBox[T, U any](b *Box[T], f func(T) U) *Box[U] {
	return &Box[U]{v: f(b.v)}
}

//go:noinline
func chainBox[T, U, V any](b *Box[T], f func(T) U, g func(U) V) *Box[V] {
	return &Box[V]{v: g(f(b.v))}
}

//go:noinline
func mapRound(seed uint64, base int64) int64 {
	calls := int64(0)

	// (T,U) = (int, *node)
	{
		src := Box[int]{v: int(base)}
		gcGate()
		dst := mapBox(&src, func(i int) *node { return newNode(seed, base+int64(i)) })
		gcGate()
		if dst == nil {
			failf("phase=a05.map seed=%d base=%d: mapBox[int,*node] 返回 nil Box", seed, base)
		}
		checkNode(dst.v, seed, base+base, "a05.map.int->node")
		calls++
	}

	// (T,U) = (*node, string)：闭包内读 canary，结果字符串带 canary。
	{
		src := Box[*node]{v: newNode(seed, base+1)}
		gcGate()
		dst := mapBox(&src, func(p *node) string {
			checkNode(p, seed, base+1, "a05.map.node->str.in")
			return fmt.Sprintf("a05m%d", p.v)
		})
		gcGate()
		if dst.v != fmt.Sprintf("a05m%d", nodeMagic(seed, base+1)) {
			failf("phase=a05.map seed=%d base=%d: node->string 结果 %q", seed, base, dst.v)
		}
		calls++
	}

	// (T,U) = (string, []*node)
	{
		src := Box[string]{v: "a05s"}
		gcGate()
		dst := mapBox(&src, func(s string) []*node {
			if s != "a05s" {
				failf("phase=a05.map seed=%d base=%d: string 入参损坏 %q", seed, base, s)
			}
			out := make([]*node, 3)
			for i := range out {
				out[i] = newNode(seed, base+2+int64(i)*10)
			}
			return out
		})
		gcGate()
		for i := range dst.v {
			checkNode(dst.v[i], seed, base+2+int64(i)*10, "a05.map.str->[]node")
		}
		calls++
	}

	// (T,U) = (rec, *node)：含指针的大值 T 进泛型函数。
	{
		src := Box[rec]{v: fillRec(seed, base+3)}
		gcGate()
		dst := mapBox(&src, func(r rec) *node {
			checkRec(&r, seed, base+3, "a05.map.rec->node.in")
			return newNode(seed, r.v)
		})
		gcGate()
		checkNode(dst.v, seed, nodeMagic(seed, base+3), "a05.map.rec->node")
		calls++
	}

	// chainBox：三独立类型参数 (T,U,V) = (node, string, int64)。
	{
		src := Box[node]{v: node{id: base + 4, v: nodeMagic(seed, base+4)}}
		gcGate()
		dst := chainBox(&src,
			func(x node) string {
				if x.id != base+4 || x.v != nodeMagic(seed, base+4) {
					failf("phase=a05.map seed=%d base=%d: chain 首段入参损坏 id=%d", seed, base, x.id)
				}
				return fmt.Sprintf("a05c%d", x.id)
			},
			func(s string) int64 { return int64(len(s)) + base })
		gcGate()
		if want := int64(len(fmt.Sprintf("a05c%d", base+4))) + base; dst.v != want {
			failf("phase=a05.map seed=%d base=%d: chain 结果=%d want=%d", seed, base, dst.v, want)
		}
		calls++
	}

	// Ref：指针接收者泛型方法（新盒 + 身份校验）。
	{
		p := newNode(seed, base+5)
		src := Box[*node]{v: p}
		gcGate()
		dst := src.Ref()
		gcGate()
		if dst == nil || dst.b == nil {
			failf("phase=a05.map seed=%d base=%d: Ref 返回 nil", seed, base)
		}
		if dst.b.v != p {
			failf("phase=a05.map seed=%d base=%d: Ref 身份漂移", seed, base)
		}
		checkNode(dst.b.v, seed, base+5, "a05.map.ref")
		calls++
	}

	atomic.AddInt64(&gForms[formMap], calls)
	return calls
}

// ---------------------------------------------------------------- 形态 2：泛型闭包捕获字典（逃逸到全局 + 跨 GC 调用）

func mkNodeT(seed uint64, id int64) *node { return newNode(seed, id) }

func mkRecT(seed uint64, id int64) rec { return fillRec(seed, id) }

func mkStrT(seed uint64, id int64) string { return fmt.Sprintf("a05cl%d", id) }

//go:noinline
func chkNodeT(n *node, seed uint64, id int64) int64 {
	checkNode(n, seed, id, "a05.closure.node")
	return n.v
}

//go:noinline
func chkRecT(r rec, seed uint64, id int64) int64 {
	checkRec(&r, seed, id, "a05.closure.rec")
	return r.seq
}

//go:noinline
func chkStrT(s string, seed uint64, id int64) int64 {
	if s != fmt.Sprintf("a05cl%d", id) {
		failf("phase=a05.closure seed=%d id=%d: 捕获 string 损坏 %q", seed, id, s)
	}
	atomic.AddInt64(&gChecks, 1)
	return int64(len(s))
}

// installClosure：泛型函数内创建闭包，闭包捕获 T 类型值（连同形状字典）并
// 逃逸到全局槽；返回的闭包跨 GC 调用时逐次校验捕获值。
//
//go:noinline
func installClosure[T any](seed uint64, id int64, mk func(uint64, int64) T, chk func(T, uint64, int64) int64) func() int64 {
	val := mk(seed, id)
	f := func() int64 {
		return chk(val, seed, id)
	}
	fnMu.Lock()
	gFns = append(gFns, f)
	fnMu.Unlock()
	return f
}

func snapshotFns() []func() int64 {
	fnMu.Lock()
	defer fnMu.Unlock()
	out := make([]func() int64, len(gFns))
	copy(out, gFns)
	return out
}

func trimFns(keep int) {
	fnMu.Lock()
	if len(gFns) > keep {
		gFns = gFns[len(gFns)-keep:]
	}
	fnMu.Unlock()
}

//go:noinline
func closureRound(seed uint64, base int64) int64 {
	f1 := installClosure(seed, base+100, mkNodeT, chkNodeT)
	f2 := installClosure(seed, base+200, mkRecT, chkRecT)
	f3 := installClosure(seed, base+300, mkStrT, chkStrT)
	_ = f1() // 安装后立即调用（GC 前）
	_ = f2()
	_ = f3()
	gcGate() // 闭包 + 捕获值跨 GC
	fns := snapshotFns()
	for _, f := range fns {
		_ = f() // 每轮调用全部存量闭包（捕获值跨多轮 GC）
	}
	trimFns(closureWindow) // 旧闭包成为垃圾 → 闭包/字典回收压力
	atomic.AddInt64(&gForms[formClosure], 3)
	return int64(len(fns))
}

// ---------------------------------------------------------------- 形态 3：递归泛型类型 Tree[T]

type Tree[T any] struct {
	v    T
	kids []*Tree[T]
}

//go:noinline
func buildTree[T any](seed uint64, base int64, depth int, fan int, mk func(uint64, int64) T) *Tree[T] {
	t := &Tree[T]{v: mk(seed, base)}
	if depth > 0 {
		t.kids = make([]*Tree[T], fan)
		for i := range t.kids {
			t.kids[i] = buildTree(seed, base+1+int64(i)*treeOff, depth-1, fan, mk)
		}
	}
	return t
}

//go:noinline
func countTree[T any](t *Tree[T], seed uint64, base int64, depth int, fan int, chk func(T, uint64, int64)) int64 {
	if t == nil {
		failf("phase=a05.tree seed=%d base=%d: nil *Tree（递归泛型树被回收/损坏）", seed, base)
	}
	chk(t.v, seed, base)
	if depth == 0 {
		if len(t.kids) != 0 {
			failf("phase=a05.tree seed=%d base=%d: 叶节点 kids=%d want=0", seed, base, len(t.kids))
		}
		return 1
	}
	if len(t.kids) != fan {
		failf("phase=a05.tree seed=%d base=%d: kids=%d want=%d", seed, base, len(t.kids), fan)
	}
	var s int64
	for i := range t.kids {
		s += countTree(t.kids[i], seed, base+1+int64(i)*treeOff, depth-1, fan, chk)
	}
	return s + 1
}

func treeSize(fan, depth int) int64 { // 满 fan 叉树节点数：(fan^(depth+1)-1)/(fan-1)
	var n int64 = 1
	for i := 0; i <= depth; i++ {
		n *= int64(fan)
	}
	return (n - 1) / int64(fan-1)
}

// countAfterDetach：摘除 skip 子树后统计存活部分（skip 槽必须为 nil，其余严格校验）。
//
//go:noinline
func countAfterDetach[T any](t *Tree[T], seed uint64, base int64, depth int, fan int, skip int, chk func(T, uint64, int64)) int64 {
	if t == nil {
		failf("phase=a05.tree seed=%d base=%d: nil *Tree（摘除后根被回收/损坏）", seed, base)
	}
	chk(t.v, seed, base)
	if depth == 0 {
		return 1
	}
	if len(t.kids) != fan {
		failf("phase=a05.tree seed=%d base=%d: kids=%d want=%d", seed, base, len(t.kids), fan)
	}
	if t.kids[skip] != nil {
		failf("phase=a05.tree seed=%d base=%d: 被摘除的子树仍存在", seed, base)
	}
	var s int64
	for i := range t.kids {
		if i == skip {
			continue
		}
		s += countTree(t.kids[i], seed, base+1+int64(i)*treeOff, depth-1, fan, chk)
	}
	return s + 1
}

//go:noinline
func treeRound(seed uint64, base int64, depth int) int64 {
	// T=*node 实例化
	tn := buildTree(seed, base, depth, treeFan, mkNodeT)
	gcGate() // 树存活跨 GC
	if got := countTree(tn, seed, base, depth, treeFan, func(n *node, s uint64, id int64) {
		checkNode(n, s, id, "a05.tree.node")
	}); got != treeSize(treeFan, depth) {
		failf("phase=a05.tree seed=%d base=%d: *node 树节点数=%d want=%d", seed, base, got, treeSize(treeFan, depth))
	}
	// 摘除根的一棵子树（成垃圾）→ GC → 根树仍完整
	tn.kids[0] = nil
	gcGate()
	if got := countAfterDetach(tn, seed, base, depth, treeFan, 0, func(n *node, s uint64, id int64) {
		checkNode(n, s, id, "a05.tree.node.after-detach")
	}); got != 1+(treeFan-1)*treeSize(treeFan, depth-1) {
		failf("phase=a05.tree seed=%d base=%d: 摘除后节点数=%d want=%d", seed, base, got, 1+(treeFan-1)*treeSize(treeFan, depth-1))
	}
	tn = nil

	// T=rec 实例化（每节点 4 指针）
	tr := buildTree(seed, base+treeOff, depth, treeFan, mkRecT)
	gcGate()
	if got := countTree(tr, seed, base+treeOff, depth, treeFan, func(r rec, s uint64, id int64) {
		checkRec(&r, s, id, "a05.tree.rec")
	}); got != treeSize(treeFan, depth) {
		failf("phase=a05.tree seed=%d base=%d: rec 树节点数=%d want=%d", seed, base, got, treeSize(treeFan, depth))
	}
	tr.kids[treeFan-1] = nil
	gcGate()
	if got := countAfterDetach(tr, seed, base+treeOff, depth, treeFan, treeFan-1, func(r rec, s uint64, id int64) {
		checkRec(&r, s, id, "a05.tree.rec.after-detach")
	}); got != 1+(treeFan-1)*treeSize(treeFan, depth-1) {
		failf("phase=a05.tree seed=%d base=%d: rec 树摘除后节点数=%d want=%d", seed, base, got, 1+(treeFan-1)*treeSize(treeFan, depth-1))
	}
	tr = nil
	gcGate()

	atomic.AddInt64(&gForms[formTree], 2)
	return 2 * treeSize(treeFan, depth)
}

// ---------------------------------------------------------------- 形态 4：泛型 struct 的 chan/map 字段

type ChanBox[T any] struct {
	ch chan T
	m  map[string]T
}

func newChanBox[T any]() *ChanBox[T] {
	return &ChanBox[T]{ch: make(chan T, 8), m: make(map[string]T, 16)}
}

//go:noinline
func (c *ChanBox[T]) put(k string, v T) {
	c.ch <- v
	c.m[k] = v
}

//go:noinline
func (c *ChanBox[T]) get(k string) T { return c.m[k] }

//go:noinline
func (c *ChanBox[T]) take() T { return <-c.ch }

//go:noinline
func chanMapRound(seed uint64, base int64) int64 {
	// T=*node
	cb := newChanBox[*node]()
	for i := 0; i < 4; i++ {
		cb.put(fmt.Sprintf("k%d", i), newNode(seed, base+10+int64(i)))
	}
	gcGate() // chan/map 内容跨 GC
	for i := 0; i < 4; i++ {
		checkNode(cb.get(fmt.Sprintf("k%d", i)), seed, base+10+int64(i), "a05.chanmap.get")
	}
	for i := 0; i < 4; i++ {
		checkNode(cb.take(), seed, base+10+int64(i), "a05.chanmap.take")
	}
	delete(cb.m, "k1")
	delete(cb.m, "k2")
	cb.put("k5", newNode(seed, base+15))
	gcGate()
	if _, ok := cb.m["k1"]; ok {
		failf("phase=a05.chanmap seed=%d base=%d: 已删除 key 仍在", seed, base)
	}
	checkNode(cb.get("k5"), seed, base+15, "a05.chanmap.k5")
	checkNode(cb.get("k0"), seed, base+10, "a05.chanmap.k0")
	if v := cb.take(); v == nil {
		failf("phase=a05.chanmap seed=%d base=%d: take 拿到 nil", seed, base)
	} else {
		checkNode(v, seed, base+15, "a05.chanmap.take5")
	}

	// T=string
	cs := newChanBox[string]()
	cs.put("s0", fmt.Sprintf("a05cs%d", base))
	cs.put("s1", fmt.Sprintf("a05cs%d", base+1))
	gcGate()
	if cs.get("s0") != fmt.Sprintf("a05cs%d", base) {
		failf("phase=a05.chanmap seed=%d base=%d: string map 值损坏", seed, base)
	}
	if cs.take() != fmt.Sprintf("a05cs%d", base) || cs.take() != fmt.Sprintf("a05cs%d", base+1) {
		failf("phase=a05.chanmap seed=%d base=%d: string chan 顺序/内容错", seed, base)
	}

	atomic.AddInt64(&gForms[formChanMap], 2)
	return 2
}

// ---------------------------------------------------------------- 形态 5：类型参数断言（shape 字典里的断言）

//go:noinline
func asPtr[T any](x any) *T {
	if p, ok := x.(*T); ok {
		return p
	}
	return nil
}

//go:noinline
func asVal[T any](x any) (T, bool) {
	v, ok := x.(T)
	return v, ok
}

//go:noinline
func assertRound(seed uint64, base int64) int64 {
	oks, fails := int64(0), int64(0)
	p := newNode(seed, base+20)

	// x.(*T) 成功：身份必须一致
	if got := asPtr[node](p); got != p {
		failf("phase=a05.assert seed=%d base=%d: asPtr[node] 身份错 got=%p want=%p", seed, base, got, p)
	} else {
		oks++
	}
	// 类型不匹配 → nil
	if got := asPtr[string](p); got != nil {
		failf("phase=a05.assert seed=%d base=%d: asPtr[string](*node) 应 nil got=%p", seed, base, got)
	} else {
		fails++
	}
	// T=*node（两层指针）断言：*node 不匹配 **node → 失败路径
	if got := asPtr[*node](any(p)); got != nil {
		failf("phase=a05.assert seed=%d base=%d: asPtr[*node](*node) 应 nil got=%p", seed, base, got)
	} else {
		fails++
	}
	// x.(T) 值断言成功路径
	if v, ok := asVal[*node](p); !ok || v != p {
		failf("phase=a05.assert seed=%d base=%d: asVal[*node] ok=%v", seed, base, ok)
	} else {
		oks++
	}
	// x.(T) 失败路径：*node 不是 rec/node/string
	if _, ok := asVal[rec](any(p)); ok {
		failf("phase=a05.assert seed=%d base=%d: asVal[rec](*node) 应失败", seed, base)
	} else {
		fails++
	}
	if _, ok := asVal[node](any(p)); ok {
		failf("phase=a05.assert seed=%d base=%d: asVal[node](*node) 应失败", seed, base)
	} else {
		fails++
	}
	// 值类型断言成功路径
	v, ok := asVal[node](any(node{id: base + 22, v: nodeMagic(seed, base+22)}))
	if !ok {
		failf("phase=a05.assert seed=%d base=%d: asVal[node] 值断言失败", seed, base)
	} else {
		checkNode(&v, seed, base+22, "a05.assert.val")
		oks++
	}
	if s, ok2 := asVal[string](any("a05as")); !ok2 || s != "a05as" {
		failf("phase=a05.assert seed=%d base=%d: asVal[string] ok=%v", seed, base, ok2)
	} else {
		oks++
	}

	gcGate() // 断言结果跨 GC
	if got := asPtr[node](p); got != p {
		failf("phase=a05.assert seed=%d base=%d: GC 后 asPtr 身份漂移", seed, base)
	}
	checkNode(p, seed, base+20, "a05.assert.post-gc")
	atomic.AddInt64(&gAssertOks, oks)
	atomic.AddInt64(&gAssertFails, fails)
	atomic.AddInt64(&gForms[formAssert], oks+fails)
	return oks + fails
}

// ---------------------------------------------------------------- 形态 6：联合近似约束 ~[]byte|~string

type byteLike interface {
	~[]byte | ~string
}

type myBytes []byte
type myString string

//go:noinline
func sumBytes[T byteLike](s T) int {
	total := 0
	for _, c := range []byte(s) {
		total += int(c)
	}
	return total
}

//go:noinline
func unionRound(seed uint64, base int64) int64 {
	plain := []byte(fmt.Sprintf("a05u%d", base))
	big := make(myBytes, 256)
	for i := range big {
		big[i] = byte(i * 7)
	}
	bigWant := 0
	for _, c := range big {
		bigWant += int(c)
	}
	b1 := myBytes(append([]byte(nil), plain...))
	s1 := myString(fmt.Sprintf("a05u%d", base))
	s2 := string(fmt.Sprintf("a05u%d", base+1))

	gcGate() // 四个实例化的输入跨 GC
	plainWant := 0
	for _, c := range plain {
		plainWant += int(c)
	}
	if got := sumBytes(plain); got != plainWant { // T=[]byte
		failf("phase=a05.union seed=%d base=%d: []byte sum=%d want=%d", seed, base, got, plainWant)
	}
	if got := sumBytes(b1); got != plainWant { // T=myBytes（~[]byte）
		failf("phase=a05.union seed=%d base=%d: myBytes sum=%d want=%d", seed, base, got, plainWant)
	}
	if got := sumBytes(s1); got != plainWant { // T=myString（~string）
		failf("phase=a05.union seed=%d base=%d: myString sum=%d want=%d", seed, base, got, plainWant)
	}
	s2Want := 0
	for _, c := range []byte(s2) {
		s2Want += int(c)
	}
	if got := sumBytes(s2); got != s2Want { // T=string
		failf("phase=a05.union seed=%d base=%d: string sum=%d want=%d", seed, base, got, s2Want)
	}
	if got := sumBytes(big); got != bigWant { // 大输入 + 交叉 GC
		failf("phase=a05.union seed=%d base=%d: big myBytes sum=%d want=%d", seed, base, got, bigWant)
	}
	gcGate()
	if got := sumBytes(b1); got != plainWant { // 二次调用（实例化字典复用）
		failf("phase=a05.union seed=%d base=%d: 二次 myBytes sum=%d want=%d", seed, base, got, plainWant)
	}
	atomic.AddInt64(&gForms[formUnion], 4)
	return 4
}

// ---------------------------------------------------------------- 形态 7：泛型排序/二分（slices.SortFunc/BinarySearchFunc）

//go:noinline
func sortRound(seed uint64, base int64, n int) int64 {
	arr := make([]*node, n)
	for i := range arr {
		arr[i] = newNode(seed, base+30+int64(i)*3)
	}
	cmpN := 0
	slices.SortFunc(arr, func(a, b *node) int {
		cmpN++
		if cmpN%256 == 0 {
			gcGate() // 比较器内 GC：排序中途对象只由 sort 帧持有
		}
		switch {
		case a.v < b.v:
			return -1
		case a.v > b.v:
			return 1
		default:
			return 0
		}
	})
	gcGate()
	for i := 1; i < len(arr); i++ {
		if arr[i].v < arr[i-1].v {
			failf("phase=a05.sort seed=%d base=%d: 未排序 i=%d v=%#x prev=%#x", seed, base, i, arr[i].v, arr[i-1].v)
		}
	}
	for i := range arr {
		j, ok := slices.BinarySearchFunc(arr, arr[i], func(a, b *node) int {
			switch {
			case a.v < b.v:
				return -1
			case a.v > b.v:
				return 1
			default:
				return 0
			}
		})
		if !ok || arr[j] != arr[i] {
			failf("phase=a05.sort seed=%d base=%d: BinarySearchFunc i=%d j=%d ok=%v（身份/结果错）", seed, base, i, j, ok)
		}
	}
	gcGate()
	for i := 0; i < len(arr); i += 64 {
		checkNode(arr[i], seed, arr[i].id, "a05.sort.sample") // 排序后按位置抽验自洽 canary
	}
	atomic.AddInt64(&gSortCmps, int64(cmpN))
	atomic.AddInt64(&gForms[formSort], 1)
	return int64(n)
}

// ---------------------------------------------------------------- weak 探针

//go:noinline
func weakProbe(seed uint64, base int64) {
	probe := newNode(seed, base+40)
	wp := weak.Make(probe)
	gcGate()
	v := wp.Value()
	if v == nil {
		failf("phase=a05.weak seed=%d base=%d: 结果仍被强引用却已回收（泛型栈图漏标）", seed, base)
	}
	checkNode(v, seed, base+40, "a05.weak")
	checkNode(probe, seed, base+40, "a05.weak.strong") // probe 在 gate 后仍使用 → 跨 GC 存活
	atomic.AddInt64(&gWeak, 1)
}

// ---------------------------------------------------------------- worker

type worker struct {
	id     int64
	seed   uint64
	base0  int64
	rounds int64
}

func treeDepth(r int64) int {
	return 4 + int(r%(treeMaxDepth-3)) // [4,10]
}

func (w *worker) round(r int64) {
	base := w.base0 + r*roundStride
	mapRound(w.seed, base)
	closureRound(w.seed, base+1000)
	treeRound(w.seed, base+2000, treeDepth(r))
	chanMapRound(w.seed, base+3000)
	assertRound(w.seed, base+4000)
	unionRound(w.seed, base+5000)
	sortRound(w.seed, base+6000, sortBase+int(r%512))
	weakProbe(w.seed, base+7000)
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
	workers := envInt("STRESS_WORKERS", 4, 1, 16)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 30, 1, 1000000))
	gSeed = seed

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds closure_window=%d tree_fan=%d tree_depth=[4,10] sort_base=%d sizes(node,rec,Box[rec],ChanBox[*node],Tree[*node])=%d,%d,%d,%d,%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, closureWindow, treeFan, sortBase,
		reflect.TypeOf(node{}).Size(), reflect.TypeOf(rec{}).Size(),
		reflect.TypeOf(Box[rec]{}).Size(), reflect.TypeOf(ChanBox[*node]{}).Size(),
		reflect.TypeOf(Tree[*node]{}).Size())
	fmt.Printf("scenario=%s phase=preflight note=generic_deep_shapes; forms=%v\n", scenario, formNames[:])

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
	if s, f := atomic.LoadInt64(&gStarted), atomic.LoadInt64(&gFinish); s != int64(workers) || f != s {
		failf("phase=final: workers started=%d finished=%d want=%d", s, f, workers)
	}
	if atomic.LoadInt64(&gChecks) == 0 {
		failf("phase=final: 没有执行 canary 校验")
	}
	if got := atomic.LoadInt64(&gForms[formMap]); got != rounds*6 {
		failf("phase=final: map 实例化=%d want=%d", got, rounds*6)
	}
	if got := atomic.LoadInt64(&gForms[formClosure]); got != rounds*3 {
		failf("phase=final: 闭包安装=%d want=%d", got, rounds*3)
	}
	if got := atomic.LoadInt64(&gForms[formTree]); got != rounds*2 {
		failf("phase=final: 树实例化=%d want=%d", got, rounds*2)
	}
	if got := atomic.LoadInt64(&gForms[formChanMap]); got != rounds*2 {
		failf("phase=final: chan/map 实例化=%d want=%d", got, rounds*2)
	}
	if got := atomic.LoadInt64(&gForms[formAssert]); got != rounds*8 {
		failf("phase=final: 断言次数=%d want=%d", got, rounds*8)
	}
	if got := atomic.LoadInt64(&gForms[formUnion]); got != rounds*4 {
		failf("phase=final: 联合约束实例化=%d want=%d", got, rounds*4)
	}
	if got := atomic.LoadInt64(&gForms[formSort]); got != rounds {
		failf("phase=final: 排序轮数=%d want=%d", got, rounds)
	}
	if got := atomic.LoadInt64(&gWeak); got != rounds {
		failf("phase=final: weak 探针=%d want=%d", got, rounds)
	}
	fnMu.Lock()
	nFns := len(gFns)
	fnMu.Unlock()
	if nFns > closureWindow {
		failf("phase=final: 全局闭包=%d 超窗口=%d（裁剪失效）", nFns, closureWindow)
	}

	runtime.GC()
	runtime.GC()
	ng := waitBaseline(baseGoroutines, 6, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final: goroutines baseline=%d after=%d: goroutine 泄漏", baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d canary_checks=%d gates=%d gc_churn=%d weak=%d map_insts=%d closures=%d tree_insts=%d chanmap_insts=%d asserts=%d assert_oks=%d assert_fails=%d union_insts=%d sort_insts=%d sort_cmps=%d closure_pool=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d\n",
		rounds, atomic.LoadInt64(&gChecks), atomic.LoadInt64(&gGates),
		atomic.LoadInt64(&gGcChurn), atomic.LoadInt64(&gWeak),
		atomic.LoadInt64(&gForms[formMap]), atomic.LoadInt64(&gForms[formClosure]),
		atomic.LoadInt64(&gForms[formTree]), atomic.LoadInt64(&gForms[formChanMap]),
		atomic.LoadInt64(&gForms[formAssert]), atomic.LoadInt64(&gAssertOks), atomic.LoadInt64(&gAssertFails),
		atomic.LoadInt64(&gForms[formUnion]), atomic.LoadInt64(&gForms[formSort]),
		atomic.LoadInt64(&gSortCmps), nFns,
		m.NumGC, m.HeapAlloc, m.HeapObjects, baseGoroutines, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
