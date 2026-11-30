// W12: 巨型 select（512 路静态 case）× 大消息指针 payload × race-free 关闭协议。
//
// selects_gen.go 由 tools/gen_select_cases.py 生成：512 个静态
// `case m, ok := <-chs[i]: return i, m, ok`。Go 没有动态 select，不能用反射或
// 运行时拼接 case，所以必须静态展开。
//
// 每 worker 每轮：
//   - 建 512 个 channel（缓冲 1–4）；8 个 producer 各按确定性 PRNG 随机目标发送
//     BigMsg（>128B，含 *node/[]*node/string/pad），消息自带 ch 索引；
//   - 单 goroutine 在一个 512 路 select 循环里接收；每收到一个值校验
//     ch == case 索引、prod/seq/round 合法、节点 canary、string/pad；
//   - 收到 closeAt = 512*3 个后通知 manager：close(stop) → producer 退出（Wait）→
//     逐个 close 全部 512 个 channel；select 收到 !ok 后把该 case 置 nil，
//     直到 512 路全部关闭；
//   - 关闭后缓冲区仍可读：全部排空后校验每路 recv == delivered、len == 0、
//     每 producer consumed == sent；
//   - 每 64 次接收插入 runtime.GC()，另有独立 gcChurn goroutine。
//
// 关闭严格走 “stop → producer 退出 → close” 的 race-free 协议（参考 w08）：
// 消费端 select 用的是 channel 数组的私有副本，置 nil 不影响 producer 读取的
// chans；close 发生在 senders.Wait() 之后，不存在 send/close 并发。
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
	scenarioName = "w12_giant_select"

	numProducers  = 8
	producerQuota = int64(1024)
	closeAt       = int64(numChans * 3)
	gcEvery       = int64(64)
	tagYoung      = int64(2)
)

type node struct {
	ID  int64
	V   uint64
	Tag int64
}

// BigMsg 实测 >128B（preflight 断言），含 string、指针数组、指针 slice 与 pad。
type BigMsg struct {
	prod  int64
	seq   int64
	ch    int64
	round int64
	s     string
	a     [2]*node
	sl    []*node
	pad   [6]uint64
}

type worker struct {
	id   int64
	seed uint64

	next        int64
	rounds      int64
	sent        int64
	recv        int64
	checks      int64
	closedChans int64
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
		v = max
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
	return x ^ (x >> 31)
}

func nodeMagic(seed uint64, id int64) uint64 {
	return mix64(seed^(uint64(id)*0x9E3779B97F4A7C15)) | 1
}

func padWord(seed uint64, seq, j int64) uint64 {
	x := seed ^ (uint64(seq) * 0x9E3779B97F4A7C15) ^ (uint64(j+1) * 0xBF58476D1CE4E5B9)
	return x*0x94D049BB133111EB + 1
}

func msgNodeID(prod, seq int64, j int) int64 {
	return prod*1_000_000_000 + seq*8 + int64(j)
}

func msgString(prod, seq, ch int64) string {
	return "w12:" + strconv.FormatInt(prod, 10) + ":" + strconv.FormatInt(seq, 10) + ":" + strconv.FormatInt(ch, 10)
}

// makeMsg 在 producer 栈/堆上分配新的 young 节点；返回后节点只能经 channel 缓冲或
// 接收方栈存活（关闭后逐值校验即缓冲/栈扫描探针）。
//
//go:noinline
func makeMsg(seed uint64, prod, seq, ch, round int64) BigMsg {
	id0 := msgNodeID(prod, seq, 0)
	id1 := msgNodeID(prod, seq, 1)
	n0 := &node{ID: id0, V: nodeMagic(seed, id0), Tag: tagYoung}
	n1 := &node{ID: id1, V: nodeMagic(seed, id1), Tag: tagYoung}
	m := BigMsg{
		prod:  prod,
		seq:   seq,
		ch:    ch,
		round: round,
		s:     msgString(prod, seq, ch),
		a:     [2]*node{n0, n1},
		sl:    []*node{n0, n1},
	}
	for j := 0; j < len(m.pad); j++ {
		m.pad[j] = padWord(seed, seq, int64(j)) + uint64(ch)*1000003 + uint64(round)*7919
	}
	return m
}

func (w *worker) checkMsgNode(n *node, wantID int64, where string, m BigMsg) {
	if n == nil {
		failf("scenario=%s phase=msg worker=%d seed=%d round=%d %s: nil *node prog=%d seq=%d ch=%d",
			scenarioName, w.id, w.seed, m.round, where, m.prod, m.seq, m.ch)
	}
	if n.ID != wantID || n.V != nodeMagic(w.seed, wantID) || n.Tag != tagYoung {
		failf("scenario=%s phase=msg worker=%d seed=%d round=%d %s: canary id=%d want=%d V=%#x want=%#x tag=%d (缓冲扫描/UAF)",
			scenarioName, w.id, w.seed, m.round, where, n.ID, wantID, n.V, nodeMagic(w.seed, wantID), n.Tag)
	}
}

func (w *worker) checkMsg(round int64, idx int, m BigMsg) {
	if m.round != round {
		failf("scenario=%s phase=msg worker=%d seed=%d: msg.round=%d want=%d ch=%d prod=%d",
			scenarioName, w.id, w.seed, m.round, round, m.ch, m.prod)
	}
	if m.ch != int64(idx) {
		failf("scenario=%s phase=msg worker=%d seed=%d round=%d: 串道 case=%d msg.ch=%d prod=%d seq=%d",
			scenarioName, w.id, w.seed, round, idx, m.ch, m.prod, m.seq)
	}
	if m.prod < 0 || m.prod >= numProducers {
		failf("scenario=%s phase=msg worker=%d seed=%d round=%d: prod=%d 越界", scenarioName, w.id, w.seed, round, m.prod)
	}
	if m.seq < 0 || m.seq >= producerQuota {
		failf("scenario=%s phase=msg worker=%d seed=%d round=%d: seq=%d 越界", scenarioName, w.id, w.seed, round, m.seq)
	}
	if want := msgString(m.prod, m.seq, m.ch); m.s != want {
		failf("scenario=%s phase=msg worker=%d seed=%d round=%d: string=%q want=%q", scenarioName, w.id, w.seed, round, m.s, want)
	}
	w.checkMsgNode(m.a[0], msgNodeID(m.prod, m.seq, 0), "a0", m)
	w.checkMsgNode(m.a[1], msgNodeID(m.prod, m.seq, 1), "a1", m)
	if len(m.sl) != 2 {
		failf("scenario=%s phase=msg worker=%d seed=%d round=%d: sl len=%d want=2", scenarioName, w.id, w.seed, round, len(m.sl))
	}
	w.checkMsgNode(m.sl[0], msgNodeID(m.prod, m.seq, 0), "sl0", m)
	w.checkMsgNode(m.sl[1], msgNodeID(m.prod, m.seq, 1), "sl1", m)
	for j := 0; j < len(m.pad); j++ {
		want := padWord(w.seed, m.seq, int64(j)) + uint64(m.ch)*1000003 + uint64(m.round)*7919
		if m.pad[j] != want {
			failf("scenario=%s phase=msg worker=%d seed=%d round=%d: pad[%d]=%#x want=%#x",
				scenarioName, w.id, w.seed, round, j, m.pad[j], want)
		}
	}
	w.checks++
}

// produce 往随机目标 channel 发送 producerQuota 条消息；stop 关闭时从阻塞发送中退出。
//
//go:noinline
func produce(seed uint64, prod int64, chans *[numChans]chan BigMsg, stop <-chan struct{}, round int64, delivered *[numChans]int64, sentByProd *[numProducers]int64) {
	r := mix64(seed ^ (uint64(prod+1) * 0x9E3779B97F4A7C15))
	for seq := int64(0); seq < producerQuota; seq++ {
		r = mix64(r)
		target := int64(r % uint64(numChans))
		m := makeMsg(seed, prod, seq, target, round)
		select {
		case chans[target] <- m:
			atomic.AddInt64(&delivered[target], 1)
			atomic.AddInt64(&sentByProd[prod], 1)
		case <-stop:
			return
		}
	}
}

func (w *worker) runRound(round int64) {
	var chans [numChans]chan BigMsg
	for i := 0; i < numChans; i++ {
		chans[i] = make(chan BigMsg, 1+i%4)
	}
	var delivered [numChans]int64
	var sentByProd [numProducers]int64
	var consumedByProd [numProducers]int64
	var recv [numChans]int64
	var totalRecv int64

	stop := make(chan struct{})
	threshold := make(chan struct{})
	var senders sync.WaitGroup
	for p := 0; p < numProducers; p++ {
		senders.Add(1)
		go func(p int64) {
			defer senders.Done()
			produce(w.seed, p, &chans, stop, round, &delivered, &sentByProd)
		}(int64(p))
	}
	managerDone := make(chan struct{})
	go func() {
		defer close(managerDone)
		<-threshold
		close(stop)
		senders.Wait() // producer 全部退出后 close，send 与 close 不并发
		for i := 0; i < numChans; i++ {
			close(chans[i])
		}
	}()

	sel := chans // 消费端私有副本：置 nil 不影响 producer 读取的 chans
	open := numChans
	var closedSeen int64
	for open > 0 {
		idx, m, ok := selectRecv(&sel)
		if !ok {
			sel[idx] = nil
			open--
			closedSeen++
			continue
		}
		w.checkMsg(round, idx, m)
		recv[idx]++
		consumedByProd[m.prod]++
		totalRecv++
		if totalRecv == closeAt {
			close(threshold)
		}
		if totalRecv%gcEvery == 0 {
			runtime.GC() // 接收/发送/close 与 GC 交错
		}
		if totalRecv%256 == 0 {
			atomic.AddInt64(&beats, 1)
		}
	}
	<-managerDone

	if closedSeen != int64(numChans) {
		failf("scenario=%s phase=close worker=%d seed=%d round=%d: closed=%d want=%d",
			scenarioName, w.id, w.seed, round, closedSeen, numChans)
	}
	var sumDelivered, sumRecv int64
	for i := 0; i < numChans; i++ {
		d := atomic.LoadInt64(&delivered[i])
		if n := len(chans[i]); n != 0 {
			failf("scenario=%s phase=drain worker=%d seed=%d round=%d: ch[%d] 排空后 len=%d",
				scenarioName, w.id, w.seed, round, i, n)
		}
		if recv[i] != d {
			failf("scenario=%s phase=drain worker=%d seed=%d round=%d: ch[%d] recv=%d delivered=%d",
				scenarioName, w.id, w.seed, round, i, recv[i], d)
		}
		sumDelivered += d
		sumRecv += recv[i]
	}
	if sumDelivered != totalRecv || sumRecv != totalRecv {
		failf("scenario=%s phase=drain worker=%d seed=%d round=%d: total recv=%d sum_recv=%d sum_delivered=%d",
			scenarioName, w.id, w.seed, round, totalRecv, sumRecv, sumDelivered)
	}
	if totalRecv < closeAt {
		failf("scenario=%s phase=drain worker=%d seed=%d round=%d: total=%d < close_at=%d",
			scenarioName, w.id, w.seed, round, totalRecv, closeAt)
	}
	for p := 0; p < numProducers; p++ {
		s := atomic.LoadInt64(&sentByProd[p])
		if s > producerQuota {
			failf("scenario=%s phase=drain worker=%d seed=%d round=%d: producer[%d] sent=%d > quota=%d",
				scenarioName, w.id, w.seed, round, p, s, producerQuota)
		}
		if consumedByProd[p] != s {
			failf("scenario=%s phase=drain worker=%d seed=%d round=%d: producer[%d] consumed=%d sent=%d",
				scenarioName, w.id, w.seed, round, p, consumedByProd[p], s)
		}
	}

	w.sent += sumDelivered
	w.recv += totalRecv
	w.closedChans += closedSeen
	w.rounds++
	atomic.AddInt64(&beats, 1)
	runtime.GC()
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
		w.runRound(r)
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
		// window（GOMAXPROCS=1+STW/GOGC=off）下无休眠 GC 循环会饿死 worker/watchdog。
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
	workers := envInt("STRESS_WORKERS", 2, 1, 8)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 6, 1, 1000000))
	gSeed = seed

	if sz := reflect.TypeOf(BigMsg{}).Size(); sz <= 128 {
		failf("scenario=%s phase=preflight: BigMsg size=%d want >128", scenarioName, sz)
	}
	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds select_cases=%d buf_cap=1..4 producers=%d close_at=%d msg_size=%d\n",
		scenarioName, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		numChans, numProducers, closeAt, reflect.TypeOf(BigMsg{}).Size())

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:   int64(i),
			seed: seed*1_000_003 + uint64(i+1)*7919,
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
		failf("scenario=%s phase=final seed=%d: started=%d finished=%d workers=%d", scenarioName, seed, s, f, workers)
	}

	var rounds, sent, recv, checks, closedChans int64
	for _, w := range ws {
		rounds += w.rounds
		sent += w.sent
		recv += w.recv
		checks += w.checks
		closedChans += w.closedChans
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenarioName, seed, w.id, w.next, fixed)
		}
	}
	if rounds == 0 {
		failf("scenario=%s phase=final seed=%d: no rounds completed", scenarioName, seed)
	}
	if sent == 0 || recv == 0 {
		failf("scenario=%s phase=final seed=%d: sent=%d recv=%d (select 未产生流量)", scenarioName, seed, sent, recv)
	}
	if sent != recv {
		failf("scenario=%s phase=final seed=%d: sent=%d recv=%d", scenarioName, seed, sent, recv)
	}
	if closedChans != rounds*int64(numChans) {
		failf("scenario=%s phase=final seed=%d: closed_chans=%d want=%d", scenarioName, seed, closedChans, rounds*int64(numChans))
	}

	runtime.GC()
	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("scenario=%s phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", scenarioName, seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d select_cases=%d sent=%d recv=%d msg_checks=%d channels_closed=%d workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		rounds, numChans, sent, recv, checks, closedChans, workers,
		atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenarioName)
}
