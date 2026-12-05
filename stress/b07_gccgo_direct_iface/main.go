// B07: direct interface（P0，covers [L17,L06]，requires [reflect]）。
//
// 根因族（go#52870 + gofrontend b4274482/e3ba8828/b5ab7b41 "do more direct interfaces"、
// 8db6b781 "歧义提升方法 stub 曾跳过"）：gccgo/gollvm 的 direct interface 布局把
// pointer-shaped 值（指针/chan/map/func/单指针字段 struct）直存接口 data word（不堆装箱）；
// 值方法 stub 的 typ 字段曾多加一层指针（**T），歧义提升方法在 direct-iface stub 生成时
// 曾被跳过（调用错方法）。本场景覆盖：
//
//   - data word 直存：struct{ p *node }（值/指针装箱）、chan、map、func、struct{ s string }
//     （2-word 非 pointer-shaped，对照走堆装箱）→ 空/非空接口装箱、经接口方法调用、
//     类型断言、每轮 GC 后全量复验（data word 与 itab 跨 GC 存活）；
//   - 值方法 stub：小值类型 smallInt（type I int64 族）的值方法经接口调用（值方法 stub
//     路径）+ 断言回具体类型；
//   - 嵌入提升：可满足链（embOuter→embMid→embBase 提升链、embShadow 自有方法遮蔽、
//     歧义类型 ambBoth 的显式路径 amb.ambA/amb.ambB 唯一可调）——歧义提升形式
//     `var _ whoer = ambBoth{}` 是编译期拒绝（Go 规范 §Selectors 同深同名歧义），
//     场景内以注释保留该断言、运行时校验可满足链与显式路径；
//   - reflect：reflect.TypeOf(ifv).Method(i).Type 逐方法校验接收者/参数/返回签名
//     （direct interface 的 typ 双重指针路径——多一层指针即失配）。
//
// 官方 Go 1.24.1 恒 PASS；CoreGoLLVM 上任何派发错值/断言失败/签名失配/崩溃即命中。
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
	scenario = "b07_gccgo_direct_iface"

	youngN = 6

	tagYoung int64 = 1
)

// ---------- 具体类型 ----------

type node struct {
	id  int64
	v   uint64
	tag int64
}

// ptrShape：单指针字段 struct —— pointer-shaped，direct iface data word 直存。
type ptrShape struct{ p *node }

func (s ptrShape) Get() int64 { return int64(s.p.v) } // 值接收者：direct iface 值方法 stub
func (s ptrShape) ID() int64  { return s.p.id }
func (s *ptrShape) Set(n *node) { s.p = n } // 指针接收者
func (s *ptrShape) GetP() *node { return s.p }

// chShape：chan 值直存 data word。
type chShape chan *node

func (c chShape) Recv() *node { return <-c }
func (c chShape) Len() int    { return len(c) }

// mapShape：map 值直存 data word。
type mapShape map[string]*node

func (m mapShape) Get(k string) *node { return m[k] }
func (m mapShape) Size() int          { return len(m) }

// fnShape：func 值直存 data word。
type fnShape func(int64) int64

func (f fnShape) Call(x int64) int64 { return f(x) }
func (f fnShape) Self() fnShape      { return f }

// strShape：struct{ s string }（2-word 非 pointer-shaped）——对照：装箱走堆。
type strShape struct{ s string }

func (s strShape) Len() int    { return len(s.s) }
func (s strShape) Str() string { return s.s }

// smallInt：小值类型——值方法 stub 路径（非 pointer-shaped 装箱 + 值方法 stub）。
type smallInt int64

func (i smallInt) Add(x int64) int64 { return int64(i) + x }
func (i smallInt) Mul(x int64) int64 { return int64(i) * x }

// ---------- 嵌入提升（可满足链 + 遮蔽 + 歧义显式路径） ----------

type embBase struct{}

func (embBase) Who() string { return "embBase" }

type embMid struct{ embBase }

type embOuter struct{ embMid }

func (embOuter) Extra() int64 { return 7 }

type embShadow struct{ embBase }

func (embShadow) Who() string { return "embShadow" } // 遮蔽 embBase.Who

type ambA struct{}

func (ambA) Who() string { return "ambA" }

type ambB struct{}

func (ambB) Who() string { return "ambB" }

type ambBoth struct {
	ambA
	ambB
}

// ---------- 接口 ----------

type getter interface{ Get() int64 }
type ider interface{ ID() int64 }
type setter interface{ Set(*node) }
type chIface interface {
	Recv() *node
	Len() int
}
type mapGetter interface {
	Get(string) *node
	Size() int
}
type caller interface{ Call(int64) int64 }
type lener interface{ Len() int }
type adder interface{ Add(int64) int64 }
type whoer interface{ Who() string }

// 编译期正向断言：可满足形态必须全部满足。
var (
	_ getter    = ptrShape{}
	_ ider      = ptrShape{}
	_ getter    = (*ptrShape)(nil)
	_ setter    = (*ptrShape)(nil)
	_ chIface   = chShape(nil)
	_ mapGetter = mapShape(nil)
	_ caller    = fnShape(nil)
	_ lener     = strShape{}
	_ lener     = chShape(nil)
	_ adder     = smallInt(0)
	_ whoer     = embOuter{}
	_ whoer     = embMid{}
	_ whoer     = embBase{}
	_ whoer     = embShadow{}
)

// 歧义嵌入的负向断言（编译期拒绝，无法出现在可编译源码里）：
//   var _ whoer = ambBoth{}   // ambA/ambB 同深同名 Who → 提升歧义（Go 规范 §Selectors）
// 运行时用显式路径 amb.ambA.Who()/amb.ambB.Who() 校验两个嵌入方法各自可达。

// ---------- worker / 全局 ----------

type worker struct {
	id   int64
	seed uint64

	youngBase int64

	next   int64
	rounds int64
	checks int64
}

var (
	beats    int64
	gcCycles int64
	started  int64
	finished int64
	gSeed    uint64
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

func nodeMagic(seed uint64, id int64) uint64 {
	x := seed*0x9E3779B97F4A7C15 + uint64(id)*0xBF58476D1CE4E5B9
	x ^= x >> 30
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return x | 1
}

func checkNode(w *worker, n *node, wantID, wantTag int64, where string) {
	if n == nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: nil node (want id=%d): UAF/漏扫描",
			scenario, where, w.id, w.seed, wantID)
	}
	if n.id != wantID || n.v != nodeMagic(w.seed, wantID) || n.tag != wantTag {
		failf("scenario=%s phase=%s worker=%d seed=%d: canary id=%d want=%d v=%#x want=%#x tag=%d want=%d (漏扫描/UAF)",
			scenario, where, w.id, w.seed, n.id, wantID, n.v, nodeMagic(w.seed, wantID), n.tag, wantTag)
	}
}

// reflectChecks：reflect.Type.Method(i).Type 逐方法校验签名——direct interface 值方法
// stub 的 typ 双重指针路径（#52870：typ 曾多加一层指针 → 签名失配/崩溃）。
//
//go:noinline
func reflectChecks(w *worker, r int64) int64 {
	var checks int64
	// 值方法 stub：ptrShape.Get 接收者必须恰为 ptrShape（多一层指针即失配）。
	t := reflect.TypeOf(ptrShape{p: nil})
	mt, ok := t.MethodByName("Get")
	if !ok {
		failf("scenario=%s phase=reflect worker=%d seed=%d: ptrShape.Get 缺失", scenario, w.id, w.seed)
	}
	if mt.Type.NumIn() != 1 || mt.Type.In(0) != t ||
		mt.Type.NumOut() != 1 || mt.Type.Out(0) != reflect.TypeOf(int64(0)) {
		failf("scenario=%s phase=reflect worker=%d seed=%d: ptrShape.Get 签名错 %v (typ 双重指针路径)", scenario, w.id, w.seed, mt.Type)
	}
	checks++
	pt := reflect.TypeOf((*ptrShape)(nil))
	mts, ok := pt.MethodByName("Set")
	if !ok {
		failf("scenario=%s phase=reflect worker=%d seed=%d: (*ptrShape).Set 缺失", scenario, w.id, w.seed)
	}
	if mts.Type.NumIn() != 2 || mts.Type.In(0) != pt || mts.Type.In(1) != reflect.TypeOf((*node)(nil)) || mts.Type.NumOut() != 0 {
		failf("scenario=%s phase=reflect worker=%d seed=%d: (*ptrShape).Set 签名错 %v", scenario, w.id, w.seed, mts.Type)
	}
	checks++
	// 小值类型值方法 stub。
	st := reflect.TypeOf(smallInt(0))
	ma, ok := st.MethodByName("Add")
	if !ok {
		failf("scenario=%s phase=reflect worker=%d seed=%d: smallInt.Add 缺失", scenario, w.id, w.seed)
	}
	if ma.Type.NumIn() != 2 || ma.Type.In(0) != st || ma.Type.In(1) != reflect.TypeOf(int64(0)) ||
		ma.Type.NumOut() != 1 || ma.Type.Out(0) != reflect.TypeOf(int64(0)) {
		failf("scenario=%s phase=reflect worker=%d seed=%d: smallInt.Add 签名错 %v", scenario, w.id, w.seed, ma.Type)
	}
	checks++
	ct := reflect.TypeOf(chShape(nil))
	mr, ok := ct.MethodByName("Recv")
	if !ok {
		failf("scenario=%s phase=reflect worker=%d seed=%d: chShape.Recv 缺失", scenario, w.id, w.seed)
	}
	if mr.Type.NumIn() != 1 || mr.Type.In(0) != ct || mr.Type.NumOut() != 1 || mr.Type.Out(0) != reflect.TypeOf((*node)(nil)) {
		failf("scenario=%s phase=reflect worker=%d seed=%d: chShape.Recv 签名错 %v", scenario, w.id, w.seed, mr.Type)
	}
	checks++
	ft := reflect.TypeOf(fnShape(nil))
	mc, ok := ft.MethodByName("Call")
	if !ok {
		failf("scenario=%s phase=reflect worker=%d seed=%d: fnShape.Call 缺失", scenario, w.id, w.seed)
	}
	if mc.Type.NumIn() != 2 || mc.Type.In(0) != ft || mc.Type.In(1) != reflect.TypeOf(int64(0)) ||
		mc.Type.NumOut() != 1 || mc.Type.Out(0) != reflect.TypeOf(int64(0)) {
		failf("scenario=%s phase=reflect worker=%d seed=%d: fnShape.Call 签名错 %v", scenario, w.id, w.seed, mc.Type)
	}
	checks++
	lt := reflect.TypeOf(strShape{})
	ml, ok := lt.MethodByName("Len")
	if !ok {
		failf("scenario=%s phase=reflect worker=%d seed=%d: strShape.Len 缺失", scenario, w.id, w.seed)
	}
	if ml.Type.NumIn() != 1 || ml.Type.In(0) != lt || ml.Type.NumOut() != 1 || ml.Type.Out(0) != reflect.TypeOf(0) {
		failf("scenario=%s phase=reflect worker=%d seed=%d: strShape.Len 签名错 %v", scenario, w.id, w.seed, ml.Type)
	}
	checks++
	// 经接口值的反射必须回到具体类型（direct iface data word 的 typ 路径）。
	var g getter = ptrShape{p: nil}
	if reflect.TypeOf(g) != t {
		failf("scenario=%s phase=reflect worker=%d seed=%d: 接口反射类型 != ptrShape", scenario, w.id, w.seed)
	}
	checks++
	return checks
}

//go:noinline
func (w *worker) round(r int64) {
	youngBase := w.youngBase + r*4096
	young := make([]*node, youngN)
	for i := 0; i < youngN; i++ {
		id := youngBase + int64(i)
		young[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagYoung}
	}
	var checks int64

	// 1. ptrShape（单指针字段 struct）：值装箱（data word 直存）+ 指针装箱 + 空接口。
	ps := ptrShape{p: young[0]}
	var g getter = ps
	if g.Get() != int64(young[0].v) {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: ptrShape 值装箱 Get=%#x want=%#x (direct data word 派发错)",
			scenario, w.id, r, w.seed, g.Get(), young[0].v)
	}
	checks++
	var gid ider = ps
	if gid.ID() != young[0].id {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: ptrShape ID=%d want=%d", scenario, w.id, r, w.seed, gid.ID(), young[0].id)
	}
	checks++
	if rt, ok := g.(ptrShape); !ok || rt.p != young[0] {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: getter 断言回 ptrShape 失败 ok=%v", scenario, w.id, r, w.seed, ok)
	}
	checks++
	var aps any = ps
	if v, ok := aps.(ptrShape); !ok || v.p != young[0] {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: 空接口断言回 ptrShape 失败", scenario, w.id, r, w.seed)
	}
	checks++

	pps := &ptrShape{p: young[1]}
	var st setter = pps
	st.Set(young[2])
	if pps.p != young[2] {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: 经接口 Set 未生效 (p=%p want=%p)", scenario, w.id, r, w.seed, pps.p, young[2])
	}
	checks++
	var g2 getter = pps
	if g2.Get() != int64(young[2].v) {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: *ptrShape Get=%#x want=%#x", scenario, w.id, r, w.seed, g2.Get(), young[2].v)
	}
	checks++
	if v, ok := g2.(*ptrShape); !ok || v != pps {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: getter 断言回 *ptrShape 失败", scenario, w.id, r, w.seed)
	}
	checks++
	var app any = pps
	if v, ok := app.(*ptrShape); !ok || v != pps {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: 空接口断言回 *ptrShape 失败", scenario, w.id, r, w.seed)
	}
	checks++

	// 2. chan（chan 值直存 data word）。
	ch := make(chShape, 2)
	ch <- young[3]
	ch <- young[4]
	var ci chIface = ch
	if ci.Len() != 2 {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: chShape Len=%d want=2", scenario, w.id, r, w.seed, ci.Len())
	}
	checks++
	checkNode(w, ci.Recv(), young[3].id, tagYoung, "b07.chan.recv")
	checks++
	var ach any = ch
	if v, ok := ach.(chShape); !ok || len(v) != 1 {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: 空接口断言回 chShape 失败", scenario, w.id, r, w.seed)
	}
	checks++

	// 3. map（map 值直存 data word）。
	mp := make(mapShape, 1)
	mp["k"] = young[5]
	var mg mapGetter = mp
	checkNode(w, mg.Get("k"), young[5].id, tagYoung, "b07.map.get")
	checks++
	if mg.Size() != 1 {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: mapShape Size=%d want=1", scenario, w.id, r, w.seed, mg.Size())
	}
	checks++
	var amp any = mp
	if v, ok := amp.(mapShape); !ok || v["k"] != young[5] {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: 空接口断言回 mapShape 失败", scenario, w.id, r, w.seed)
	}
	checks++

	// 4. func（func 值直存 data word）。
	f := fnShape(func(x int64) int64 { return x*3 + 1 })
	var cl caller = f
	if cl.Call(7) != 22 {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: fnShape Call(7)=%d want=22", scenario, w.id, r, w.seed, cl.Call(7))
	}
	checks++
	var af any = f
	if v, ok := af.(fnShape); !ok || v(1) != 4 {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: 空接口断言回 fnShape 失败", scenario, w.id, r, w.seed)
	}
	checks++

	// 5. strShape（2-word：非 pointer-shaped 对照，装箱走堆）。
	ss := strShape{s: "b07:str:" + strconv.FormatInt(r, 10)}
	var ln lener = ss
	if ln.Len() != len(ss.s) {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: strShape Len=%d want=%d", scenario, w.id, r, w.seed, ln.Len(), len(ss.s))
	}
	checks++
	if v, ok := ln.(strShape); !ok || v.Str() != ss.s {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: lener 断言回 strShape 失败", scenario, w.id, r, w.seed)
	}
	checks++

	// 6. smallInt 小值类型（值方法 stub 路径）。
	si := smallInt(41 + r%5)
	var ad adder = si
	if ad.Add(1) != int64(si)+1 {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: smallInt Add(1)=%d want=%d (值方法 stub 派发错)",
			scenario, w.id, r, w.seed, ad.Add(1), int64(si)+1)
	}
	checks++
	if v, ok := ad.(smallInt); !ok || v != si {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: adder 断言回 smallInt 失败", scenario, w.id, r, w.seed)
	}
	checks++
	var asi any = si
	if v, ok := asi.(smallInt); !ok || v != si {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: 空接口断言回 smallInt 失败", scenario, w.id, r, w.seed)
	}
	checks++

	// 7. 嵌入提升：可满足链 + 遮蔽 + 歧义显式路径。
	var wf whoer = embOuter{}
	if wf.Who() != "embBase" {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: embOuter 提升链 Who=%q want=embBase (提升 stub 跳过/派发错)",
			scenario, w.id, r, w.seed, wf.Who())
	}
	checks++
	if _, ok := wf.(embOuter); !ok {
		failf("scenario=%s phase=assert worker=%d round=%d seed=%d: whoer 断言回 embOuter 失败", scenario, w.id, r, w.seed)
	}
	checks++
	var wf2 whoer = embShadow{}
	if wf2.Who() != "embShadow" {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: embShadow 遮蔽 Who=%q want=embShadow", scenario, w.id, r, w.seed, wf2.Who())
	}
	checks++
	var wf3 whoer = embMid{}
	if wf3.Who() != "embBase" {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: embMid 提升 Who=%q want=embBase", scenario, w.id, r, w.seed, wf3.Who())
	}
	checks++
	amb := ambBoth{}
	if amb.ambA.Who() != "ambA" || amb.ambB.Who() != "ambB" {
		failf("scenario=%s phase=dispatch worker=%d round=%d seed=%d: ambBoth 显式路径 Who 错", scenario, w.id, r, w.seed)
	}
	checks++

	runtime.GC() // 每轮 GC churn：direct data word 与 itab 跨 GC 存活

	// GC 后全量复验：同一批接口值再派发/再断言。
	if g.Get() != int64(young[0].v) {
		failf("scenario=%s phase=postgc worker=%d round=%d seed=%d: ptrShape 值装箱 Get 跨 GC 错值", scenario, w.id, r, w.seed)
	}
	checks++
	if g2.Get() != int64(young[2].v) {
		failf("scenario=%s phase=postgc worker=%d round=%d seed=%d: *ptrShape Get 跨 GC 错值", scenario, w.id, r, w.seed)
	}
	checks++
	checkNode(w, ci.Recv(), young[4].id, tagYoung, "b07.chan.recv.postgc")
	checks++
	checkNode(w, mg.Get("k"), young[5].id, tagYoung, "b07.map.get.postgc")
	checks++
	if cl.Call(7) != 22 {
		failf("scenario=%s phase=postgc worker=%d round=%d seed=%d: fnShape Call 跨 GC 错值", scenario, w.id, r, w.seed)
	}
	checks++
	if ln.Len() != len(ss.s) {
		failf("scenario=%s phase=postgc worker=%d round=%d seed=%d: strShape Len 跨 GC 错值", scenario, w.id, r, w.seed)
	}
	checks++
	if ad.Add(1) != int64(si)+1 {
		failf("scenario=%s phase=postgc worker=%d round=%d seed=%d: smallInt Add 跨 GC 错值", scenario, w.id, r, w.seed)
	}
	checks++
	if wf.Who() != "embBase" || wf2.Who() != "embShadow" {
		failf("scenario=%s phase=postgc worker=%d round=%d seed=%d: 提升链 Who 跨 GC 错值", scenario, w.id, r, w.seed)
	}
	checks++
	if v, ok := aps.(ptrShape); !ok || v.p != young[0] {
		failf("scenario=%s phase=postgc worker=%d round=%d seed=%d: 空接口 ptrShape 断言跨 GC 失败", scenario, w.id, r, w.seed)
	}
	checks++
	if v, ok := ach.(chShape); !ok || len(v) != 0 {
		failf("scenario=%s phase=postgc worker=%d round=%d seed=%d: 空接口 chShape 断言跨 GC 失败", scenario, w.id, r, w.seed)
	}
	checks++

	runtime.GC()
	checks += reflectChecks(w, r)

	// 全部 young 节点完好（根 = 接口 data word/chan 缓冲/map/本帧 slice）。
	for i := 0; i < youngN; i++ {
		checkNode(w, young[i], youngBase+int64(i), tagYoung, "b07.post-round")
	}
	w.checks += checks + youngN
	if r%4 == 0 {
		runtime.GC()
	}
	w.rounds++
	w.next = r + 1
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
				failf("scenario=%s phase=watchdog seed=%d: no worker progress for %s (beats=%d)", scenario, gSeed, time.Since(lastChange), cur)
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
	workers := envInt("STRESS_WORKERS", 4, 1, 32)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds shapes=7\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:        int64(i),
			seed:      seed*1_000_003 + uint64(i+1)*7919,
			youngBase: (int64(i) + 1) << 40,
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

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("scenario=%s phase=final seed=%d: started=%d finished=%d workers=%d", scenario, seed, s, f, workers)
	}

	var roundsTotal, checks int64
	for _, w := range ws {
		roundsTotal += w.rounds
		checks += w.checks
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenario, seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("scenario=%s phase=final seed=%d: no rounds completed", scenario, seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("scenario=%s phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", scenario, seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d checks=%d workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		roundsTotal, checks, workers, atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
