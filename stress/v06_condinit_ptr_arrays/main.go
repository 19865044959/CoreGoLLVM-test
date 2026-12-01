// V06: 条件初始化大指针数组栈局部（P0，covers L17/L11）。
//
// 与 v05 同族（栈映射把槽标为活指针、槽在首个 safepoint 前未初始化），但局部是
// **大指针数组**：[64]*node、[8][8]*node、[16]kv{p *node}、[32]string。
// 条件分支只初始化一部分下标（predicate 非常量、seed/轮次派生），GC 在部分初始化后；
// 校验已写下标 canary、未写下标 == nil（或零值）。
//
// 关键形态：
//   - 循环内反复声明（3 次迭代，每轮迭代重新零化）——零化点必须在循环头/进入时；
//     runtime.GC() 在每轮迭代顶部（刚零化、未写任何下标时）与部分初始化后；
//   - 栈数组取址（&a）经 noinline 函数使用（内部 runtime.GC()）——确保数组是栈对象
//     且不逃逸（-m 验证；若被意外堆化见 scenario.md 说明）；
//   - defer 闭包捕获栈数组（arr64Defer）：defer 执行体 GC 后按 predicate 校验。
//
// 每轮先 dirtyArr（noinline）用新鲜短命对象刷满同形栈帧并帧内 GC 清扫成悬挂指针，
// 数组帧复用这些字时：未重新清零即被顶部 GC 命中（崩溃）或被零值校验命中。
//
// 官方 Go（CoreGo 在 zero-point 清零）为合法程序、恒 PASS；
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
	scenario = "v06_condinit_ptr_arrays"

	tagYoung int64 = 1
	tagOld   int64 = 2

	youngN   = 8
	loopIter = 3 // 循环内反复声明的迭代数
)

// node 的 v 是 canary；每次访问都要求 v == nodeMagic(seed,id)。
type node struct {
	id  int64
	v   uint64
	tag int64
}

// kv：struct 数组元素（v06 的 struct 数组 shape）。
type kv struct {
	p  *node
	id int64
}

type worker struct {
	id   int64
	seed uint64

	youngBase int64

	next        int64
	rounds      int64
	checks      int64
	deferChecks int64
	branchSeen  uint64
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

// dirtyArr 用同形数组局部（新鲜短命对象）刷满栈帧，帧内最后 runtime.GC() 把这些
// 对象清扫成悬挂（局部已死、帧字节不变），随后 shape 帧复用这些字时：
// 未写下标若未被 zero-point 重新清零，顶部 GC 即命中（崩溃）或零值校验命中。
//
//go:noinline
func dirtyArr(seed uint64, r int64) uint64 {
	var a [64]*node
	var b [8][8]*node
	var c [16]kv
	var d [32]string
	var sum uint64
	for i := range a {
		if i&1 == 0 {
			a[i] = &node{id: -100000 - int64(r)*100 - int64(i), v: nodeMagic(seed, -100000-int64(r)*100-int64(i)), tag: tagOld}
		}
	}
	for r0 := range b {
		b[r0][r0] = &node{id: -200000 - int64(r)*100 - int64(r0), v: nodeMagic(seed, -200000-int64(r)*100-int64(r0)), tag: tagOld}
	}
	for i := range c {
		c[i] = kv{p: &node{id: -300000 - int64(r)*100 - int64(i), v: nodeMagic(seed, -300000-int64(r)*100-int64(i)), tag: tagOld}, id: int64(i)}
	}
	for i := range d {
		d[i] = "v06:dirty:" + strconv.FormatInt(r, 10) + ":" + strconv.Itoa(i)
	}
	for i := range a {
		if a[i] != nil {
			sum += a[i].v
		}
	}
	for r0 := range b {
		if b[r0][r0] != nil {
			sum += b[r0][r0].v
		}
	}
	for i := range c {
		if c[i].p != nil {
			sum += c[i].p.v + uint64(c[i].id)
		}
	}
	for i := range d {
		sum += uint64(len(d[i]))
	}
	runtime.GC() // 局部在此 safepoint 已死 → 帧内指针全部成为悬挂
	return sum
}

// ---------- shape 1：[64]*node ----------

// arr64Hit 是 seed 派生的非常量下标集合判定：(i*31+mix)%4==0 的 i 被初始化。
func arr64Hit(i, mix int) bool { return (i*31+mix)%4 == 0 }

// verify64：按 predicate 校验 [64]*node——已写下标 canary、未写下标必须 nil。
//
//go:noinline
func verify64(w *worker, r int64, a *[64]*node, branch, mix, it int, young []*node, youngBase int64, where string) int64 {
	for i := 0; i < 64; i++ {
		if branch != 0 && arr64Hit(i, mix) {
			checkNode(w, a[i], youngBase+int64((i+mix+it)%len(young)), tagYoung, where)
		} else if a[i] != nil {
			failf("scenario=%s phase=%s worker=%d round=%d seed=%d: a[%d]=%p 非 nil (zero-point 未支配/越界写入)",
				scenario, where, w.id, r, w.seed, i, a[i])
		}
	}
	return 64
}

// useArr64：栈数组取址经 noinline 函数使用（内部 runtime.GC()）——
// 确保编译器把数组放栈上且不逃逸（-m 验证）。
//
//go:noinline
func useArr64(w *worker, r int64, a *[64]*node, branch, mix, it int, young []*node, youngBase int64) uint64 {
	runtime.GC()
	checks := verify64(w, r, a, branch, mix, it, young, youngBase, "arr64.use")
	var sum uint64
	for i := 0; i < 64; i++ {
		if a[i] != nil {
			sum += a[i].v
		}
	}
	runtime.KeepAlive(a)
	return sum + uint64(checks)
}

// arr64：循环内反复声明 [64]*node（每轮迭代重新零化），条件分支只初始化
// predicate 下标；GC 在每轮顶部（零化点必须已在循环头生效）与部分初始化后。
//
//go:noinline
func arr64(w *worker, r int64, branch int, young []*node, youngBase int64) int64 {
	var checks int64
	for it := 0; it < loopIter; it++ {
		var a [64]*node
		runtime.GC() // 循环顶 GC：a 刚零化、尚未写入任何下标
		for i := range a {
			if a[i] != nil {
				failf("scenario=%s phase=arr64.top worker=%d round=%d it=%d seed=%d: a[%d]=%p 非 nil (零化点未在循环头生效)",
					scenario, w.id, r, it, w.seed, i, a[i])
			}
		}
		checks += 64
		mix := int((w.seed + uint64(r)*0x9E3779B97F4A7C15 + uint64(it)*17) >> 24)
		if branch != 0 {
			for i := 0; i < 64; i++ {
				if arr64Hit(i, mix) {
					a[i] = young[(i+mix+it)%len(young)]
				}
			}
		}
		runtime.GC() // 部分初始化后的 GC
		checks += verify64(w, r, &a, branch, mix, it, young, youngBase, "arr64.afterwrite")
		_ = useArr64(w, r, &a, branch, mix, it, young, youngBase)
	}
	return checks
}

// ---------- shape 2：[8][8]*node ----------

func arr88Hit(r0, c0, mix int) bool { return (r0*5+c0*7+mix)%5 == 0 }

//go:noinline
func useArr88(w *worker, r int64, a *[8][8]*node, branch, mix, it int, young []*node, youngBase int64) uint64 {
	runtime.GC()
	var sum uint64
	for r0 := 0; r0 < 8; r0++ {
		for c0 := 0; c0 < 8; c0++ {
			if branch != 0 && arr88Hit(r0, c0, mix) {
				checkNode(w, a[r0][c0], youngBase+int64((r0*8+c0+mix+it)%len(young)), tagYoung, "arr88.use")
				sum += a[r0][c0].v
			} else if a[r0][c0] != nil {
				failf("scenario=%s phase=arr88.use worker=%d round=%d seed=%d: a[%d][%d]=%p 非 nil (zero-point)",
					scenario, w.id, r, w.seed, r0, c0, a[r0][c0])
			}
		}
	}
	runtime.KeepAlive(a)
	return sum
}

//go:noinline
func arr88(w *worker, r int64, branch int, young []*node, youngBase int64) int64 {
	var checks int64
	for it := 0; it < loopIter; it++ {
		var a [8][8]*node
		runtime.GC() // 循环顶 GC
		for r0 := 0; r0 < 8; r0++ {
			for c0 := 0; c0 < 8; c0++ {
				if a[r0][c0] != nil {
					failf("scenario=%s phase=arr88.top worker=%d round=%d it=%d seed=%d: a[%d][%d]=%p 非 nil (零化点未在循环头生效)",
						scenario, w.id, r, it, w.seed, r0, c0, a[r0][c0])
				}
			}
		}
		checks += 64
		mix := int((w.seed + uint64(r)*0x9E3779B97F4A7C15 + uint64(it)*31) >> 24)
		if branch != 0 {
			for r0 := 0; r0 < 8; r0++ {
				for c0 := 0; c0 < 8; c0++ {
					if arr88Hit(r0, c0, mix) {
						a[r0][c0] = young[(r0*8+c0+mix+it)%len(young)]
					}
				}
			}
		}
		runtime.GC() // 部分初始化后的 GC
		for r0 := 0; r0 < 8; r0++ {
			for c0 := 0; c0 < 8; c0++ {
				if branch != 0 && arr88Hit(r0, c0, mix) {
					checkNode(w, a[r0][c0], youngBase+int64((r0*8+c0+mix+it)%len(young)), tagYoung, "arr88.afterwrite")
				} else if a[r0][c0] != nil {
					failf("scenario=%s phase=arr88.afterwrite worker=%d round=%d seed=%d: a[%d][%d]=%p 非 nil (zero-point)",
						scenario, w.id, r, w.seed, r0, c0, a[r0][c0])
				}
			}
		}
		checks += 64
		_ = useArr88(w, r, &a, branch, mix, it, young, youngBase)
	}
	return checks
}

// ---------- shape 3：[16]kv（struct 数组） ----------

func arrKVHit(i, mix int) bool { return (i*11+mix)%3 == 0 }

//go:noinline
func useArrKV(w *worker, r int64, a *[16]kv, branch, mix, it int, young []*node, youngBase int64) uint64 {
	runtime.GC()
	var sum uint64
	for i := 0; i < 16; i++ {
		if branch != 0 && arrKVHit(i, mix) {
			checkNode(w, a[i].p, youngBase+int64((i+mix+it)%len(young)), tagYoung, "arrKV.use")
			sum += a[i].p.v
		} else if a[i].p != nil || a[i].id != 0 {
			failf("scenario=%s phase=arrKV.use worker=%d round=%d seed=%d: a[%d] p=%p id=%d 非零值 (zero-point)",
				scenario, w.id, r, w.seed, i, a[i].p, a[i].id)
		}
	}
	runtime.KeepAlive(a)
	return sum
}

//go:noinline
func arrKV(w *worker, r int64, branch int, young []*node, youngBase int64) int64 {
	var checks int64
	for it := 0; it < loopIter; it++ {
		var a [16]kv
		runtime.GC() // 循环顶 GC
		for i := 0; i < 16; i++ {
			if a[i].p != nil || a[i].id != 0 {
				failf("scenario=%s phase=arrKV.top worker=%d round=%d it=%d seed=%d: a[%d] p=%p id=%d 非零值 (零化点未在循环头生效)",
					scenario, w.id, r, it, w.seed, i, a[i].p, a[i].id)
			}
		}
		checks += 16
		mix := int((w.seed + uint64(r)*0x9E3779B97F4A7C15 + uint64(it)*47) >> 24)
		if branch != 0 {
			for i := 0; i < 16; i++ {
				if arrKVHit(i, mix) {
					a[i].p = young[(i+mix+it)%len(young)]
					a[i].id = youngBase + int64((i+mix+it)%len(young))
				}
			}
		}
		runtime.GC() // 部分初始化后的 GC
		for i := 0; i < 16; i++ {
			if branch != 0 && arrKVHit(i, mix) {
				checkNode(w, a[i].p, youngBase+int64((i+mix+it)%len(young)), tagYoung, "arrKV.afterwrite")
				if a[i].id != youngBase+int64((i+mix+it)%len(young)) {
					failf("scenario=%s phase=arrKV.afterwrite worker=%d round=%d seed=%d: a[%d].id=%d want=%d (漏扫描/覆盖)",
						scenario, w.id, r, w.seed, i, a[i].id, youngBase+int64((i+mix+it)%len(young)))
				}
			} else if a[i].p != nil || a[i].id != 0 {
				failf("scenario=%s phase=arrKV.afterwrite worker=%d round=%d seed=%d: a[%d] p=%p id=%d 非零值 (zero-point)",
					scenario, w.id, r, w.seed, i, a[i].p, a[i].id)
			}
		}
		checks += 16
		_ = useArrKV(w, r, &a, branch, mix, it, young, youngBase)
	}
	return checks
}

// ---------- shape 4：[32]string ----------

func arrStrHit(i, mix int) bool { return (i*17+mix)%5 == 0 }

func arrStrVal(r int64, it, i int) string {
	return "v06:" + strconv.FormatInt(r, 10) + ":" + strconv.FormatInt(int64(it), 10) + ":" + strconv.FormatInt(int64(i), 10)
}

//go:noinline
func useArrStr(w *worker, r int64, a *[32]string, branch, mix, it int) uint64 {
	runtime.GC()
	var sum uint64
	for i := 0; i < 32; i++ {
		if branch != 0 && arrStrHit(i, mix) {
			if a[i] != arrStrVal(r, it, i) {
				failf("scenario=%s phase=arrStr.use worker=%d round=%d seed=%d: a[%d]=%q want=%q (漏扫描/覆盖)",
					scenario, w.id, r, w.seed, i, a[i], arrStrVal(r, it, i))
			}
			sum += uint64(len(a[i]))
		} else if a[i] != "" {
			failf("scenario=%s phase=arrStr.use worker=%d round=%d seed=%d: a[%d]=%q 非零值 (zero-point)",
				scenario, w.id, r, w.seed, i, a[i])
		}
	}
	runtime.KeepAlive(a)
	return sum
}

//go:noinline
func arrStr(w *worker, r int64, branch int) int64 {
	var checks int64
	for it := 0; it < loopIter; it++ {
		var a [32]string
		runtime.GC() // 循环顶 GC
		for i := 0; i < 32; i++ {
			if a[i] != "" {
				failf("scenario=%s phase=arrStr.top worker=%d round=%d it=%d seed=%d: a[%d]=%q 非零值 (零化点未在循环头生效)",
					scenario, w.id, r, it, w.seed, i, a[i])
			}
		}
		checks += 32
		mix := int((w.seed + uint64(r)*0x9E3779B97F4A7C15 + uint64(it)*61) >> 24)
		if branch != 0 {
			for i := 0; i < 32; i++ {
				if arrStrHit(i, mix) {
					a[i] = arrStrVal(r, it, i)
				}
			}
		}
		runtime.GC() // 部分初始化后的 GC
		for i := 0; i < 32; i++ {
			if branch != 0 && arrStrHit(i, mix) {
				if a[i] != arrStrVal(r, it, i) {
					failf("scenario=%s phase=arrStr.afterwrite worker=%d round=%d seed=%d: a[%d]=%q want=%q (漏扫描/覆盖)",
						scenario, w.id, r, w.seed, i, a[i], arrStrVal(r, it, i))
				}
			} else if a[i] != "" {
				failf("scenario=%s phase=arrStr.afterwrite worker=%d round=%d seed=%d: a[%d]=%q 非零值 (zero-point)",
					scenario, w.id, r, w.seed, i, a[i])
			}
		}
		checks += 32
		_ = useArrStr(w, r, &a, branch, mix, it)
	}
	return checks
}

// ---------- 变体：defer 闭包捕获栈数组 ----------

// arr64Defer：defer 闭包捕获栈数组（open-coded defer 下栈对象被 defer 捕获），
// defer 执行体 runtime.GC() 后按 predicate 校验；函数返回前再 GC + 校验。
//
//go:noinline
func arr64Defer(w *worker, r int64, branch int, young []*node, youngBase int64) int64 {
	var checks int64
	var a [64]*node
	mix := int((w.seed + uint64(r)*0x9E3779B97F4A7C15 + 13) >> 24)
	if branch != 0 {
		for i := 0; i < 64; i++ {
			if arr64Hit(i, mix) {
				a[i] = young[(i+mix)%len(young)]
			}
		}
	}
	runtime.GC() // 写入后 GC
	checks += verify64(w, r, &a, branch, mix, 0, young, youngBase, "arr64Defer.pre-return")
	defer func() {
		runtime.GC() // defer 执行体 GC：被 defer 捕获的栈对象必须仍在栈上且可扫
		verify64(w, r, &a, branch, mix, 0, young, youngBase, "arr64Defer.deferred")
		w.deferChecks++
	}()
	runtime.GC() // 返回前最后 GC：栈对象在函数退出前最后窗口可扫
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
	_ = dirtyArr(w.seed, r)

	branch := int((uint64(r) + w.seed) & 1)
	w.branchSeen |= 1 << uint(branch)

	var checks int64
	checks += arr64(w, r, branch, young, youngBase)
	checks += arr88(w, r, branch, young, youngBase)
	checks += arrKV(w, r, branch, young, youngBase)
	checks += arrStr(w, r, branch)
	checks += arr64Defer(w, r, branch, young, youngBase)

	// shape 帧内的 GC 后 young 节点必须完好（根 = shape 帧元素/本帧 slice）。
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds shapes=4 loop_iter=%d young_per_round=%d defer_variant=arr64\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, loopIter, youngN)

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

	var roundsTotal, checks, defers int64
	for _, w := range ws {
		roundsTotal += w.rounds
		checks += w.checks
		defers += w.deferChecks
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenario, seed, w.id, w.next, fixed)
		}
		// 固定轮数 >= 2 时每个 worker 必须把 2 种分支全部走一遍。
		if seconds == 0 && fixed >= 2 && w.branchSeen != 0x3 {
			failf("scenario=%s phase=final seed=%d worker=%d: branch coverage=%#x want=%#x (路径未全覆盖)", scenario, seed, w.id, w.branchSeen, 0x3)
		}
		// defer 变体每轮必须恰好执行一次。
		if w.deferChecks != w.rounds {
			failf("scenario=%s phase=final seed=%d worker=%d: deferChecks=%d rounds=%d (defer 变体未逐轮执行)", scenario, seed, w.id, w.deferChecks, w.rounds)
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
	fmt.Printf("metrics: rounds=%d checks=%d defer_checks=%d workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		roundsTotal, checks, defers, workers, atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
