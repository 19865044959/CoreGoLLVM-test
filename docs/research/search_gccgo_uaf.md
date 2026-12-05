# gccgo / gofrontend / libgo / gollvm 历史 GC·栈映射·写屏障·生命周期缺陷调研

> 2026-12-05。检索面：gcc bugzilla（component=go 469 条 + 全库 quicksearch）、gcc-patches 归档（inbox.sourceware.org，Atom 检索）、gofrontend git 全史（2862 提交，clone 于 2026-12-05）、golang/go issue tracker（gccgo/gofrontend/gollvm/libgo 标题检索 619+90 条）。
> 对照：本仓 stress 103 场景（`stress/README.md`）。与 `docs/research/stress_history_bugs.md` 的分工：该文已收录 gccgo gcstack（extra G）与 WB buffer 保守扫描两条补丁（其 #13/#14，对应本仓 z06/n04），本文档覆盖其余 gofrontend 独有实现差异族。
> 阅读口径：gollvm 与 CoreGoLLVM 共享 gofrontend 前端 lowering（gccgo 的 middle-end 路径用 LLVM 后端替代），故 gofrontend 前端缺陷直接适用；libgo 运行时侧（信号展开扫描等）为 CoreGo 运行时移植时的对照面。

## 0. gofrontend 独有实现差异清单（本文档骨架）

| 差异点 | gofrontend 实现 | gc 工具链对照 |
|---|---|---|
| defer | `__go_defer` 栈记录（执行≤1次者栈分配，2019-08），thunk 亦可栈分配（2017-12） | open-coded defer / 堆 _defer 链 |
| 方法值 | 绑定方法生成 thunk struct（含 receiver 字段）+ func descriptor；go/defer 方法调用须做 receiver 求值期快照 | 方法值包装函数 |
| 闭包捕获 | 2015 起用 static chain；此前 `__go_set_closure/get_closure` TLS 对（无调用间隔假设） | 闭包 = funcval + 捕获环境堆对象 |
| 接口 itab | **direct interface**：pointer-shaped 值（指针/chan/map/func/单指针字段 struct）直接放 data word；值方法 stub 的 typ 字段单独维护（2019-03 起与 gc 对齐） | 同布局（gc 首创），但 gccgo 独立实现 |
| 泛型 | shape/字典实例化（types.cc），2020-10 起；gccgo 12 交付 | stenciling/字典双路径 |
| 分片/字符串 header | 前端直接生成 2-word header；零长字符串常量 data 指针用 nil（2022-02） | 同布局 |
| 写屏障 | **前端插入**（2017-04 起）：无法彻底阻止对栈写的屏障 → 缓冲区必须保守扫描；另有独立 WB 删除优化族 | SSA 后端插入 + 精确栈判定 |
| `//go:` 指令 | gofrontend 自解析（nointerface/notinheap/linkname/noescape/nowritebarrierrec 等，独立实现） | gc 前端解析 |
| cgo 路径 | `CgocallBack()/defer CgocallBackDone()` 包裹；structToFFI 布局自算（三次补丁）；extra G/gcstack | asmcgocall/写屏障态切换 |

## 1. 缺陷条目表

| # | 来源 | 机制（一句话） | 本仓覆盖 | 候选新场景形态 | P |
|---|---|---|---|---|---|
| 1 | [gcc-patches 2019-08-16，Cherry Zhang：Scan write barrier buffer conservatively](https://inbox.sourceware.org/gcc-patches/CAOyqgcVyC4sjQanPhpLRY=04LO4_ze-Vmc2QcDGArqUkDK7Qqw@mail.gmail.com/) | gccgo 的 WB 在前端插入，**无法阻止对未初始化/垃圾栈内存的写进入 WB 缓冲区**；libgo 改为保守扫描（坏指针不 mark）。漏扫 = 活对象被回收；误标 = 扫垃圾 | 部分（n04/u01 只写已初始化字段；w10 打地址判定；w09 打堆零化） | **u01 扩展**：脏栈铺垫（dirtyRec 同深下降）后，对**从未写过任何字段**的含指针 struct 栈槽直接写指针字段（触发 WB）+ 立即 GC + 其余字段零值/垃圾判定 | P0 |
| 2 | [gcc-patches 2018-12-05，Cherry Zhang：Add precise stack scan support](https://inbox.sourceware.org/gcc-patches/CAOyqgcWS1nnv+pi3zGC9kDFFoj8_CnJaPa3YmuXdUZuTo9TDLQ@mail.gmail.com/) + [2019-02-19 Stop stack scan when we can't unwind](https://inbox.sourceware.org/gcc-patches/CAOyqgcXOs9cziPvGfz9Us9Aq2HTJaYQDKZdk8Y_DG52myUo0vg@mail.gmail.com/) | libgo 精确栈扫描三通路：自己扫/`runtime.gogo` 切换扫/**syscall 阻塞者发信号由 handler 展开扫**；信号落在 vdso/setcontext/gogo 中点无法展开 → 放弃扫描 = 漏根；_URC_END_OF_STACK 不可信 | 部分（x08 打 altstack/ucontext 换栈；u06 指针参数跨 syscall+GC 但非长阻塞） | **u06 扩展**：goroutine 深帧（指针只在深帧槽）阻塞于 raw `read(pipe)`（长阻塞），期间 GC 风暴；唤醒后 canary 全量校验（信号展开路径漏扫 = canary 失配） | P0 |
| 3 | [gofrontend afac7d7b 2017-12-27：make sure variables captured by defer closure live](https://github.com/golang/gofrontend/commit/afac7d7b) | defer 闭包捕获的局部被后端认为只活在 try 块；`-O1/-O2` 下**对捕获变量的 store 被后端当死代码消除**（例：`didPanic=false` 被删），finally 块读到旧值/悬挂 | **未覆盖**（u08/y06/x03 打 defer 展开与栈对象，不打"优化消除对 defer 闭包捕获变量的写"） | **v 系列**：`func F(fn func())` 复刻 + 变体——局部 p 赋值（canary）后仅由 defer 闭包读取，函数体继续深递归/GC；`-O2` 构建，若 store 被消则 defer 读到脏槽 → FAIL；再变体：捕获指针、写后经 GC 由 defer 校验内容 | P0 |
| 4 | [gofrontend 4bdff733 2021-03-16：copy receiver argument for go/defer of method call](https://github.com/golang/gofrontend/commit/4bdff733) | `go/defer r.M()` 须在**语句求值时快照 receiver**（thunk struct 拷贝）；否则语句与执行间 receiver 变量被改写时，方法看到新值（语义错 + 旧对象提前失活） | **未覆盖**（u02/v10 打方法值调用与捕获槽，不打 go/defer 后 receiver 变量改写） | **g/v 系列**：`defer r.M()` 注册后立即 `r = other`（other 带不同 magic），defer 执行期断言方法见到旧 receiver 的 canary；再变体 `go` + 值 receiver 大 struct 快照跨 GC | P1 |
| 5 | [gofrontend 3e9f4ee1 2021-11-10：traverse func subexprs when creating func descriptors](https://github.com/golang/gofrontend/commit/3e9f4ee1)，fix golang/go#49512 | `F().M()`（F 返回接口）的方法值 thunk 在 do_flatten/do_get_backend 旁路创建，**未经 order_evaluations**；被 thunk 函数返回多结果时语句序错 → 静默取错值 | **未覆盖**（v10 打方法值捕获槽，无接口返回调用形态） | **v 系列**：`ifaceCall().M()` 多返回值（指针+聚合混合）+ 每 call 边界 GC + 逐字段 canary；接口返回实现轮换 | P1 |
| 6 | [gofrontend b4274482/e3ba8828/b5ab7b41 2019-03~05，do more direct interfaces](https://github.com/golang/gofrontend/commit/b4274482) + [8db6b781 2022-05-12 #52870 歧义提升方法 stub](https://github.com/golang/gofrontend/commit/8db6b781) | **direct interface**：pointer-shaped 值（指针/chan/map/func/单指针字段 struct）直存 data word；值方法 stub 的 typ 字段曾多加一层指针（**T）；歧义提升方法在 direct-iface stub 生成时曾被跳过（调用错方法）；SPARC32 值方法签名错误 | **未覆盖**（a06 打提升/itab churn/大 struct 装箱，无单指针字段 struct 的 direct-iface 形态） | **a 系列**：`struct{*N}`（+ chan/map/func/unsafe.Pointer 变体）作为接口值 → itab 值/指针方法调用 + 接口 data word 跨 GC + `reflect.Type.Method` 校验 typ 字段 + 歧义嵌入 direct-iface 方法表 | P0 |
| 7 | [gofrontend 0140cca9 2022-09-19 #55146：synchronize empty struct field handling](https://github.com/golang/gofrontend/commit/0140cca9)（同族：2018-07-11 skip zero-sized fields in FFI、2019-01-11 pad structs ending with zero-sized field、2019-01-15 runtime padding） | cgo FFI 的 structToFFI 对**零尺寸尾字段**的 padding 规则与编译器后端不一致（三年三次补丁）→ 跨 C 边界 struct 布局错位 → 字段读错/越界写 | **未覆盖**（a03/x07/n07 的 cgo struct 均为标量/常规布局，无尾零尺寸字段） | **a 系列（cgo）**：`//export` 函数以含尾零尺寸字段的 struct byval（`_ struct{}`、命名空 struct、尾零长数组三种）进出 C，逐字段 magic 校验 + 两侧 offset 对照 | P1 |
| 8 | [gofrontend 2017-06-15：complete defer handling in CgocallBackDone](https://github.com/golang/gofrontend/commit/0a20181d) | cgo 回调骨架 `CgocallBack(); defer CgocallBackDone(); RealFn()`：C 自建线程不返回 Go，**deferreturn 的清理在 m/g 已归还 freelist 后执行** → 与新线程拿到的 g 竞态 | **未覆盖**（x07 打回调内 panic 展开；z06 打新线程栈增长，均不带"返回 C 时的 defer 清理"） | **z06 扩展（cgo）**：每轮新建 C 线程回调 Go → Go 函数注册带指针参数 defer → 返回 C（defer 在 CgocallBackDone 清理）→ 并发 GC + 下一轮线程复用同 g；canary 校验 | P1 |
| 9 | [gofrontend 2019-08-15：allocate defer records on the stack](https://github.com/golang/gofrontend/commit/4b47cadf)（移植 gc CL171758） | 执行≤1次的 defer 的 `__go_defer` 记录**栈分配**：`__arg` 指针字段在"注册后→执行前"窗口与"执行后→帧结束"窗口都必须有正确的栈映射；执行后槽位残留 = 脏指针 | 部分（z05 打 defer 记录挂链/参数校验/panic 路径；w02 打 byval 大记录+栈增长） | **v 系列**：栈 defer 记录执行后，同栈槽（同深下降复用）再声明新局部**先 GC 后填充**——记录参数槽残留 must be dead or zeroed；加执行前窗口长驻 + GC 变体 | P1 |
| 10 | [gofrontend 2016-10-17：scan caller-saved registers for non-split-stack](https://github.com/golang/gofrontend/commit/0a49b1da) | 非 split-stack 目标：runtime_mcall 把 caller-saved 寄存器存栈供 GC 扫，但 **gcnextsp 指到 mcall 参数** → 寄存器里的唯一指针 GC 看不见 → 回收后 UAF | 部分（u02/w01/z03 打寄存器驻留指针与抢占窗口，同失败类） | 无新场景（失败类已被 u02/w01 覆盖；libgo 内部 gcnextsp 修复属运行时侧，w01 形态可作回归锚点） | — |
| 11 | [gofrontend 2018-06-07：avoid introducing redundant write barriers](https://github.com/golang/gofrontend/commit/c3ef5bbf) fix golang/go#25867 | WB 插入遍历会重访**遍历中新插入的语句** → 全局复合字面量初始化产生重复 WB 守卫（`var G *S = &S{N: nil, K: 101}`） | 部分（u01 A/B 交替与高频写打并发 mark；n04 打改边存活性；重复插入形状未打） | u01 加形态：包级/函数级 `&S{...}` 多指针字段初始化（构造期 WB 序列）+ 构造后立即 GC + 字段校验 | P2 |
| 12 | [gofrontend 2022-02-12：don't set ptrmask bit for pointer to notinheap type](https://github.com/golang/gofrontend/commit/7f8fee09)（同族 2022-02-08 treat notinheap types as not pointers、2021-08-06 store pointers to notinheap indirectly） | gcprog/ptrmask 生成时 notinheap 指针位错置 → GC 扫 notinheap 内存（崩溃/误标）；相反漏置 → notinheap 里的指针不扫（回收误判） | **未覆盖**（y08 的 36 类型不含 notinheap；a07 指令矩阵打 noescape/nosplit/nocheckptr） | **y08 扩展**：巨型类型加入 `//go:notinheap` 字段指针 + 全局数组（notinheap 指针）跨 GC 内容校验 + reflect 物化 gcdata | P2 |
| 13 | [gofrontend 54aacecc 2019-05-16：SHA1-hash for long gcbits symbols](https://github.com/golang/gofrontend/commit/54aacecc) fix golang/go#32083 | gcbits 符号名按位图 32 字符编码，罕见位图 → 超长符号名（构建失败级）；另 2016-12-15 `gc_symbol_constructor` 数组长度 off-by-1、2016-12-29 register_gc_vars 类型失准 | 部分（y08 36 种巨型全局类型打 gcprog/ptrdata 生成与物化） | 无需新场景；y08 已覆盖失败面（可加"最大位图变体"备注） | P2 |
| 14 | [gofrontend 869bb2d1 2014-08-13：Fix unexpected GC interfering with closure passing](https://github.com/golang/gofrontend/commit/869bb2d1) | 旧闭包传递靠 `__go_set_closure/__go_get_closure` TLS 对（要求零调用间隔）；**实参转接口触发分配→GC→pool cleanup 重入 set_closure** → 被调方拿到错误闭包值；2015-01-16 改 static chain 根治 | **未覆盖**（u02/v10 打捕获槽与调用，不打"参数构造期分配重入"） | P2 备注：现代等价形态 = 调用 setup 中隐式分配（接口转换/map key）与闭包状态的交错；u02 可加变体 | P2 |
| 15 | [gofrontend 480477ca 2019-07-23：use correct value type in 2-case select send](https://github.com/golang/gofrontend/commit/480477ca) fix golang/go#33235 | 2-case select 的 send lowering 漏了到 chan 元素类型的**隐式转换** → 发出错误类型值（静默错值，含指针值）；同族 2021-08-03 selectnbrecv 双返回值 | 部分（w12 打 512 路生成 select 的指针 payload；2-case 类型转换形态未打） | w12 变体：2-case select send 隐式转换元素类型（named type/接口元素）+ 收发逐字段校验 | P2 |
| 16 | [gofrontend 2019-03-15：preserve nointerface property when inlining methods](https://github.com/golang/gofrontend/commit/cc70be24) fix golang/go#30862 | 跨包内联导入方法时 `//go:nointerface` 属性丢失 → 类型描述符/方法表生成错（`//go:` 指令处理独立实现面） | **未覆盖**（a07 指令矩阵打 noescape/nosplit/nocheckptr，无 nointerface 跨包内联） | a07 扩展（多包形态）：导出内联方法标 `//go:nointerface`，跨包调用点 GC + 反射方法表校验 | P2 |
| 17 | [gofrontend 2021-08-03/04/06：escape analysis for new constructs / strict builtins / runtime calls](https://github.com/golang/gofrontend/commit/616ee658) | gofrontend 自有逃逸分析对泛型/unsafe.Add·Slice/builtin/runtime 调用的收紧（2018-02 默认开启，2016-2021 十余次补丁；gccgo #23667 开启即回归族） | 部分（a05 泛型深层形态 + z08 逃逸失败五形态；"逃逸分析本身对泛型 shape 的边界"未打） | a05 扩展：泛型函数内 builtin（len/cap/append/unsafe.Add）参数逃逸边界 + 每 call 边界 GC + canary | P2 |
| 18 | gcc bugzilla [59866](https://gcc.gnu.org/bugzilla/show_bug.cgi?id=59866)/[60134](https://gcc.gnu.org/bugzilla/show_bug.cgi?id=60134)/[61498](https://gcc.gnu.org/bugzilla/show_bug.cgi?id=61498)/[64001](https://gcc.gnu.org/bugzilla/show_bug.cgi?id=64001)/[68562](https://gcc.gnu.org/bugzilla/show_bug.cgi?id=68562)/[69511](https://gcc.gnu.org/bugzilla/show_bug.cgi?id=69511)/[82131](https://gcc.gnu.org/bugzilla/show_bug.cgi?id=82131) | 2014-2018 保守扫描/非 split-stack 时代的运行时对齐缺陷族：gc work buffer 未对齐、unmarkspan 未对齐指针、gcnext_sp 未指针对齐、morestack 栈错位（$rsp 损坏/SIGBUS）、G.gcstack_size uintptr vs size_t、CgoCallbackGC morestack SEGV | 部分（栈增长/对齐面由 s03/w04/w01 覆盖；libgo 内部字段类不可直接测） | 备注类：CoreGo 运行时若保留非 split-stack 路径（32 位/非 GNU）需回归；不立项 | P2 |
| 19 | golang/go [#16271](https://github.com/golang/go/issues/16271)（gccgo 快速建 goroutine 栈内存泄漏）、[#56147](https://github.com/golang/go/issues/56147)（schedule: spinning with local work）、[#15051](https://github.com/golang/go/issues/15051)（stoptheworld 死锁 ppc64le） | libgo 调度/栈回收缺陷族（非前端） | 部分（a08 gFree 复用、u07 churn、a04 唤醒风暴打同族失败面） | 备注类：不立项 | P2 |
| 20 | gcc bugzilla [#124423](https://gcc.gnu.org/bugzilla/show_bug.cgi?id=124423)（=golang/go#77937 gccgo ICE in do_type，2025）、[#91712](https://gcc.gnu.org/bugzilla/show_bug.cgi?id=91712)（bind_field_or_method） | gofrontend 泛型/类型绑定编译期崩溃（ICE 类，非运行时缺陷） | 部分（n08 前端深递归打 gc 前端；CoreGo 前端独立实现） | 备注类：不作为 stress 场景 | — |

## 2. 未覆盖项汇总（新场景立项建议）

| 候选场景 | 瞄准机制 | P | 归口系列 |
|---|---|---|---|
| defer 闭包捕获变量的 store 被优化消除（didPanic 复刻，-O2） | 条目 3：try/finally liveness 不达后端 | P0 | v |
| direct interface：单指针字段 struct 直存 data word + itab stub/typ/歧义提升 | 条目 6：gofrontend 独有 itab 布局 | P0 | a |
| WB 写入未初始化栈槽（脏栈铺垫 + 首写即 WB + GC） | 条目 1：前端 WB 无法阻止栈写 | P0 | u01 扩展 |
| raw syscall 长阻塞 + 指针仅深帧槽 + GC 风暴（信号展开扫描通路） | 条目 2：精确扫描三通路之信号通路 | P0 | u06 扩展 |
| go/defer 方法调用 receiver 求值期快照（注册后改 receiver） | 条目 4：thunk struct 求值期拷贝 | P1 | g/v |
| `F().M()` 接口返回调用 thunk 未经 order_evaluations | 条目 5：func descriptor 子表达式遍历 | P1 | v |
| structToFFI 尾零尺寸字段 padding × cgo 双向 | 条目 7：cgo FFI 布局三年三修 | P1 | a（cgo） |
| cgo 回调 defer 清理 × m/g 复用竞态（CgocallBackDone） | 条目 8：deferreturn 在已归还 g 上清理 | P1 | z06 扩展 |
| 栈 defer 记录执行后参数槽残留 + 同槽复用 | 条目 9：栈分配 __go_defer 窗口 | P1 | v |
| notinheap 字段/全局的 ptrmask 位（gcprog 生成） | 条目 12：notinheap 指针位错置 | P2 | y08 扩展 |
| 2-case select send 隐式转换 / nointerface 跨包内联 | 条目 15/16：lowering 类型保真 | P2 | w12/a07 扩展 |
| 泛型 shape × 逃逸分析 builtin 边界 | 条目 17：gofrontend 自有逃逸分析 | P2 | a05 扩展 |

## 3. 与既有文档的增量结论

- `stress_history_bugs.md` 中 gccgo 条目（#13 WB buffer、#14 gcstack）经本次核对已有归宿（n04/u01/y07 与 z06），本文档 20 条中与其不重复。
- **gofrontend 前端缺陷的最大空窗在 defer 体系**：103 场景里 defer 相关场景（z05/w02/u08/g03/x03）全按 gc 工具链语义（open-coded defer/g0 挂链）设计，未按 gccgo 的 `__go_defer` 栈记录 + thunk + 捕获变量 liveness 三件套设计——条目 3/9/4/5 四个候选即补此空窗。
- **接口体系空窗**：a06 覆盖提升歧义与 itab churn，但 direct interface（数据字直存）布局在 gccgo/gollvm 是独立实现且 2019 年刚补齐与 gc 的对齐，是 CoreGoLLVM 接口 lowering 的最高风险面。
- 检索受限说明：golang/gollvm GitHub 仓库已不可访问（repo 不存在），其 issue 历史经 golang/go 的 gollvm 标题检索（#52870/#52846/#52811 等）间接获得；go.googlesource.com 在本环境间歇不可达，gofrontend 全史经 GitHub 官方镜像（golang/gofrontend）clone。

## 4. 来源索引

- gcc-patches（inbox.sourceware.org）检索词：`"write barrier" gofrontend`、`"stack map"`、`stackmap`、`escape analysis gofrontend`、`"method value" gofrontend`、`gollvm`；关键补丁：precise stack scan（2018-12-05）、stop stack scan（2019-02-19）、WB buffer conservative scan（2019-08-16）、defer records on stack（2019-08-15）、record pointer var values to remove WBs（2019-08-23）、GC roots index（2018-09-13）、traverse func subexprs（2021-11-11）。
- gofrontend git（github.com/golang/gofrontend，2026-12-05 clone，2862 提交）：条目 3/4/5/6/7/8/9/10/11/12/13/14/15/16/17 全部 commit hash 见上表。
- gcc bugzilla：product=gcc&component=go 共 469 条 + quicksearch=gccgo 66 条；GC/栈相关见条目 18/20。
- golang/go issues：gccgo 标题 619 条、gofrontend 27 条、libgo 24 条、gollvm 检索（#52870/#52846/#52811/#52808/#51648 等）；条目 19 引用。
