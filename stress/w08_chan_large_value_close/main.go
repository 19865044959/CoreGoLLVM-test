// W08: 大值 channel（>128B，含指针 slice/string）+ 关闭竞态 + 高频 GC。
//
// 每轮按 r%3 运行一个变体：
//
//	A. 有界 chan（缓冲 64）存 BigMsg：2 个 producer 并发发送；delivered 达阈值后经 stop
//	   协议让 sender 退出（sync.Once 只关一次），期间同一 channel 上做一次收-发-收的
//	   双向往返；随后 close，确定性 send-after-close 探针走 recover 只计 send-on-closed；
//	   consumer 在关闭后接收并逐值校验缓冲里跨 GC 的未消费大值。
//	B. 4 个有界 chan + select 多路接收；manager 达到阈值后统一停 sender 再逐个 close；
//	   select 中跳过已关闭通道，并在线程内插入 runtime.GC()（send/recv/close 与 GC 交错）。
//	C. 无缓冲 chan：接收方收满 N 个后经 stop 协议停 sender、等退出后 close；
//	   再用确定性 send-after-close 探针覆盖 recover 路径（只计数）。
//
// 注意：直接 close 与 send 并发在 Go 内存模型里是数据竞争（-race 会报告），且在
// stock Go 1.24.1 + GOGC=1 下实测会触发 runtime "found pointer to free object" 崩溃；
// 因此关闭统一走 “stop → sender 退出 → close → 探针” 的 race-free 协议。
//
// 消息里的 young 节点只在无 inline 的 producer 函数内分配；函数返回后（A/B）消息中的指针
// 只能经 channel 缓冲区存活，GC 后逐字段 canary 校验即 channel 缓冲指针扫描探针。
package main

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenarioName = "w08_chan_large_value_close"

	tagOld   = int64(1)
	tagYoung = int64(2)

	oldSlabN   = int64(512)
	youngSlabN = int64(256)
	chanCap    = 64
)

type node struct {
	id  int64
	v   uint64
	tag int64
}

type BigMsg struct {
	prod  int64
	seq   int64
	round int64
	varnt int64
	s     string
	a     [4]*node
	b     [4]*node
	pad   [8]uint64
	sl    []*node
}

type worker struct {
	id        int64
	seed      uint64
	oldBase   int64
	old       []*node
	youngBase int64

	next    int64
	rounds  int64
	sent    int64
	recv    int64
	drained int64
	checks  int64
}

var (
	beats        int64
	gcCycles     int64
	sendOnClosed int64
	started      int64
	finished     int64
	gSeed        uint64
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

func nodeMagic(seed uint64, id int64) uint64 {
	x := seed*0x9E3779B97F4A7C15 + uint64(id)*0xBF58476D1CE4E5B9
	x ^= x >> 30
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return x | 1
}

func padWord(seed uint64, seq, j int64) uint64 {
	x := seed ^ (uint64(seq) * 0x9E3779B97F4A7C15) ^ (uint64(j+1) * 0xBF58476D1CE4E5B9)
	return x*0x94D049BB133111EB + 1
}

func (w *worker) youngID(round, prod int64) int64 {
	return w.youngBase + round*1_000_000 + prod*10_000
}

func youngIdxA(seq, j int64) int64  { return (seq*11 + j*7) % youngSlabN }
func youngIdxB(seq, j int64) int64  { return (seq*19 + j*9 + 3) % youngSlabN }
func youngIdxSL(seq, j int64) int64 { return (seq*23 + j*15 + 7) % youngSlabN }
func oldIdxA(seq, prod, j int64) int64 {
	return (seq*13 + j*3 + prod*7) % oldSlabN
}
func oldIdxB(seq, prod, j int64) int64 {
	return (seq*17 + j*5 + prod*11) % oldSlabN
}
func oldIdxSL(seq, prod int64) int64 { return (seq*29 + prod*13) % oldSlabN }

func msgString(varnt, round, prod, seq int64) string {
	return "w08:" + strconv.FormatInt(varnt, 10) + ":" + strconv.FormatInt(round, 10) + ":" +
		strconv.FormatInt(prod, 10) + ":" + strconv.FormatInt(seq, 10)
}

func (w *worker) makeMsg(pool []*node, round, prod, seq, varnt int64) BigMsg {
	var m BigMsg
	m.prod, m.seq, m.round, m.varnt = prod, seq, round, varnt
	m.a[0] = pool[youngIdxA(seq, 0)]
	m.a[1] = pool[youngIdxA(seq, 1)]
	m.a[2] = w.old[oldIdxA(seq, prod, 2)]
	m.a[3] = w.old[oldIdxA(seq, prod, 3)]
	m.b[0] = w.old[oldIdxB(seq, prod, 0)]
	m.b[1] = w.old[oldIdxB(seq, prod, 1)]
	m.b[2] = pool[youngIdxB(seq, 2)]
	m.b[3] = pool[youngIdxB(seq, 3)]
	sl := make([]*node, 3)
	sl[0] = pool[youngIdxSL(seq, 0)]
	sl[1] = w.old[oldIdxSL(seq, prod)]
	sl[2] = pool[youngIdxSL(seq, 2)]
	m.sl = sl
	m.s = msgString(varnt, round, prod, seq)
	for j := int64(0); j < 8; j++ {
		m.pad[j] = padWord(w.seed, seq, j) + uint64(prod)*1000003 + uint64(round)*7919
	}
	return m
}

func checkMsgNode(n *node, seed uint64, wantID, wantTag int64, where string, m BigMsg) {
	if n == nil {
		failf("scenario=%s phase=msg seed=%d %s: nil *node prod=%d seq=%d round=%d", scenarioName, seed, where, m.prod, m.seq, m.round)
	}
	if n.id != wantID || n.v != nodeMagic(seed, wantID) || n.tag != wantTag {
		failf("scenario=%s phase=msg seed=%d %s: canary id=%d want=%d v=%#x want=%#x tag=%d want=%d (缓冲扫描/UAF)",
			scenarioName, seed, where, n.id, wantID, n.v, nodeMagic(seed, wantID), n.tag, wantTag)
	}
}

// checkMsg 用消息自带的 prod/seq/round 重建确定性期望，校验值按副本穿过 channel 后的完整性。
func (w *worker) checkMsg(m BigMsg, where string) {
	if m.varnt < 0 || m.varnt > 2 || m.prod < 0 || m.prod > 7 ||
		m.round < 0 || m.round > 1<<30 || m.seq < 0 || m.seq > 1<<30 {
		failf("scenario=%s phase=msg worker=%d seed=%d %s: 消息头损坏 varnt=%d prod=%d round=%d seq=%d",
			scenarioName, w.id, w.seed, where, m.varnt, m.prod, m.round, m.seq)
	}
	ybase := w.youngID(m.round, m.prod)
	checkMsgNode(m.a[0], w.seed, ybase+youngIdxA(m.seq, 0), tagYoung, where+".a0", m)
	checkMsgNode(m.a[1], w.seed, ybase+youngIdxA(m.seq, 1), tagYoung, where+".a1", m)
	checkMsgNode(m.a[2], w.seed, w.oldBase+oldIdxA(m.seq, m.prod, 2), tagOld, where+".a2", m)
	checkMsgNode(m.a[3], w.seed, w.oldBase+oldIdxA(m.seq, m.prod, 3), tagOld, where+".a3", m)
	checkMsgNode(m.b[0], w.seed, w.oldBase+oldIdxB(m.seq, m.prod, 0), tagOld, where+".b0", m)
	checkMsgNode(m.b[1], w.seed, w.oldBase+oldIdxB(m.seq, m.prod, 1), tagOld, where+".b1", m)
	checkMsgNode(m.b[2], w.seed, ybase+youngIdxB(m.seq, 2), tagYoung, where+".b2", m)
	checkMsgNode(m.b[3], w.seed, ybase+youngIdxB(m.seq, 3), tagYoung, where+".b3", m)
	if len(m.sl) != 3 {
		failf("scenario=%s phase=msg worker=%d seed=%d %s: slice len=%d want=3 (缓冲内 slice header)", scenarioName, w.id, w.seed, where, len(m.sl))
	}
	checkMsgNode(m.sl[0], w.seed, ybase+youngIdxSL(m.seq, 0), tagYoung, where+".sl0", m)
	checkMsgNode(m.sl[1], w.seed, w.oldBase+oldIdxSL(m.seq, m.prod), tagOld, where+".sl1", m)
	checkMsgNode(m.sl[2], w.seed, ybase+youngIdxSL(m.seq, 2), tagYoung, where+".sl2", m)
	if want := msgString(m.varnt, m.round, m.prod, m.seq); m.s != want {
		failf("scenario=%s phase=msg worker=%d seed=%d %s: string=%q want=%q", scenarioName, w.id, w.seed, where, m.s, want)
	}
	for j := int64(0); j < 8; j++ {
		if want := padWord(w.seed, m.seq, j) + uint64(m.prod)*1000003 + uint64(m.round)*7919; m.pad[j] != want {
			failf("scenario=%s phase=msg worker=%d seed=%d %s: pad[%d]=%#x want=%#x", scenarioName, w.id, w.seed, where, j, m.pad[j], want)
		}
	}
	w.checks++
}

// sendBig：带 stop 的发送；stop 非 nil 时用 select 退出（避免 close 与 send 并发，
// 区别于早期"直接 close 与 send 竞争"的写法——那是数据竞争，-race 会如实报告）。
func sendBig(ch chan BigMsg, stop <-chan struct{}, m BigMsg) (sent bool) {
	defer func() {
		if r := recover(); r != nil {
			if !strings.Contains(fmt.Sprint(r), "send on closed channel") {
				failf("scenario=%s phase=send seed=%d: unexpected panic: %v", scenarioName, gSeed, r)
			}
			atomic.AddInt64(&sendOnClosed, 1)
			sent = false
		}
	}()
	if stop == nil {
		ch <- m
		return true
	}
	select {
	case ch <- m:
		return true
	case <-stop:
		return false
	}
}

// sendClosedProbe：确定性 send-after-close 探针（close 已完成、无并发），
// 验证 panic 路径与计数，且不构成数据竞争。
func sendClosedProbe(ch chan BigMsg) (closedPanic bool) {
	defer func() {
		if r := recover(); r != nil {
			if !strings.Contains(fmt.Sprint(r), "send on closed channel") {
				failf("scenario=%s phase=probe seed=%d: unexpected panic: %v", scenarioName, gSeed, r)
			}
			atomic.AddInt64(&sendOnClosed, 1)
			closedPanic = true
		}
	}()
	ch <- BigMsg{}
	return false
}

// produce 在自身栈上分配本轮 young slab；返回后 young 节点只能经 channel 存活（A/B）。
//
//go:noinline
func produce(w *worker, ch chan BigMsg, stop <-chan struct{}, round, prod, quota, varnt int64, delivered *int64, closed *int32) {
	ybase := w.youngID(round, prod)
	pool := make([]*node, youngSlabN)
	for i := int64(0); i < youngSlabN; i++ {
		id := ybase + i
		pool[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagYoung}
	}
	for seq := int64(0); seq < quota; seq++ {
		if atomic.LoadInt32(closed) != 0 {
			return
		}
		if !sendBig(ch, stop, w.makeMsg(pool, round, prod, seq, varnt)) {
			return
		}
		atomic.AddInt64(delivered, 1)
		if seq%16 == 0 {
			atomic.AddInt64(&beats, 1)
		}
	}
}

// drainBuffered 在 close 之后排空缓冲：关闭后仍可读到缓冲内所有值，逐值校验。
func (w *worker) drainBuffered(ch chan BigMsg, want int64, where string) int64 {
	var got int64
	closedSeen := false
	for {
		m, ok := <-ch
		if !ok {
			closedSeen = true
			break
		}
		w.checkMsg(m, where)
		got++
		if got%16 == 0 {
			atomic.AddInt64(&beats, 1)
		}
		if got%32 == 0 {
			runtime.GC() // 缓冲中剩余大值跨 GC
		}
	}
	if !closedSeen {
		failf("scenario=%s phase=%s worker=%d seed=%d: channel 未观察到 close", scenarioName, where, w.id, w.seed)
	}
	if got != want {
		failf("scenario=%s phase=%s worker=%d seed=%d: 关闭后读到 %d 个值 want=%d", scenarioName, where, w.id, w.seed, got, want)
	}
	if len(ch) != 0 {
		failf("scenario=%s phase=%s worker=%d seed=%d: 排空后 len=%d", scenarioName, where, w.id, w.seed, len(ch))
	}
	return got
}

// variantBuffered：有界 chan + stop/close 协议 + 同 channel 双向往返；consumer 关闭后才开始接收。
func (w *worker) variantBuffered(round int64) {
	const (
		producers = 2
		quota     = int64(96)
		closeAt   = int64(48)
	)
	ch := make(chan BigMsg, chanCap)
	var delivered int64
	var closed int32
	stop := make(chan struct{})
	var once sync.Once
	var senders sync.WaitGroup

	for p := int64(0); p < producers; p++ {
		senders.Add(1)
		go func(p int64) {
			defer senders.Done()
			produce(w, ch, stop, round, p, quota, 0, &delivered, &closed)
		}(p)
	}
	for atomic.LoadInt64(&delivered) < closeAt {
		runtime.Gosched()
	}
	// 关闭协议：stop 信号 → sender 全部退出 → 再 close（race-free）。
	once.Do(func() {
		atomic.StoreInt32(&closed, 1)
		close(stop)
	})
	senders.Wait()

	// 双向 channel：同一缓冲 chan 上先收一个未消费值，再按值发回（净缓冲数不变）。
	// 两个方向都拷贝 200B 大值，send 侧覆盖大值入缓冲的指针拷贝。
	m1, ok := <-ch
	if !ok {
		failf("scenario=%s phase=buffered worker=%d round=%d seed=%d: duplex 收到底层关闭", scenarioName, w.id, round, w.seed)
	}
	w.checkMsg(m1, "duplex.recv")
	ch <- m1

	// 所有 sender 已退出，close 与 send 不再并发；随后用确定性探针覆盖 send-on-closed。
	close(ch)
	if !sendClosedProbe(ch) {
		failf("scenario=%s phase=buffered worker=%d round=%d seed=%d: send-after-close 未 panic", scenarioName, w.id, round, w.seed)
	}

	pending := int64(len(ch))
	sent := atomic.LoadInt64(&delivered)
	if pending == 0 || pending != sent {
		failf("scenario=%s phase=buffered worker=%d round=%d seed=%d: close 后缓冲 pending=%d delivered=%d (want>0 且相等)",
			scenarioName, w.id, round, w.seed, pending, sent)
	}
	// producer 已返回：消息里的 young 节点/string/slice 只能经 channel 缓冲存活。
	runtime.GC()
	got := w.drainBuffered(ch, sent, "buffered")
	w.sent += sent
	w.recv += got
	w.drained += got
}

// variantMulti：4 路有界 chan + select 多路接收 + 各自关闭。
func (w *worker) variantMulti(round int64) {
	const (
		k       = 4
		quota   = int64(48)
		closeAt = int64(8)
		capN    = 16
	)
	var chans [k]chan BigMsg
	var stops [k]chan struct{}
	var delivered [k]int64
	var closed [k]int32
	var senders sync.WaitGroup

	for p := 0; p < k; p++ {
		p := p
		chans[p] = make(chan BigMsg, capN)
		stops[p] = make(chan struct{})
		senders.Add(1)
		go func() {
			defer senders.Done()
			produce(w, chans[p], stops[p], round, int64(p), quota, 1, &delivered[p], &closed[p])
		}()
	}
	// 单一 manager：全部 Add 完成后才启动（避免 WaitGroup Add/Wait 交错），
	// 达到 closeAt 总量 → 停全部 sender → 等退出 → 逐个 close（race-free）。
	managerDone := make(chan struct{})
	go func() {
		defer close(managerDone)
		for {
			var total int64
			for p := 0; p < k; p++ {
				total += atomic.LoadInt64(&delivered[p])
			}
			if total >= closeAt*int64(k) {
				break
			}
			runtime.Gosched()
		}
		for p := 0; p < k; p++ {
			atomic.StoreInt32(&closed[p], 1)
			close(stops[p])
		}
		senders.Wait()
		for p := 0; p < k; p++ {
			close(chans[p])
		}
	}()

	c0, c1, c2, c3 := chans[0], chans[1], chans[2], chans[3]
	var recv [k]int64
	open := k
	gcDone := false
	for open > 0 {
		select {
		case m, ok := <-c0:
			if !ok {
				c0 = nil
				open--
				continue
			}
			if m.prod != 0 {
				failf("scenario=%s phase=multi worker=%d round=%d seed=%d: ch0 收到 prod=%d", scenarioName, w.id, round, w.seed, m.prod)
			}
			w.checkMsg(m, "multi.0")
			recv[0]++
		case m, ok := <-c1:
			if !ok {
				c1 = nil
				open--
				continue
			}
			if m.prod != 1 {
				failf("scenario=%s phase=multi worker=%d round=%d seed=%d: ch1 收到 prod=%d", scenarioName, w.id, round, w.seed, m.prod)
			}
			w.checkMsg(m, "multi.1")
			recv[1]++
		case m, ok := <-c2:
			if !ok {
				c2 = nil
				open--
				continue
			}
			if m.prod != 2 {
				failf("scenario=%s phase=multi worker=%d round=%d seed=%d: ch2 收到 prod=%d", scenarioName, w.id, round, w.seed, m.prod)
			}
			w.checkMsg(m, "multi.2")
			recv[2]++
		case m, ok := <-c3:
			if !ok {
				c3 = nil
				open--
				continue
			}
			if m.prod != 3 {
				failf("scenario=%s phase=multi worker=%d round=%d seed=%d: ch3 收到 prod=%d", scenarioName, w.id, round, w.seed, m.prod)
			}
			w.checkMsg(m, "multi.3")
			recv[3]++
		}
		total := recv[0] + recv[1] + recv[2] + recv[3]
		if !gcDone && total >= 16 {
			runtime.GC() // send/recv/close 交错中的 GC
			gcDone = true
		}
		if total%32 == 0 && total > 0 {
			atomic.AddInt64(&beats, 1)
		}
	}
	senders.Wait()
	<-managerDone
	if !sendClosedProbe(chans[0]) {
		failf("scenario=%s phase=multi worker=%d round=%d seed=%d: send-after-close 未 panic", scenarioName, w.id, round, w.seed)
	}

	for p := 0; p < k; p++ {
		d := atomic.LoadInt64(&delivered[p])
		if int64(len(chans[p])) != 0 {
			failf("scenario=%s phase=multi worker=%d round=%d seed=%d: ch%d 排空后 len=%d", scenarioName, w.id, round, w.seed, p, len(chans[p]))
		}
		if recv[p] != d {
			failf("scenario=%s phase=multi worker=%d round=%d seed=%d: ch%d received=%d delivered=%d", scenarioName, w.id, round, w.seed, p, recv[p], d)
		}
		w.sent += d
		w.recv += recv[p]
		w.drained += recv[p]
	}
}

// variantUnbuffered：无缓冲 chan；收满阈值后经 stop 协议停 sender、退出后 close，
// 再用确定性探针覆盖 "send on closed channel" 的 recover 仅计数路径。
func (w *worker) variantUnbuffered(round int64) {
	const (
		producers = 2
		quota     = int64(128)
		closeAt   = int64(32)
	)
	ch := make(chan BigMsg)
	var delivered int64
	var closed int32
	stop := make(chan struct{})
	var once sync.Once
	var senders sync.WaitGroup

	for p := int64(0); p < producers; p++ {
		senders.Add(1)
		go func(p int64) {
			defer senders.Done()
			produce(w, ch, stop, round, p, quota, 2, &delivered, &closed)
		}(p)
	}
	// stop → sender 退出 → close（race-free）。
	var closer sync.WaitGroup
	closer.Add(1)
	go func() {
		defer closer.Done()
		senders.Wait()
		close(ch)
	}()

	var got int64
	for {
		m, ok := <-ch
		if !ok {
			break
		}
		if m.prod < 0 || m.prod >= producers {
			failf("scenario=%s phase=unbuffered worker=%d round=%d seed=%d: prod=%d", scenarioName, w.id, round, w.seed, m.prod)
		}
		w.checkMsg(m, "unbuffered")
		got++
		if got == closeAt {
			once.Do(func() {
				atomic.StoreInt32(&closed, 1)
				close(stop)
			})
		}
		if got%8 == 0 {
			atomic.AddInt64(&beats, 1)
		}
		if got%16 == 0 {
			runtime.GC() // 发送/接收握手中的 GC
		}
	}
	senders.Wait()
	closer.Wait()
	// 无缓冲语义下缓冲区本应为空；close 之后发送必须 panic，recover 路径只计数。
	if !sendClosedProbe(ch) {
		failf("scenario=%s phase=unbuffered worker=%d round=%d seed=%d: send-after-close 未 panic", scenarioName, w.id, round, w.seed)
	}

	sent := atomic.LoadInt64(&delivered)
	if got != sent {
		failf("scenario=%s phase=unbuffered worker=%d round=%d seed=%d: received=%d delivered=%d", scenarioName, w.id, round, w.seed, got, sent)
	}
	if got < closeAt {
		failf("scenario=%s phase=unbuffered worker=%d round=%d seed=%d: received=%d < close_at=%d", scenarioName, w.id, round, w.seed, got, closeAt)
	}
	w.sent += sent
	w.recv += got
}

func (w *worker) round(r int64) {
	switch r % 3 {
	case 0:
		w.variantBuffered(r)
	case 1:
		w.variantMulti(r)
	default:
		w.variantUnbuffered(r)
	}
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) build() {
	w.old = make([]*node, oldSlabN)
	for i := int64(0); i < oldSlabN; i++ {
		id := w.oldBase + i
		w.old[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagOld}
	}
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
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 12, 1, 1000000))
	gSeed = seed

	if sz := reflect.TypeOf(BigMsg{}).Size(); sz <= 128 {
		failf("scenario=%s phase=preflight: BigMsg size=%d want >128", scenarioName, sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds buf_cap=%d old=%d young=%d msg_size=%d\n",
		scenarioName, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		chanCap, oldSlabN, youngSlabN, reflect.TypeOf(BigMsg{}).Size())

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

	var roundsTotal, sent, recv, drained, checks int64
	for _, w := range ws {
		roundsTotal += w.rounds
		sent += w.sent
		recv += w.recv
		drained += w.drained
		checks += w.checks
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenarioName, seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("scenario=%s phase=final seed=%d: no rounds completed", scenarioName, seed)
	}
	if sent == 0 || recv == 0 {
		failf("scenario=%s phase=final seed=%d: sent=%d recv=%d (channel 未产生流量)", scenarioName, seed, sent, recv)
	}
	if drained == 0 {
		failf("scenario=%s phase=final seed=%d: 关闭后未读到任何缓冲值 (drained=0)", scenarioName, seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("scenario=%s phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", scenarioName, seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d sent=%d recv=%d drained_after_close=%d msg_checks=%d send_on_closed=%d workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		roundsTotal, sent, recv, drained, checks, atomic.LoadInt64(&sendOnClosed), workers,
		atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenarioName)
}
