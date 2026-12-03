# stress 层前端/类型系统/代码生成形态覆盖审计

- 日期：2026-12-03
- 范围：`stress/*/` 89 个场景（g/n/s/u/v/w/x/y/z 系列），仅统计 main.go 中的语言形态，不含 `cases/` 19 维层
- 方法：通读 `stress/README.md` 场景清单；对 89 个 `main.go` 做关键词/模式穷举 grep（泛型、接口、方法值、闭包、defer/panic、goto/select、转换、const/init、//go: 指令、unsafe 等 12 组）；抽查 y03 / v10 / x13 / z02 / u02 / n08 / x06 / z05 / u04 / y08 等主要场景的代码段
- 判定约定：✓ 有专门或充分覆盖；◐ 零星出现/部分覆盖（不足以构成该形态的 stress）；✗ 完全缺失
- stress 层定位提醒：89 个场景全部围绕"GC 注入 × 栈图/逃逸/零化/RVO/FCA/写屏障"的运行时正确性（L17/L18/L05 为主），语言形态覆盖率与 `cases/` 层互补——本表只评 stress 层内是否有该形态**处于 GC 注入压力下**，不评语义正确性是否被 cases 层覆盖

## 一、覆盖总览表

### 1. 泛型

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| 类型参数约束（接口） | ✓ | y03 `fillable[T any]`（F-bounded 约束接口）、x13 `genPtr`、n08 生成代码 | y03 是 stress 层泛型最深点 |
| 近似约束 `~T` | ◐ | 仅 x13 `interface{ ~*mnode }`（1 处） | 无 `~[]byte`/`~string` 等方法集近似；无近似+方法组合约束 |
| 联合约束（`A\|B`） | ✗ | — | 全部 89 个 main.go 无 `\|` 约束 |
| `comparable` 约束 | ✗ | — | 无 |
| 方法集泛型（泛型接口） | ✓ | y03 `getterIface[T any] interface{ Get() T }` | 经 itab 字典路径派发 |
| 泛型方法（方法带独立类型参数） | ✗ | — | y03 `Box[T].Get()` 无独立类型参数；`func (b *Box[T]) Map[U any](...)` 形态全缺 |
| 泛型闭包（闭包捕获类型参数值） | ✗ | — | 7 个泛型场景（y03/x01/x13/w06/z08/y10/n08）的泛型函数内均无闭包 |
| 泛型内联 | ◐ | w06 `addr[T any]`（小函数）、y03 noinline 对照 | 无"泛型函数内联后 + 调用方槽注入 GC"的专门形态 |
| 字典/shape 实例化 | ✓ | y03「直接/itab 字典/泛型局部三路」、x01 8 种实例化 | 单态化+字典双路径有专门打点 |
| 泛型与接口/断言 | ◐ | z08 `returnLocal[T]` + `chan interface{}`、y10 | 类型参数值断言 `v.(T)`、对类型参数的 type switch 全缺 |
| 泛型递归类型 | ✗ | — | 无 `type Tree[T] struct{ Children []Tree[T] }` |
| 泛型 slice/map/chan | ◐ | x01 `Box[[]*payload]`、`Box[any]`、`Box[[2]*payload]` | 仅 slice/数组/any 实参；泛型类型内 `chan T`/`map[string]T` 字段、泛型 map/chan 操作全缺 |
| 泛型方法与指针接收者 | ✗ | — | y03/w06 均值接收者或函数 |
| 跨包泛型 | ✗ | — | 约定单包 `package main`，无法覆盖（见 G9） |

### 2. 接口

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| 嵌入（多重/歧义） | ✗ | — | 无任何接口嵌入另一接口 |
| 方法提升（多层嵌入） | ✗ | — | struct 无匿名字段；接口无嵌入 |
| 空接口 | ✓ | 全部场景（`failf(...interface{})`、缓存、z08 `chan interface{}`） | 密度极高 |
| 接口转换矩阵 | ◐ | 具体→接口装箱广泛（s01/s06/y05/u02）；接口→接口转换 ✗ | 空↔非空、非空↔非空重叠方法集、`. (er)` 断言未见 |
| 类型断言快/慢路径 | ◐ | n01/n02/n03/n12 `.(*T)` 与 comma-ok | 无"接口值上断言"（慢路径）、无断言失败分支 stress |
| type switch | ◐ | n12、u03（各 2-3 处，incidental） | 无专门 type switch + GC 场景 |
| 接口作为 map key | ✗ | — | 无（含泛型接口 key） |
| 接口与闭包 | ✓ | g01 `writerFn func(...)`（func 类型带方法进接口）、z02 iface_method | |
| itab 缓存 | ✗ | — | 无多类型 itab churn/回收；y05/u02 仅 3 实现热切换 |

### 3. 方法

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| 值/指针接收者方法集 | ✓ | y05（264B 值 receiver 拷贝 + 指针 receiver）、u02 | |
| 方法值（-fm） | ✓ | v10 `pmv := pobj.psum`、u02 bump、z02 method_value | |
| 方法表达式 | ✓ | v10 `bigRecv.sum(obj)` + `sumExtra(obj,7,gcAndReturnNode(...))`、z02 `(*upTarget).consume(...)` | v10 覆盖参数半写窗口 |
| 嵌入方法调用链 | ✗ | — | 随嵌入缺失 |
| 泛型方法 | ◐ | y03 `Box[T].Get()`（值接收者） | 见泛型行 |
| receiver 逃逸 | ✓ | w06（值接收者取址逃逸七变体）、v10 方法值捕获 receiver、u02 | |

### 4. 闭包

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| 按值/按引用捕获 | ✓ | v10 单/多捕获、x13 closure_capture、u02 闭包链 | |
| 捕获循环变量 | ✗ | — | 所有 `go func` 均显式传参（g01/g02/.../w07）；1.22 每迭代新变量语义的捕获压力也缺（见 G8） |
| 闭包逃逸/栈分配 | ✓ | z08 五形态、y06 stackobj + defer 闭包取址、x05 | |
| 递归闭包 | ✓ | s03 `var rec func(int,*node); rec = func(...){...rec...}` | |
| 闭包内 defer/panic | ◐ | u08（defer 闭包跨展开持指针）、z05 | 闭包内 panic+recover 链未见 |
| 方法值闭包 | ✓ | v10/u02/z02 | |

### 5. defer / panic / recover

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| open-coded defer | ✓ | z05（递归 3/5/8 简单 defer + panic/recover 三层链） | |
| 循环 defer | ✓ | y09 B2 变体（循环内 defer 堆 _defer 记录参数区） | |
| goto 跨 defer | ◐ | w05（goto 复杂 CFG，函数含 defer） | goto 与 deferreturn 交错见 w05 但非其主测点 |
| 嵌套 defer | ✓ | w02（深度 200-600 递归 × 大拷贝 defer） | |
| defer 参数求值时机 | ✓ | y09 形态 B（求值/执行间 2×GC 窗口） | |
| panic(nil)（1.21 语义） | ✗ | — | 无；`*runtime.PanicNilError` 符号链接路径未测 |
| recover 返回类型断言 | ◐ | z05/w08/x03 等 recover 后判 nil | recover 后 `.(error)`/`.(*T)`/PanicNilError 断言矩阵无专门形态 |
| panic 值大结构/指针 | ✓ | z05（大 struct+指针 payload）、u08、x05 | |

### 6. 控制流

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| goto 回边/不可约 | ✓ | w05_goto_cfg_zero_point（标签处 GC、不可约区域、zero-point） | |
| switch 表达式 | ✓ | s05 生成 1024 分支 dispatch、v07、n06/n12 等 | |
| switch 无表达式 | ✓ | n06/n09/n10/s01/s05/u03/u11/u12（10+ 处） | |
| switch fallthrough | ✓ | v07 32-case fallthrough 链、w05 | |
| type switch | ◐ | n12、u03 | 见接口行 |
| select 巨型 | ✓ | w12 512 路静态 select | |
| select 零通道/默认分支 | ◐ | 大量 default:（60+ 场景）；`select{}` 空 select ✗ | w08 置 nil 排空接近但非空 select |
| label 嵌套 | ◐ | w07 `break sleepLoop` | 无 continue label/嵌套 label 矩阵 |

### 7. 转换

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| string↔[]byte 复制 | ◐ | n11 `string(b)`、n12、s01 等（incidental） | 无"转换点注入 GC + 结果校验"专门形态 |
| string↔[]byte 零拷贝 | ✓ | u04（单表达式 unsafe.Pointer 视图 + 丢弃原持有者 + canary 三路径） | 反向 []byte→string 零拷贝（StringData+Slice 重建）部分覆盖 |
| []byte↔[]rune | ✗ | — | |
| 接口↔具体 | ✓ | 广泛 | 接口→接口见 §2 |
| unsafe.SliceData / unsafe.String / unsafe.NewSlice | ✗ | — | u04 仅用 `unsafe.StringData` + `unsafe.Slice` + `unsafe.Add`；三个构造函数（String/SliceData/NewSlice）全缺 |
| 数值转换 | ✓ | 广泛（uint64/int64 互转、位运算） | |

### 8. 常量 / 初始化

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| 常量表达式折叠 | ◐ | n08 生成 `C%03d = i*3+seed%7` 常量 | 无 1<<63 边界、无类型常量溢出、const 数组长度折叠形态 |
| iota | ✓ | n03/n12/s01/u02/u06/u11/u12/w06/x13/z02（10 场景） | 均为小型计数链 |
| 包级变量初始化依赖 | ◐ | 全部场景 var 块 | 依赖链浅、单文件；`var X = f()` 交叉引用链无专门 stress |
| init 多文件顺序 | ✗ | — | 仅 u05 一个 `func init()`；z09 三个 init 单文件（测栈增长非顺序） |
| blank import | ✗ | — | |
| var 引用函数调用 | ✓ | 广泛（`var global = make/...`） | |

### 9. 内联 / 优化

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| 内联预算边界 | ◐ | v08（6 个可内联函数 `-m` 验证 + noinline 对照） | 非"预算 ± 边界"本身；x10 内联 wrapper 链 |
| 内联 + 逃逸 | ✓ | z08 五形态（含闭包捕获逃逸、方法值捕获） | |
| 内联 + 闭包 | ◐ | v08 链式+中间 GC、x10 | |
| 内联 + defer | ✓ | x10（last-call/deferreturn pcdata 区间）、y04 | |
| RVO/复制消除 | ✓ | x03、y04、x13 namedret_rvo | |
| 死代码消除 | ✗ | — | |
| 边界检查消除（BCE） | ✗ | — | |
| 常量传播 | ✗ | — | |
| loop-invariant（LICM） | ✓ | z04（守卫内 unsafe 算术 × LICM，go#82865/#83420 复刻） | |
| devirtualization | ✗ | — | |
| 写屏障消除 | ✓ | w10（8 路径地址判定） | |

### 10. 语法边角

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| 变参 | ✓ | `failf(...interface{})` 全场景 + z03 variadic MakeFunc + `append(..., x...)` 展开 | |
| 多返回值 | ✓ | 广泛（y02/v01/w01 专门形态） | |
| 命名返回 | ✓ | w01/x03/x10/x13/n09 | |
| 空返回（裸 return） | ✓ | 广泛 | |
| 类型别名 | ✗ | — | `type X = Y` 零覆盖 |
| 定义类型 | ✓ | 广泛（`type node struct` 等） | |
| 指针接收者 nil 检查 | ✓ | u02（3 实现 + method value 的 nil receiver failf）、y05 | |
| 复合字面量 | ✓ | 广泛 | |
| 嵌套结构体 | ✓ | x01/w03/y08 | |
| 嵌入字段地址 | ✗ | — | n03 是命名字段内部指针（`&base.pad[1]`）；匿名字段 `&s.embedded.field` 零覆盖 |
| slice 三索引 `a[lo:hi:max]` | ✗ | — | |
| append 语义 | ✓ | 广泛；y07 append 扩容 + GC 专门 | |
| range 语义 | ✓ | 广泛 | range-over-int（1.22）✗；range-over-func 直接形态 ✗（x06 经 iter.Pull 间接） |

### 11. 特殊指令

| 指令 | 状态 | 证据场景 |
|---|---|---|
| `//go:noinline` | ✓ | 587 处，全部场景 |
| `//go:uintptrescapes` | ✓ | z02（direct/method_value/method_expr/func_value/iface_method 5 形态矩阵） |
| `//go:nocheckptr` | ✓ | 5 处（z04 等） |
| `//go:noescape` | ✗ | — |
| `//go:nosplit` | ✗ | — |
| `//go:linkname` | ✗ | — |
| `//go:notinheap` | ✗ | — |
| `//go:nointerface` | ✗ | — |
| `//go:registerparams` | ✗ | — |

### 12. 其他

| 形态 | 状态 | 证据场景 | 备注 |
|---|---|---|---|
| 字面量大初始化 | ◐ | w04（8MB 帧数组）、y08（36 巨型全局类型、175 万指针位） | map 字面量大初始化 ✗（均循环构建） |
| tagged struct | ✓ | s01/n12（json 等 tag） | |
| 内存对齐/padding | ✓ | x01/w03（>128B BigVal、pad 字段）、y08（稀疏 pad/密集指针布局） | |
| 位域级类型 | ✓（n/a） | uint64 bitmask 广泛 | Go 无位域语法 |
| big 类型 | ✗ | — | math/big 零覆盖（uint64 大数组有） |

## 二、覆盖密度统计

- ✓ 充分覆盖：约 38 / 77 项
- ◐ 部分覆盖：约 18 / 77 项
- ✗ 缺口：约 21 / 77 项
- 结论：**运行时压力形态（栈图/逃逸/零化/RVO/FCA/写屏障）覆盖密度极高**；缺口集中在三个面上：①泛型深层形态（方法/闭包/递归/容器/断言，gollvm 字典机制）；②接口体系（嵌入/提升/itab 缓存/转换矩阵）；③优化与指令交互（BCE/devirt/常量传播/registerparams/noescape/nosplit）与语法新特性（3 索引 slice/range-over-int/类型别名/unsafe 新构造函数）。

## 三、缺口候选清单（8 项 + 备选）

### G1（P0）泛型深层形态矩阵 `a01_generic_deep_forms`

- 形态：①泛型方法带独立类型参数、指针接收者 `func (b *Box[T]) Map[U any](f func(T) U) Box[U]`；②泛型闭包 `func f[T any](v T) func() T { return func() T { return v } }`（闭包携带字典）；③泛型递归类型 `type Tree[T] struct{ V T; Children []Tree[T] }`；④泛型类型内 `chan T`/`map[string]T`/`[4]T` 字段并执行泛型 map/chan 操作；⑤类型参数断言 `v.(T)`、对类型参数 type switch、`comparable` 约束的泛型 map key；⑥`~[]byte|~string` 联合近似约束、近似+方法集约束
- 为什么：gollvm 泛型走字典+shape 实例化（y03 已验证三路）；字典经闭包捕获/方法接收者传递、递归实例化去重、类型参数断言（assertE2I2+字典）都是字典机制最易错处；形态错位→栈图缺指针或 itab 错位→GC 后 canary 崩。`~`/联合约束的 shape 计算是 gollvm 前端独立实现（非 gc 前端复用），单点 `~*mnode`（x13）远不够
- 打法：复用 y03 三路（单态化/字典 itab/泛型局部）× x13 每步 noinline 边界注入 GC

### G2（P0）接口嵌入 + itab 矩阵 `a02_iface_embed_itab`

- 形态：①接口嵌入（多层、菱形歧义——编译期行为对照官方编译器）；②多层 struct 嵌入方法提升 `type S3 struct{ S2 }` + `&s3.embedded.field` 取址逃逸 + promoted 方法经接口派发；③数十~数百个不同定义类型实现同一接口，装箱/断言/type switch churn + GC（itab 缓存增长与回收）；④接口→接口转换矩阵（空→非空、非空→空、重叠方法集非空→非空、断言失败 fast/slow 路径）；⑤接口值作 map key（hash/eq 生成）
- 为什么：合并方法集、生成 itab 与断言辅助函数是前端对 gc 运行时 itab 布局假设的密集区；嵌入提升错误=静默调错方法；itab 回收与 GC 交互是 runtime×codegen 交界；接口 map key 要求 gollvm 生成 hash/eq 函数
- 不变量：方法计数矩阵、promoted 方法结果、canary 经接口往返后内容、map key 存取一致

### G3（P0）指令形态矩阵 `a03_directive_forms`

- 形态：①`//go:noescape` 抑制逃逸 + 调用点前后 GC + 指针内容校验（错误堆化/栈化即 UAF 判据）；②`//go:nosplit` 函数内注入 GC 与栈增长探测；③`//go:registerparams`（amd64）多指针参数 + callee 内 GC（寄存器参数假栈对象）；④`//go:linkname` 链接 runtime 可见符号（探测性，版本敏感降级）；⑤`//go:nointerface` 于 gollvm 支持时启用
- 为什么：指令直通前端→代码生成决策；registerparams 决定参数不进栈槽（栈图须靠寄存器假栈对象，与 z03 MakeFunc RegArgs 同机理但走编译器指令路径）；noescape 误处理→逃逸分析×栈图交互；nosplit 下 gollvm 若漏插/多插 morestack 直接崩
- 注意：notinheap 仅 runtime 内部可用，不进形态；主力是前三条

### G4（P1）panic 值 / recover 断言矩阵 `a04_panic_value_matrix`

- 形态：`panic(nil)`（1.21 后 `*runtime.PanicNilError`，recover 后 type switch 判定）；panic(*T)/panic(大值 T)/panic(error 接口值)/panic(string)；recover 返回值断言（`.(error)`/`.(*T)`/PanicNilError）；defer 内二次 panic；同帧复用后同类型值再 panic
- 为什么：gopanic/deferreturn 路径的接口装箱与类型元数据；PanicNilError 需链接 runtime 类型符号（gollvm 缺符号直接 link 失败）；recover 断言走 itab 比较，defer 展开中 GC 是 u08/z05 未覆盖的"值形态×展开"组合

### G5（P1）优化交互注入 `a05_opt_interaction`

- 形态：①BCE：边界检查消除后路径语义探测（消除与否行为一致 + 越界 panic 保留）；②SROA：大含指针 struct 被拆散 + 分字段写入间隙注入 GC（复用 y01 18 步写法但不 noinline，促 SROA）；③常量传播：string 字面量 data 指针/全局常量跨 GC；④devirtualization：静态可证接口直调 vs itab 调用结果一致 + 尾调用链；⑤内联预算边界：函数体逼近预算 ± 若干行两侧栈图一致
- 为什么：gollvm 后端是 LLVM，pass（SROA/instcombine/tailcallelim/partial-inline）重排指针生命周期而栈图必须同步；z04 已验证 LICM 能引出 Go 1.27 回归（go#82865/#83420），方法论推广到 BCE/SROA/devirt 是 gollvm 独有风险面

### G6（P1）初始化与常量形态 `a06_init_const_forms`

- 形态：①单文件 8 个 `init()` 依赖链（包级 var 引用函数调用交叉）+ main 入口 GC；②blank import + `var X = expr` 副作用顺序；③iota 巨型链 + 常量算术折叠边界（`1<<63`、无类型常量溢出、const 数组长度）；④包级 map/slice 字面量大初始化（含指针值）+ init 后立即 GC；⑤init 内 panic/recover
- 为什么：gollvm 把 init 合并进 LLVM global ctor（顺序/依赖建模与 gc 不同，L12）；包级初始化位图/zerorange 与 y08 的 36 类型（类型形态）互补（此处打初始化表达式形态）；常量边界折叠曾引发前端差异

### G7（P1）语法边角组 `a07_syntax_corners`

- 形态：①slice 三索引 `s[lo:hi:max]`（含指针元素 + GC，cap 限制路径）；②range-over-int `for i := range n`（1.22 新 lowering）+ 循环体 GC；③类型别名 `type P = *node` 经接口/断言/反射；④unsafe.String/SliceData/NewSlice 构造视图跨 GC（补全 u04 只覆盖 StringData+Slice+Add 的缺口）；⑤嵌入字段地址 `&s.embedded.field` 逃逸 + GC；⑥`[]byte↔[]rune` 往返 + GC；⑦range-over-func 直接形态（非 iter.Pull）
- 为什么：每条对应 gollvm 前端独立 lowering/typecheck 路径；3 索引 slice 与 range-over-int 是新近特性（gollvm 前端跟进滞后常见）；unsafe.NewSlice 返回 Pointer 有别名分析交互；别名类型在 itab 比较/断言的类型同一性上易错（identity vs defined type）

### G8（P2）循环变量捕获 churn `a08_loopvar_capture`

- 形态：1.22 每迭代新变量语义下 `for i := range 1000 { f := func() int { return i }; go use(f) }`——各闭包持独立 i，交错 GC + 校验无跨迭代别名；与显式传参对照
- 为什么：1.22 语义使捕获变量每轮堆化；上千转义闭包 + GC churn 打 gollvm 转义分析对 per-iteration 变量物化点的建模（alloc 点放循环体内外的差异即别名 bug）；当前全部场景刻意传参规避了该形态

### 备选（未入前 8）

- **G9（P2）跨包泛型**：需要打破"单包 package main"约定（引入 `internal/` 子包），覆盖跨包实例化/字典共享；价值真实但约定成本高
- **G10（P2）空 select / 零通道矩阵**：`select{}`、全 nil chan select、无缓冲发送竞争+GC；w08 已接近，补空 select 即可
- **G11（P2）math/big 大整数**：gollvm 前端对 big.Int 内部 uint 数组的栈图/位图（Word 数组）；价值低（stdlib 由 w11 管线模式覆盖）

## 四、与现有场景的关系（复用而非新建的项）

- y03 的泛型三路打法 → G1 的骨架；x13 的"每步 noinline 边界注入 GC" → G1/G2/G5 的注入方法论
- z04 的 LICM 守卫形态 → G5 的优化交互范式
- z02 的 5 形态指令矩阵 → G3 的形态枚举范式
- u04 的 canary 三路径 → G7④ 的零拷贝构造函数校验
- v07/w05 的 zero-point 复合校验 → G2③/G6 的不变量写法
