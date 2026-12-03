# stress 层 ABI / 架构 / 跨平台 覆盖审计

日期：2026-12-03
范围：`stress/*/` 共 89 个场景（s01–s06 / n01–n12 / u01–u12 / x01–x14 / g01–g06 / y01–y10 / z01–z09 / w01–w12 / v01–v10）。
方法：通读 `stress/README.md` 场景清单，抽查 w01 / x09 / n07 / u06 / g02 源码，并对全部场景做关键词 grep（float / variadic / build tag / GOARCH / GOOS / unsafe 布局 / 大小端 / 汇编 / 原子 / cgo 签名 / run.sh 基础设施）。

记号：✅ 已有场景覆盖；🟡 部分覆盖（附带说明）；❌ 无覆盖。

## 一、覆盖表

### 1. 参数传递

| 形态 | 状态 | 覆盖场景与说明 |
|---|---|---|
| 寄存器参数数量边界（amd64 6 / arm64 8） | ✅ | w01：3–10 个 `*node` 参数独立 noinline 函数，`intArgRegs()` 按 GOARCH 自适应（amd64=6 / arm64=8 / 其余保守 8），覆盖"刚满/刚溢出"两侧 |
| 浮点参数 | ❌ | 无任何场景把 float64/float32/complex128 作为**主测对象**传递。y09 `manyArgsUse` 末尾混了 `f1,f2 float64`（仅值相等校验，覆盖溢出到栈后的浮点参数），未覆盖浮点寄存器（amd64 XMM0–14 / arm64 V0–7）边界、float 与 int/ptr 混排抢占整数寄存器时的分配 |
| 混合 int/float/pointer 参数 | 🟡 | y09 `manyArgsUse`：12 指针 + int/string/slice/iface/float×2 混合（主目标是"8+ 指针溢出栈传参区"，float 只是乘客）。无"float 挤占/被挤占寄存器"的专项 |
| 聚合参数拆分进寄存器（字段级） | ✅ | w01 `mixAgg`（struct{a,b *node; x,y int64}）、`ptrStrAgg`（[3]*node + string 2-word）；x01 嵌套数组 FCA（[2]*T、[2][2]*T、8 泛型实例化） |
| 聚合超寄存器栈传（>N 寄存器） | ✅ | w01 3–10 指针参数矩阵（>6/8 即栈传）；x01 混合 byval |
| 大 byval（>128B 走栈） | ✅ | w01 `Big` 232B；w02 264B defer byval；x01 >128B 混合；v10 264B receiver |
| 变参（variadic） | 🟡 | 仅 `failf(...)` 被 fmt 消费（非测试对象）；z03 有 reflect.MakeFunc variadic 变体（回调收打包 slice）。**普通 Go 函数变参的直接 ABI 形态（变参切片打包、指针变参跨 GC、尾参寄存器传递）无** |
| 方法 receiver 参数 | ✅ | w01 `(Big)ReceiverSum`（大值 receiver 占寄存器/栈）；v10 264B 值 receiver 方法值；w06 值 receiver 变体 |
| cgo 参数 | 🟡 | n07 / x07 / x08 / z06 的 `//export` 回调参数**全部是 C.int32_t/int64_t 标量**；Go→C 侧也是标量+`&outcalls`（C 侧 int64 指针）。**无 Go 指针参数跨 C 边界、无 cgo struct byval、无大结构返回值跨 C** |

### 2. 返回值

| 形态 | 状态 | 覆盖场景与说明 |
|---|---|---|
| 寄存器返回（标量/指针） | ✅ | w01 `retMixed`、`retBig` 第二返回值 |
| 多返回值混合（寄存器+goret） | ✅ | w01 `(int64,*node,[2]*node,int64)`、`(Big,int64)`；y02 多槽并置；g05 分字段逐步写入 |
| 聚合返回值字段级进寄存器 | 🟡 | w01 返回 `[2]*node`（2-word 聚合进寄存器）；x01 goret 混排。**纯标量聚合返回（struct{a,b int64} 双字拆 AX/BX、struct{f float64; i int} 跨类寄存器）无专项** |
| goret 栈槽（隐藏结果指针） | ✅ | g01–g05（issue2 根因族）、y01–y03、v01–v03、w01 `retBig`、x01 |
| 大结构 RVO / 消拷贝 | ✅ | x03（命名返回+defer+RVO）、y04（内联消拷贝直接构造调用方槽 + 返回值字段地址逃逸） |
| 返回值地址逃逸 | ✅ | y04（&ret.p → 接口/chan）、g04（逃逸结果 heapaddr） |
| 返回错误路径零值 | ✅ | y02（错误路径提前 return 时其他结果槽未初始化窗口）；v02（从未写入的命名结果零值路径） |
| 浮点返回值 | ❌ | 无 float64/float32/complex128 返回值场景（含浮点 goret 聚合返回） |

### 3. 寄存器分配

| 形态 | 状态 | 覆盖场景与说明 |
|---|---|---|
| spill/reload 风暴 | 🟡 | g02 `checkRec` 每帧 4 个 int64 槽迫使 spill（服务 adjustpointers 目标）；s03 每层 32 指针槽。**无专门把寄存器分配器压到 spill 边界的场景（大量同时活值 + 高频 call 交错）** |
| 长生命周期寄存器变量 | ✅ | u02（三种持针形态在极少调用循环里被栈扫描——寄存器指针）、s04（无调用紧循环+unsafe 寄存器往返） |
| 寄存器压力（大量同时活值） | ❌ | 无 20+ 同时活值变量跨 GC/调用的压力场景；无 spill 槽被 GC 扫描的密集矩阵（g02 的 4 槽只是陪衬） |
| 浮点寄存器 | ❌ | 无 float 局部在寄存器中跨 call/GC 存活、XMM/V 寄存器 spill/reload、float 寄存器压力场景 |
| 调用约定 wrapper（ABI0/ABIInternal） | 🟡 | x09：严格 ABI0 汇编帧 ↔ Go 调用（amd64）。**ABIInternal 侧 wrapper（//go:registerparams、ABI0→ABIInternal 跳转桩、reflect 桩之外的内部 ABI 边界）无专项**；z03 覆盖 reflect MakeFunc RegArgs |
| tail call | ✅ | x10（musttail 候选：wrapper 链/method expr/interface 派发 last-call pcdata）、y05（尾调用链穿透大返回值） |
| 方法值 wrapper（-fm thunk） | ✅ | x10、v10（264B 值 receiver 方法值构造后 GC 再调用）、y05、z02（uintptrescapes method_value 形态） |

### 4. 栈

| 形态 | 状态 | 覆盖场景与说明 |
|---|---|---|
| 帧布局（参数区/局部区/返回槽） | ✅ | y09（a10 落在栈传参区并取址导出，args 区边界）；g/y/v 族打返回槽；x09 汇编帧 FP 布局 |
| 栈对齐（8/16 字节） | ❌ | 无任何对齐断言（无 `&0x7`/`&0xF`/Alignof 检查、无 16 字节对齐敏感类型取址验证） |
| 栈探针（stack probe） | ❌ | 无专项；w04 8MB 帧间接经过 morestack/大帧路径但未断言探针行为（Go 为 >probe 阈值帧插 probe 指令，gollvm 对应路径未验证） |
| 帧指针 | 🟡 | 仅 x09 汇编帧的 FP 相对寻址（amd64）。**Go 侧帧指针（arm64 强制 FP、amd64 RBP 回溯）无**——n05 的 pprof/trace 回溯间接用到但非断言目标 |
| SP/FP 相对寻址 | 🟡 | x09（amd64 汇编）✅；Go 侧寻址由编译器内部决定，无直接测试手段，可接受 |
| 栈上聚合字段寻址（嵌套） | ✅ | x02（局部数组+非常量下标+取址跨 noinline call）、x01（嵌套数组 FCA）、v06 |
| 栈对象偏移 / stackmap | ✅ | y06（stackObjectRecord 正常流）、z01（KeepAlive 栈对象）、x09（asm args/results bitmap） |
| 超大帧 | ✅ | w04 8MB 帧（64×128KB 拼帧、稀疏指针）；s03 64KB 帧 |
| 多帧混合 | ✅ | g05（深帧复用+结果写入窗口）、y10（三形态混合终验）、x13（12 shape × 21 点穷举） |

### 5. 架构差异

| 形态 | 状态 | 覆盖场景与说明 |
|---|---|---|
| amd64 vs arm64 参数寄存器数 | ✅ | w01 自适应（amd64=6 / arm64=8，preflight 断言 fN 覆盖溢出边界） |
| arm64 其余 ABI（帧指针强制、FP/LR、V 寄存器、汇编） | ❌ | x09 是 amd64-only（`//go:build amd64`）；全 stress 层无 arm64 汇编、无 arm64 调用约定专项。issue1 本身是 arm64-only 布局差异，但 g02 依赖 arm64 机器运行而非 arm64 形态设计 |
| 大小端 | 🟡 | n09（LittleEndian 编码 WAL）、n12（BigEndian 读 PNG 头）——固定字节序的协议处理。**无 GOARCH 字节序分支（`unsafe` 读机器序、大小端布局差异断言）** |
| 32 位（GOARCH=386/arm） | ❌ | 完全无：无 386/arm 构建标签、无指针 4 字节布局、无 64 位值拆双字传参、无 32 位栈传参 ABI（386 无寄存器 ABI）、无 32 位未对齐 uint64 原子 |
| GOARCH 相关构建标签 | 🟡 | 仅 x09 `asm_amd64.s` 一个 build tag 文件 |
| unsafe.Sizeof/Offsetof 依赖 | 🟡 | w10 用 Offsetof 做字段地址算术（wb 地址判定）、y08 间接依赖 layout（reflect 构造 gcdata）、z04 unsafe 算术。**无显式布局断言矩阵（Sizeof/Offsetof 跨架构期望值表）** |
| 对齐（字段/栈/原子） | ❌ | 无显式对齐断言；atomic 广泛使用但都是 typed API（编译器保证对齐），无 32 位下未对齐 uint64 风险场景 |
| float64 双字 | 🟡 | z07 帧含 [64]float64、complex128（栈槽，验证 zero 不误杀）；无浮点参数/返回值双字传递、无 32 位下 8 字节对齐栈槽 |
| 原子指令 64 位对齐 | 🟡 | 89 场景普遍使用 atomic.*（typed）。386/arm 下第一字段 uint64 未对齐的经典 bug 形态无场景 |

### 6. 平台

| 形态 | 状态 | 覆盖场景与说明 |
|---|---|---|
| linux | ✅ | 主要跑批平台（n01 /proc/self/fd 计数 linux-only） |
| windows | 🟡 | n06 显式 skip、u06 用 reflect 兼容 Windows syscall 签名（运行时跳过 rawCall）——**无 Windows 专项场景（信号语义、栈行为、cgo Win64 调用约定）** |
| darwin | ❌ | 无任何 darwin 特判/专项（u06 的 rwTraps 含 darwin 号但无运行验证） |
| 信号 | ✅ | n06（SIGQUIT/exec）、x08（sigaltstack/gsignal/sigpanic 跨 C 帧） |
| 文件/socket | ✅ | u06（pipe/文件/fd 复用）、n01（loopback TCP）、n11（TLS/连接池） |
| cgo 跨平台 | 🟡 | 仅本机 C 工具链（SysV amd64）；Win64/arm64 cgo 调用约定无 |
| asm 跨平台 | ❌ | 仅 x09 amd64 汇编；无 arm64 .s（含 FP/LR、帧指针） |
| endian 字节序处理 | 🟡 | n09/n12 固定字节序编解码存在；机器字节序敏感路径无 |

### 7. 交叉编译 / 构建

| 形态 | 状态 | 覆盖场景与说明 |
|---|---|---|
| GOOS/GOARCH 组合交叉编译 | ❌ | run.sh 无交叉编译目标；BUILD_ONLY 只做本机编译检查。GOARCH=386/arm/arm64 的编译+运行验证完全缺失 |
| cgo 关闭（CGO_ENABLED=0） | ❌ | 无 no-cgo 构建验证 profile；n07/x07/x08/z06 标 requires:[cgo] 被跳过但无显式"cgo 关闭下其余 85 场景编译通过"的矩阵 |
| purego 路径 | ❌ | 无 purego 构建标签场景（stdlib 的 crypto 等 purego fallback 未被 stress 层构建过） |

## 二、缺口候选清单（按优先级）

### G1. arm64 汇编帧 stackmap（x09 的 arm64 镜像）— P0，arm64 特定
- **形态**：`x09b_asm_arm64_stackmap`——手写 `asm_arm64.s`（FP/LR 帧布局、V 寄存器、ABI0 args/results bitmap），镜像 x09 的四种形状（指针参数跨 Go 调用 / 结果指针跨 helperSink / 循环内反复 CALL / 5 符号有界递归链），对照纯 Go 校验和。
- **暴露机制**：issue1 正是 arm64-only 布局差异（g02 场景自身不区分架构设计，靠 arm64 机器偶现）。arm64 强制帧指针、参数寄存器 8 个、汇编帧的 GO_ARGS bitmap 与 amd64 完全不同——gollvm 后端对 arm64 汇编帧 stackmap 的生成（GoAsmFuncStackMap arm64 侧）至今零覆盖。
- **依赖**：需要 arm64 汇编 + arm64 机器（或 qemu）。

### G2. 浮点 ABI 矩阵（参数/返回值/寄存器保活）— P0，amd64/arm64 双架构
- **形态**：`w13_fp_abi_matrix`——float64 参数 1–16 个边界（amd64 XMM0–14 溢出到栈 / arm64 V0–7 溢出）、float+int+ptr 混排（浮点寄存器与整数寄存器独立配额交叉）、float64 返回值、struct{float64,float64} 聚合返回（V/XMM 双字拆）、float 聚合参数拆分、callee 内 GC 后浮点参数/返回值精确位模式校验；另加"float64 局部仅寄存器存活跨 runtime.GC（无可寻址栈槽）"形态。
- **暴露机制**：gollvm 对浮点参数的寄存器分配/溢出栈槽、GC 对浮点寄存器类（非指针）的忽略路径、混合排布下整数指针参数被挤到栈传参区（栈图覆盖）均无验证。y09 的 f1/f2 是顺带校验，不构成边界。
- **依赖**：无（纯 Go，amd64/arm64 各自跑）。

### G3. cgo 指针/struct 参数跨边界 — P0，双架构
- **形态**：`n13_cgo_ptr_byval`——① `//export` 回调接收 Go 指针参数（C 侧把它存全局、回调内 GC、C 侧再触发第二次回调经该指针读字段）；② C→Go 传 C struct byval（含指针成员）→ Go 侧字段校验；③ Go→C 大 struct 按值传递（C 侧 memcmp）；④ Go 侧返回大 struct 给 C。
- **暴露机制**：现有 4 个 cgo 场景参数全是标量——cgo 指针参数要求 gollvm 在 cgo 桩（asmcgocall/x_cgo 边界帧）上标记指针；struct byval 涉及 C ABI 与 Go ABI 的布局/寄存器映射。跨边界指针漏标 = 回调内 GC 直接回收（可精确复现 canary 失配）。
- **依赖**：cgo（标 requires:[cgo]）；Win64/SysV 差异可后续加。

### G4. 32 位架构专项（GOARCH=386/arm）— P1，386/arm 特定
- **形态**：`a01_goarch_386_arm`——32 位下运行的关键差异断言：① 8+ 指针参数全部栈传（386 无寄存器 ABI，w01 的自适应矩阵在 386 上的形态验证）；② uint64/int64 参数拆双字传递与返回（奇偶对齐）；③ 结构体首字段 uint64 在 32 位下未 8 字节对齐时的 atomic.AddUint64（经典对齐 bug 形态）；④ unsafe.Sizeof(uintptr)==4 断言矩阵（含 Sizeof/Offsetof 跨架构期望值表）；⑤ 深递归+GC 在 32 位栈布局下（halfword 槽）扫描。
- **暴露机制**：gollvm 对 32 位 target 的指针宽度、对齐、栈槽布局是高风险区；当前 89 场景默认 64 位假设（指针 8 字节、6/8 寄存器）。
- **依赖**：386/arm 交叉编译 + 运行环境（或 qemu-user）。

### G5. 普通函数变参 ABI — P1，双架构
- **形态**：`w14_variadic_slices`——`func f(fix *node, rest ...*node)` 变参指针跨 callee 内 GC 逐项校验；变参数量跨越寄存器边界（amd64：1 个定参+5/6/7 个变参使尾部进/出寄存器）；变参切片打包后的 [N]*T 切片头存活；变参与固定参数混合；嵌套转发 `fwd(rest...)`。
- **暴露机制**：寄存器 ABI 下变参把尾部参数打包为切片，切片头+定参进寄存器、元素数组可能栈传——gollvm 对该打包布局及 GC 对变参切片头的扫描无验证；z03 只覆盖反射路径。
- **依赖**：无。

### G6. 栈对齐 / 栈探针 / Go 侧帧指针 — P1，双架构
- **形态**：`a02_stack_align_probe`——① 对齐断言：大帧内取 [16]byte/[8]uint64 地址断言 16 字节对齐、SP 敏感类型（[8]byte、float64）取址 % 8 == 0；② 帧大小跨越探针阈值（Go 对大帧插 stack probe）：1KB/4KB/8KB 帧内写越界哨兵；③ 回溯断言：panic 的 `debug.Stack()` 在 arm64（强制 FP）与 amd64 上回溯深递归帧数与每帧符号正确（帧指针规则间接验证）。
- **暴露机制**：gollvm 帧布局对齐若错（SP 16 字节约定破坏），内嵌 asm/syscall/某些 stdlib 会 misaligned fault；探针缺失在 w04 8MB 帧上可能撞 guard page 而非 morestack。
- **依赖**：无（③ 依赖运行时回溯，amd64 需验证 gollvm 是否启用帧指针）。

### G7. 寄存器压力 + spill 风暴专项 — P1，双架构
- **形态**：`a03_reg_pressure`——单个 noinline 函数内 24–32 个同时活值的指针/标量混合变量（每轮交错 GC），迫使寄存器分配器大量 spill 到栈槽；spill 槽含指针跨 GC 逐一校验；配合 4/8 浮点变量混排（浮点+整数双寄存器文件同时压满）；不同 live-range 拓扑（交叉/嵌套/相邻）。
- **暴露机制**：gollvm 的栈槽分配/指针 spill 槽位图在高压力下最易出错（spill 槽漏标、槽位重叠、float spill 槽被当指针扫）。现有场景活值最多 12 个（y09 参数）且无压力设计。
- **依赖**：无。

### G8. 交叉编译矩阵 + cgo 关闭/purego 构建验证（基础设施）— P1
- **形态**：run.sh 增加 `CROSS="linux/amd64,linux/arm64,linux/386,windows/amd64,darwin/arm64"` 的 BUILD_ONLY 编译检查；`CGO_ENABLED=0` 下全 85 个非 cgo 场景编译+固定轮跑批；新增 purego 构建标签冒烟场景（验证纯 Go fallback 路径可编译运行）。
- **暴露机制**：gollvm 对交叉编译 target 的代码生成问题（指令集、调用约定、linkname 差异）在 CI 完全看不到；cgo 关闭路径（无 libc 的 syscall 编号、linkname 缺失）可能编译失败而无人知晓。这是前 7 条中 32 位/arm64 场景能跑起来的前提。
- **依赖**：交叉编译工具链（gollvm 各 target 支持度本身也是被测对象）。

### G9. 大小端/布局断言矩阵（并入 G4 或独立）— P2
- **形态**：`a04_layout_assert`——unsafe.Sizeof/Offsetof/Alignof 断言表（指针 8/4、string 16/8、interface 16/8、struct 填充规则、[0]byte 尾部字段对齐）；机器字节序检测（`*(*uint16)(unsafe.Pointer(&[2]byte{1,0}))==1`）驱动双字节序编解码路径。
- **暴露机制**：gollvm 若把 struct 布局/对齐按 C 规则生成（gollvm 历史坑），Sizeof/Offsetof 依赖场景（w10/y08 已间接依赖）会静默错位。

## 三、结论摘要

89 个场景的 ABI/架构覆盖集中于 **amd64 整数参数/返回槽/栈收缩** 一族（w01/y09/g/y/v 族 + x09 asm），且有很强的"按 GOARCH 自适应"意识（w01）。系统性空白集中在四条线：

1. **浮点 ABI 全线缺失**（参数/返回值/寄存器保活/聚合拆分，G2）；
2. **arm64 形态缺失**（汇编 stackmap、帧指针、V 寄存器，G1——与 issue1 的 arm64-only 特性直接相关）；
3. **跨边界形态单一**（cgo 全是标量参数，G3；变参无直接形态，G5）；
4. **构建/运行基础设施无多架构**（32 位完全无覆盖、无交叉编译矩阵、无 no-cgo/purego 验证，G4/G8）。

另有中等缺口：栈对齐/探针/帧指针断言（G6）、寄存器压力专项（G7）、布局/字节序断言（G9）。
