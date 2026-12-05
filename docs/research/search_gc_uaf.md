# gc 编译器/运行时历史经典 UAF 类缺陷补充调研（超出已收录 18 条）

> 2026-12-05。检索面：golang/go issue tracker（GitHub Search API，label:compiler/runtime + 20 组关键词：invalid/bad pointer、found pointer to free object、miscompile、liveness、escape、inline、devirtualization、bounds check、write barrier、append/growslice、map iteration、loopvar/range、KeepAlive、constant folding、dead code elimination、PGO、method value、checkptr、zero-length、rematerialize 等）+ `test/fixedbugs/issueNNNNN.go` 复现文件逐条核对 + issue 正文抽读。
> 说明：本环境 WebSearch 工具不可用（403），中文社区/博客检索无法进行；已改用「issue 正文 + fixedbugs 复现」作为一手来源（每条机制均有代码级依据）。中文深度分析可后续补充（见文末 TODO）。
> 分工：`stress_history_bugs.md` 已收录 18 条（10353/16249/22458/30476/37688/37782/41816/44623/75477/75778/82865/34684/57170/68220/80799/79592 等）；`search_gccgo_uaf.md` 覆盖 gofrontend/gccgo 侧。本文收录**gc 工具链侧**其余经典缺陷。
> 对照：本仓 stress 103 场景（`stress/README.md`：s01–s06/n01–n12/u01–u12/x01–x14/g01–g06/y01–y10/z01–z09/w01–w12/v01–v10/a01–a14）。

## 1. 缺陷条目表

| # | 来源 | 机制（一句话） | 本仓覆盖 | 候选新场景形态 | P |
|---|---|---|---|---|---|
| 1 | [go#9384](https://github.com/golang/go/issues/9384)（2014，runtime） | map 迭代的 **hiter 栈槽**在迭代体内 safepoint（如 makemap）被 GC 扫描时含陈旧/未初始化指针（`it.value` 第二字）→ `garbage collector found invalid heap pointer` | **未覆盖**（n02/u12 打 map 扩容/遍历/删除行为，从不注入"迭代体内首行分配+GC"、不打 hiter 槽本身） | **n02 扩展**：`for k,v := range m { if k==x {continue outer}; newM[k]=...; runtime.GC() }`（GC 落在 mapiternext 后第一写点）+ 脏栈预热（dirtyRec 同深下降铺 hiter 槽）+ window profile（漏清/误标即 panic）；叠加 20029 的 VARKILL 形态 | P0 |
| 2 | [go#20029](https://github.com/golang/go/issues/20029)（2017，cmd/compile liveness） | 歧义存活变量（内层 range 的 **hiter**）在 VARKILL 处未清零 → GC 扫到旧迭代器字段 | **未覆盖**（同上，无"VARKILL 时刻 GC 注入"） | 与 #1 合并为 **map 迭代器栈槽生命周期族**：嵌套 range + `continue outer` 破出 + 循环底 GC 注入 + hiter 槽 canary 断言 | P0 |
| 3 | [go#83504](https://github.com/golang/go/issues/83504)（2026，**open**，cmd/compile escape） | 逃逸分析把 `b.buf = b.buf[:]` 判为 no-op self-assign，**忽略同一 multi-value 赋值里闭包 retarget 把 b 改指 global** → backing 留在栈上，global.buf 指向死栈帧 → 悬空/栈帧复用后读坏数据 | **未覆盖**（z08 五形态：闭包/append/装箱/方法值/泛型 `&v`，无 self-assign+retarget 形态） | **z08 扩展**：holder 复刻——局部 `[32]uint64` 切片存入 struct，`b = &local; a, b.buf = f(), b.buf[:]` 句中 retarget 闭包改 `b=&global`；返回后 GC；经 global 读 canary（栈帧复用处再分配同尺寸对象填 badVal）+ finalizer 断言 | P0 |
| 4 | [go#71228](https://github.com/golang/go/issues/71228)（2025，cmd/compile，1.22–1.23 backport 71229/71230） | 含指针 struct（`S{a,b string; ptr *T}`，ptr 指 512B 堆对象）的整拷贝 `*dst = *sp`（栈→堆；前有 `_ = *dst` 提前 nil check）编译器漏插指针槽写屏障 → 老→新指针无屏障 → 新对象被回收（zombie report，~5% 复现率） | 部分（y07 打 typedmemmove 运行时各路径；w10 打 WB 地址判定删除；**未打"编译期 WB 生成在 nil-check/整拷贝折叠路径的省略"**） | **u01/y07 扩展**：f 复刻（`_ = *dst` 提前 nil check + `*dst = *sp` 整拷贝，sp.ptr=young canary）+ 多 worker 老→新高频 + GC storm + window profile zombie 探针（GOMAXPROCS=2 复刻原条件） | P0 |
| 5 | [go#71932](https://github.com/golang/go/issues/71932)（2025，cmd/compile prove/SSA，arm64 复现） | prove 消掉边界检查后，`p := &t[i*j-1]` 被重写为 `q := &t[i*j]; *(q-1)=0`，**q（指向对象末端外）在中间 safepoint 存活** → `found pointer to free object` | **未覆盖**（x02 打局部数组 liveness；z04 打 LICM 移出守卫；未打"prove 重写地址计算 + 中间 safepoint 的越界一指针"） | **z04 扩展**：fixedbugs 复刻（noinline + prove 消 bounds + 两次 GC 间指针驻留）+ `&t[i*j-1]`/`&t[i*j]`/负下标三变体 + amd64/arm64 双跑 + canary | P0 |
| 6 | [go#43292](https://github.com/golang/go/issues/43292)（2020，cmd/compile devirt；fixedbugs issue43292.go） | 接口被 chan recv/select **重赋值**后调用 `i.M()`，devirtualization 仍按初始化时的具体类型直接调用 → 调错方法/runtime panic（三种赋值形态） | **未覆盖**（y05 打接口 3 实现派发与尾调用，无"重赋值+devirt 陈旧类型"形态；a05/a06 无） | **y05 扩展**：`i := I(A{}); i, ok = <-b`（chan/select/`i,ok=` 三形态，b 送 B{}）后 `i.M()`，A/B 方法返回不同 magic；devirt 前后对照 + GC 注入 | P1 |
| 7 | [go#78404](https://github.com/golang/go/issues/78404)/[#78409](https://github.com/golang/go/issues/78409)（2026，cmd/compile devirt，1.26 回归） | 泛型值嵌入 struct 的提升方法在**死分支**赋值另一实现后，devirt 按首个赋值的类型直接调用 → 误 panic（方法表/类型推理错误） | **未覆盖**（同 #6） | 并入 #6 devirt 族：加泛型 `Iface[IO any]` + 死分支 `val = &Impl2{}` 变体 | P1 |
| 8 | [go#83238](https://github.com/golang/go/issues/83238)（2026，cmd/compile，386/arm/mips64/ppc64） | **WB 标志 load 与其 test 之间**的 inline mark nop 是异步抢占点：preempt 落此并等 GC 周期后恢复 → 用旧标志值做**无屏障** store → 可达对象被回收（flag load/test 非原子，amd64 免疫） | **未覆盖**（u01/n04 打屏障执行与改边存活性；未打"屏障被抢占窗口跳过"） | **u01 扩展**：`p.recordLine(&line)` 循环（栈局部指针写堆字段 + 调用点 GC）+ SIGURG 洪水 + GC storm + 活对象存活断言；CoreGo 后端若把 WB 拆成 load/test 两指令同样成立（后端对照面） | P1 |
| 9 | [go#83501](https://github.com/golang/go/issues/83501)（2026，cmd/compile，1.27 回归；fixedbugs issue83501.go） | **就地 append 先写目标 slice header 再写新元素**：当目标恰是源 slice 自身元素（`s[1]=s[:1]; s[1]=append(s[1],...)`）时元素写覆盖刚写的 header → len/cap/内容静默错（S/T/A/E 四形态） | **未覆盖**（y07 打 typedmemmove/append 扩容路径；未打"append 目标=自身元素"的自别名形态） | **y07 扩展**：S/T/A/E 四形态复刻 + 指针字段变体 + 每步 GC 注入 + len/cap/canary 断言 | P1 |
| 10 | [go#81612](https://github.com/golang/go/issues/81612)（2026，cmd/compile，1.27 回归） | append 构造的 slice 上连续两次 `&slice[i].Field` 被**复用同一 memo 临时** → 第二个指针别名第一个（静默错值/别名损坏） | **未覆盖**（同 #9 的 append 优化族） | 并入 #9 族：`s := append(s, e); p1 := &s[i].F; p2 := &s[j].F` 断言 p1≠p2 且各指各字段 | P1 |
| 11 | [go#83209](https://github.com/golang/go/issues/83209)（2026，cmd/compile，1.27 回归；fixedbugs issue83209.go） | `append(f(), make([]T, g())...)` 中 f/g 被内联后**求值顺序错乱，丢副作用**（先求长度后求源） | **未覆盖**（v08 打内联临时槽扫描，不打 append+内联求值序） | **v08 扩展**：fixedbugs 复刻 + 副作用计数变体（GC 注入在 f/g 内）+ 泛型 T | P1 |
| 12 | [go#11053](https://github.com/golang/go/issues/11053)（2015，cmd/compile escape；fixedbugs issue11053.dir） | **内联生成的接口方法包装**（`func (T) Add` 内联 `p.Int32`）**未做逃逸分析** → 包装内参数取址 `&i` 未被识别逃逸 → 栈地址经接口返回调用方 | **未覆盖**（z08 五形态无"内联方法包装跳过逃逸分析"；v08 打内联临时槽不打出栈地址逃逸） | **z08/v08 扩展**：`p.Int32` 复刻（可内联函数 `return &i` 经接口方法包装跨包返回）+ 返回后 GC + 经返回指针读 canary + `-m` 逃逸输出断言 | P1 |
| 13 | [go#61730](https://github.com/golang/go/issues/61730)（2023，cmd/compile staticinit/escape，go1.20.x 上报） | `[...][][]int` 大复合字面量初始化**把栈临时对象的 slice header 写进全局变量**（中间步骤 MOV 栈地址进全局，初始化完成前全局即含栈指针 → GC 落此窗口即悬空） | **未覆盖**（y08 打全局 gcprog/反射物化，不打"复合字面量初始化中间态持栈指针"） | **y08 扩展**：多形态全局复合字面量（嵌套 slice/interface 装箱/取址字段）+ main 首行 GC + 全局内容 canary 校验 | P2 |
| 14 | [go#80706](https://github.com/golang/go/issues/80706)（2026，cmd/compile，1.26.0–1.26.5 回归，darwin/arm64） | range 索引变量在**局部数组字面量取元素 + 同复合字面量内接口方法调用**组合下被误编译 → string header 损坏（len 上千/乱码）；linux/amd64 不复现 | **未覆盖**（a05 打泛型形态；无"range 变量×数组字面量×接口调用"组合） | **a05 扩展**：worldsShape 复刻 + 变体（接口调用改 GC 调用/赋值序交换）+ arm64 跑面；range 1.22 语义族锚点 | P2 |
| 15 | [go#79236](https://github.com/golang/go/issues/79236)（2026，cmd/compile；fixedbugs issue79236.go） | **零尺寸数组** `[2][0]int`/`[0][2]int` 的下标越界检查缺失 → 越界读写被静默放行（邻接内存/越界写面） | **未覆盖**（n03/x14 打 zero-size 对象的 finalizer/weak，不打零尺寸数组下标） | **a14 扩展**：a1/a2/a3 三形态 + 越界写后邻接 canary 校验 + GC | P2 |
| 16 | [go#83502](https://github.com/golang/go/issues/83502)（2026，cmd/compile SSA rules） | 泛型移位折叠规则 `((x >> c) & d) << e` 把 shift count 当有符号比较**无 bounds 守卫** → `s[idx]` 巨下标越界读（内存损坏级） | **未覆盖**（a13 打 slices 泛型实例化，不打 SSA 移位规则守卫） | **a13 扩展**：readAt 复刻（移位折叠 + 守卫依赖）+ 边界值种子 + GC 注入 | P2 |
| 17 | [go#69614](https://github.com/golang/go/issues/69614)（2024，**open** 未定位） | **PGO 构建**下 biogo-igor 结果错值（PGO 内联/devirt 热路径疑似误编译） | **未覆盖**（全仓无 PGO 构建面） | **新场景（PGO）**：-pgo 双构建对照——热路径内联/接口 devirt 密集 workload，PGO 与非 PGO 输出逐字段一致断言（PGO 侧潜在误编译探测） | P2 |
| 18 | [go#83372](https://github.com/golang/go/issues/83372)（2026，**open**） | **泛型方法 + 闭包 + 栈增长**组合下 SIGSEGV（pc=0x100000000；-N -l 不复现，优化敏感） | **未覆盖**（a05 泛型形态无"泛型方法经闭包调用 + morestack"） | **a05 扩展**：dupok 复刻（泛型方法经闭包 + q.Twice 调用 + 深递归促栈增长）+ GC 穿插 | P2 |
| 19 | [go#19078](https://github.com/golang/go/issues/19078)（2017；fixedbugs issue19078.go） | defer 使**返回槽被标记 live**：`identity(u)` 写坏的 uintptr 槽 + 带 defer 的调用复用同槽（参数经 `sink=&x` 堆提升）→ GC 扫无效指针 | 部分（g01/y01/v01 打"槽未清零"与 defer 写槽；19078 的"堆提升参数+defer 返回槽 liveness"组合未显式打） | **g 系列扩展**：liveReturnSlot 复刻——同槽先装非指针再经带 defer 的堆提升参数调用复用 + GC 注入 + 零值断言 | P2 |
| 20 | [go#16095](https://github.com/golang/go/issues/16095)（2016；fixedbugs issue16095.go，16249 同族） | panic 展开后 deferreturn 把**堆提升结果**拷回栈，读取的栈槽在 runtime.GC 调用期未标 live → 对象被回收+同 size 重分配+clobber → 拷回垃圾 | 部分（z01/g01 族：16249 已录"部分"；16095 的 panic 路径形态未打） | 并入 z01 族：x05 扩展——panic 展开 + deferreturn 拷回 + 对象回收探测 | P2 |
| 21 | [go#8036](https://github.com/golang/go/issues/8036)（2014；fixedbugs issue8036.go） | **同值 store 被当冗余消除**：返回槽栈映射依赖逐字段 store 落槽（`t.Y = t.X`），优化器视其为冗余不落槽 → 槽内残留前一帧的非指针值 → GC 漏扫指针 | 部分（w10 打 WB 删除的地址判定；未打"自赋值/冗余 store 消除对栈槽初始化"） | **w10 扩展**：F 复刻（返回 struct 逐字段自赋值 + 首字段 newint 内 GC）+ 槽位逐字段 canary | P2 |
| 22 | [go#63657](https://github.com/golang/go/issues/63657)（2023，**-race 构建**；fixedbugs issue63657.go） | **-race** 下地址计算 `&x.b` 上浮到 nil check 之前 → race 插桩把 nil+offset 的无效指针留在栈槽 → GC 扫到 / `invalid pointer found on stack` | **未覆盖**（stress 层无 -race 常驻构建面；w08 仅自查 race-free；CoreGo 工具链暂不带 race 时低优先） | 备注类：a12 可加 -race 对照跑法（mustPanic 复刻 + 断言 panic 而非 GC 崩溃） | P2 |
| 23 | [go#16996](https://github.com/golang/go/issues/16996)（2016，liveness 泄漏方向） | **variadic 调用**的实参被活到函数结束（打包切片）→ 对象收集延迟（反向 UAF：泄漏） | 部分（z01 打 KeepAlive 提前回收；未打"variadic 打包导致的过度保活"） | 备注类：finalizer 提前触发=FAIL 的对称面（应触发却未触发=FAIL）可作 n03 变体 | P2 |
| 24 | [go#64111](https://github.com/golang/go/issues/64111)（2023） | fmt `%T` 打印 cgo 包装的 `void*` 时 `bad pointer in frame fmt.(*pp).printValue`（cgo+reflect 栈映射边界） | 部分（w11 打 stdlib 管线，无 cgo+fmt 组合；n07/a03 打 cgo 但无 reflect 打印路径） | 备注类：a03 变体——cgo 指针值经 `fmt.Sprintf("%T/%v")` + GC | P2 |
| 25 | [go#65309](https://github.com/golang/go/issues/65309)（2024，runtime） | `marked free object in span` 指向 `runtime.gopark` 变量：gopark 帧栈槽陈旧引用保活已回收对象（Go 1.16 用户现场，根因未完全公开定位） | 部分（u02 打挂起点持针（Gosched/channel/sleep），gopark 帧本身与陈旧槽复用未打） | 备注类：u02 可加"阻塞挂起+槽位改写+GC"陈旧引用形态 | P2 |

## 2. 未覆盖项汇总（新场景立项建议，前 8 为头条）

| 候选场景 | 瞄准机制 | P | 归口 |
|---|---|---|---|
| map 迭代器栈槽生命周期（迭代体首行 GC + VARKILL 注入 + 脏槽预热） | 条目 1/2：hiter 槽未清零/歧义存活 | P0 | n02/u12 扩展（或新 u 场景） |
| 逃逸 self-assign + 同句 retarget（全局持栈指针） | 条目 3：escape.assignList 误判 | P0 | z08 扩展 |
| 整 struct 拷贝 WB 省略（提前 nil check + 512B 拷贝 + 并发 GC） | 条目 4：编译期 WB 生成缺槽 | P0 | u01/y07 扩展 |
| prove 重写地址计算 + 越界一指针驻留 safepoint | 条目 5：BCE 后指针形状变换 | P0 | z04/x02 扩展 |
| devirt 陈旧类型（chan/select 重赋值 + 泛型死分支） | 条目 6/7：devirtualization 误判 | P1 | y05 扩展 |
| WB 标志 load/test 抢占窗口 | 条目 8：屏障被异步抢占跳过 | P1 | u01 扩展 |
| append 自别名就地写（header 先写/元素覆盖/memo 别名/求值序） | 条目 9/10/11：append 优化族（1.27 回归族） | P1 | y07/v08 扩展 |
| 内联方法包装跳过逃逸分析（栈地址经接口返回） | 条目 12：inline×escape×wrapper | P1 | z08/v08 扩展 |
| 复合字面量初始化中间态持栈指针 | 条目 13 | P2 | y08 扩展 |
| range 变量×数组字面量×接口调用（1.26 回归） | 条目 14 | P2 | a05 扩展 |
| 零尺寸数组 bounds / 移位折叠守卫 | 条目 15/16 | P2 | a14/a13 扩展 |
| PGO 双构建对照（热路径误编译探测） | 条目 17 | P2 | 新场景 |
| 泛型方法×闭包×栈增长 | 条目 18 | P2 | a05 扩展 |

## 3. 检索未命中的机制（诚实记录）

- **copy elision 错误**：gc 工具链未检索到独立经典 UAF 条目；RVO/defer 消拷贝缺陷面已由 D19/y04/g 系列覆盖，gccgo 侧见 `search_gccgo_uaf.md`。
- **string 拼接逃逸**：未检索到独立经典条目；最接近为 [go#69710](https://github.com/golang/go/issues/69710)（1.23 起 string data 为 nil + len 损坏，windows 现场，疑外部代码/cgo 构造字符串，未定位为编译器缺陷）。
- **growslice 指针**：编译器侧见条目 9/10；运行时侧 [go#75209](https://github.com/golang/go/issues/75209)（growslice 未计入 gc.MallocHeaderSize 的 size class 取整，2025 已修）属 allocator 算术缺陷，不立项。
- **常量折叠指针**：未检索到指针专用条目；常量折叠误编译见 [go#82786](https://github.com/golang/go/issues/82786)（MVNshiftRA 丢补码，arm）与条目 16（移位规则）。
- **dead code 移除带指针**：条目 21（冗余 store 消除 vs 栈扫描）+ [go#54625](https://github.com/golang/go/issues/54625)（OpInlMark 被 SSA DCE 移除 → inline tree 无效，2022 开放）备注。
- **栈对象 remat**：30476 已覆盖（z01）；[go#67911](https://github.com/golang/go/issues/67911)（regalloc remat 残留死指令，非 UAF）备注。
- **map 迭代器并发写**：迭代并发写自 1.6 起为 throw 检测（concurrent map iteration and map write），非静默 UAF；静默面即条目 1/2。
- **架构限定条目**（收录但不立项）：[go#62507](https://github.com/golang/go/issues/62507)（plan9 invalid pointer，open）、[go#51101](https://github.com/golang/go/issues/51101)（riscv64 指针差被标为指针）、[go#75477](https://github.com/golang/go/issues/75477)（mips64 zerorange，已录）、[go#83465](https://github.com/golang/go/issues/83465)（findwghi 栈收缩 off-by-one，open）。
- **泄漏方向（反向 UAF）**：[go#68488](https://github.com/golang/go/issues/68488)（slices.Clone 零长切片保活整块 backing，CL 598875 修）——零长切片族的 liveness 面，可作 n03 finalizer 断言变体。

## 4. 来源

- [go#9384 bad pointer due to map iteration](https://github.com/golang/go/issues/9384)
- [go#20029 zero at VARKILLs of ambiguously live variables](https://github.com/golang/go/issues/20029)（fixedbugs/issue20029.go）
- [go#83504 escape self-assignment multi-value retarget](https://github.com/golang/go/issues/83504)
- [go#71228 broken write barrier](https://github.com/golang/go/issues/71228)（backport [#71229](https://github.com/golang/go/issues/71229)/[#71230](https://github.com/golang/go/issues/71230)）
- [go#71932 prove/BCE 越界一指针](https://github.com/golang/go/issues/71932)（fixedbugs/issue71932.go）
- [go#43292 bad devirtualization](https://github.com/golang/go/issues/43292)（fixedbugs/issue43292.go）；[go#78404](https://github.com/golang/go/issues/78404)（fixedbugs/issue78404.go）
- [go#83238 WB flag load/test 抢占点](https://github.com/golang/go/issues/83238)
- [go#83501 in-place append header first](https://github.com/golang/go/issues/83501)（fixedbugs/issue83501.go）；[go#81612](https://github.com/golang/go/issues/81612)（fixedbugs/issue81612.go）；[go#83209](https://github.com/golang/go/issues/83209)（fixedbugs/issue83209.go）
- [go#11053 inlined method wrapper escape](https://github.com/golang/go/issues/11053)（fixedbugs/issue11053.dir）
- [go#61730 stack pointer into global](https://github.com/golang/go/issues/61730)
- [go#80706 range 变量×数组字面量](https://github.com/golang/go/issues/80706)
- [go#79236 zero-size bounds](https://github.com/golang/go/issues/79236)（fixedbugs/issue79236.go）；[go#83502](https://github.com/golang/go/issues/83502)（fixedbugs/issue83502.go）
- [go#69614 PGO 误编译](https://github.com/golang/go/issues/69614)；[go#83372](https://github.com/golang/go/issues/83372)
- [go#19078](https://github.com/golang/go/issues/19078)（fixedbugs/issue19078.go）；[go#16095](https://github.com/golang/go/issues/16095)（fixedbugs/issue16095.go）；[go#8036](https://github.com/golang/go/issues/8036)（fixedbugs/issue8036.go）；[go#63657](https://github.com/golang/go/issues/63657)（fixedbugs/issue63657.go）
- [go#16996](https://github.com/golang/go/issues/16996)；[go#64111](https://github.com/golang/go/issues/64111)；[go#65309](https://github.com/golang/go/issues/65309)；[go#69710](https://github.com/golang/go/issues/69710)；[go#68488](https://github.com/golang/go/issues/68488)；[go#54625](https://github.com/golang/go/issues/54625)；[go#75209](https://github.com/golang/go/issues/75209)；[go#67911](https://github.com/golang/go/issues/67911)；[go#62507](https://github.com/golang/go/issues/62507)；[go#51101](https://github.com/golang/go/issues/51101)；[go#83465](https://github.com/golang/go/issues/83465)；[go#82786](https://github.com/golang/go/issues/82786)

## TODO（检索面受环境限制的部分）

- WebSearch 工具 403、Bing/segmentfault 无有效返回 → **中文社区/英文博客深度分析**（datasea/segmentfault/公众号类）未完成；待网络可用后按关键词「Go 编译器 栈扫描 坏指针 / GC 崩溃 分析 / 写屏障 漏标」补一轮并回填 §1 备注列。
