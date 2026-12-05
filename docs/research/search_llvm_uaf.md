# LLVM 后端误编译缺陷调研：StackColoring / lifetime 标记 / 内联 / 优化 × GC 语言 UAF

> 2026-12-05。检索面：bugs.llvm.org 存档（可单条访问、无全文检索）、GitHub API（llvm/llvm-project issues/commits、rust-lang/rust、swiftlang/swift）、LLVM LangRef/ReleaseNotes、StackColoring 回归测试文件。gollvm 上游仓 golang/llvm-project 已 404（归档下线），gollvm 侧缺陷无法直接引用，以本仓 issue（issue_x05.md，CoreGoLLVM 2.0.6 = LLVM 15.x）为同族锚点。
> 视角：gollvm 把 Go 局部变量直接交给 LLVM——alloca + `llvm.lifetime.start/end` + 栈槽复用（StackColoring）；一旦 LLVM 某个 pass 对槽生命周期/别名判断出错，Go 的栈扫描/引用语义即被破坏，与本仓 goret 脏槽（issue2/g01）同族。下表按"机制族"列出可追溯缺陷，并给出去 Go 场景的迁移形态。

## 0. 结论先行（未覆盖迁移场景 Top 8）

| # | P | 形态（一行） |
|---|---|---|
| 1 | P0 | **同块 lifetime.end→start 重启槽错并**：循环/展开后同一 alloca 在一个基本块内二次 `lifetime.start`，两段都含 noinline+GC 逃逸读，StackColoring 只认第一次 start → 槽被合并 → 旧指针读到新对象（PR15707/#57725） |
| 2 | P0 | **槽复用破坏指针相等**：两个生命周期不重叠的栈对象地址经 uintptr/unsafe 比较（`&a[0]==&b[0]`），StackColoring 合并后二者同址但 icmp 判不等 → 旧指针被当新对象复用（bz46380/#45725，LLVM 15.0.7 实测，rust#107975） |
| 3 | P0 | **逃逸地址仍被合并**：连续两个局部各把 `&x` 交给 noinline 记录地址的 callee（callee 内 GC），lifetime 不重叠却同槽 → 二次调用读到前者残留指针，GC 扫陈旧指针（#132085，`-lifetime-start-on-first-use` 默认开启） |
| 4 | P0 | **lifetime.end 提前 → DSE 删活存**：goto 回跳/标签落在首个 cleanup 前 + 取址经全局指针逃逸 → DSE 把仍会被读的写入当死存删除（#241287/#99887；Go 形态 = goto + 全局捕获指针） |
| 5 | P1 | **load 提升过 lifetime.start 读复用槽**：循环内两个不重叠接口/方法值局部 + 循环不变量 load（itab）被 LICM 提升 → 槽复用后 load 读旧 itab → 调错方法（#235544） |
| 6 | P1 | **setjmp 分支槽合并**：cgo 的 C 代码 setjmp/longjmp 跨 Go 回调，两条分支分别 start 的槽被合并 → longjmp 后活对象被覆写（#235647 + BasicAA e2a6fc57b，returns_twice 家族） |
| 7 | P1 | **mem2reg 删 lifetime 标记**：标量/单指针局部被 PromoteMemToReg 提升而标记残留/删除不当 → phi 错值（#191909 两轮 revert、#224617；Google 下游被炸） |
| 8 | P1 | **musttail×DSE 删 byval 拷贝**：尾调用 wrapper 传大值，DSE 把写入 byval 临时槽的 memcpy 当死写删除 → 尾调用收到垃圾（#56435；x10 只打 pcdata 不打此机制） |

## 1. 缺陷表

格式：来源 / 机制一句话 / 迁移到 Go 场景的形态 / 本仓覆盖 / 候选形态 / P 级。
"LLVM15" 标注 = CoreGoLLVM 当前基线（2.0.6，LLVM 15.x）命中面。

### A. StackColoring / 栈槽复用（本调研核心族）

| # | 来源 | 机制（一句话） | 迁移到 Go 场景的形态 | 本仓覆盖 | P |
|---|---|---|---|---|---|
| A1 | [PR15707](https://bugs.llvm.org/show_bug.cgi?id=15707)（2013，修复 [d2c42d76](https://github.com/llvm/llvm-project/commit/d2c42d766d9b)） | 同一基本块内 `start(A); …; end(A); …; start(A)` 时 calculateLiveIntervals 忽略第二次 start → 把"已死"的 A 与 B 合并 | gollvm 对循环携带生命周期的变量（迭代器、for 循环内取址局部被循环展开后）会生成同块 end→start 重启；合并后第一段逃逸出去的指针指向 B 的槽 → GC 扫到陈旧指针/写坏对象 | ❌ 无（v04/v05 只打 Go 前端零化点；v09 循环重初始化是前端 zero-point 不是 LLVM 标记重启） | 大 alloca 同块二次 start + 两段各一次 noinline+GC 逃逸读 + 断言两次读到不同对象 | P0（LLVM15 已修复；回归 watch + 变体 #57725） |
| A2 | [LLVM#57725](https://github.com/llvm/llvm-project/issues/57725)（2022，open） | 递归函数内 T_0..T_3 四个 allocas，lifetime 标记顺序与支配关系错位 → 栈槽错并，`ptrtoint` 相等断言失败 | 递归 Go 函数内多个条件分支各自 start 的局部（`-m` 不逃逸但地址被 ptrtoint 记录），同栈区深度递归复用 → 断言"同深度不同分支两局部地址必不等"失败 | ❌ 无（s03/g02 打栈复制，不打槽复用相等断言） | 递归 + 分支条件 start + ptrtoint 地址校验矩阵 | P0（2022 报告 ≈ LLVM15/16 窗口，LLVM15 需实测） |
| A3 | [LLVM#45725](https://github.com/llvm/llvm-project/issues/45725)（= [bz46380](https://bugs.llvm.org/show_bug.cgi?id=46380)，2020；[rust#107975](https://github.com/rust-lang/rust/issues/107975) 用 **LLVM 15.0.7** 复现） | 两个生命周期不重叠的 alloca 地址被 `icmp eq` 比较且两地址都逃逸；槽合并后同址，但优化把比较判为 false/两路不一致 → "相等指针比较不相等" | Go：`pa := &a[0]; …; pb := &b[0]; uintptr(pa)==uintptr(pb)` 跨作用域比较（unsafe 校验/去重表常用）；合并后旧指针等于新对象地址 → 把死对象当活对象用 → UAF | ❌ 无（z02/w10 打 uintptr 语义，从不比较两栈对象地址） | 双栈数组 disjoint 作用域 + 指针相等断言 + 经"相等"路径解引用 | P0（LLVM15 实测命中，最高优先） |
| A4 | [LLVM#132085](https://github.com/llvm/llvm-project/issues/132085)（2025，open） | `stackcoloring-lifetime-start-on-first-use` 把存活区间缩到首次 use；地址被 callee `g` 捕获的 alloca 仍被合并 → 两次调 g 观察同址但对象不同 | Go：连续两个局部，各经 noinline callee（callee 内 runtime.GC 后读 `*p`）传 `&x`；gollvm 对不逃逸局部插 start 点常在首用前 → 命中该选项（源于 bz25776 的复用增强，现默认开启，LLVM15 含） | ❌ 无（w06 打 byval 参数逃逸=前端堆化决策，不是"逃逸后仍被 LLVM 合并"） | 双局部各传址给 noinline callee + callee 记录并跨调用比对 + GC | P0 |
| A5 | [LLVM#235647](https://github.com/llvm/llvm-project/issues/235647)（2026-10，open） | returns_twice（setjmp）后两条分支分别 start 的两个槽被合并 → longjmp 后第一个对象仍活（转义保存的指针）却被第二个对象覆写 | cgo：C 库用 setjmp/longjmp（PCRE2 类回溯库）经 `//export` 回调 Go；Go 侧两个局部在 setjmp 两分支初始化；longjmp 后旧指针读坏值。同族 [BasicAA e2a6fc57b](https://github.com/llvm/llvm-project/commit/e2a6fc57b)（2026-10：BasicAA 缺 longjmp 重入路径 → 误判 NoAlias） | ❌ 无（x07/x08 打 cgo 深栈/altstack，从不用 setjmp；全仓无 returns_twice 形态） | cgo setjmp/longjmp + 双分支栈对象 + longjmp 后经转义指针校验 | P1（需 cgo） |
| A6 | [LLVM#234781](https://github.com/llvm/llvm-project/issues/234781)（2026-10，open；源自 [rust#164667](https://github.com/rust-lang/rust/issues/164667)，pass bisection 锁定 stack-coloring） | Rust -O1 整数结果差 1；bisection 指 stack-coloring 阶段槽复用/存活分析错 | 迁移形态同 A1–A4 的复合：小局部密集 + 逃逸 + 条件 lifetime；Go 侧用 fuzz 形态（a05 泛型深层 + 局部密集）触发 | ❌ 无 | 见 A1/A3/A4 候选 | P1（LLVM 23 实测；LLVM15 同族风险） |

### B. lifetime 标记放置/存活判断错误

| # | 来源 | 机制（一句话） | 迁移到 Go 场景的形态 | 本仓覆盖 | P |
|---|---|---|---|---|---|
| B1 | [LLVM#241287](https://github.com/llvm/llvm-project/issues/241287)（2026-11，open） | 前端（clang）在"标签早于首个 cleanup"时漏记标签 → 向后 goto 仍处于变量生命周期内却插了 lifetime.end → DSE 删除仍会被读的写入 | Go 的 goto/标签 + 声明后取址 + 指针经全局/unsafe 逃逸：若 gollvm 前端有同类标签记账缺陷，DSE 删写入 → 对象字段陈旧值（w05 同语法面，打的是 adjustZeroPoint 不是 lifetime 放置） | 部分（w05 语法面同族，机制未覆盖） | goto 回跳 + 取址逃逸 + DSE 后读校验 + GC | P0 |
| B2 | [LLVM#99887](https://github.com/llvm/llvm-project/issues/99887)（2024，open） | `lifetime.end` 后经 volatile/全局指针仍读该槽；DSE 凭标记判死 → 删掉逃逸写 → SystemZ -Os 输出错 | Go：`uintptr(unsafe.Pointer(&x))` 存入全局 + x 声明块结束后经全局读回（z02/w10 语义面）——lifetime 结束后"复活读"形态 | ❌ 无（z02 测 uintptrescapes 调用形态，不测 lifetime.end 后复活读） | 块内局部取址存全局 + 块外读回 + DSE 删写断言 | P0 |
| B3 | [LLVM#241269](https://github.com/llvm/llvm-project/issues/241269)（2026-11，open） | coroutine：同块 `end(A)` 之后又有 `start(A)` + suspend；块级判定把区间当已关闭 → resume 后读死槽 | Go 不用 LLVM coroutine（goroutine 是 runtime 级），但形态 = **块级 lifetime 折叠**；迁移：iter.Pull/yield 内局部 + 循环展开后同块 end→start（x06 打 coro 切换的栈扫描，不打槽折叠） | 部分（x06 语法面，机制未覆盖） | 见 A1 候选（同块重启） | P1 |
| B4 | [LLVM#235544](https://github.com/llvm/llvm-project/issues/235544)（2026-10，open） | LICM 把临时对象的 vptr load 提升到 lifetime.start/构造之前 → StackColoring 复用槽 → hoisted load 读到另一对象的 vptr → SIGSEGV | Go 无 vtable；等价形态 = 接口值 itab 字段 / 方法值代码指针：循环内两个不重叠接口局部 + 循环不变量 load(itab) 被 LICM 提升 → 槽复用后读到旧 itab → 调错方法（z04 同 pass 不同机制：守卫内 unsafe 算术提升） | 部分（z04 打 LICM 提升，不打"提升过 lifetime.start + 槽复用"） | 循环双接口局部 + 不变量 itab load + 槽复用 + 调用结果断言 | P1 |
| B5 | [r234581 事件](https://github.com/llvm/llvm-project/commit/1c565c31b)（2015：revert → [dc012fa26](https://github.com/llvm/llvm-project/commit/dc012fa26) re-revert） | 让 DSE 利用 lifetime 标记后 Chromium 大规模 miscompile；事后证明标记暴露了既有优化缺陷（标记本身无罪） | 说明性条目：lifetime 标记是优化"放大器"——gollvm 每插一个 start/end 都在放大下游 pass 的既有缺陷面 | —（背景） | — | — |
| B6 | [647a5fca](https://github.com/llvm/llvm-project/commit/647a5fcae7aa)（2026-07） | EarlyMachineLICM 把机器层 LIFETIME_START/END 提升出原位 → miscompile；修复 = MachineInstr::isSafeToMove 标记不可移动 | 不可直接构造（后端内部）；形状 = 分支内大局部 + 循环，marker 位于可提升位置；经差分压测/校验命中 | ❌ 无（且不可直接构造，靠差分） | 大帧 + 分支嵌套 marker 位形矩阵（差分兜底） | P2 |

### C. DSE / mem2reg / SROA / 别名分析（lifetime 的下游消费者）

| # | 来源 | 机制（一句话） | 迁移到 Go 场景的形态 | 本仓覆盖 | P |
|---|---|---|---|---|---|
| C1 | [LLVM#56435](https://github.com/llvm/llvm-project/issues/56435)（2022，open） | musttail 调用时 DSE 把写入 byval 临时槽的 memcpy 当死写删除（按"函数尾部死"判断，无视 musttail 实参）→ 尾调用收到垃圾 | Go：值 receiver/大结构体经尾调用 wrapper 穿透（x10 已验证有 musttail 候选形态）；DSE 删拷贝 → 尾调用读未初始化槽（含指针位 → GC 扫垃圾） | 部分（x10 打 pcdata 区间，不打 byval temp 被 DSE 删） | 尾调用 wrapper 传 >128B 含指针值 + callee 内 GC + 全字段校验 | P1 |
| C2 | [LLVM#191909](https://github.com/llvm/llvm-project/pull/191909)（2026-08 → 两轮 revert → [9073b4d71](https://github.com/llvm/llvm-project/commit/9073b4d71) 修复） | PromoteMemToReg 删除被提升 alloca 的 lifetime 标记时需插 `store undef`，否则 phi 拿到错误初值；实现又引入块索引缓存 bug → **Google/ROCm 下游被炸两轮** | Go 最热路径：单指针/标量局部（每帧都是）被 mem2reg 提升 + gollvm 标记残留 → phi 错值/未定义初值窗口；GC 落在该窗口即扫到垃圾 | ❌ 无（v08 打内联临时槽，不打 mem2reg×lifetime 交互） | 条件分支初始化标量局部 + GC 边界 + 未初始化分支断言 | P1（gollvm 是 Google 下游同源风险面） |
| C3 | [LLVM#33479](https://github.com/llvm/llvm-project/issues/33479)（2017，open） | 跨函数 SROA（标量替换聚合）在 ABI 边界拆结构体传参时 miscompile | Go：聚合按值传参/返回（FCA/byval 拆解）正是 x01/w01 的形态；若 LLVM 对该结构做跨函数 SROA 错位 → 指针字段错位 → GC 扫错 | 部分（x01/w01 打形态正确性，可加差分对照） | x01 形态 + `-O2` 差分 + 逐字段校验（现有框架可复用） | P1 |
| C4 | [LLVM#233212](https://github.com/llvm/llvm-project/issues/233212)（2026-10，open） | LCSSA 声称保持 MemorySSA 却丢了 lifetime 标记 → MSSA 陈旧 → LICM/DSE 读已释放内存（分析层 use-after-free） | Go：循环体内声明局部 + 取址 + 循环出口后使用（Go 合法且常见：循环内闭包/迭代器状态）→ 命中 LCSSA+MSSA 交互 | ❌ 无（v09 打循环重初始化，不打循环出口后使用 + 标记） | 循环体 alloca + 出口后经转义指针读 + GC | P2 |
| C5 | [LSR term-fold](https://github.com/llvm/llvm-project/commit/33330966e)（2023，[#62660](https://github.com/llvm/llvm-project/issues/62660)） | SCEV 推导 bug → LSR terminator folding miscompile（多起：2023-03/06/10 三连） | Go：slice 遍历 + 指针步进 + 终止折叠（`for i, p := range` 优化形态）→ 步进错 → 越界/读错元素 | ❌ 无（无 LSR/循环变换定向场景） | range 步进 + 终止折叠 + 越界/checksum 断言 | P2 |

### D. 机器层（MachineSink / RegisterCoalescer / SelectionDAG）

| # | 来源 | 机制（一句话） | 迁移到 Go 场景的形态 | 本仓覆盖 | P |
|---|---|---|---|---|---|
| D1 | [8ee1419ab](https://github.com/llvm/llvm-project/commit/8ee1419ab)（2020）/ [LLVM#240874](https://github.com/llvm/llvm-project/issues/240874)（2026-11，open） | RegisterCoalescer 类：跨调用丢失向量上半/零扩展 miscompile | Go：浮点/向量（a02 打的 FP ABI 矩阵）× 跨调用存活 → 位模式校验可命中 | 部分（a02 形态存在，可加 -O2 差分位模式断言） | a02 形态差分 + 位模式逐位校验 | P2 |
| D2 | [195050721](https://github.com/llvm/llvm-project/commit/195050721)（2023-10） | AArch64 MachineSink sink-and-fold 默认开启后 CTMark/sqlite3 + GISel miscompile → revert | 后端 pass 默认开关类；本仓靠差分矩阵（AArch64 时 w01 边界矩阵 + s05 生成代码） | 部分（w01/s05 形态可复用） | arm64 构建差分 + 现有 soak | P2 |
| D3 | [LLVM#222894](https://github.com/llvm/llvm-project/pull/222894)（2026-09，closed） | SelectionDAG 跨块 gc.relocate 处理：常量/alloca 未标 live-out → RegisterCoalescer 前后 verifier 错误（GC statepoint 基础设施） | gollvm 不用 statepoint（自建栈图），但 CoreGoLLVM 若引入 statepoint/rewrite 方案此缺陷族直接适用；列入观察 | n/a（不适用当前架构） | — | P2（观察） |

### E. 内联 × 栈槽（历史族）

| # | 来源 | 机制（一句话） | 迁移到 Go 场景的形态 | 本仓覆盖 | P |
|---|---|---|---|---|---|
| E1 | [bz27903](https://bugs.llvm.org/show_bug.cgi?id=27903)（2016，r270559 数据流重写引发） | ThinLTO 导入 + 内联后 StackColoring 数据流错 → 自举 segfault | Go：内联链（wrapper 层层内联，x10/v08 形态）× 同名局部 → 内联后槽合并错位 | 部分（v08 内联边界，未打 LLVM 层槽合并） | 深内联链 + 同名局部 + GC 边界 | P2 |
| E2 | [LLVM 17 ReleaseNotes](https://raw.githubusercontent.com/llvm/llvm-project/llvmorg-17.0.6/llvm/docs/ReleaseNotes.rst) | inliner 的 alloca 合并被移除（"Backend stack coloring should handle cases"）——即 LLVM15 基线仍走 inliner 合并 + StackColoring 两条路径 | 说明性条目：CoreGoLLVM（LLVM15）同时暴露两条槽复用路径的缺陷面 | — | — | — |

## 2. 机制族归纳

1. **lifetime 语义边界族**（A1/A3/B1/B3）：谁有权判"死"——同块重启、goto 回跳、复活读。LangRef 明确 `lifetime.start` 可在 `end` 后再次调用且不改变地址；实现侧（calculateLiveIntervals、前端标记放置、块级折叠）反复在此失守。
2. **槽复用与可观察地址族**（A2/A3/A4/A5）：栈对象地址一旦被比较/记录/逃逸，槽合并就从"不可观察的优化"变成语义破坏。`-lifetime-start-on-first-use`（bz25776 引入的复用增强）是 A4 的直接来源。
3. **标记放置错误族**（B1/B2/B4/B6）：前端插错位置（标签记账）、机器层移动（MachineLICM）、优化提升越过标记（LICM）→ 下游 DSE/StackColoring 按错误区间行事。
4. **分析失效族**（C4/C5/D3）：MemorySSA 陈旧、SCEV 推导错、SelectionDAG 跨块 live-out——不是标记错，是"相信分析的结论"错。
5. **与 goret 槽缺陷的同族关系**：issue2（g01）是 Go 前端自己的"槽生命周期窗口"；本表 = LLVM 各 pass 制造同一窗口的机器。CoreGoLLVM 栈上对象由 GC 扫描，窗口内任何陈旧指针即 `found bad pointer`/对象被提前回收——与本仓 u 系列探针（canary magic + finalizer + clobberfree）直接兼容，候选场景可直接套用现有探针框架。

## 3. 覆盖矩阵（103 场景 × 本表）

| 机制 | 已覆盖（部分） | 空白 |
|---|---|---|
| LLVM 层槽复用/lifetime 标记 | 无（v04/v05/v06/v07/v09 全是 Go 前端零化点，非 LLVM StackColoring） | **全部 A 族** |
| 指针相等/复活读 | z02（uintptrescapes 调用形态） | A2/A3/B2 |
| goto 语法面 | w05（adjustZeroPoint） | B1（lifetime.end 放置） |
| LICM 提升 | z04（守卫内 unsafe 算术，go#82865） | B4（提升过 lifetime.start + 槽复用） |
| 内联 | v08/x10（前端 pcdata/临时槽） | E1/C2（LLVM 层内联槽合并、mem2reg×lifetime） |
| cgo | n07/x07/x08/z06 | A5（setjmp/longjmp） |
| 尾调用 | x10（musttail 候选 pcdata） | C1（DSE 删 byval 拷贝） |
| coroutine | x06（runtime 级栈切换） | B3（块级 lifetime 折叠） |
| 循环变换 | 无 | C5（LSR/SCEV） |

## 4. 候选形态（供 stress 扩批，按 P 级排序）

1. **P0 `llvm01_restart_slot`**（A1+A4）：大 alloca 同块二次 lifetime.start（用循环展开/尾重写形状生成）+ 两段各 noinline+GC 逃逸读 + 两槽地址必不等断言 + `-lifetime-start-on-first-use` 逃逸地址记录 callee。
2. **P0 `llvm02_ptr_equality`**（A2/A3）：双栈数组 disjoint 作用域 + uintptr 相等断言 + 经"相等"指针解引用 + finalizer 探针（LLVM15 实测命中族，最先做）。
3. **P0 `llvm03_escaped_merge`**（A4/B2）：连续局部传址给记录地址的 noinline callee + 跨调用地址/内容比对 + GC。
4. **P0 `llvm04_goto_end`**（B1）：goto 回跳 + 标签首个 cleanup 前 + 取址存全局 + 回跳后经全局读 + DSE 删写断言 + GC。
5. **P1 `llvm05_hoist_itab`**（B4）：循环双接口局部 + 循环不变量 itab load + 槽复用 + 调用结果断言。
6. **P1 `llvm06_setjmp_slot`**（A5，cgo）：C setjmp/longjmp 跨 Go 回调 + 双分支栈对象 + longjmp 后转义指针校验。
7. **P1 `llvm07_mem2reg_lifetime`**（C2）：条件分支初始化标量局部 + GC 边界 + 未初始化分支断言 + phi 值校验。
8. **P1 `llvm08_musttail_dse`**（C1）：尾调用 wrapper 传 >128B 含指针值 + callee 内 GC + 全字段校验。
9. **P2 `llvm09_loopcarry_use`**（C4）：循环体 alloca + 出口后经转义指针读 + GC。
10. **P2 `llvm10_lsr_step`**（C5）：range 指针步进 + 终止折叠 + checksum/越界断言。
11. **P2 `llvm11_machine_marker`**（B6/D1/D2）：大帧分支 marker 位形矩阵 + FP 位模式 + 差分兜底（不可直接构造，靠 soak+差分）。

## 5. 来源

- [bz15707 StackColoring 忽略第二次 lifetime.start](https://bugs.llvm.org/show_bug.cgi?id=15707) / 修复 [d2c42d76](https://github.com/llvm/llvm-project/commit/d2c42d766d9b)（2013-05-15）
- [LLVM#57725 incorrect stack slot merging](https://github.com/llvm/llvm-project/issues/57725)（2022-09）
- [LLVM#45725 = bz46380 icmp×lifetime 语义](https://github.com/llvm/llvm-project/issues/45725) / [bz46380](https://bugs.llvm.org/show_bug.cgi?id=46380) / [rust#107975 相等指针比较不相等（LLVM 15.0.7）](https://github.com/rust-lang/rust/issues/107975)
- [LLVM#132085 lifetime-start-on-first-use 错并](https://github.com/llvm/llvm-project/issues/132085)（2025-03）；选项缘起 [bz25776](https://bugs.llvm.org/show_bug.cgi?id=25776)
- [LLVM#234781 Rust -O1 结果错（bisection 锁定 stack-coloring）](https://github.com/llvm/llvm-project/issues/234781) / [rust#164667](https://github.com/rust-lang/rust/issues/164667)
- [LLVM#235647 setjmp/longjmp 槽合并](https://github.com/llvm/llvm-project/issues/235647)（2026-10）/ [BasicAA longjmp 重入修复 e2a6fc57b](https://github.com/llvm/llvm-project/commit/e2a6fc57b)
- [LLVM#241287 goto×lifetime.end miscompile](https://github.com/llvm/llvm-project/issues/241287)（2026-11）
- [LLVM#99887 lifetime.end×DSE wrong code](https://github.com/llvm/llvm-project/issues/99887)（2024-07）
- [LLVM#241269 coroutine 块级 lifetime 折叠](https://github.com/llvm/llvm-project/issues/241269)（2026-11）
- [LLVM#235544 LICM 提升 vptr load 过 lifetime.start](https://github.com/llvm/llvm-project/issues/235544)（2026-10）
- [r234581 revert（Chromium miscompile）1c565c31b](https://github.com/llvm/llvm-project/commit/1c565c31b) / [re-revert dc012fa26](https://github.com/llvm/llvm-project/commit/dc012fa26)
- [MachineLICM 移动 lifetime 标记修复 647a5fca](https://github.com/llvm/llvm-project/commit/647a5fcae7aa)（2026-07）
- [LLVM#56435 musttail×DSE](https://github.com/llvm/llvm-project/issues/56435)（2022-07）
- [PromoteMemToReg×lifetime：191909](https://github.com/llvm/llvm-project/pull/191909) / [revert 218804](https://github.com/llvm/llvm-project/pull/218804) / [修复 224617](https://github.com/llvm/llvm-project/commit/9073b4d71)（2026-08~09，Google/ROCm 下游）
- [LLVM#33479 跨函数 SROA miscompile](https://github.com/llvm/llvm-project/issues/33479)（2017）
- [LLVM#233212 LCSSA×MemorySSA×lifetime UAF](https://github.com/llvm/llvm-project/issues/233212)（2026-10）
- [LSR/SCEV miscompile 测试 33330966e](https://github.com/llvm/llvm-project/commit/33330966e) / [LSR term-fold #62660](https://github.com/llvm/llvm-project/issues/62660)（2023）
- [RegisterCoalescer 零扩展 miscompile 8ee1419ab](https://github.com/llvm/llvm-project/commit/8ee1419ab)（2020）/ [LLVM#240874 向量跨调用丢半](https://github.com/llvm/llvm-project/issues/240874)（2026-11）
- [MachineSink sink-and-fold revert 195050721](https://github.com/llvm/llvm-project/commit/195050721)（2023-10）
- [DAG 跨块 gc.relocate 修复 #222894](https://github.com/llvm/llvm-project/pull/222894)（2026-09）
- [bz27903 ThinLTO+内联+StackColoring segfault](https://bugs.llvm.org/show_bug.cgi?id=27903)（2016）
- [LLVM 17 ReleaseNotes：移除 inliner alloca merging](https://raw.githubusercontent.com/llvm/llvm-project/llvmorg-17.0.6/llvm/docs/ReleaseNotes.rst)
- [LangRef llvm.lifetime.start/end 语义（end 后可再次 start）](https://raw.githubusercontent.com/llvm/llvm-project/release/19.x/llvm/docs/LangRef.rst)
- 本仓锚点：`issue/issue_x05.md`（CoreGoLLVM 2.0.6 / LLVM 15.x，goret 脏槽 UAF）、`stress/README.md`（103 场景清单）
