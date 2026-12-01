// V05: 条件初始化栈局部（聚合类型）——goret"未初始化被扫"在局部槽上的对应（P0，covers L17/L11）。
//
// 根因族（issue/issue2.md §2/§4）：栈映射把某槽标为活指针，但该槽在首个 safepoint 前未初始化。
// 本场景把同一形状搬到局部变量：var s string / var sl []*node / var i any /
// var mp map[string]*node / var ch chan *node（全是 2-3 word 聚合）仅当 seed 分支成立时赋值；
// 未赋值分支上执行 noinline gcHelper()（内部 runtime.GC()），使 zero-point 必须支配该 safepoint——
// GC 扫到"活但未初始化"的槽时：正确实现应看到零值；缺陷实现扫到陈旧栈垃圾（bad pointer 崩溃即命中）。
//
// 矩阵：4 种 CFG 形态（if/else、if 无 else、switch、goto 到标签）× 5 种聚合类型；
// 每轮 (form,branch) 由 seed 轮换（8 组合，任意连续 8 轮全覆盖）、5 种类型全跑。
// join 处 runtime.GC() 后按分支校验：未赋值路径必须全零值；赋值路径 canary/内容正确。
// 每轮先 dirtyAll（noinline）用新鲜短命对象刷满同形栈帧并帧内 GC 清扫成悬挂指针，
// 后续 cond 帧复用这些字时：未重新清零即被 GC 命中（崩溃）或被零值校验命中。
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
	scenario = "v05_condinit_aggregate_locals"

	formIfElse   = 0 // if/else：未赋值路径在 else 分支，else 内 gcHelper
	formIfNoElse = 1 // if 无 else：未赋值路径 if 体内 gcHelper
	formSwitch   = 2 // switch(branch)：case 0 = 未赋值路径（case 内 gcHelper）
	formGoto     = 3 // goto 到标签：未赋值路径 gcHelper 后 goto join 标签
	formN        = 4

	comboN    = 8    // (form,branch) 组合数
	comboMask = 0xFF // 覆盖断言：任意连续 8 轮必须全覆盖

	tagYoung int64 = 1
	tagOld   int64 = 2

	youngN = 8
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

	next      int64
	rounds    int64
	checks    int64
	comboSeen uint64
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

// gcHelper 在"局部尚未赋值"的路径上执行：内部 runtime.GC() 使调用方帧里
// 未初始化的活槽被栈扫描——zero-point 必须支配此 safepoint。
//
//go:noinline
func gcHelper(seed uint64, r int64, where string) {
	runtime.GC()
	p := &node{id: -1 - r, v: nodeMagic(seed, -1-r), tag: tagOld}
	if p.v != nodeMagic(seed, p.id) {
		failf("scenario=%s phase=gcHelper where=%s seed=%d: 自检 canary", scenario, where, seed)
	}
	runtime.KeepAlive(p)
	_ = where
}

// ---------- join 后按分支校验 ----------

func checkString(w *worker, r int64, form, branch int, s, want, where string) int64 {
	if branch != 0 {
		if s != want {
			failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 赋值路径 string=%q want=%q (canary 失配/漏扫描)",
				scenario, where, w.id, r, w.seed, form, s, want)
		}
	} else if s != "" {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 未赋值路径 string 非零 %q (zero-point 未支配 safepoint)",
			scenario, where, w.id, r, w.seed, form, s)
	}
	return 1
}

func checkSlice(w *worker, r int64, form, branch int, sl []*node, young []*node, youngBase int64, where string) int64 {
	yl := int64(len(young))
	if branch != 0 {
		if len(sl) != 2 {
			failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 赋值路径 slice len=%d want=2",
				scenario, where, w.id, r, w.seed, form, len(sl))
		}
		for k := 0; k < 2; k++ {
			checkNode(w, sl[k], youngBase+(r+int64(k))%yl, tagYoung, where)
		}
		return 3
	}
	if sl != nil {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 未赋值路径 slice 非 nil len=%d (zero-point)",
			scenario, where, w.id, r, w.seed, form, len(sl))
	}
	return 1
}

func checkIface(w *worker, r int64, form, branch int, i any, young []*node, youngBase int64, where string) int64 {
	yl := int64(len(young))
	if branch != 0 {
		n, ok := i.(*node)
		if !ok || n == nil {
			failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 赋值路径 iface 非 *node (%T)",
				scenario, where, w.id, r, w.seed, form, i)
		}
		checkNode(w, n, youngBase+(r+2)%yl, tagYoung, where)
		return 2
	}
	if i != nil {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 未赋值路径 iface 非 nil %#v (zero-point)",
			scenario, where, w.id, r, w.seed, form, i)
	}
	return 1
}

func checkMap(w *worker, r int64, form, branch int, mp map[string]*node, young []*node, youngBase int64, where string) int64 {
	yl := int64(len(young))
	if branch != 0 {
		if mp == nil || len(mp) != 2 {
			failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 赋值路径 map nil=%v len=%d want=2",
				scenario, where, w.id, r, w.seed, form, mp == nil, len(mp))
		}
		for k := 0; k < 2; k++ {
			key := "k0"
			if k == 1 {
				key = "k1"
			}
			checkNode(w, mp[key], youngBase+(r+int64(3+k))%yl, tagYoung, where)
		}
		return 3
	}
	if mp != nil {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 未赋值路径 map 非 nil len=%d (zero-point)",
			scenario, where, w.id, r, w.seed, form, len(mp))
	}
	return 1
}

func checkChan(w *worker, r int64, form, branch int, ch chan *node, young []*node, youngBase int64, where string) int64 {
	yl := int64(len(young))
	if branch != 0 {
		if ch == nil {
			failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 赋值路径 chan 为 nil",
				scenario, where, w.id, r, w.seed, form)
		}
		n := <-ch
		checkNode(w, n, youngBase+(r+5)%yl, tagYoung, where)
		if len(ch) != 0 {
			failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 赋值路径 chan len=%d want=0",
				scenario, where, w.id, r, w.seed, form, len(ch))
		}
		return 3
	}
	if ch != nil {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d form=%d: 未赋值路径 chan 非 nil len=%d cap=%d (zero-point)",
			scenario, where, w.id, r, w.seed, form, len(ch), cap(ch))
	}
	return 1
}

// ---------- 5 种聚合类型 × 4 种 CFG 形态（各一 noinline 帧，zero-point 按类型隔离） ----------

//go:noinline
func condS(w *worker, r int64, form, branch int, want string) int64 {
	var s string
	switch form {
	case formIfElse:
		if branch != 0 {
			s = want
		} else {
			gcHelper(w.seed, r, "condS.ifelse-zero")
		}
	case formIfNoElse:
		if branch == 0 {
			gcHelper(w.seed, r, "condS.ifnoelse-zero")
		}
		if branch != 0 {
			s = want
		}
	case formSwitch:
		switch branch {
		case 0:
			gcHelper(w.seed, r, "condS.switch-zero")
		case 1:
			s = want
		}
	case formGoto:
		if branch != 0 {
			goto condSAssign
		}
		gcHelper(w.seed, r, "condS.goto-zero")
		goto condSJoin
	condSAssign:
		s = want
	condSJoin:
	}
	runtime.GC()
	return checkString(w, r, form, branch, s, want, "condS.join")
}

//go:noinline
func condSL(w *worker, r int64, form, branch int, young []*node, youngBase int64) int64 {
	yl := int64(len(young))
	var sl []*node
	switch form {
	case formIfElse:
		if branch != 0 {
			sl = []*node{young[(r+0)%yl], young[(r+1)%yl]}
		} else {
			gcHelper(w.seed, r, "condSL.ifelse-zero")
		}
	case formIfNoElse:
		if branch == 0 {
			gcHelper(w.seed, r, "condSL.ifnoelse-zero")
		}
		if branch != 0 {
			sl = []*node{young[(r+0)%yl], young[(r+1)%yl]}
		}
	case formSwitch:
		switch branch {
		case 0:
			gcHelper(w.seed, r, "condSL.switch-zero")
		case 1:
			sl = []*node{young[(r+0)%yl], young[(r+1)%yl]}
		}
	case formGoto:
		if branch != 0 {
			goto condSLAssign
		}
		gcHelper(w.seed, r, "condSL.goto-zero")
		goto condSLJoin
	condSLAssign:
		sl = []*node{young[(r+0)%yl], young[(r+1)%yl]}
	condSLJoin:
	}
	runtime.GC()
	return checkSlice(w, r, form, branch, sl, young, youngBase, "condSL.join")
}

//go:noinline
func condI(w *worker, r int64, form, branch int, young []*node, youngBase int64) int64 {
	yl := int64(len(young))
	var i any
	switch form {
	case formIfElse:
		if branch != 0 {
			i = young[(r+2)%yl]
		} else {
			gcHelper(w.seed, r, "condI.ifelse-zero")
		}
	case formIfNoElse:
		if branch == 0 {
			gcHelper(w.seed, r, "condI.ifnoelse-zero")
		}
		if branch != 0 {
			i = young[(r+2)%yl]
		}
	case formSwitch:
		switch branch {
		case 0:
			gcHelper(w.seed, r, "condI.switch-zero")
		case 1:
			i = young[(r+2)%yl]
		}
	case formGoto:
		if branch != 0 {
			goto condIAssign
		}
		gcHelper(w.seed, r, "condI.goto-zero")
		goto condIJoin
	condIAssign:
		i = young[(r+2)%yl]
	condIJoin:
	}
	runtime.GC()
	return checkIface(w, r, form, branch, i, young, youngBase, "condI.join")
}

//go:noinline
func condMP(w *worker, r int64, form, branch int, young []*node, youngBase int64) int64 {
	yl := int64(len(young))
	var mp map[string]*node
	switch form {
	case formIfElse:
		if branch != 0 {
			mp = make(map[string]*node, 2)
			mp["k0"] = young[(r+3)%yl]
			mp["k1"] = young[(r+4)%yl]
		} else {
			gcHelper(w.seed, r, "condMP.ifelse-zero")
		}
	case formIfNoElse:
		if branch == 0 {
			gcHelper(w.seed, r, "condMP.ifnoelse-zero")
		}
		if branch != 0 {
			mp = make(map[string]*node, 2)
			mp["k0"] = young[(r+3)%yl]
			mp["k1"] = young[(r+4)%yl]
		}
	case formSwitch:
		switch branch {
		case 0:
			gcHelper(w.seed, r, "condMP.switch-zero")
		case 1:
			mp = make(map[string]*node, 2)
			mp["k0"] = young[(r+3)%yl]
			mp["k1"] = young[(r+4)%yl]
		}
	case formGoto:
		if branch != 0 {
			goto condMPAssign
		}
		gcHelper(w.seed, r, "condMP.goto-zero")
		goto condMPJoin
	condMPAssign:
		mp = make(map[string]*node, 2)
		mp["k0"] = young[(r+3)%yl]
		mp["k1"] = young[(r+4)%yl]
	condMPJoin:
	}
	runtime.GC()
	return checkMap(w, r, form, branch, mp, young, youngBase, "condMP.join")
}

//go:noinline
func condCH(w *worker, r int64, form, branch int, young []*node, youngBase int64) int64 {
	yl := int64(len(young))
	var ch chan *node
	switch form {
	case formIfElse:
		if branch != 0 {
			ch = make(chan *node, 1)
			ch <- young[(r+5)%yl]
		} else {
			gcHelper(w.seed, r, "condCH.ifelse-zero")
		}
	case formIfNoElse:
		if branch == 0 {
			gcHelper(w.seed, r, "condCH.ifnoelse-zero")
		}
		if branch != 0 {
			ch = make(chan *node, 1)
			ch <- young[(r+5)%yl]
		}
	case formSwitch:
		switch branch {
		case 0:
			gcHelper(w.seed, r, "condCH.switch-zero")
		case 1:
			ch = make(chan *node, 1)
			ch <- young[(r+5)%yl]
		}
	case formGoto:
		if branch != 0 {
			goto condCHAssign
		}
		gcHelper(w.seed, r, "condCH.goto-zero")
		goto condCHJoin
	condCHAssign:
		ch = make(chan *node, 1)
		ch <- young[(r+5)%yl]
	condCHJoin:
	}
	runtime.GC()
	return checkChan(w, r, form, branch, ch, young, youngBase, "condCH.join")
}

// dirtyAll 用同形聚合局部（新鲜短命对象）刷满栈帧，帧内最后 runtime.GC() 把这些
// 对象清扫成悬挂（局部已死、帧字节不变），随后 cond 帧复用这些字时：
// 未赋值槽若未被 zero-point 重新清零，top 扫描即命中（崩溃）或零值校验命中。
//
//go:noinline
func dirtyAll(seed uint64, r int64) uint64 {
	var s string
	var sl []*node
	var i any
	var mp map[string]*node
	var ch chan *node
	s = "v05:dirty:" + strconv.FormatInt(r, 10)
	sl = []*node{{id: -100 - r, v: nodeMagic(seed, -100-r), tag: tagOld}, {id: -101 - r, v: nodeMagic(seed, -101-r), tag: tagOld}}
	i = sl[0]
	mp = map[string]*node{"x": sl[0], "y": sl[1]}
	ch = make(chan *node, 1)
	ch <- sl[1]
	sum := uint64(len(s) + len(sl) + len(mp) + cap(ch))
	if n, ok := i.(*node); ok {
		sum += n.v
	}
	n2 := <-ch
	sum += n2.v
	runtime.GC() // 局部在此 safepoint 已死 → 帧内指针全部成为悬挂
	return sum
}

//go:noinline
func (w *worker) round(r int64) {
	youngBase := w.youngBase + r*4096
	young := make([]*node, youngN)
	for i := 0; i < youngN; i++ {
		id := youngBase + int64(i)
		young[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagYoung}
	}
	_ = dirtyAll(w.seed, r)

	form := int((uint64(r) + w.seed) % formN)
	branch := int(((uint64(r) + w.seed) / formN) & 1)
	combo := form*2 + branch
	w.comboSeen |= 1 << uint(combo)
	wantS := "v05:condS:r=" + strconv.FormatInt(r, 10)

	var checks int64
	checks += condS(w, r, form, branch, wantS)
	checks += condSL(w, r, form, branch, young, youngBase)
	checks += condI(w, r, form, branch, young, youngBase)
	checks += condMP(w, r, form, branch, young, youngBase)
	checks += condCH(w, r, form, branch, young, youngBase)

	// cond 帧内的 GC 后 young 节点必须完好（根 = cond 帧局部/本帧 slice）。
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
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds forms=%d types=5 combos=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, formN, comboN)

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
	var union uint64
	for _, w := range ws {
		roundsTotal += w.rounds
		checks += w.checks
		union |= w.comboSeen
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenario, seed, w.id, w.next, fixed)
		}
		// 固定轮数 >= 8 时每个 worker 必须把 8 种 (form,branch) 组合全部走一遍。
		if seconds == 0 && fixed >= comboN && w.comboSeen != comboMask {
			failf("scenario=%s phase=final seed=%d worker=%d: combo coverage=%#x want=%#x (路径未全覆盖)", scenario, seed, w.id, w.comboSeen, comboMask)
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
	fmt.Printf("metrics: rounds=%d checks=%d combos=%#x workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		roundsTotal, checks, union, workers, atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
