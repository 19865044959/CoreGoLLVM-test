// V07: switch 分支部分初始化——多分支 zero-point（P0，covers L17/L11）。
//
// 与 v05/v06 同族（栈映射把槽标为活指针、槽在首个 safepoint 前未初始化），触发形态
// 换成 switch：每个 case 初始化**不同局部**，未执行 case 的局部在 join 处必须保持零值。
//
// 两个 switch 每轮都跑：
//   - 8-case 平铺 switch（entry8=(r+seed)%8）：仅 entry 一个 case 执行，每个 case 入口
//     gcHelper()（进入"本 case 局部尚未初始化"的路径），case 内初始化该局部；
//   - 32-case fallthrough 链（entryF=(r+seed)%32）：窗口 [entryF,31] 连续执行，每个
//     case j 初始化 local(j%8) 的 variant j（指针/interface 用新鲜 canary 节点、
//     string 带 j、slice 两个节点、[8]*node 写 a0[j/8]），后续同局部 case 覆盖前值；
//     两个 switch 共享同一帧局部，join 校验按"最后写者"判定（fallthrough 窗口内
//     variant j > 平铺 entry8 variant > 零值）——覆盖"多个 case 连续初始化不同字段子集"
//     的全部窗口大小。
//
// 局部混合：p0/p1 *node、s0/s1 string、i0/i1 any、sl0 []*node、a0 [8]*node。
// GC 在**每个 case 入口**（gcHelper，未初始化局部被扫）与**两处 join 后**（runtime.GC()），
// 随后按 entry 校验：已执行 case 的局部 canary 正确、未执行 case 的局部严格零值。
//
// 每轮先 dirtySwitch（noinline）用新鲜短命对象刷满同形栈帧并帧内 GC 清扫成悬挂指针，
// switchPartial 帧复用这些字时：未重新清零即被 case 入口 GC 命中（崩溃）或被零值校验命中。
//
// 官方 Go（CoreGo 在 zero-point 清零局部槽）为合法程序、恒 PASS；
// CoreGoLLVM 上任何崩溃或 canary/零值失配即命中。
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
)

const (
	scenario = "v07_switch_partial_init"

	tagYoung int64 = 1
	tagOld   int64 = 2

	youngN = 8

	plainCases = 8  // 平铺 switch 的 case 数
	fallCases  = 32 // fallthrough 链的 case 数
	entry8Mask = 0xFF
	entryFMask = 0xFFFFFFFF
)

// node 的 v 是 canary；每次访问都要求 v == nodeMagic(seed,id)。
type node struct {
	id  int64
	v   uint64
	tag int64
}

type worker struct {
	id   int64
	seed uint64

	youngBase int64

	next       int64
	rounds     int64
	checks     int64
	entry8Seen uint64
	entryFSeen uint64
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

func mkNode(seed uint64, id, tag int64) *node {
	return &node{id: id, v: nodeMagic(seed, id), tag: tag}
}

// gcHelper 在"进入未初始化 case 的路径"上执行：内部 runtime.GC() 使调用方帧里
// 尚未赋值的局部槽被栈扫描——zero-point 必须支配此 safepoint。
//
//go:noinline
func gcHelper(seed uint64, r int64, where string) {
	runtime.GC()
	p := mkNode(seed, -1-r, tagOld)
	if p.v != nodeMagic(seed, p.id) {
		failf("scenario=%s phase=gcHelper where=%s seed=%d: 自检 canary", scenario, where, seed)
	}
	runtime.KeepAlive(p)
	_ = where
}

// dirtySwitch 用与 switchPartial 同形的混合局部（新鲜短命对象）刷满栈帧，
// 帧内最后 runtime.GC() 把这些对象清扫成悬挂（局部已死、帧字节不变）。
//
//go:noinline
func dirtySwitch(seed uint64, r int64) uint64 {
	var p0, p1 *node
	var s0, s1 string
	var i0, i1 any
	var sl0 []*node
	var a0 [8]*node
	p0 = mkNode(seed, -100-r, tagOld)
	p1 = mkNode(seed, -200-r, tagOld)
	s0 = "v07:dirty:0"
	s1 = "v07:dirty:1"
	i0 = mkNode(seed, -300-r, tagOld)
	i1 = mkNode(seed, -400-r, tagOld)
	sl0 = []*node{mkNode(seed, -500-r, tagOld), mkNode(seed, -501-r, tagOld)}
	for i := range a0 {
		a0[i] = mkNode(seed, -600-int64(r)*100-int64(i), tagOld)
	}
	var sum uint64
	sum += uint64(len(s0) + len(s1) + len(sl0))
	if n, ok := i0.(*node); ok {
		sum += n.v
	}
	if n, ok := i1.(*node); ok {
		sum += n.v
	}
	sum += p0.v + p1.v
	for i := range a0 {
		if a0[i] != nil {
			sum += a0[i].v
		}
	}
	runtime.GC() // 局部在此 safepoint 已死 → 帧内指针全部成为悬挂
	return sum
}

// ---------- 8-case 平铺 switch 校验 ----------

func verifyPlain(w *worker, r int64, e int, p0 *node, s0 string, i0 any, sl0 []*node, p1 *node, a0 [8]*node, s1 string, i1 any, young []*node, youngBase int64) int64 {
	var checks int64
	if e == 0 {
		checkNode(w, p0, youngBase+0, tagYoung, "v07.plain.join.p0")
	} else if p0 != nil {
		failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: p0=%p 未执行 case 却非 nil (zero-point)", scenario, w.id, r, w.seed, e, p0)
	}
	checks++
	if e == 1 {
		want := "v07:" + strconv.FormatInt(r, 10) + ":1"
		if s0 != want {
			failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: s0=%q want=%q (漏扫描/覆盖)", scenario, w.id, r, w.seed, e, s0, want)
		}
	} else if s0 != "" {
		failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: s0=%q 未执行 case 却非零 (zero-point)", scenario, w.id, r, w.seed, e, s0)
	}
	checks++
	if e == 2 {
		n, ok := i0.(*node)
		if !ok || n == nil {
			failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: i0 非 *node (%T)", scenario, w.id, r, w.seed, e, i0)
		}
		checkNode(w, n, youngBase+1, tagYoung, "v07.plain.join.i0")
	} else if i0 != nil {
		failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: i0=%#v 未执行 case 却非 nil (zero-point)", scenario, w.id, r, w.seed, e, i0)
	}
	checks++
	if e == 3 {
		if len(sl0) != 2 {
			failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: sl0 len=%d want=2", scenario, w.id, r, w.seed, e, len(sl0))
		}
		checkNode(w, sl0[0], youngBase+2, tagYoung, "v07.plain.join.sl0[0]")
		checkNode(w, sl0[1], youngBase+3, tagYoung, "v07.plain.join.sl0[1]")
	} else if sl0 != nil {
		failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: sl0 未执行 case 却非 nil len=%d (zero-point)", scenario, w.id, r, w.seed, e, len(sl0))
	}
	checks++
	if e == 4 {
		checkNode(w, p1, youngBase+4, tagYoung, "v07.plain.join.p1")
	} else if p1 != nil {
		failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: p1=%p 未执行 case 却非 nil (zero-point)", scenario, w.id, r, w.seed, e, p1)
	}
	checks++
	if e == 5 {
		checkNode(w, a0[0], youngBase+5, tagYoung, "v07.plain.join.a0[0]")
	} else if a0[0] != nil {
		failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: a0[0]=%p 未执行 case 却非 nil (zero-point)", scenario, w.id, r, w.seed, e, a0[0])
	}
	for i := 1; i < 8; i++ {
		if a0[i] != nil {
			failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: a0[%d]=%p 从未写入却非 nil (zero-point)", scenario, w.id, r, w.seed, e, i, a0[i])
		}
	}
	checks += 8
	if e == 6 {
		want := "v07:" + strconv.FormatInt(r, 10) + ":6"
		if s1 != want {
			failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: s1=%q want=%q (漏扫描/覆盖)", scenario, w.id, r, w.seed, e, s1, want)
		}
	} else if s1 != "" {
		failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: s1=%q 未执行 case 却非零 (zero-point)", scenario, w.id, r, w.seed, e, s1)
	}
	checks++
	if e == 7 {
		n, ok := i1.(*node)
		if !ok || n == nil {
			failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: i1 非 *node (%T)", scenario, w.id, r, w.seed, e, i1)
		}
		checkNode(w, n, youngBase+6, tagYoung, "v07.plain.join.i1")
	} else if i1 != nil {
		failf("scenario=%s phase=v07.plain.join worker=%d round=%d seed=%d entry=%d: i1=%#v 未执行 case 却非 nil (zero-point)", scenario, w.id, r, w.seed, e, i1)
	}
	checks++
	return checks
}

// ---------- 32-case fallthrough 链校验 ----------

// verifyFall：平铺 switch 与 fallthrough 链共享同一帧局部——join 校验按"两个 switch
// 的最后写者"判定：窗口 [e,31] 内由 fallthrough 最后对应 case（j 最大者）写入（variant j）；
// 窗口外但平铺 entry8 写过该局部 → 平铺 variant；两者都没写 → 必须保持零值。
// a0 由 fallthrough cases 5/13/21/29 写 a0[0..3]、平铺 case 5 写 a0[0]。
func verifyFall(w *worker, r int64, entry8, e int, p0 *node, s0 string, i0 any, sl0 []*node, p1 *node, a0 [8]*node, s1 string, i1 any, young []*node, youngBase int64) int64 {
	var checks int64
	// p0：fallthrough 最后写者 24；平铺 case 0；否则零值。
	if 24 >= e {
		checkNode(w, p0, youngBase+1000+24, tagYoung, "v07.fall.join.p0")
	} else if entry8 == 0 {
		checkNode(w, p0, youngBase+0, tagYoung, "v07.fall.join.p0")
	} else if p0 != nil {
		failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: p0=%p 未写入却非 nil (zero-point)", scenario, w.id, r, w.seed, entry8, e, p0)
	}
	checks++
	// s0：fallthrough 最后写者 25；平铺 case 1；否则零值。
	if 25 >= e {
		want := "v07:" + strconv.Itoa(25) + ":s0"
		if s0 != want {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: s0=%q want=%q (漏扫描/覆盖)", scenario, w.id, r, w.seed, entry8, e, s0, want)
		}
	} else if entry8 == 1 {
		want := "v07:" + strconv.FormatInt(r, 10) + ":1"
		if s0 != want {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: s0=%q want=%q (漏扫描/覆盖)", scenario, w.id, r, w.seed, entry8, e, s0, want)
		}
	} else if s0 != "" {
		failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: s0=%q 未写入却非零 (zero-point)", scenario, w.id, r, w.seed, entry8, e, s0)
	}
	checks++
	// i0：fallthrough 最后写者 26；平铺 case 2；否则零值。
	if 26 >= e {
		n, ok := i0.(*node)
		if !ok || n == nil {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: i0 非 *node (%T)", scenario, w.id, r, w.seed, entry8, e, i0)
		}
		checkNode(w, n, youngBase+2000+26, tagYoung, "v07.fall.join.i0")
	} else if entry8 == 2 {
		n, ok := i0.(*node)
		if !ok || n == nil {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: i0 非 *node (%T)", scenario, w.id, r, w.seed, entry8, e, i0)
		}
		checkNode(w, n, youngBase+1, tagYoung, "v07.fall.join.i0")
	} else if i0 != nil {
		failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: i0=%#v 未写入却非 nil (zero-point)", scenario, w.id, r, w.seed, entry8, e, i0)
	}
	checks++
	// sl0：fallthrough 最后写者 27；平铺 case 3；否则零值。
	if 27 >= e {
		if len(sl0) != 2 {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: sl0 len=%d want=2", scenario, w.id, r, w.seed, entry8, e, len(sl0))
		}
		checkNode(w, sl0[0], youngBase+3000+27, tagYoung, "v07.fall.join.sl0[0]")
		checkNode(w, sl0[1], youngBase+3001+27, tagYoung, "v07.fall.join.sl0[1]")
	} else if entry8 == 3 {
		if len(sl0) != 2 {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: sl0 len=%d want=2", scenario, w.id, r, w.seed, entry8, e, len(sl0))
		}
		checkNode(w, sl0[0], youngBase+2, tagYoung, "v07.fall.join.sl0[0]")
		checkNode(w, sl0[1], youngBase+3, tagYoung, "v07.fall.join.sl0[1]")
	} else if sl0 != nil {
		failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: sl0 未写入却非 nil len=%d (zero-point)", scenario, w.id, r, w.seed, entry8, e, len(sl0))
	}
	checks++
	// p1：fallthrough 最后写者 28；平铺 case 4；否则零值。
	if 28 >= e {
		checkNode(w, p1, youngBase+4000+28, tagYoung, "v07.fall.join.p1")
	} else if entry8 == 4 {
		checkNode(w, p1, youngBase+4, tagYoung, "v07.fall.join.p1")
	} else if p1 != nil {
		failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: p1=%p 未写入却非 nil (zero-point)", scenario, w.id, r, w.seed, entry8, e, p1)
	}
	checks++
	// s1：fallthrough 最后写者 30；平铺 case 6；否则零值。
	if 30 >= e {
		want := "v07:" + strconv.Itoa(30) + ":s1"
		if s1 != want {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: s1=%q want=%q (漏扫描/覆盖)", scenario, w.id, r, w.seed, entry8, e, s1, want)
		}
	} else if entry8 == 6 {
		want := "v07:" + strconv.FormatInt(r, 10) + ":6"
		if s1 != want {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: s1=%q want=%q (漏扫描/覆盖)", scenario, w.id, r, w.seed, entry8, e, s1, want)
		}
	} else if s1 != "" {
		failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: s1=%q 未写入却非零 (zero-point)", scenario, w.id, r, w.seed, entry8, e, s1)
	}
	checks++
	// i1：fallthrough 最后写者 31；平铺 case 7；否则零值。
	if 31 >= e {
		n, ok := i1.(*node)
		if !ok || n == nil {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: i1 非 *node (%T)", scenario, w.id, r, w.seed, entry8, e, i1)
		}
		checkNode(w, n, youngBase+6000+31, tagYoung, "v07.fall.join.i1")
	} else if entry8 == 7 {
		n, ok := i1.(*node)
		if !ok || n == nil {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: i1 非 *node (%T)", scenario, w.id, r, w.seed, entry8, e, i1)
		}
		checkNode(w, n, youngBase+6, tagYoung, "v07.fall.join.i1")
	} else if i1 != nil {
		failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: i1=%#v 未写入却非 nil (zero-point)", scenario, w.id, r, w.seed, entry8, e, i1)
	}
	checks++
	// a0：fallthrough cases 5/13/21/29 写 a0[0..3]；平铺 case 5 写 a0[0]；a0[4..7] 从未写入。
	a0Cases := [...]int{5, 13, 21, 29}
	for idx, j := range a0Cases {
		if j >= e {
			checkNode(w, a0[idx], youngBase+5000+int64(j), tagYoung, "v07.fall.join.a0")
		} else if entry8 == 5 && idx == 0 {
			checkNode(w, a0[idx], youngBase+5, tagYoung, "v07.fall.join.a0")
		} else if a0[idx] != nil {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: a0[%d]=%p 未写入却非 nil (zero-point)", scenario, w.id, r, w.seed, entry8, e, idx, a0[idx])
		}
		checks++
	}
	for idx := 4; idx < 8; idx++ {
		if a0[idx] != nil {
			failf("scenario=%s phase=v07.fall.join worker=%d round=%d seed=%d entry8=%d entry=%d: a0[%d]=%p 从未写入却非 nil (zero-point)", scenario, w.id, r, w.seed, entry8, e, idx, a0[idx])
		}
	}
	checks += 4
	return checks
}

// ---------- 核心：两个 switch（每个 case 入口 gcHelper，join 后 GC + 校验） ----------

//go:noinline
func switchPartial(w *worker, r int64, young []*node, youngBase int64) int64 {
	var p0, p1 *node
	var s0, s1 string
	var i0, i1 any
	var sl0 []*node
	var a0 [8]*node
	var checks int64

	// (1) 8-case 平铺 switch：每个 case 入口 gcHelper（进入"本 case 局部尚未初始化"的
	// 路径），仅 entry8 一个 case 执行。
	entry8 := int((uint64(r) + w.seed) % plainCases)
	switch entry8 {
	case 0:
		gcHelper(w.seed, r, "v07.plain.case0")
		p0 = young[0]
	case 1:
		gcHelper(w.seed, r, "v07.plain.case1")
		s0 = "v07:" + strconv.FormatInt(r, 10) + ":1"
	case 2:
		gcHelper(w.seed, r, "v07.plain.case2")
		i0 = young[1]
	case 3:
		gcHelper(w.seed, r, "v07.plain.case3")
		sl0 = []*node{young[2], young[3]}
	case 4:
		gcHelper(w.seed, r, "v07.plain.case4")
		p1 = young[4]
	case 5:
		gcHelper(w.seed, r, "v07.plain.case5")
		a0[0] = young[5]
	case 6:
		gcHelper(w.seed, r, "v07.plain.case6")
		s1 = "v07:" + strconv.FormatInt(r, 10) + ":6"
	case 7:
		gcHelper(w.seed, r, "v07.plain.case7")
		i1 = young[6]
	}
	runtime.GC() // join GC：已执行 case 的局部可扫；未执行 case 的局部必须仍为零
	checks += verifyPlain(w, r, entry8, p0, s0, i0, sl0, p1, a0, s1, i1, young, youngBase)
	w.entry8Seen |= 1 << uint(entry8)

	// (2) 32-case fallthrough 链：窗口 [entryF,31] 连续执行，每个 case 入口 gcHelper，
	// case j 初始化 local(j%8) 的 variant j（新鲜 canary 节点/带 j 的 string）。
	entryF := int((uint64(r) + w.seed) % fallCases)
	switch entryF {
	case 0:
		gcHelper(w.seed, r, "v07.fall.case0")
		p0 = mkNode(w.seed, youngBase+1000+0, tagYoung)
		fallthrough
	case 1:
		gcHelper(w.seed, r, "v07.fall.case1")
		s0 = "v07:" + strconv.Itoa(1) + ":s0"
		fallthrough
	case 2:
		gcHelper(w.seed, r, "v07.fall.case2")
		i0 = mkNode(w.seed, youngBase+2000+2, tagYoung)
		fallthrough
	case 3:
		gcHelper(w.seed, r, "v07.fall.case3")
		sl0 = []*node{mkNode(w.seed, youngBase+3000+3, tagYoung), mkNode(w.seed, youngBase+3001+3, tagYoung)}
		fallthrough
	case 4:
		gcHelper(w.seed, r, "v07.fall.case4")
		p1 = mkNode(w.seed, youngBase+4000+4, tagYoung)
		fallthrough
	case 5:
		gcHelper(w.seed, r, "v07.fall.case5")
		a0[0] = mkNode(w.seed, youngBase+5000+5, tagYoung)
		fallthrough
	case 6:
		gcHelper(w.seed, r, "v07.fall.case6")
		s1 = "v07:" + strconv.Itoa(6) + ":s1"
		fallthrough
	case 7:
		gcHelper(w.seed, r, "v07.fall.case7")
		i1 = mkNode(w.seed, youngBase+6000+7, tagYoung)
		fallthrough
	case 8:
		gcHelper(w.seed, r, "v07.fall.case8")
		p0 = mkNode(w.seed, youngBase+1000+8, tagYoung)
		fallthrough
	case 9:
		gcHelper(w.seed, r, "v07.fall.case9")
		s0 = "v07:" + strconv.Itoa(9) + ":s0"
		fallthrough
	case 10:
		gcHelper(w.seed, r, "v07.fall.case10")
		i0 = mkNode(w.seed, youngBase+2000+10, tagYoung)
		fallthrough
	case 11:
		gcHelper(w.seed, r, "v07.fall.case11")
		sl0 = []*node{mkNode(w.seed, youngBase+3000+11, tagYoung), mkNode(w.seed, youngBase+3001+11, tagYoung)}
		fallthrough
	case 12:
		gcHelper(w.seed, r, "v07.fall.case12")
		p1 = mkNode(w.seed, youngBase+4000+12, tagYoung)
		fallthrough
	case 13:
		gcHelper(w.seed, r, "v07.fall.case13")
		a0[1] = mkNode(w.seed, youngBase+5000+13, tagYoung)
		fallthrough
	case 14:
		gcHelper(w.seed, r, "v07.fall.case14")
		s1 = "v07:" + strconv.Itoa(14) + ":s1"
		fallthrough
	case 15:
		gcHelper(w.seed, r, "v07.fall.case15")
		i1 = mkNode(w.seed, youngBase+6000+15, tagYoung)
		fallthrough
	case 16:
		gcHelper(w.seed, r, "v07.fall.case16")
		p0 = mkNode(w.seed, youngBase+1000+16, tagYoung)
		fallthrough
	case 17:
		gcHelper(w.seed, r, "v07.fall.case17")
		s0 = "v07:" + strconv.Itoa(17) + ":s0"
		fallthrough
	case 18:
		gcHelper(w.seed, r, "v07.fall.case18")
		i0 = mkNode(w.seed, youngBase+2000+18, tagYoung)
		fallthrough
	case 19:
		gcHelper(w.seed, r, "v07.fall.case19")
		sl0 = []*node{mkNode(w.seed, youngBase+3000+19, tagYoung), mkNode(w.seed, youngBase+3001+19, tagYoung)}
		fallthrough
	case 20:
		gcHelper(w.seed, r, "v07.fall.case20")
		p1 = mkNode(w.seed, youngBase+4000+20, tagYoung)
		fallthrough
	case 21:
		gcHelper(w.seed, r, "v07.fall.case21")
		a0[2] = mkNode(w.seed, youngBase+5000+21, tagYoung)
		fallthrough
	case 22:
		gcHelper(w.seed, r, "v07.fall.case22")
		s1 = "v07:" + strconv.Itoa(22) + ":s1"
		fallthrough
	case 23:
		gcHelper(w.seed, r, "v07.fall.case23")
		i1 = mkNode(w.seed, youngBase+6000+23, tagYoung)
		fallthrough
	case 24:
		gcHelper(w.seed, r, "v07.fall.case24")
		p0 = mkNode(w.seed, youngBase+1000+24, tagYoung)
		fallthrough
	case 25:
		gcHelper(w.seed, r, "v07.fall.case25")
		s0 = "v07:" + strconv.Itoa(25) + ":s0"
		fallthrough
	case 26:
		gcHelper(w.seed, r, "v07.fall.case26")
		i0 = mkNode(w.seed, youngBase+2000+26, tagYoung)
		fallthrough
	case 27:
		gcHelper(w.seed, r, "v07.fall.case27")
		sl0 = []*node{mkNode(w.seed, youngBase+3000+27, tagYoung), mkNode(w.seed, youngBase+3001+27, tagYoung)}
		fallthrough
	case 28:
		gcHelper(w.seed, r, "v07.fall.case28")
		p1 = mkNode(w.seed, youngBase+4000+28, tagYoung)
		fallthrough
	case 29:
		gcHelper(w.seed, r, "v07.fall.case29")
		a0[3] = mkNode(w.seed, youngBase+5000+29, tagYoung)
		fallthrough
	case 30:
		gcHelper(w.seed, r, "v07.fall.case30")
		s1 = "v07:" + strconv.Itoa(30) + ":s1"
		fallthrough
	case 31:
		gcHelper(w.seed, r, "v07.fall.case31")
		i1 = mkNode(w.seed, youngBase+6000+31, tagYoung)
	}
	runtime.GC() // join GC：两 switch 已写入的局部可扫；未写入的局部必须仍为零
	checks += verifyFall(w, r, entry8, entryF, p0, s0, i0, sl0, p1, a0, s1, i1, young, youngBase)
	w.entryFSeen |= 1 << uint(entryF)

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
	_ = dirtySwitch(w.seed, r)
	checks := switchPartial(w, r, young, youngBase)

	// switch 帧内的 GC 后 young 节点必须完好（根 = switch 帧局部/本帧 slice）。
	for i := 0; i < youngN; i++ {
		id := youngBase + int64(i)
		if young[i].id != id || young[i].v != nodeMagic(w.seed, id) || young[i].tag != tagYoung {
			failf("scenario=%s phase=post-round worker=%d round=%d seed=%d: young[%d] corrupted", scenario, w.id, r, w.seed, i)
		}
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
				failf("scenario=%s phase=watchdog seed=%d: 无 worker 进展 %s (beats=%d)", scenario, gSeed, time.Since(lastChange), cur)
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
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 64, 1, 1000000))
	gSeed = seed

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds plain_cases=%d fall_cases=%d young_per_round=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, plainCases, fallCases, youngN)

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
	var union8, unionF uint64
	for _, w := range ws {
		roundsTotal += w.rounds
		checks += w.checks
		union8 |= w.entry8Seen
		unionF |= w.entryFSeen
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenario, seed, w.id, w.next, fixed)
		}
		// 固定轮数 >= 8 时每个 worker 必须把 8 个平铺 case 全部走一遍。
		if seconds == 0 && fixed >= plainCases && w.entry8Seen != entry8Mask {
			failf("scenario=%s phase=final seed=%d worker=%d: entry8 coverage=%#x want=%#x (路径未全覆盖)", scenario, seed, w.id, w.entry8Seen, entry8Mask)
		}
		// 固定轮数 >= 32 时每个 worker 必须把 32 个 fallthrough 入口全部走一遍。
		if seconds == 0 && fixed >= fallCases && w.entryFSeen != entryFMask {
			failf("scenario=%s phase=final seed=%d worker=%d: entryF coverage=%#x want=%#x (路径未全覆盖)", scenario, seed, w.id, w.entryFSeen, entryFMask)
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
	fmt.Printf("metrics: rounds=%d checks=%d entry8=%#x entryF=%#x workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		roundsTotal, checks, union8, unionF, workers, atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
