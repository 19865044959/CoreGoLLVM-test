# stress 层 runtime 内核机制覆盖审计

- 日期：2026-12-03
- 范围：`stress/*/` 89 个场景（README 清单 + 各 scenario.md frontmatter covers + main.go/scenario.md 关键词全文核对）
- 判定口径：
  - **覆盖**：有场景将机制作为被测目标（README "测" 行明确，或场景内直接施加压力/断言）；
  - **覆盖（间接）**：机制被动运转但无针对断言（如 stackalloc 由海量 goroutine 场景隐式打）；
  - **缺口**：无任何场景触及该机制，或仅作为背景噪声存在、关键危险面从未被测。

## 一、覆盖表

### 1. 分配器

| 机制 | 覆盖场景 | 判定 |
|---|---|---|
| tiny allocator（<16B） | n03（`new(int8)`/zero-size finalizer）、x14（interior/tiny weak） | 覆盖（仅 finalizer/weak 目标面；多对象同字组合未打 → 见缺口 C-2） |
| small size classes | g04（同 size class 脏堆填埋）、s02、u05、w09 | 覆盖 |
| large object（>32KB） | w09（大 makeslice 空写）、detector profile（efence 逐对象 page）、z07（>32KB 帧，非堆） | 覆盖（间接；无"大对象含指针"专用 span 扫描/复用场景 → 见缺口 C-2） |
| arena/calloc 路径 | w09（GoHeapObjAccess/GoCallocize/GoReplaceZeroAllocs） | 覆盖（针对 CoreGo pass，非 runtime arena 机制） |
| mallocgc 零初始化 | s02、w09、v05、z07 | 覆盖 |
| size class 回收复用 | g04（同 size class 填埋→GC→victim）、u05（Pool 复用）、s02 | 覆盖（间接；无 allocBits/span 复用压力 → C-2） |
| pacer | — | **缺口**（C-1） |
| assist（mutator 在分配点 mark） | u03（GOMEMLIMIT 贴近 live heap 推进 assist）、x07（cgo 深栈 + assist） | 覆盖 |
| background GC 并发 | u01、u03、g06、s01–s06 soak 系 | 覆盖 |
| scavenger | s01/s02/s03/u03/y06/w04/w09（FreeOSMemory）、w04（GC+scavenge 后小栈再增长） | 覆盖（间接；只打归还入口，未打 scavenger 节奏/credit/madvise 交还 → C-2） |
| heap goal | — | **缺口**（C-1） |
| GC trigger（utilization 触发点） | — | **缺口**（C-1） |
| GOMEMLIMIT soft limit | u03（1.0x/1.1x/1.2x 轮换）、x07、w07 | 覆盖 |
| GOGC 动态 | u01（GOGC 1↔50 抖动）、u03、w07、w08、z01 | 覆盖 |
| GC assist 栈状态 | u03（assist 期间 mutator 栈扫描 + canary 校验） | **覆盖（u03 已覆盖，标注）** |

### 2. GC 扫描

| 机制 | 覆盖场景 | 判定 |
|---|---|---|
| 栈扫描 | 全部 GC 注入场景（g/v/w/x/y/z 系 + x13 穷举注入） | 覆盖 |
| 寄存器扫描 | s04（异步抢占落在无调用紧循环内）、u02（三种持针形态 × 挂起点） | 覆盖 |
| heap bitmap | 无专用场景；经 y07（typedmemmove）、w09/w10（消除零化/消除屏障→GC 扫陈旧指针）间接打 | 覆盖（间接） |
| type bitmap / gcprog | y08（175 万指针位巨型全局类型 + typelinks 物化 gcdata）、w03（大值 map 桶位图） | 覆盖 |
| weak.Pointer | x14（专用）+ 30+ 场景作漏标断言工具 | 覆盖 |
| Pinner（pin 不回收/不移动） | — | **缺口**（C-1） |
| finalizer / AddCleanup | n03（finalizer 生命周期全矩阵）、x14（AddCleanup 交错/Stop + 复活重注册） | 覆盖 |
| 对象复活 | n03、x14 | 覆盖 |
| sweep（sweep 状态机/与分配竞争） | 无专用场景；x13 window profile 的"同步 sweep"仅作放大器 | **缺口**（C-1） |
| zombie 检查 | w08 注释明确：close/send 并发在 stock Go 会触发 `found pointer to free object`（zombie 检查），**被有意回避**作基线 | **缺口（已知危险路径未正面覆盖）**（C-1） |
| write barrier 单点 | n04、u01（单地址 2048 连写、A/B 交替） | 覆盖 |
| write barrier bulk | n04（批量 copy/append）、u01、y07（typedmemmove 全路径） | 覆盖 |
| write barrier 栈目标 | w10（GoRemoveStackWriteBarriers 地址判定 8 路径，栈上直写对照） | 覆盖 |
| write barrier 缓冲（wbBuf flush） | u01（并发 GC 与写重叠制造 wbBuf flush 竞态窗口） | 覆盖 |

### 3. 栈

| 机制 | 覆盖场景 | 判定 |
|---|---|---|
| stackalloc | w07（2 万 goroutine 栈）、u07（短命 churn 栈缓存复用） | 覆盖（间接） |
| stack growth（morestack 各触发面） | s03、w04（8MB 帧两段增长）、z09（init 期）、z06（cgo 新线程回调内 800–2000 层）、x07、g02、z07（帧中部 morestack） | 覆盖 |
| stack copy | s03、g02（adjustpointers 坏指针）、w04、y06、w02 | 覆盖 |
| stack shrink | u09（锯齿收缩循环）、s03、g02、y06、x04（finalizer 内 growStack） | 覆盖 |
| stack cache（每 P） | u07、w07 | 覆盖（间接） |
| maxstacksize（1GB 上限/快速增长保护） | —（w04 的 8MB 帧远低于上限） | **缺口**（C-2） |
| stack-allocated defer/闭包 | z05（open-coded defer 记录）、v10（闭包/方法值捕获槽）、w02（defer 按值大拷贝记录） | 覆盖 |
| 栈上 slice/string/interface header | v05、w05、y09、s01、x13 | 覆盖 |
| 栈对象（stack object record） | y06（3 个 stack object × GC 后 defer 校验）、z01（仅由栈对象引用的堆对象） | 覆盖 |
| 栈局部地址逃逸 | z08（五形态）、w06（byval 参数取址）、y04 | 覆盖 |

### 4. 调度

| 机制 | 覆盖场景 | 判定 |
|---|---|---|
| goroutine 创建/退出 | u07（数百短 goroutine × defer/panic/Goexit 各路径）、w07 | 覆盖 |
| gFree 缓存 | — | **缺口**（C-1） |
| 线程池（M 创建/回收/峰值） | n07（extra M）、z06（extra G 复用陈旧 gcstack） | 覆盖（间接；无 M 池 churn 场景 → C-2） |
| LockOSThread/UnlockOSThread | x04（递归 + 不 Unlock Goexit + STW）、x06（LockOSThread 变体） | 覆盖 |
| GOMAXPROCS 变化 | s04（STRESS_GMX 1,2,4）、u02（1↔2）、g06（阶段切换） | 覆盖 |
| work stealing | —（多 worker soak 被动运转） | **缺口**（C-2） |
| 阻塞 syscall | u06（pipe/临时文件/syscall.Syscall 直调）、n06（fork/exec） | 覆盖 |
| netpoll 回调 | n01（loopback TCP accept/echo/半关/过期 deadline）、n11（TLS/连接池/Hijack） | 覆盖 |
| 定时器 | n01（Timer Stop/Reset/AfterFunc 重挂链/ticker 双消费）、u11（数十万 AfterFunc 堆 sift） | 覆盖 |
| 抢占（异步 SIGURG） | s04、u02（GOMAXPROCS=1 只剩 SIGURG 窗口最窄） | 覆盖 |
| 抢占（同步 Gosched/chan/sleep） | u02（三种挂起点） | 覆盖 |
| 抢占（GC 触发） | x13（每 call 边界必测注入）、u02 | 覆盖 |
| goexit 路径 | u07、x05（Goexit defer 链 + 死栈对象）、x04 | 覆盖 |
| goroutine 栈本地状态 | 30+ 场景（每场景 goroutine 基线断言） | 覆盖 |

### 5. 信号/异常

| 机制 | 覆盖场景 | 判定 |
|---|---|---|
| signal 处理 | n06（SIGQUIT 转储路径）、x08（SIGURG+SIGPROF 洪水 + ucontext 换栈） | 覆盖 |
| altstack | x08（C 自建 sigaltstack 回调 Go、sigpanic 穿 C 帧） | 覆盖 |
| SIGSEGV | x08（nil deref → sigpanic） | 覆盖 |
| SIGURG | s04、u02、x08 | 覆盖 |
| SIGPROF | n05（profile 观察者反复采样）、x08 | 覆盖 |
| os/signal 用户级注册（handler 链/sigsend） | — | **缺口**（C-2，runtime 信号路径已覆盖，用户级注册链未打） |
| panic 展开 | u08（三层链 + runtime.Error 深栈）、s03（512 层）、w02、x05、x07 | 覆盖 |
| defer 记录 | z05（open-coded defer 挂 g0/陈旧条目）、w02（byval 大拷贝记录） | 覆盖 |
| recover | 15+ 场景 | 覆盖 |
| Goexit | u07、x05、x04 | 覆盖 |

### 6. 并发原语

| 机制 | 覆盖场景 | 判定 |
|---|---|---|
| channel 缓冲/无缓冲/select/close/超时 | s06、w08（大值三形态 + 关闭协议 + send-after-close 探针）、w12（512 路 select）、n01 | 覆盖 |
| mutex | 无专用；13 场景附带 sync.Mutex（g02/n01/n03/n09/n10/s01/s06/u06/u10/u11/w07/x13/y08） | **缺口**（无竞争/饥饿/唤醒顺序压力，C-2） |
| rwmutex | n02、n09、u03、u12（附带） | 覆盖（间接，C-2） |
| cond | s06（背压 gate，sync.NewCond） | 覆盖（浅，C-2） |
| once | n01、w08、y08（附带） | 覆盖（浅，C-2） |
| waitgroup | 全部场景 harness | 覆盖 |
| atomic | 全部 harness 计数器 + u10（LoadPointer/StorePointer 原子换代 + finalizer 断言）+ x09（atomic.Pointer） | 覆盖（浅；无专用内存序/竞争窗口场景 → C-1） |
| sync.Pool | u05（身份复用/两代 victim）、n03（Pool+finalizer） | 覆盖 |
| sync.Map | n02（Load/Store/Range/Delete 并发） | 覆盖 |
| semaphore（runtime 信号量/阻塞队列） | — | **缺口**（C-2） |

### 7. 其他

| 机制 | 覆盖场景 | 判定 |
|---|---|---|
| runtime.Callers | x05（三层 panic + Callers 走查） | 覆盖（浅） |
| runtime.Stack | 全部场景 watchdog 全栈转储（间接） | 覆盖（浅） |
| pprof/trace/metrics | n05（四类 profile + trace Start/Stop + metrics 周期读） | 覆盖 |
| reflect 内部 | z03（MakeFunc RegArgs）、w11（reflect/fmt/sort/template 管线）、n08、y08 | 覆盖 |
| cgo（extra M、回调、指针规则） | n07（pthread 回调 + GC）、x07（深栈 panic 跨 C 边界）、x08、z06 | 覆盖 |
| 内存序（happens-before） | — | **缺口**（C-1） |

## 二、缺口候选清单

格式：机制 | 候选形态（1 行） | 危险原因 | 优先级

### C-1（P0）

| # | 机制 | 候选形态 | 危险原因 |
|---|---|---|---|
| 1 | sweep / zombie 检查 | 专用场景：finalizer 复活对象落在**正在 sweep 的 span** 上 + 高频分配竞争同一 span + `GOGC=1` 下 close/send 并发通道（w08 注释已证实 stock 可触发 `found pointer to free object`，现被有意回避）；canary + checkfinalizers/clobberfree profile | sweep 状态机与 zombie 判定是 gollvm GC 移植中最易丢的路径——漏判即"活对象被复用"，是确定性 UAF 而不是偶现崩溃 |
| 2 | Pinner | `runtime.Pinner.Pin(&x)` 后跨 GC 强写 + Unpin 后 finalizer 断言回收；堆分配对象经 `go:linkname` 或 cgo 传指针字段（pin 期间对象不得移动/回收） | pin 列表若被 gollvm 的 GC 标记忽略，对象被移动/回收后 Go 侧指针静默悬挂，编译期/race 均查不出 |
| 3 | pacer / heap goal / GC trigger | 场景内读 `runtime/metrics`（`/gc/heap/goal:bytes`、`/gc/gogc:percent`）对分配速率做闭环断言：goal 必须随分配斜坡上升、GOGC 变化后 trigger 随之移动；分配/扫描比例压到 100% assist | heap goal 计算错 → GC 频率失控（OOM 或 CPU 打满）；GOMEMLIMIT 与 pacer 交互（u03 打了 assist 行为，未打 pacer 的触发/目标计算本身） |
| 4 | 内存序（happens-before） | 专用场景：chan/mutex/atomic 三种同步边界的 message-passing 断言（release 写 → acquire 读必见）；松序 atomic 只记不判 + 强序路径每轮断言；配合 `-race` 双跑 | gollvm 后端若重排跨函数调用/同步原语的访存，数据竞态不会立刻崩，而是数据静默损坏——stress 层唯一能暴露它的形态 |
| 5 | atomic 专用（竞争窗口） | `atomic.Pointer` 无锁队列/无锁栈在 2^N 并发 worker 下压栈弹栈校验（ABA 计数）+ `atomic.Uintptr` 状态机 + x09 的 atomic.Pointer 升级为压力主体 | 现有 atomic 使用全是 harness 计数器（无竞争断言）；u10 是唯一打 atomic 语义的场景，但无锁数据结构竞争窗口未覆盖 |

### C-2（P1）

| # | 机制 | 候选形态 | 危险原因 |
|---|---|---|---|
| 6 | gFree 缓存 / 线程池 | goroutine 创建-退出风暴按**栈深分组**（小栈/中栈/大栈 goroutine 交错退出），让 gFree 复用不同尺寸栈段；同时打 M 创建/回收（阻塞 syscall 突发 + GOMAXPROCS 抖动看线程峰值） | gFree 复用的栈段若残留陈旧 gcstack（z06 已在 cgo 路径命中过同族缺陷），纯 Go 路径同样可能触发"扫描已 unmap 栈" |
| 7 | tiny allocator 多对象同字 / 大对象含指针 | tiny 对象（≤16B 指针/标量混合）批量分配填满同一字后部分释放再复用，跨 GC 断言剩余对象内容；大对象（>32KB）持内部指针 + 位图边界 GC 断言（detector/efence profile 放大） | tiny 同字多对象共享一个字、部分 free 后复用是 UAF 高发区；大 span 的位图边界（bitmap word 跨 span 页）是扫描易错点 |
| 8 | work stealing | 专用场景：GOMAXPROCS=4 下制造窃取压力（一个 P 上长队列 + 短任务突发），统计完成轮数 + 指针 payload 跨 P 迁移后 GC 断言 | 栈扫描错误在窃取窗口（goroutine 在另一 P 上被扫）才暴露；现有 soak 的多 worker 是均匀负载，窃取率低 |
| 9 | maxstacksize 边界 | 深递归逼近 1GB 上限触发 `goroutine stack exceeds 1000000000-byte limit` + 快速栈增长保护（copystack 后 guard 检验）；恢复路径断言 | maxstacksize 溢出路径带 panic+展开，gollvm 若栈映射错，这里是最深的栈——扫不全就丢指针 |
| 10 | mutex/semaphore 专用 | 高竞争 mutex（N worker 抢 1 锁 + 唤醒顺序统计）+ runtime 信号量阻塞队列（chan 深阻塞队列的唤醒顺序/公平性）断言；配合 rwmutex/cond/once 组合矩阵 | mutex/semaphore 唤醒走 g0 和 g 栈切换，队列顺序错 → 活锁或饥饿；现有场景只"使用"不"验证" |
| 11 | scavenger 节奏 | FreeOSMemory 后读 `/memory/classes/heap/released:bytes` 断言归还量单调 + 再分配后重新占有；OS 层页归还（madvise）用 /proc 观测 | scavenger credit 计算错会内存不归还（容器 OOM）或过度 madvise（性能崩）；现有场景只调用入口不看效果 |
| 12 | os/signal 用户级注册 | signal.Notify(SIGINT/SIGTERM) 注册-注销风暴 + 投递期间 GC + 阻塞 syscall 中信号到达（EINTR 路径） | 信号 handler 链与投递竞态在 gollvm 的 signal 转发下易丢投递或死锁（n06/x08 只打 SIGQUIT/SIGURG/SIGPROF 的 runtime 路径） |

## 三、结论

- 89 个场景对**栈/GC 扫描/写屏障/调度抢占/cgo** 的覆盖密度极高（多场景多角度重复覆盖，与 CoreGoLLVM 的 goret 根因族直接对应）。
- 主要缺口集中在**官方 runtime 自带、但 gollvm 编译产物会踩进**的路径：sweep/zombie 判定、Pinner、pacer/heap goal、gFree 栈段复用、内存序、tiny 复用——其中 **C-1 前 2 条（sweep/zombie、Pinner）建议优先立项**：w08 注释已证实 zombie 路径在 stock Go 可确定性触发，是"已知危险但被回避"的现成入口。
