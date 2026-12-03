# 审计驱动批次（a01–a14）：五维审计产出的 P0/P1 缺口

> 依据 `docs/research/audit_{runtime_core,stdlib_surface,frontend_types,concurrency,abi_arch}.md`。
> 交叉去重后选 14 个不重叠的空白。

| ID | 场景 | 来源审计 | 为什么空白 |
|---|---|---|---|
| a01 | pinner_lifecycle | runtime_core #2 | 全 89 场景零 `runtime.Pinner`；Pin 后跨 GC + Unpin 后 finalizer 断言 |
| a02 | fp_abi_matrix | abi_arch #2 | w01 只打整数参数；浮点参数/返回/寄存器保活零覆盖（双架构） |
| a03 | cgo_ptrarg_liveness | abi_arch #3 | n07/x07/z06 的 cgo 参数全是标量；Go 指针跨 C 调用存活（另一线程 GC）零覆盖 |
| a04 | worksteal_runnable_storm | concurrency G1 | w07 故意分块唤醒绕开"海量一次性唤醒 + GC + GOMAXPROCS 切换" |
| a05 | generic_deep_shapes | frontend #1 | 泛型方法(独立类型参数)/泛型闭包/递归泛型/泛型 chan·map 字段/`v.(T)` 断言/`~[]byte|~string` 联合约束 |
| a06 | iface_embed_itab_churn | frontend #2 | 多层嵌入提升(歧义)/数十类型单接口 itab churn+GC/接口↔接口矩阵/接口作 map key |
| a07 | directive_matrix | frontend #3 | 指令只用过 3 条；noescape/nosplit/nocheckptr/registerparams 形态零覆盖 |
| a08 | gfree_stack_pool | runtime_core #5 | goroutine 创建/退出风暴按**栈深分组**复用 gFree 不同尺寸栈段 |
| a09 | atomic_ptr_chain_value | concurrency G2 | 无锁链 CAS 推入/摘除 + GC；atomic.Value 全库零覆盖 |
| a10 | signal_notify_matrix | stdlib #4 | os/signal.Notify(SIGUSR1/2)+Stop/Reset+GC 穿插零覆盖（n06 只打原始信号） |
| a11 | math_big_pipeline | stdlib #2 | 1024-bit Mul/ModExp/GCD + 别名写 `x.Mul(x,y)`，limbs 是指针对象 |
| a12 | panic_semantics_matrix | frontend #5 | `panic(nil)`(1.21 PanicNilError)/panic 大值/error/recover 断言 + 展开中 GC |
| a13 | slices_sortfunc_delete | stdlib #5 | `slices.SortFunc([]*Big)` 比较器内 GC + `slices.Delete` 重叠区间（pdqsort 内部 unsafe） |
| a14 | tinyalloc_span_bits | runtime_core #6 | ≤16B 共享字部分释放后复用 + >32KB span 位图边界，跨 GC 断言 |

## 验收

固定轮数 + 3s soak/window + `-race`；a02/a04 在 window 与 soak 都要过；a03/a10 标 requires（cgo/unix）按能力；a05 标 requires: [generics]；全部官方 Go 1.24.1 上必须全绿（合法程序）。
