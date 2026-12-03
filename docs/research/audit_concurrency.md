# stress 层并发/调度/生命周期覆盖审计

> 日期：2026-12-03。范围：`stress/*/` 89 个场景对并发/调度/生命周期形态的覆盖核查；不改 `stress/`、`cases/` 任何文件。
> 方法：通读 `stress/README.md` 场景清单 + 抽查 s01/s02/s04/s06/u02/u07/w07/n06/x04 等关键场景源码 + 对 89 个 `main.go` 做并发原语全量 grep，逐形态标记 已有/缺口/薄/N/A。
> 结论先行：**调度路径（抢占/timer/netpoll/cgo/锁线程）覆盖深**；缺口集中在 **sync 高级原语的竞争形态（WaitGroup 复用、Once 竞争、atomic.Pointer/Value）、海量可运行 goroutine 风暴、channel 嵌套组合、闭包捕获/限流/崩溃路径** 六类。

## 1. 覆盖表

图例：**有**=有场景直接覆盖；**隐**=作为旁路形态出现（非场景目标）；**薄**=仅有零星/侧面覆盖；**缺**=无覆盖；**N/A**=Go 运行时不存在该行为。

### 1.1 goroutine 生命周期

| 形态 | 结论 | 场景证据 |
|---|---|---|
| 创建风暴（高频 spawn churn） | 有 | u07（192/轮/worker × 4 worker，defer/panic/Goexit 三退出路径） |
| 海量同时存活 | 有 | w07（20k goroutine × 64 指针槽，chan/select/mutex/WG/sleep 五种阻塞态，全量就绪后连续 GC） |
| 退出风暴（一次性大规模退出） | 缺 | u07 是每轮数百的 churn；w07 释放**故意分 chunk=32**（注释明言"避免 N 个 goroutine 一次性同时唤醒造成调度尖峰"）——该形态被有意绕开，见缺口 G1 |
| Goexit | 有 | u07 mode2、x04（LockOSThread 后 Goexit=oldm 路径）、x05、z05 |
| panic 退出（unrecovered，进程内崩溃路径） | 缺 | n06 仅子进程 panic；n12 只统计 recovered panic；进程内未恢复 panic + crash 文本校验无，见缺口 G8 |
| panic+recover 退出路径 | 有 | u07 mode1（panic 携指针 recover 后校验） |
| goroutine 泄漏检测 | 有 | 全部场景收尾 NumGoroutine 回基线断言（u07/w07/n06/n10/n11 最严格） |
| 栈生命周期与 goroutine 回收（stackpool 复用扫描） | 有 | u07（退出窗口 + 栈缓存复用时 GC 扫描）；w07（army 退出后回落基线） |
| 启动参数按值拷贝 vs 指针/闭包捕获 | 缺 | 仅故意传 per-worker 指针（w07/u03/u11）；`&loopvar`、共享 slice header、接口装指针等反模式形态零覆盖，见缺口 G6 |

### 1.2 channel

| 形态 | 结论 | 场景证据 |
|---|---|---|
| 缓冲/无缓冲 | 有 | w08（缓冲/无缓冲/多路三种 chan 存 >128B 消息）、s06（有界流水线） |
| select 多路 | 有 | w12（生成 512 路静态 select，per-case 计数守恒）、w07、n01 |
| close 协议（stop→join→close→drain） | 有 | w08（race-free 关闭协议 + 确定性 send-after-close 探针 + 关闭后排空校验） |
| for-range over channel | 有 | s06 aggregator（`for m := range out`）、w08 drainBuffered |
| 单向 channel | 隐 | u07 `chan<- *node`、s06 等普遍使用（非目标形态） |
| channel of channel / 嵌套 chan | 缺 | 全库 grep `chan chan` 零命中，见缺口 G4 |
| channel 容量增长（rehash） | N/A | Go channel 是**定长环形缓冲**，运行时无增长/rehash；最接近的"扩容搬移"路径是 map，已由 u12（0→百万 entry 多次搬迁）/w03/n02 覆盖 |
| nil channel | 薄 | v05（零值 chan 局部被扫描——liveness 形态，非 select 语义）；w12（close 后置 nil 排空）；专用"nil 禁用 select case + 重新启用"惯用法无，见缺口 G9 |
| 超时模式（timer+select） | 有 | n01（Timer 收取/Stop/Reset + context 树）、w07 mode4（select+After 循环）、n11（短 deadline） |
| channel 指针扫描（缓冲内对象跨 GC） | 有 | w08（缓冲未消费大值跨 GC 逐字段校验）、w07、s06 |

### 1.3 sync / atomic

| 形态 | 结论 | 场景证据 |
|---|---|---|
| Mutex/RWMutex 争用与队列 | 薄 | 13 场景用 Mutex、4 场景用 RWMutex（n02/n09/u03/u12），但均为正确性配角；无专用高争用/公平性/写者饥饿场景，见缺口 G10 |
| Cond 广播 | 有 | s06（producer 节奏门 Wait/Broadcast） |
| WaitGroup 复用 | 缺 | 89 场景全部把 WG 当一次性 join（w07 是同一轮内 Add/Done 循环，非 Wait 返回后复用）；Add-after-Wait、Wait/Add 并发窗口零覆盖，见缺口 G3 |
| Once | 薄 | n01/w08 仅作"close-once"helper；N goroutine 竞争首次 Do（含 init 内分配+GC、init panic 恢复语义）零覆盖，见缺口 G5 |
| semaphore（chan 计数信号量） | 有 | n06 jobsSem（限并发 exec 上限） |
| Pool | 有 | u05（复用无旧指针残留 + 外持后 Put + victim）、n03（Pool+finalizer） |
| Map（sync.Map） | 有 | n02（并发 Load/Store/Range/Delete） |
| atomic 计数（AddInt64/Load/CAS） | 有 | 89 场景几乎全部使用（计数器/心跳） |
| atomic.Pointer 链 / atomic.Value | 缺 | atomic.Pointer 仅 x09 一处（作 batch sink）；**atomic.Value 全库零覆盖**；无锁链（CAS 推入/摘除 + GC churn）无，见缺口 G2 |

### 1.4 调度交互

| 形态 | 结论 | 场景证据 |
|---|---|---|
| Gosched 密集 | 薄 | u02（挂起点之一）、g02/g06（循环内让出）；无"密集 Gosched 调度压力"专用场景 |
| GOMAXPROCS 动态 | 有 | n01/s04 STRESS_GMX（阶段边界 1,2,4）、u02（运行中 1↔2 切换，=1 时只剩 SIGURG 异步抢占） |
| runtime.GC 与并发 worker | 有 | u03（GOMEMLIMIT 贴近 live heap 推 assist + 并发改边）、g02（GC worker 与 shrinkstack）、w07、全场景 gcChurn |
| 抢占点（异步抢占/持针挂起窗口） | 有 | s04（无调用紧循环 + unsafe 往返 + 周期 GC）、u02（三种持针形态 × 三种挂起点 × GOMAXPROCS 1↔2） |
| syscall 阻塞 | 有 | u06（pipe 阻塞读 + syscall.Syscall 直调 EINTR 重试 + fd 复用跨 GC） |
| netpoll 阻塞 | 有 | n01（loopback TCP accept/echo/半关/过期 SetReadDeadline）、n11（httptest TLS + 受控 Transport） |
| IO 取消 | 有 | n11（3% Hijack/半截/垃圾、1/8 cancel-in-dial、1/8 连接级 25ms deadline、每 13 请求短 context）、n01 |
| 定时器（Reset/Stop/AfterFunc 重挂/heap churn） | 有 | n01（Timer 收取→Stop→Reset 风暴 + AfterFunc 自重挂链 + ticker 双消费者）、u11（数十万一次性 AfterFunc + 长周期 Stop） |
| 海量 runnable goroutine 抢 P（work-stealing 风暴） | 缺 | w07 故意 chunk 化避免该形态；无一次性唤醒数万 runnable goroutine + 同时 GC 的场景，见缺口 G1 |

### 1.5 生命周期

| 形态 | 结论 | 场景证据 |
|---|---|---|
| 对象跨 goroutine 传递（chan/global/pool） | 有 | s06（msg 经 5 级 chan 流水线）、u05（pool）、n03（全局 collector） |
| 所有权转移（生产者丢引用、消费者唯一持有） | 隐 | s06（逐级深拷贝 + 每级 GC 后校验）、u05（外部持引用后 Put）——canary 校验等价验证"唯一持有者"语义 |
| 弱引用 | 有 | x14（weak.Make 强引用持有必非 nil、interior/tiny）+ 20+ 场景 weak 探针 |
| finalizer 与 goroutine | 有 | n03（finalizer goroutine 与 live set 交互、Pool+finalizer、可达不终结）、x14（复活再注册/AddCleanup 交错）、z01（提前终结=FAIL） |
| cgo 线程生命周期 | 有 | n07（pthread 回调 + Go 调 C + extra M）、z06（每轮新建 C 线程 + 深递归栈增长）、x07（cgo×深栈×panic×assist）、x08（altstack/信号） |
| 锁线程 | 有 | x04（LockOSThread 深递归 + 不 Unlock 直接 Goexit + ReadMemStats STW + finalizer 内 growStack） |

### 1.6 多 goroutine 组合

| 形态 | 结论 | 场景证据 |
|---|---|---|
| 扇入/扇出 | 有 | s06（producers → 2×stage1 → 2×stage2 → aggregator） |
| work-stealing 模拟 | 缺 | 同 §1.4 末行，见缺口 G1 |
| barrier | 有 | g06 waveGate（整波 case 在浅栈点集合统一 GC——t.Parallel 同构） |
| 多级流水线 | 有 | s06（5 级有界 pipeline + 优雅关闭逐级 drain） |
| 并发 map/slice 分片 | 有 | n02（分片 map owner 写 + 读锁并发抽查）、n09、u12、w03 |
| 读者-写者 | 有 | n02（RWMutex + 持锁 reflect 抽查）、n09（并发读写 compact） |
| 协调取消（context） | 有 | n01（context 超时树）、n06（exec cancel）、n10（watch cancel）、n11（短 context 轮换） |
| 信号量 | 有 | n06 jobsSem |
| 限流（rate limiter/令牌桶） | 缺 | 全库无 ticker 发牌 + 桶缓冲 + select 取牌的限流形态，见缺口 G7 |

## 2. 缺口候选清单（按优先级）

优先级判据：形态是否可能暴露调度/栈扫描/生命周期缺陷（本项目 UAF/漏标导向）、形态距现有场景的差异度、形态真实代码出现频率。

### G1（P0）海量 runnable goroutine 同时唤醒风暴（work-stealing 模拟 + 退出风暴）——建议编号 w13/u13

- **形态**：N=10k–50k goroutine 各持 16–64 指针槽阻塞在各自的 chan/barrier/cond 上；全部就绪后**一次性** close 广播唤醒（不做 chunk 化），唤醒瞬间并发 runtime.GC × GOMAXPROCS 1↔N 切换；唤醒后全部退出（退出风暴）。校验：每 goroutine canary + weak 探针 + 收尾基线回零。
- **为什么可能暴露问题**：runqueue 长度极值、work-stealing 窃取路径、sudog 一次性唤醒竞态；唤醒瞬间栈扫描窗口是 u02（单 goroutine 挂起）×群体放大；退出风暴下 stackpool/gFree 复用（u07 仅数百/轮）。w07 注释明确承认"避免 N 个 goroutine 一次性同时唤醒造成调度尖峰"——该形态被现有场景**有意绕开**，是调度覆盖最大空洞。
- **差异度**：与 w07（全阻塞后 GC）互补——w07 测"阻塞中扫描"，G1 测"唤醒瞬间 + 退出瞬间扫描"。

### G2（P1）atomic.Pointer 无锁链 + atomic.Value 负载——建议编号 w14

- **形态**：atomic.Pointer 构建无锁栈/队列：生产者 CAS 推入带 canary 节点，消费者摘除后交 GC churn，每节点 weak 探针；并发多生产者 ABA 轮换；atomic.Value 存大结构/接口（Store/Load 与 GC 交错，混类型首 Store 类型锁路径）。
- **为什么可能暴露问题**：atomic.Pointer 的 Store/Load 在栈槽上的扫描（原子写不经写屏障语义）、atomic.Value 首次 Store 类型固定 + copy-on-store + EFace 槽 GC 扫描，是 CoreGoLLVM 易误判路径（与 y07 的 typedmemmove、w10 的屏障判定同类）。
- **现状**：atomic.Pointer 全库仅 x09 一处（作 batch sink，非链式）；**atomic.Value 零覆盖**。

### G3（P1）WaitGroup 复用与竞态形态——建议编号 w15

- **形态**：长跑循环内**合法**复用（Wait 返回后再 Add 再 Wait，即对象池式复用同一 WG）；大计数（1e6）Add/Done 风暴；Wait 与后续 Add 的并发窗口（不合法但只断言不崩溃）；按值拷贝误用探针。
- **为什么可能暴露问题**：WG 内部 state/counter 状态机、semacquire 等待队列、复用窗口内的陈旧 sudog 唤醒——与 w07 的 mutex/WG 阻塞态互补（w07 只做一次性 Add(1)/Done(1)）。
- **现状**：89 场景全部把 WG 当一次性 join 使用。

### G4（P2）channel of channel / 嵌套 chan 组合——建议编号 w16

- **形态**：`chan chan T` 动态路由（worker 注册自身 ack chan）+ 沿嵌套层级传播的 close 风暴；每层缓冲内 chan 指针与消息跨 GC 校验。
- **为什么可能暴露问题**：channel 缓冲存 chan 类型时 sudog/指针扫描路径、嵌套 close 的发送方竞态、动态路由下 ack chan 生命周期（路由表换代的 UAF，与 u10 换代形态同族但载体不同）。
- **现状**：`chan chan` grep 全库零命中。

### G5（P2）Once 并发首次调用风暴——建议编号 w17

- **形态**：每轮新建 Once + N goroutine 同时 Do（init 内分配+GC+深层调用）；随机 1/16 的 init panic 观察竞争行为；done 计数守恒 + 基线。
- **为什么可能暴露问题**：Once fast-path/slow-path 状态机、panic 时 defer 恢复语义、init 内 GC 与等待者栈扫描。
- **现状**：n01/w08 仅 close-once helper 用法，竞争路径零覆盖。

### G6（P2）goroutine 启动参数与闭包捕获形态——建议编号 w18

- **形态**：循环内 spawn 传 `&loopvar`（N 个子 goroutine 共享同一地址）vs 按值 vs 结构体内含共享 slice header，子 goroutine 校验 canary 并交回父 goroutine；与 GC 交错。
- **为什么可能暴露问题**：捕获变量逃逸分析结果、go 语句参数求值与寄存器传递（与 w01 参数边界同族但目标在 go 语句）、共享 header 别名生命周期（持有者退出后另一持有者读取）。
- **现状**：仅故意传 per-worker 指针（安全形态），反模式/边界形态零覆盖。

### G7（P2）限流/令牌桶 rate limiter——建议编号 w19

- **形态**：ticker 发牌 + 带缓冲 chan 桶 + select 取牌/超时；突发 vs 稳态交替；桶满丢弃计数守恒；N 消费者竞争取牌。
- **为什么可能暴露问题**：timer reset 循环、select 公平性（多 case 同时就绪）、缓冲满的背压语义——timer 与 channel 的交界面（n01 各自为战，无组合形态）。

### G8（P2）进程内 panic 退出与崩溃路径——建议编号 w20

- **形态**：受控 worker 每轮 1 次未恢复 panic（形态轮换），supervisor goroutine recover 隔离 + `debug.SetCrashOutput` 捕获全文断言（goroutine 栈/寄存器转储可解析性）；其他 goroutine 阻塞在 panic 者 channel 上的语义校验；收尾基线。
- **为什么可能暴露问题**：gopanic 崩溃路径本身、crash 转储文本、panic 者死亡后等待者永不唤醒的泄漏形态——n06 只经子进程、n12 只统计 recovered panic，进程内路径空白。
- **风险**：需要 runner 容忍场景内部 crash 捕获（STRESS_CRASH_FILE 已就绪）。

### G9（P2）nil channel select 惯用法（专用）——建议编号 w21

- **形态**：`case <-ch` + ch 置 nil 禁用、条件重新启用；关闭态 vs 禁用态组合矩阵；禁用期间指针局部跨 GC。
- **为什么可能暴露问题**：nil case 在 select 编译形态下的 gostate 处理、与 close 态（立即就绪）的区分——w12 的置 nil 排空只是该惯用法的 1/4 组合。
- **现状**：v05 是零值 chan 的栈扫描（liveness 形态），w12 只走"close 后置 nil 排空"单一路径。

### G10（P2）Mutex/RWMutex 高争用与等待队列——建议编号 w22

- **形态**：数百 goroutine 争一把 Mutex（读多写少 RWMutex 写者饥饿形态），持锁段内 GC + canary 校验；TryLock 轮询 + 阻塞混合；解锁瞬间批量唤醒与 GC 交错。
- **为什么可能暴露问题**：锁等待队列 sudog 生命周期、写者饥饿、持锁栈扫描——现有 13 个 Mutex 场景均为正确性配角，无争用放大。

## 3. 附注

- **channel 容量增长（rehash）**：Go channel 定长环形缓冲，运行时无增长；该形态不适用。若意图是"扩容搬移的指针扫描"，由 map 家族覆盖（u12/w03/n02）。
- **退出风暴**：w07 的 20k 释放是分批（chunk=32）的，是"防调度尖峰"的设计决策而非缺口；G1 把它作为独立形态补回。
- 覆盖表证据均来自 89 个 `main.go` 的并发原语 grep + s01/s02/s04/s06/u02/u07/w07/n06/x04/n01/n02/n11/w08/w12/x04 等关键场景源码抽查，非仅 README 转述。
