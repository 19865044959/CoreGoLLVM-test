# 第六批（w01–w08）：机制级空白

> 依据：z01–z09 无命中后的再审视。结论：不是"类"没覆盖，而是若干**编译机制的具体边界**从未被压到——
> 参数寄存器溢出边界的**精确计数**（且 arm64 与 amd64 不同；issue1 正是 arm64-only）、defer 记录中的**按值大拷贝**、
> 大值类型的 map 桶扫描、**MB 级帧**的栈复制、goto 形态的 zero-point、byval 参数**取址逃逸**、海量 goroutine 同时扫描、大值 channel 关闭竞态。

| ID | 场景 | 机制空白 | 优先级 |
|---|---|---|---|
| w01 | abi_arg_boundary_matrix | 参数个数/聚合拆分恰好越过寄存器边界的**精确点**（amd64 6 个整数寄存器 / arm64 8 个）；混合指针+标量；byval>128B；返回混合寄存器+goret。按 GOARCH 参数化边界值 | P0 |
| w02 | defer_byval_copies | `defer f(bigByVal)`：defer 时**按值拷贝**大结构（含指针）进 defer 记录（栈上）；深递归 × 多个大拷贝 defer × 递归中栈增长 × defer 执行时 GC | P0 |
| w03 | map_large_value_gc | `map[K]BigVal`（value >128B、含指针）：百万级插入触发桶扩容搬移、删除重插、并发遍历 + GC；大值类型的桶位图/gcprog/typedmemmove | P0 |
| w04 | megaframe_growth | **1–8MB 栈帧**（稀疏指针数组）触发超大型 morestack 栈复制；帧内 GC、多帧递归、收缩 | P0 |
| w05 | goto_cfg_zero_point | goto/标签/switch fallthrough 构成的复杂 CFG 中 alloca zero point 调整（gollvm adjustZeroPoint 的敏感形态）；跨标签指针局部 | P1 |
| w06 | byval_param_addr_escape | `func f(b Big) *Big { return &b }`——**按值参数取址逃逸**（编译器必须把参数副本堆化）；方法 receiver 版本；泛型版本；调用方 GC 后校验 | P0 |
| w07 | goroutine_army_scan | **2 万+ 同时存活 goroutine**，每个持指针密集帧并阻塞；反复 GC（markroot 扫描规模）；释放后全量校验 | P0 |
| w08 | chan_large_value_close | 缓冲 chan 存大值（含指针）+ 生产/消费/关闭竞态 + GC；关闭时缓冲区未消费值的生命周期 | P1 |

## 与现有 58 场景的差异

- u/x 系列最多 8+ 参数，但**未按架构的寄存器边界精确布点**；w01 在 amd64/arm64 上各覆盖 5/6/7 与 7/8/9 两侧。
- z05 的 defer 只带指针参数，**没有 byval 大拷贝进 defer 记录**；w02 专打。
- y07 打 copy/append，但 map 的 value 是 *node；w03 的 value 是 >128B 大结构（桶位图与 gcprog 不同）。
- 现有最大帧 64KB；w04 到 8MB。
- u07 是短 goroutine churn（同时存活少）；w07 是**同时存活 2 万+**（扫描规模）。
- s06/y07 的 channel 值是中小结构；w08 打大值 + 关闭竞态。

## 验收

固定轮数 + 3s soak/window + `-race`；w04/w07 用 STRESS_* 参数控制规模，默认 60s 内可完成；
所有场景输出确定性、无墙钟断言；gcChurn 在 GOMAXPROCS=1 时让出。
