# 检索驱动批次（b01–b12）：四路经典 UAF 检索的未覆盖缺口

> 依据 `docs/research/search_{gc_uaf,gccgo_uaf,jit_gc_bugs,llvm_uaf}.md`（websearch 被 403 时改用 curl 直查 tracker/API，条目均已核验）。
> 与现有 103 场景逐条对照后去重，12 个不重叠；优先 LLVM 后端层（CoreGoLLVM = gollvm = LLVM 15.x 后端，lifetime/栈着色/DSE 直接作用在 Go 栈对象上）。

| ID | 场景 | 来源 | 机制 |
|---|---|---|---|
| b01 | llvm_lifetime_restart | PR15707/#57725 | 同一 alloca 块内 lifetime.end→start 二次重启，StackColoring 只认第一次 start → 槽错并 → 陈旧指针 |
| ~~b02 llvm_dse_lifetime_goto~~ | #241287/#99887 | **移除**：仅经 uintptr 读已死栈槽属 Go 规范 UB（stock 编译器有权复用槽），无法作判据；goto+标签+合法指针观察者形态与 v04 同族，不新增 |
| b03 | llvm_itab_load_hoist | #235544 | 循环双接口局部，LICM 把 itab load 提升过 lifetime.start → 槽复用后读旧 itab 调错方法 |
| b04 | llvm_musttail_byval_dse | #56435 | 尾调用 wrapper 传 >128B 含指针值，DSE 删掉写 byval temp 的 memcpy → 尾调用收垃圾 |
| b05 | llvm_mem2reg_phi | #191909/#224617 | 标量局部被 PromoteMemToReg 提升而 lifetime 标记删除不当 → phi 错值 |
| b06 | gccgo_defer_closure_store | gofrontend afac7d7b | 局部赋值仅被 defer 闭包读，`-O1/-O2` 删 store（liveness 不达后端） |
| b07 | gccgo_direct_iface | go#52870 | pointer-shaped 值（struct{*N}/chan/map/func）直存接口 data word，值方法 stub、歧义提升错 |
| b08 | gccgo_receiver_snapshot | gofrontend 4bdff733 | `defer r.M()` 的 receiver 应在语句期快照；thunk 未拷贝 → 执行期读错 receiver |
| b09 | gc_hiter_map_iter | go#9384/#20029 | map 迭代器 hiter 栈槽生命周期：迭代体内分配+GC 扫到陈旧 hiter |
| b10 | gc_struct_copy_wb | go#71228（1.22/1.23 backport） | 整 struct 拷贝（栈→堆）漏写屏障 → zombie object |
| b11 | gc_prove_ptr_rewrite | go#71932 | prove 消边界检查后重写指针地址运算（`&t[i*j-1]`→`&t[i*j]`），GC 落在中间 |
| b12 | gc_atomic_result_reg | .NET#133843 | atomic 结果/比较值仅存寄存器，紧循环并发 GC 窗口 → 提前回收 |

## 验收

固定轮数 + 3s soak/window + `-race`；b07/b10/b12 需 `requires: [reflect]`（b07 用 reflect.Type.Method 校验）；全部官方 Go 1.24.1 合法程序（必须全绿）；任何崩溃/canary 失配即命中。
