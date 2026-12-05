# 业界 JIT GC 安全点/栈映射缺陷调研（JVM/.NET/V8/WebKit/SpiderMonkey/Erlang）

> 目的：JVM（HotSpot C1/C2）、.NET（RyuJIT/GCInfo）、V8、WebKit JSC、SpiderMonkey、Erlang/OTP 的 GC 安全点（safepoint）/栈映射（stack map / oop map / GCInfo / pointer map）类缺陷与 Go stackmap 机制同构，逐条迁移为 Go 场景，对照 `stress/README.md` 的 103 个场景标覆盖。
>
> 检索方式：bugs.openjdk.org JIRA REST、GitHub REST（dotnet/runtime、erlang/otp、v8/v8 镜像）、bugzilla.mozilla.org / bugs.webkit.org REST、cveawg.mitre.org。条目均为查询核实的结果，非记忆转述。

## 0. 机制同构表

| 业界机制 | Go 对应物 | 差异 |
|---|---|---|
| HotSpot OopMap（safepoint 处 live oop 集合） | 编译器 pcdata（`PCDATA_StackMapIndex` → `stackmap`） | Go 的栈图含寄存器位图（register ABI）；HotSpot 的 oop map 不含向量/raw 值 |
| C2 逃逸分析 + 标量化（scalar replacement） | Go 逃逸分析 + RVO/栈对象 | 方向相同：误判不逃逸 → 对象不分配在堆 → 引用即悬挂 |
| C1→C2 OSR / .NET Tier0→Tier1 OSR | coro 栈切换（x06）、异步抢占恢复 | 同构点：入口处帧状态半物化 + 立即 GC |
| 冻结/解冻栈（Loom stackChunk） | coro 挂起、cgo 切出的 g 栈、挂起记录 | 槽内指针在"栈不在扫描集"期间必须仍有效或可重定位 |
| .NET GCInfo 寄存器 liveness（kill 语义） | 寄存器持指针 + 异步抢占（s04/u02/w01） | 同构：寄存器值"已死但未 kill" = 陈旧指针被更新 |
| SpiderMonkey IonMonkey safepoint/OsiPoint | safepoint PC 表 + pcdata 边界 | 同构：PC 不在表内 → 用错映射 |
| V8（栈保守扫描，无 stackmap UAF 类） | 官方 Go 精确栈图 | V8 的缺陷集中在 EA/标量化/写屏障，Go 两处都打 |
| Erlang 精确 tag 栈 + 挂起记录（trapping BIF） | 异步抢占 + runtime 挂起状态 | 同构：挂起点保存的指针跨后续 GC 失效 |

---

## 1. HotSpot JVM（C2/C1）

### 1.1 JDK-8376189 / JDK-8372649（2025）— raw oop 活跨 safepoint 但不在 OopMap
- 来源：bugs.openjdk.org。机制：C2 VectorAPI 编译产生 rawptr 形态的 Phi/打包值，对象**确实存活于寄存器/内存，但 safepoint 处 OopMap 无条目**，`assert: there should be an oop in OopMap instead of a live raw oop at safepoint`。
- 迁移到 Go：向量化/位操作打包（SIMD 寄存器或 `[N]T` 拆解）中的指针活跨 GC 点，栈图缺条目 → GC 不扫不更新。
- 本仓覆盖：a02 打浮点寄存器位模式、w01 打整数寄存器边界，但**向量寄存器/打包 rawptr 跨 safepoint 未覆盖** → U7。

### 1.2 JDK-8366490（2025）— CastP2X 无 ctrl 浮过 SafePoint 产生陈旧 oop
- 来源：bugs.openjdk.org。机制：**无控制依赖的指针→整数转换节点被 GCM 上浮越过 safepoint**；GC 搬移对象后该值不在 oop map 上、不被更新，继续使用 = 陈旧指针（移动 GC 下的 use-after-move）。
- 迁移到 Go：LICM/代码移动把 uintptr 中间量（或地址派生值）提到 GC 点之上；CoreGoLLVM 若为移动 GC，该副本不被更新。
- 本仓覆盖：z04（LICM 把指针算术提出守卫，官方非移动语义）；**移动 GC 下"陈旧副本 vs 已更新指针"值分叉未覆盖** → U3。

### 1.3 JDK-8299816 / JDK-8298834 / JDK-8276064（2022–23）— CheckCastPP 携 raw oop 下沉过 safepoint
- 来源：bugs.openjdk.org。机制：**窄化节点带 raw oop 输入被调度到 safepoint 之后**——safepoint 处映射声称值已死，其后又被使用。
- 迁移到 Go：类型断言/窄化（`v.(*T)` 结果、`unsafe.Pointer` 转换）被优化移到 GC 点之后，中间态指针无映射。
- 本仓覆盖：z02（uintptrescapes 5 形态）近似；**断言窄化节点的 liveness 边界未覆盖** → U7 同族。

### 1.4 JDK-8393613 / JDK-8393461 / JDK-8389610（2025）— ARM32 JNI 包装器解锁陈旧 oop
- 来源：bugs.openjdk.org。机制：**runtime 生成的胶水代码（native 方法包装器）在 GC 搬移对象后仍持有旧地址并解锁/写回**——胶水帧的指针不在任何可扫描位置。
- 迁移到 Go：cgo 桩/asm 包装帧（或 gollvm 生成的转换胶水）中指针跨 GC 后写回旧值。
- 本仓覆盖：a03（cgo 指针跨调用）、x09（asm 栈图）、z06（cgo 栈增长）；**胶水代码自身生成的指针搬移后陈旧未覆盖**（移动 GC 维度）→ U3 同族。

### 1.5 JDK-8298780 / JDK-8298376（2022）— ZGC 解冻 stackChunk 携陈旧 oops；JDK-8392084（2025）— GC 扫描冻结 C2 OSR 帧断言
- 来源：bugs.openjdk.org。机制：**Loom 冻结的栈块从 GC 视图消失，解冻时槽内指针未随并发搬移更新**；以及 GC 扫到冻结 OSR 帧的非法状态。
- 迁移到 Go：coro 挂起 / g 切出的栈在挂起期间不被扫；对象被移动（移动 GC）或提前回收（liveness 误判）→ 恢复后陈旧指针。
- 本仓覆盖：x06（coro 切换穿插 GC，官方非移动语义）；**挂起期间对象搬移/回收的陈旧维度未覆盖** → U4。

### 1.6 JDK-8297940 家族（8 个，2022）— C1→C2 OSR 切换结果错误；JDK-8263870 家族（5 个，2021–22）— OSR 内存指令放置错误
- 来源：bugs.openjdk.org。机制：**OSR 入口处活跃状态从 C1 迁移到 C2 时丢失/错位**（结果错误而非崩溃）；内存指令被放在 OSR 入口之前。
- 迁移到 Go：栈切换入口的半物化状态 + 立即 GC（Go 无 OSR，同构体为 coro 切换与异步抢占恢复）。
- 本仓覆盖：x06（coro）、x13（call 边界穷举）；OSR 式"入口状态迁移"无直接场景，**半物化帧 + 立即 GC 的组合缺口** → U4 同族。

### 1.7 JDK-8337557（2024，Valhalla）— 标量化使字段 load 活跨 safepoint
- 来源：bugs.openjdk.org。机制：**标量化对象被拆成字段后，个别字段 load 因 safepoint 调试信息被错误保活**（保活过度/保活对象语义错）。
- 迁移到 Go：栈对象/RVO 拆解后字段 liveness 与对象整体 liveness 不一致。
- 本仓覆盖：y06（stackObjectRecord 正常流）、y04（RVO）、z01（liveness 缩短）；**标量化字段级保活语义未覆盖** → 并入 U8。

### 1.8 JDK-8385993（2025）— EA 在 reduce allocation merges 误判导致 NPE
- 来源：bugs.openjdk.org。机制：**分支汇合处的分配合并（allocation merge）被逃逸分析错误判定**，对象未堆分配 → 引用悬挂 → NPE。
- 迁移到 Go：`if/else` 两分支各自构造对象、汇合点统一返回/使用；EA 误判不逃逸。
- 本仓覆盖：z08 五形态（闭包/append/装箱/方法值/泛型 `&v`），**phi 合并分配点形态未覆盖** → U8。

### 1.9 JDK-8147157 家族（2015）— 内联 + EA 误编译
- 来源：bugs.openjdk.org。机制：复杂代码中**内联后逃逸分析结果与别名事实不符**（callee 内逃逸路径被漏算）。
- 迁移到 Go：跨内联边界的逃逸合并（callee 逃逸 + caller 不逃逸的混合链）。
- 本仓覆盖：x10（内联链 pcdata）、z08；**内联跨界逃逸合并未显式覆盖** → 并入 U8。

### 1.10 JDK-8251485 家族（2020）— MonitorInfo 跨 safepoint 持 raw oop
- 来源：bugs.openjdk.org。机制：**runtime 元数据（偏向锁 MonitorInfo）在 safepoint 间直接持有 raw oop**，GC 视其为死值。
- 迁移到 Go：无直接对应（Go 锁不携对象引用），标注**不适用**；提示类同于"runtime 侧旁路表"风险（见 U5）。

### 1.11 JDK-8018037 家族（2013）— jni_exit 偏向锁撤销 safepoint 的 naked oop
- 来源：bugs.openjdk.org。机制：**jit 出口路径在偏向锁撤销 safepoint 处暴露未包装 oop**，safepoint 期间 GC 无法保护。
- 迁移到 Go：等价于"调用边界出口/入口处指针未受保护窗口"。
- 本仓覆盖：a03/u02 近似（挂起点持针）；**入口/出口临界指令窗口未覆盖** → U1 同族。

### 1.12 JDK-8271276（2021）— receiver null check 使用错误 JVM state
- 来源：bugs.openjdk.org。机制：**隐式 null check（uncommon trap 触发）的 deopt 状态取错** → 误编译。
- 迁移到 Go：sigpanic 隐式 nil 检查按 PC 查栈图错位、恢复时用错帧状态。
- 本仓覆盖：x08（sigpanic 穿 C 帧）、x13；**nil-check trap 点栈图错位未显式覆盖** → U7 同族。

### 1.13 JDK-8148871（2016）/ JDK-8262134（2021）— deopt 表达式栈深度错误；JDK-8214128（2019）— ARM32 deopt 栈对齐
- 来源：bugs.openjdk.org。机制：**deopt/unpack 时栈深、对齐与编译期记录不符** → 展开后状态错乱。
- 迁移到 Go：panic/recover 展开、traceback 的栈深/对齐一致性。
- 本仓覆盖：u08/a12（panic 帧）、n05（traceback）；视为已覆盖。

---

## 2. .NET（RyuJIT / GCInfo / OSR）

### 2.1 dotnet/runtime#133843（2025，2026-09 closed）— Interlocked.Exchange 后寄存器 GC root 缺失
- 来源：github.com/dotnet/runtime。机制：**fully interruptible 代码中 `Interlocked.Exchange(ref obj, null)` 的返回值仅活于寄存器，GCInfo 到下一指令组边界才报活** → GC 落窗即提前回收（.NET 8.0.30/31 纯托管复现，Dispose 派发处崩溃）。
- 迁移到 Go：`old := atomic.Pointer[T].Swap(&slot, nil)` 后旧指针仅存寄存器/未 spill，紧循环 + 并发 GC 打窗口；swap 语义 = 槽已置空，旧指针只在寄存器。
- 本仓覆盖：a09（无锁链正确性，无 GC 插窗）、z01（KeepAlive/栈对象引用链）、u02/s04（寄存器持针）；**atomic 结果寄存器窗口 + GC 插窗未覆盖** → U1。

### 2.2 dotnet/runtime#138268（2025 open）— ARM64 unpin 对存重排入两条 ref 赋值之间
- 来源：github.com/dotnet/runtime。机制：**调度器把两条 `stp xzr,xzr` unpin 清零合并为一条并排在 `xRef=…` 与 `dRef=…` 之间**；GC 落点处 dRef 新值在未跟踪寄存器、旧值已 kill → GC hole（fully interruptible 范围实证）。
- 迁移到 Go：编译器/后端把槽清零（unpin/KeepAlive 结束/typedmemclr）与相邻指针赋值的顺序重排；GC 落在"第二条赋值前、第一条后"窗口。
- 本仓覆盖：a01（Pinner 生命周期，源码级）、z01；**清零指令与指针写之间的调度重排窗口未覆盖** → U6。

### 2.3 dotnet/runtime#138328（2025 open）— 扫描被 throw 中断的帧时 GCInfo 解码器崩溃
- 来源：github.com/dotnet/runtime。机制：**大方法序言被异常展开中止，GC 扫描该帧时 GCInfo 位流解码越界**（`TGcInfoDecoder::EnumerateLiveSlots` AV）。
- 迁移到 Go：panic 展开中断半初始化帧（序言中 morestack 或部分 alloca 后）+ 立即 GC 扫该帧。
- 本仓覆盖：u08（panic×栈）、s03（展开校验）、w05（复杂 CFG 零化点）；**展开中止的半初始化帧扫描未显式覆盖** → U6 同族（低）。

### 2.4 dotnet/runtime#135427（2025 open）— 地址寿命延长误分类 native local 为 byref
- 来源：github.com/dotnet/runtime。机制：**copy/地址寿命延长优化把本机局部错误分类为 byref** → GC 按引用更新非引用值。
- 迁移到 Go：地址导出（`&v` 存活期延长）与按值副本混用的 liveness 分类；移动 GC 下错分 = 更新了不该更新的值。
- 本仓覆盖：w06（byval 参数取址逃逸）、y04；**寿命延长分类（非逃逸方向）未覆盖** → U3 同族。

### 2.5 dotnet/runtime#136472（2025 closed）— 解释器实例化桩首次调用遗留陈旧 this
- 来源：github.com/dotnet/runtime。机制：**首次经解释器实例化桩（generic stub）调用时 GC 使 callee 的 `this` 陈旧**——桩内指针未上报。
- 迁移到 Go：泛型实例化/itab 派发桩首次调用期间 GC（gollvm 的字典桩/thunk 若为惰性生成）。
- 本仓覆盖：a05（泛型深层形态）、a06（itab churn）、y03（泛型返回槽）；**桩内指针跨 GC 未显式覆盖** → U5 同族（低）。

### 2.6 dotnet/runtime#136411（2025 closed）— adrp 后必须 kill 目标寄存器
- 来源：github.com/dotnet/runtime。机制：**两步地址物化（adrp+add）中间态目标寄存器仍持旧指针位模式**，GC 落两指令之间 → 陈旧值被更新/误扫。
- 迁移到 Go：多指令指针物化窗口（load+扩展、PC 相对地址两条指令之间）被异步抢占；官方 Go 保守扫描容忍位模式，CoreGoLLVM 移动 GC 会更新半物化值。
- 本仓覆盖：s04/u02（持针循环）；**多指令物化中间窗口未覆盖** → U3 同族。

### 2.7 dotnet/runtime#135525（2025 open）— LL/SC CAS 重试标签丢 comparand GC root
- 来源：github.com/dotnet/runtime。机制：**ARM64 LL/SC `CompareExchange` 的重试标签处 comparand 未报活** → CAS 假失败重试路径上 comparand 被回收。
- 迁移到 Go：CAS 重试循环（LL/SC 或软件循环）comparand 仅存寄存器 + 重试窗口被抢占 GC。
- 本仓覆盖：a09（Treiber 栈 CAS 链，无插窗断言）；**重试标签 liveness 未覆盖** → U1 同族。

### 2.8 dotnet/runtime#135523（2025 open）— stp 配对 spill 使槽报活过晚
- 来源：github.com/dotnet/runtime。机制：**宽对存把 spill 临时与 tracked GC 局部配对，槽的 live 起点推迟到整条指令后** → GC hole。
- 迁移到 Go：16B 宽存储覆盖相邻槽（指针槽+普通槽配对）时栈图按单指令粒度错位。
- 本仓覆盖：g02（非指针值被扫）、w01（ABI 边界）；**宽存储的槽粒度错位未覆盖** → U2。

### 2.9 dotnet/runtime#135390 / #135387（2025）— rorx/AVX 饱和转换不 kill 目标寄存器 GC liveness
- 来源：github.com/dotnet/runtime。机制：**内存源/寄存器目标的特殊指令未清除目标寄存器的旧指针 liveness** → GC 把已死旧值当 live 更新（移动 GC 下写回错误值）。
- 迁移到 Go：寄存器复用点 liveness kill 语义——新 ISA 指令（gollvm 后端）遗漏 kill 标注。
- 本仓覆盖：w01/a02（参数边界位模式）；**寄存器 kill 语义矩阵未覆盖** → U3 同族。

### 2.10 dotnet/runtime#133754（2025 closed）— if-conversion 把 init 下沉过 safepoint
- 来源：github.com/dotnet/runtime。机制：**if-conversion 把未跟踪 GC 局部的显式初始化下沉到 safepoint 之后**，GC 扫到未初始化（残留陈旧指针）的已报活槽。
- 迁移到 Go：槽清零/初始化指令被优化移动过 call（GC 点）；扫到前一轮帧复用残留的指针。
- 本仓覆盖：v04/v05/v09（源码级未初始化路径，非优化移动）、z04（LICM 上浮）；**优化移动初始化指令的形态未覆盖** → U6。

### 2.11 dotnet/runtime#134067（2025 closed）— InitBlk 展开的派生地址未报 byref
- 来源：github.com/dotnet/runtime。机制：**批量清零展开中调整后的目标地址（派生指针）未上报**，压缩 GC 搬移后陈旧。
- 迁移到 Go：bulk 操作（memclr/memmove/append）进行中的内部指针；y07 覆盖 typedmemmove 内容但**搬移进行中的派生地址窗口未覆盖** → U3 同族（低）。

### 2.12 dotnet/runtime#131373（2025 closed）— wasm/R2R on-frame locals 未报 pinned → 压缩 GC 后陈旧
- 来源：github.com/dotnet/runtime。机制：**栈上 GC 局部未报 pinned，操作数栈副本在压缩 GC 后陈旧**。
- 迁移到 Go：栈帧内多个副本（slot+寄存器+操作数）只有部分入栈图 → 移动 GC 后副本分化。
- 本仓覆盖：w01（寄存器↔栈边界）、x09；**多副本一致性（移动 GC）未覆盖** → U3 同族。

### 2.13 dotnet/runtime#138484（2025 open）— OSR 方法 16B 存储覆盖相邻局部
- 来源：github.com/dotnet/runtime。机制：**OSR 版本以 16B 宽存储写 Vector3 字段，越界覆盖 Tier0 帧的相邻局部** → 相邻槽（可能是指针槽）被破坏，GC 扫到损坏值。
- 迁移到 Go：栈切换/栈复制/OSR 同构（coro、copystack）后布局错配的宽写覆盖相邻槽。
- 本仓覆盖：s03/u09（栈复制正确性）、w04（超大帧）；**宽写覆盖相邻槽的破坏形态未覆盖** → U2。

### 2.14 dotnet/runtime#137842（2025 closed）— InlineArray 与 offset-0 ref 字段重叠丢 GC 槽
- 来源：github.com/dotnet/runtime。机制：**布局重叠（ref 字段在 offset 0）使元素 1..N-1 丢失 GC 槽** → 跨 gen 时对象被提前回收。
- 迁移到 Go：unsafe 结构体布局重叠/union 形态 + 类型位图只覆盖首字段。
- 本仓覆盖：w03/y08（gcprog/位图）、w10（地址混淆）；**布局重叠丢槽未显式覆盖** → 并入 U5 同族（低）。

### 2.15 dotnet/runtime#137662（2025 open）— 异常 filter 内跨块临时槽不上报
- 来源：github.com/dotnet/runtime。机制：**解释器异常 filter 中跨基本块的临时槽从不向 GC 上报**。
- 迁移到 Go：recover 路径跨块的临时槽 liveness（defer/recover 块间）。
- 本仓覆盖：u08（defer 闭包跨展开持针）、z05（opendefer 记录）；**filter 式跨块临时未显式覆盖** → 低，U6 同族。

### 2.16 dotnet/runtime#83783（2023 closed）— OSR 暴露 struct locals 不够保守
- 来源：github.com/dotnet/runtime。机制：**OSR 对 struct 局部的暴露（保守性）不足** → 入口状态缺失。
- 迁移到 Go：栈切换/入口状态保守化（与 x06 coro 同构）。
- 本仓覆盖：x06、w05；已覆盖。

---

## 3. V8（栈保守扫描，无 stackmap UAF 类）

### 3.1 CVE-2017-5121（crbug 769852）— TheHole 逃逸 FixedDoubleArray（TurboFan EA/标量化）
- 来源：cveawg.mitre.org（"Inappropriate use of JIT optimisation in V8 … Chrome prior to 61.0.3163.100"）+ v8/v8 镜像 `test/mjsunit/regress/regress-crbug-769852.js`。
- 机制：**TurboFan 逃逸分析/标量化错误使 hole 哨兵值从 FixedDoubleArray 逃逸** → 类型混淆 → 任意代码执行。V8 的 JS 栈采用保守扫描（栈上每个字都可能是指针），因此没有 JVM/.NET 式的"栈图条目缺失 UAF"；其缺陷集中在**逃逸分析/标量化误判**与**写屏障缺失**两类。
- 迁移到 Go：标量化/RVO 拆开的对象字段与哨兵值（零值/nil/特殊位模式）混写；GC 扫到半初始化拆解槽。
- 本仓覆盖：y04（RVO 消拷贝）、y06（栈对象）；**哨兵值穿透标量化界面未覆盖** → U8。

### 3.2 架构注
- V8 栈保守扫描 → 栈方向无精确栈图缺陷可迁移；但其 **deopt（frame translation）错误** 类与 x13（穷举注入）同构，已由 x13 覆盖。

---

## 4. WebKit JSC（DFG/FTL，精确栈图）

### 4.1 bug 64387（2011 FIXED）— DFG put_by_id 缓存引用的 structure/prototype 链未告知 GC
- 来源：bugs.webkit.org。机制：**JIT 缓存（内联缓存）持有的元数据对象不在任何 GC 可扫描位置** → 被回收 → 悬挂引用。这类缺陷 = "编译产物持有的指针不入根集"。
- 迁移到 Go：gollvm 惰性生成的缓存表（itab 缓存/typelink 表/方法分派缓存）持指针但漏注册 GC 根 → 元数据被回收。
- 本仓覆盖：a06（itab churn，正确性）、y08（typelinks 构造）；**缓存表漏根注册未覆盖** → U5。

### 4.2 bug 128072（2014 FIXED）— GC 不保活内联进优化代码的 structures
- 来源：bugs.webkit.org。机制：**内联进 DFG/FTL 代码的类型结构只要 globalObject 活着就被复用，GC 却不保活它们**。
- 迁移到 Go：内联方法体引用的类型描述符/元数据在对象自身被回收后的悬挂（gollvm 若内联类型信息）。
- 本仓覆盖：无直接对应 → U5。

### 4.3 bug 119449（2013，仍 NEW）— DFG::clobberize 不在所有分配操作上读写 GCState
- 来源：bugs.webkit.org。机制：**效应建模漏 GC 效应 → CSE/上浮可跨过分配点**（= 允许对象在 GC 点前后重排引用）。
- 迁移到 Go：IR 副作用建模漏 GC 点 → 优化跨 GC 移动引用（z04 的泛化）。
- 本仓覆盖：z04（LICM 守卫内 uintptr）；**GC 效应建模缺口的其他 IR 节点未覆盖** → U6 同族。

### 4.4 bug 108580（2013）— CFGSimplification keepOperandAlive 混淆 liveness 与 availability
- 来源：bugs.webkit.org。机制：**liveness（GC 需要）与 availability（优化需要）混淆** → 前者被后者的简化破坏。
- 迁移到 Go：死代码/CFG 简化误删"对 GC 而言必须保活"的引用（z01 的编译器侧形态）。
- 本仓覆盖：z01（KeepAlive 目标）；**CFG 简化删保活引用未覆盖** → U1 同族（低）。

### 4.5 bug 292875（2025-05 FIXED）— await 后调用局部变量 + GC 段错误
- 来源：bugs.webkit.org。机制：**async 恢复点（await 之后）局部变量 liveness 缺失，GC 回收其指向的对象** → 恢复后段错误。
- 迁移到 Go：挂起恢复点（channel 收/select/coro 恢复）后局部变量的 liveness；x06 覆盖 coro 切换点但**普通挂起点恢复窗口 + 立即 GC 未覆盖** → U4 同族。

### 4.6 bug 140348（2013 FIXED）/ bug 67354（2011）— 局部 JSArray*/ValueProfile 值跨 GC 未标记
- 来源：bugs.webkit.org。机制：C++/编译器侧局部指针跨 GC 调用未入根集（67354 为 DFG ValueProfile 跨 GC 窥视）。
- 迁移到 Go：runtime/C++ 层局部指针跨 GC（cgo 混合、gollvm runtime 胶水）。
- 本仓覆盖：a03/n07 近似；**runtime 层局部未入根未覆盖** → U5 同族（低）。

---

## 5. SpiderMonkey（IonMonkey，精确 safepoint + 栈图）

### 5.1 bug 825966（2012）— JSOP_CASE/JSOP_DEFAULT 目标未标 safepoint
- 来源：bugzilla.mozilla.org。机制：**分支目标（跳转表/switch 目标）处没有 safepoint 条目** → 该 PC 无对应映射，GC 用邻近映射或漏扫。
- 迁移到 Go：间接跳转/跳转表/switch 目标、尾调用边界外的 pcdata 条目缺失 → 该点 GC 用错栈图。
- 本仓覆盖：x10（内联/尾调用 pcdata 边界）、w05（goto CFG）；**跳转表目标条目缺失未显式覆盖** → U7。

### 5.2 bug 905148 / 905091 / 1217645（2013/2015）— OsiPoint 前活寄存器被改/搬移
- 来源：bugzilla.mozilla.org。机制：**寄存器分配器在指令与其 OsiPoint（GC 可能发生点）之间插入 movegroup/修改活寄存器** → 映射与实际寄存器内容不一致。
- 迁移到 Go：safepoint 记录点与实际 GC 触发点之间的指令（spill/搬运）改变寄存器内容。
- 本仓覆盖：s04/u02（寄存器持针循环）、w01；**OsiPoint 紧邻指令窗口未覆盖** → U7 同族。

### 5.3 bug 814997（2012）— safepoint 不应人为延长 vreg 寿命
- 来源：bugzilla.mozilla.org。机制：safepoint 保守延长虚拟寄存器寿命 → 保活过度（泄漏方向，非 UAF）。
- 迁移到 Go：栈图保守性 > 必要 → 对象迟回收。z01 打反向（提前回收），**保活过度无场景**；标注低优先/不迁移。

### 5.4 bug 890414（2013）— safepoint 处 slots/elements 指针断言失败
- 来源：bugzilla.mozilla.org。机制：**safepoint 处 slots/elements 内部指针的映射缺失/错位**。
- 迁移到 Go：内部指针（&arr[i]、切片 data 字段）在 safepoint 的映射。
- 本仓覆盖：u04（内部指针作为唯一引用跨 GC）、n03（interior 字段）；已覆盖。

### 5.5 bug 975959（2014）— GenerationalGC AssertValidObjectPtr（JIT 侧）
- 来源：bugzilla.mozilla.org。机制：分代 GC 下 JIT 代码持非法对象指针（缺写屏障/根）断言。
- 迁移到 Go：写屏障/根集缺漏（n04/u01 已覆盖同族）；已覆盖。

---

## 6. Erlang/OTP（精确 tag 栈，无栈图；缺陷在挂起记录与 off-heap）

### 6.1 erlang/otp#11923（2025 open）— trapping BIF 保存的 live_hf_end 被后续 dirty GC 复用
- 来源：github.com/erlang/otp。机制：**挂起（trapping BIF，Erlang 的 safepoint 同构体）时保存的堆状态指针在后续 GC 后陈旧** → 保活垃圾或状态错乱。挂起是 Erlang 唯一"跨 GC 保存指针"的窗口。
- 迁移到 Go：runtime 保存的挂起状态（netpoll/timer/select 挂起记录）中的指针跨 GC 陈旧；u11/n01 打 timer 堆本身，**挂起记录指针陈旧未覆盖** → U4 同族。

### 6.2 erlang/otp#11522（2025 open）— minor GC 的 sweep_off_heap 与并发模块加载竞争
- 来源：github.com/erlang/otp。机制：**JIT 时代 GC 清扫 off-heap（code/字面量区）与并发加载竞争** → 段错误。
- 迁移到 Go：gollvm 惰性编译/加载与 GC 的竞争（若支持运行时代码加载）；当前无对应机制 → 标注观察项。

### 6.3 架构注
- Erlang 每进程独立精确 GC（tag 位区分指针/立即数），无编译器栈图 → 无 stackmap UAF 类可迁移；其历史缺陷集中在 **NIF/off-heap binary 引用计数** 与 **挂起状态**。对 Go 的迁移价值在 U4（挂起状态指针陈旧）。

---

## 7. 汇总：未覆盖迁移场景（8 条候选）

| # | 场景名（建议） | 形态（一行） | 业界来源 | P 级 |
|---|---|---|---|---|
| U1 | atomic 结果寄存器窗口 | `old := atomic.Pointer[T]{}.Swap(&slot,nil)` / CAS 重试 comparand 后仅存寄存器，紧循环+并发 GC 插窗 → 提前回收 | .NET#133843/#135525、JDK-8018037 | P0 |
| U2 | 宽存储跨槽覆盖 | 16B 宽写（向量/对存）覆盖相邻指针槽或半写窗口被扫 → 槽损坏/GC hole | .NET#138484/#135523 | P1 |
| U3 | 移动 GC 陈旧派生指针 | uintptr 中间量/胶水代码/多副本未入栈图，GC 搬移后继续解引用陈旧值 | JDK-8366490/#8393613、.NET#131373/#136411/#135427 | P0 |
| U4 | 冻结槽跨 GC 陈旧 | coro 挂起/挂起记录/await 恢复点保存的指针在挂起期间对象被移动或提前回收 | JDK-8298780/#8392084、WebKit#292875、Erlang#11923 | P1 |
| U5 | 元数据缓存漏 GC 根 | itab/typelink/分派缓存表持指针未注册根 → 元数据被回收后悬挂 | WebKit#64387/#128072、.NET#136472 | P1 |
| U6 | 初始化指令移动跨 GC 点 | 槽清零/初始化被优化（下沉/if-conversion）移到 GC 点之后 → 扫到陈旧指针 | .NET#133754/#138268、WebKit#119449 | P1 |
| U7 | 栈图条目缺失点 | 跳转表目标/向量打包 rawptr/序言半途等 PC 无栈图 → GC 用错映射 | SM#825966、JDK-8376189/#8271276 | P1 |
| U8 | EA 分配合并/哨兵穿透 | 分支汇合分配合并被误判不逃逸；哨兵值穿透标量化界面 | JDK-8385993/#8147157、V8 CVE-2017-5121 | P2 |

### 已覆盖对照（供复核）

- JDK-8297940（OSR 切换）、JDK-8263870（OSR 内存放置）→ x06/x13；JDK-8337557（标量化字段活跨 safepoint）→ y04/y06；JDK-8148871/8214128（deopt 栈深/对齐）→ u08/a12/n05；SM#814997（保活过度）→ 反向不迁移；SM#890414（内部指针映射）→ u04/n03；SM#975959（分代写屏障）→ n04/u01；WebKit#108580（liveness/availability）→ z01/x13 近似；.NET#83783（OSR 保守暴露）→ x06/w05。

## 8. 检索证据备注

- JIRA 查询：`text ~ "wrong oop map"`、`summary ~ safepoint`、`summary ~ "escape analysis"`、`summary ~ OSR`、`summary ~ "raw oop"/"stale oop"/"naked oop"`（bugs.openjdk.org/rest/api/2/search）。
- GitHub 查询：`repo:dotnet/runtime GCInfo`、`"GC hole"`、`OSR in:title`、`repo:erlang/otp garbage/gc`。
- Bugzilla：bugzilla.mozilla.org（Core/JavaScript Engine，safepoint/OsiPoint）、bugs.webkit.org（JavaScriptCore，DFG/use-after-free/garbage collection）。
- V8：v8/v8 镜像回归测试 `regress-crbug-769852.js` + cveawg.mitre.org CVE 记录；issues.chromium.org 不可达，V8 侧结论以其架构（保守栈扫描）为准。
- 全部条目 ID 与标题均经对应 tracker 实时查询核实（2026-12-05）。
