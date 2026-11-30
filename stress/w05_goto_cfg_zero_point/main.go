// W05: goto/标签/switch fallthrough 构成的复杂 CFG 中，带指针局部的 zero point 与栈槽清零。
//
// 单个 noinline 大函数内声明 [64]*node 大数组、string、slice、interface、多个 *node 局部；
// 控制流包含：
//
//	a) 向后 goto 到块之前的标签（块内声明局部，每次重入都应重新零初始化）；
//	b) 循环等价 goto（label: ... if cond goto label）；
//	c) switch fallthrough 链，每层初始化不同局部，尾部标签处 runtime.GC()；
//	d) 两入口的不可约区域（irrA/irrB 互相跳转），收敛标签处 runtime.GC()；
//	e) 前向 goto 跳过初始化块后，未走分支的局部必须保持零值（合法读取）。
//
// 每轮 seed+round 选择路径组合（8 种全覆盖）；GC 落在标签处，校验已初始化局部 canary 与
// 未初始化局部的零值；调用前先用 dirtyStack 弄脏栈槽，放大漏清零/zero point 偏移。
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
	scenarioName = "w05_goto_cfg_zero_point"

	tagOld   = int64(1)
	tagYoung = int64(2)

	oldSlabN  = 512
	youngN    = 32
	backingN  = 1024
	comboN    = 8
	comboMask = 0xFF
)

type node struct {
	id  int64
	v   uint64
	tag int64
}

type cfgResult struct {
	combo  uint8
	checks int64
	sum    uint64
}

type worker struct {
	id      int64
	seed    uint64
	oldBase int64
	old     []*node
	backing []*node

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

func checkLocalNode(w *worker, n *node, wantID, wantTag int64, combo, round int64, where string) {
	if n == nil {
		failf("scenario=%s phase=goto worker=%d round=%d combo=%d seed=%d %s: nil local pointer (zero point/漏扫描)",
			scenarioName, w.id, round, combo, w.seed, where)
	}
	if n.id != wantID || n.v != nodeMagic(w.seed, wantID) || n.tag != wantTag {
		failf("scenario=%s phase=goto worker=%d round=%d combo=%d seed=%d %s: local canary id=%d want=%d v=%#x want=%#x tag=%d want=%d (漏扫描/UAF)",
			scenarioName, w.id, round, combo, w.seed, where, n.id, wantID, n.v, nodeMagic(w.seed, wantID), n.tag, wantTag)
	}
}

func checkZeroLocal(w *worker, n *node, combo, round int64, where string) {
	if n != nil {
		failf("scenario=%s phase=goto worker=%d round=%d combo=%d seed=%d %s: 未初始化局部非零 %p (zero point/栈槽未清零)",
			scenarioName, w.id, round, combo, w.seed, where, n)
	}
}

// verifySwitch 校验 fallthrough 链按 entry 决定的初始化状态；phase 用于区分 switch 后与最终 GC 后。
func verifySwitch(w *worker, entry int, p0, p1 *node, s0 string, sl0 []*node, if0 interface{}, combo int, round int64, yl int, youngBase int64, phase string) {
	wl := len(w.old)
	if entry == 0 {
		checkLocalNode(w, p0, youngBase+int64(combo%yl), tagYoung, int64(combo), round, phase+".p0")
		if s0 != "w05:case0" {
			failf("scenario=%s phase=goto worker=%d round=%d combo=%d %s: string local=%q want=%q", scenarioName, w.id, round, combo, phase+".s0", s0, "w05:case0")
		}
	} else if p0 != nil || s0 != "" {
		failf("scenario=%s phase=goto worker=%d round=%d combo=%d %s: entry=%d 未走 case 0 但 p0=%p s0=%q (zero point)",
			scenarioName, w.id, round, combo, phase, entry, p0, s0)
	}
	if entry <= 1 {
		if len(sl0) != 2 {
			failf("scenario=%s phase=goto worker=%d round=%d combo=%d %s: sl0 len=%d want=2", scenarioName, w.id, round, combo, phase, len(sl0))
		}
		checkLocalNode(w, sl0[0], youngBase+int64((combo+1)%yl), tagYoung, int64(combo), round, phase+".sl0[0]")
		checkLocalNode(w, sl0[1], w.oldBase+int64((combo*3+1)%wl), tagOld, int64(combo), round, phase+".sl0[1]")
	} else if sl0 != nil {
		failf("scenario=%s phase=goto worker=%d round=%d combo=%d %s: entry=%d 未走 case 1 但 sl0 非 nil (zero point)", scenarioName, w.id, round, combo, phase, entry)
	}
	if entry <= 2 {
		checkLocalNode(w, p1, w.oldBase+int64((combo*7+2)%wl), tagOld, int64(combo), round, phase+".p1")
	} else if p1 != nil {
		failf("scenario=%s phase=goto worker=%d round=%d combo=%d %s: entry=%d 未走 case 2 但 p1=%p (zero point)", scenarioName, w.id, round, combo, phase, entry, p1)
	}
	n, ok := if0.(*node)
	if !ok || n == nil {
		failf("scenario=%s phase=goto worker=%d round=%d combo=%d %s: iface local 非 *node (%T)", scenarioName, w.id, round, combo, phase, if0)
	}
	checkLocalNode(w, n, youngBase+int64((combo+2)%yl), tagYoung, int64(combo), round, phase+".if0")
}

func verifyForward(w *worker, combo int, p2 *node, keep []*node, round int64, yl int, youngBase int64, phase string) {
	if combo&4 == 0 {
		if p2 != nil || keep != nil {
			failf("scenario=%s phase=goto worker=%d round=%d combo=%d %s: 前向跳过的分支未保持零值 p2=%p keep_len=%d (zero point)",
				scenarioName, w.id, round, combo, phase, p2, len(keep))
		}
		return
	}
	checkLocalNode(w, p2, w.oldBase+int64((combo*11+5)%len(w.old)), tagOld, int64(combo), round, phase+".p2")
	if len(keep) != 16 {
		failf("scenario=%s phase=goto worker=%d round=%d combo=%d %s: keep len=%d want=16", scenarioName, w.id, round, combo, phase, len(keep))
	}
	for i := 0; i < 16; i++ {
		checkLocalNode(w, keep[i], youngBase+int64((i+combo)%yl), tagYoung, int64(combo), round, phase+".keep")
	}
}

func verifyIrr(w *worker, combo, irrEntry int, q0, q1, q2 *node, round int64, yl int, youngBase int64, phase string) {
	checkLocalNode(w, q0, w.oldBase+int64((combo*13+1)%len(w.old)), tagOld, int64(combo), round, phase+".q0")
	checkLocalNode(w, q1, youngBase+int64((combo+5)%yl), tagYoung, int64(combo), round, phase+".q1")
	idx := (combo + 3) % yl
	if irrEntry != 0 {
		idx = (combo + 6) % yl
	}
	checkLocalNode(w, q2, youngBase+int64(idx), tagYoung, int64(combo), round, phase+".q2")
}

// dirtyStack 用指针填满一层栈帧后返回，增加调用方栈槽里出现脏值的概率。
//
//go:noinline
func dirtyStack(seed uint64, round int64, old []*node) uint64 {
	var p [32]*node
	var arr [64]*node
	var s string
	var sl []*node
	var iface interface{}
	var sum uint64
	for i := range p {
		p[i] = old[(int(round)*7+i*13)%len(old)]
		sum += p[i].v
	}
	for i := range arr {
		if i&3 == 0 {
			arr[i] = p[(i*5+int(round))%32]
		}
	}
	s = "w05:dirty"
	sl = p[:16]
	iface = sl
	sum += uint64(len(s)+len(sl)) + (seed & 0xff)
	if sl2, ok := iface.([]*node); ok {
		sum += uint64(len(sl2))
	}
	if arr[0] != nil {
		sum += arr[0].v
	}
	return sum
}

// gotoCFG 是本场景的核心：所有分支都可达（combo 0..7），每轮路径组合不同。
//
//go:noinline
func gotoCFG(w *worker, round int64, young []*node, youngBase int64) (res cfgResult) {
	combo := int((uint64(round) + w.seed) & (comboN - 1))
	res.combo = uint8(combo)
	wl := len(w.old)
	yl := len(young)

	var p0, p1, p2 *node
	var q0, q1, q2 *node
	var s0 string
	var sl0 []*node
	var if0 interface{}
	var arrA, arrB [64]*node
	var keep []*node

	// 两个 [64]*node 大数组：只填部分元素，其余必须在所有 GC/分支之后仍为零。
	if combo&2 != 0 {
		for i := 0; i < 64; i += 2 {
			arrA[i] = young[(i+combo)%yl]
		}
	}
	if combo&4 != 0 {
		for i := 1; i < 64; i += 4 {
			arrB[i] = w.old[(i*3+combo)%wl]
		}
	}

	// (c) switch fallthrough 链：从 entry 进入，逐层初始化不同局部，最后在标签处 GC。
	entry := combo & 3
	switch entry {
	case 0:
		p0 = young[combo%yl]
		s0 = "w05:case0"
		fallthrough
	case 1:
		sl0 = []*node{young[(combo+1)%yl], w.old[(combo*3+1)%wl]}
		fallthrough
	case 2:
		p1 = w.old[(combo*7+2)%wl]
		fallthrough
	case 3:
		if0 = young[(combo+2)%yl]
		runtime.GC() // 零初始化点敏感的标签：已初始化的局部必须被扫描，未初始化分支不能被写脏。
	}
	verifySwitch(w, entry, p0, p1, s0, sl0, if0, combo, round, yl, youngBase, "post-switch-gc")

	// (e) 前向 goto 跳过初始化块；跳过时 p2/keep 必须保持零值。
	if combo&4 == 0 {
		goto fwdJoin
	}
	{
		start := (combo * 7) % (len(w.backing) - 16)
		p2 = w.old[(combo*11+5)%wl]
		for i := 0; i < 16; i++ {
			w.backing[start+i] = young[(i+combo)%yl] // 老 backing 写 young 指针（写屏障）
		}
		keep = w.backing[start : start+16]
	}
fwdJoin:
	runtime.GC()
	verifyForward(w, combo, p2, keep, round, yl, youngBase, "post-fwd-gc")

	// (a)(b) 向后 goto 到块之前的标签：块内局部每次重入都重新零初始化；
	// 偶数次进入时初始化，奇数次进入时保持零值。GC 在块内标签处。
	iter := int64(0)
backLoop:
	{
		var blkNode, blkNode2 *node
		var blkStr string
		var blkSl []*node
		var blkArr [64]*node
		if combo&1 != 0 {
			if iter&1 == 0 {
				blkNode = young[(int(iter)+combo)%yl]
				blkNode2 = w.old[(int(iter)*5+combo)%wl]
				blkStr = "w05:blk"
				blkSl = []*node{blkNode, blkNode2}
				for i := 0; i < 64; i += 8 {
					blkArr[i] = young[(i+combo)%yl]
				}
			}
		} else {
			blkNode = w.old[(int(iter)+combo*3)%wl]
			blkStr = "w05:blk"
			blkSl = []*node{blkNode}
		}
		runtime.GC() // 重入块的 zero point：奇数次进入时上面全部局部应为零。
		switch {
		case combo&1 == 0:
			checkLocalNode(w, blkNode, w.oldBase+int64((int(iter)+combo*3)%wl), tagOld, int64(combo), round, "back.old")
			if blkStr != "w05:blk" || len(blkSl) != 1 {
				failf("scenario=%s phase=goto worker=%d round=%d combo=%d iter=%d back.old: string/slice 状态错误", scenarioName, w.id, round, combo, iter)
			}
			checkLocalNode(w, blkSl[0], w.oldBase+int64((int(iter)+combo*3)%wl), tagOld, int64(combo), round, "back.old.sl")
			for i := range blkArr {
				checkZeroLocal(w, blkArr[i], int64(combo), round, "back.old.arr")
			}
		case iter&1 == 0:
			checkLocalNode(w, blkNode, youngBase+int64((int(iter)+combo)%yl), tagYoung, int64(combo), round, "back.y")
			checkLocalNode(w, blkNode2, w.oldBase+int64((int(iter)*5+combo)%wl), tagOld, int64(combo), round, "back.old2")
			if blkStr != "w05:blk" || len(blkSl) != 2 {
				failf("scenario=%s phase=goto worker=%d round=%d combo=%d iter=%d back.y: string/slice 状态错误", scenarioName, w.id, round, combo, iter)
			}
			for i := 0; i < 64; i++ {
				if i%8 == 0 {
					checkLocalNode(w, blkArr[i], youngBase+int64((i+combo)%yl), tagYoung, int64(combo), round, "back.y.arr")
				} else {
					checkZeroLocal(w, blkArr[i], int64(combo), round, "back.y.arr")
				}
			}
		default:
			checkZeroLocal(w, blkNode, int64(combo), round, "back.zero.node")
			checkZeroLocal(w, blkNode2, int64(combo), round, "back.zero.node2")
			if blkStr != "" || blkSl != nil {
				failf("scenario=%s phase=goto worker=%d round=%d combo=%d iter=%d back.zero: 重入块局部未清零 (zero point)", scenarioName, w.id, round, combo, iter)
			}
			for i := range blkArr {
				checkZeroLocal(w, blkArr[i], int64(combo), round, "back.zero.arr")
			}
		}
		res.checks += 4
	}
	iter++
	if iter < 4 {
		goto backLoop
	}

	// (d) 不可约区域：irrA/irrB 互为回边，两个入口由 combo bit2 选择。
	x, y := 0, 0
	irrEntry := combo & 4
	if irrEntry != 0 {
		goto irrB
	}
irrA:
	if x == 0 {
		q0 = w.old[(combo*13+1)%wl]
		x++
		goto irrB
	}
	q2 = young[(combo+3)%yl]
	goto irrDone
irrB:
	if y == 0 {
		q1 = young[(combo+5)%yl]
		y++
		goto irrA
	}
	q2 = young[(combo+6)%yl]
	goto irrDone
irrDone:
	runtime.GC()
	verifyIrr(w, combo, irrEntry, q0, q1, q2, round, yl, youngBase, "post-irr-gc")
	if x != 1 || y != 1 {
		failf("scenario=%s phase=goto worker=%d round=%d combo=%d: 不可约区域计数 x=%d y=%d", scenarioName, w.id, round, combo, x, y)
	}
	res.checks += 5

	// (a) 前向 goto 跨过一个带声明的块；随后最终 GC，所有已初始化局部与零值局部都要复验。
	if combo&2 == 0 {
		goto finalLabel
	}
	{
		var lp *node
		lp = w.old[(combo*19+3)%wl]
		if lp == nil || lp.id != w.oldBase+int64((combo*19+3)%wl) || lp.v != nodeMagic(w.seed, lp.id) || lp.tag != tagOld {
			failf("scenario=%s phase=goto worker=%d round=%d combo=%d: 块内局部 lp 内容错误", scenarioName, w.id, round, combo)
		}
	}
finalLabel:
	runtime.GC()

	verifySwitch(w, entry, p0, p1, s0, sl0, if0, combo, round, yl, youngBase, "final-gc")
	verifyForward(w, combo, p2, keep, round, yl, youngBase, "final-gc")
	verifyIrr(w, combo, irrEntry, q0, q1, q2, round, yl, youngBase, "final-gc")

	if combo&2 != 0 {
		for i := 0; i < 64; i++ {
			if i&1 == 0 {
				checkLocalNode(w, arrA[i], youngBase+int64((i+combo)%yl), tagYoung, int64(combo), round, "final.arrA")
			} else {
				checkZeroLocal(w, arrA[i], int64(combo), round, "final.arrA")
			}
		}
	} else {
		for i := range arrA {
			checkZeroLocal(w, arrA[i], int64(combo), round, "final.arrA")
		}
	}
	if combo&4 != 0 {
		for i := 0; i < 64; i++ {
			if i&3 == 1 {
				checkLocalNode(w, arrB[i], w.oldBase+int64((i*3+combo)%wl), tagOld, int64(combo), round, "final.arrB")
			} else {
				checkZeroLocal(w, arrB[i], int64(combo), round, "final.arrB")
			}
		}
	} else {
		for i := range arrB {
			checkZeroLocal(w, arrB[i], int64(combo), round, "final.arrB")
		}
	}
	res.checks += 14
	res.sum = uint64(combo)*0x9E3779B97F4A7C15 + uint64(len(young)) + uint64(iter)
	return res
}

func (w *worker) build() {
	w.old = make([]*node, oldSlabN)
	for i := 0; i < oldSlabN; i++ {
		id := w.oldBase + int64(i)
		w.old[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagOld}
	}
	w.backing = make([]*node, backingN)
	for i := range w.backing {
		w.backing[i] = w.old[(i*37)%oldSlabN]
	}
}

func (w *worker) round(r int64) {
	youngBase := w.youngBase + r*4096
	young := make([]*node, youngN)
	for i := 0; i < youngN; i++ {
		id := youngBase + int64(i)
		young[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagYoung}
	}
	_ = dirtyStack(w.seed, r, w.old)
	res := gotoCFG(w, r, young, youngBase)

	want := uint8((uint64(r) + w.seed) & (comboN - 1))
	if res.combo != want {
		failf("scenario=%s phase=round worker=%d round=%d seed=%d: combo=%d want=%d", scenarioName, w.id, r, w.seed, res.combo, want)
	}
	w.comboSeen |= 1 << res.combo

	// 返回后 young 仍由本帧 slice 持根：GC 后必须内容完好（栈扫描）。
	for i := 0; i < youngN; i++ {
		id := youngBase + int64(i)
		if young[i].id != id || young[i].v != nodeMagic(w.seed, id) || young[i].tag != tagYoung {
			failf("scenario=%s phase=post-round worker=%d round=%d seed=%d: young[%d] corrupted", scenarioName, w.id, r, w.seed, i)
		}
	}
	w.checks += res.checks + int64(youngN)
	if r%4 == 0 {
		runtime.GC()
	}
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)

	w.build()
	runtime.GC()
	runtime.GC() // old slab 晋升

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
		w.next = r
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
				failf("scenario=%s phase=watchdog seed=%d: 无 worker 进展 %s (beats=%d)", scenarioName, gSeed, time.Since(lastChange), cur)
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds old=%d young_per_round=%d backing=%d combos=%d\n",
		scenarioName, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		oldSlabN, youngN, backingN, comboN)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		w := &worker{
			id:      int64(i),
			seed:    seed*1_000_003 + uint64(i+1)*7919,
			oldBase: (int64(i) + 1) << 40,
		}
		w.youngBase = w.oldBase + (1 << 30)
		ws[i] = w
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
		failf("scenario=%s phase=final seed=%d: started=%d finished=%d workers=%d", scenarioName, seed, s, f, workers)
	}

	var roundsTotal, checks int64
	var union uint64
	for _, w := range ws {
		roundsTotal += w.rounds
		checks += w.checks
		union |= w.comboSeen
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenarioName, seed, w.id, w.next, fixed)
		}
		// 固定轮数 >= 8 时每个 worker 必须把 8 种路径组合全部走一遍。
		if seconds == 0 && fixed >= comboN && w.comboSeen != comboMask {
			failf("scenario=%s phase=final seed=%d worker=%d: combo coverage=%#x want=%#x (路径未全覆盖)", scenarioName, seed, w.id, w.comboSeen, comboMask)
		}
	}
	if roundsTotal == 0 {
		failf("scenario=%s phase=final seed=%d: no rounds completed", scenarioName, seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("scenario=%s phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", scenarioName, seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d checks=%d combos=%#x workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		roundsTotal, checks, union, workers, atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenarioName)
}
