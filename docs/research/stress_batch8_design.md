# 第八批（v01–v10）：goret 根因族的其余槽形态

> 依据 `issue/issue1.md`（cel-go ARM64 shrinkstack 坏指针 0xa6）、`issue/issue2.md`（goret 槽未初始化 + 堆逃逸闭包晚写入，zeroGoRetArgs 修复）。
> 共同根因：**栈映射把某槽标为活指针，但该槽在首个 safepoint 前未初始化（或复用后未重新初始化）**。
> goret（命名结果内存槽）只是其中一种；本批覆盖同族的其余 9 种槽与触发形态。全部在官方 Go 上是合法程序（必须全绿）；在 CoreGoLLVM 上任何崩溃/canary 失配即命中。

| ID | 槽形态 | 触发形态 | 与 goret 的差异 |
|---|---|---|---|
| v01 | **未命名多返回槽** | `return mkNode(), explodeWithGC()`：返回值在**两个调用都完成后**才写入结果槽；GC 发生在第二个参数求值内部 → 结果槽（始终 live）在 GC 时未写 | goret 修复覆盖命名结果；未命名+表达式求值内 GC 的触发形态未专测 |
| v02 | **命名结果槽（GC 在一切写入前）** | `func f() (r *node, b Big) { gcHelper(); panic(x) }`：defer recover 内读 r/b 必须为零值 | g-series 是 defer 写入后；这是"从未写"路径 |
| v03 | **大结构 goret 槽** | `return makeBig(), explodeWithGC()`：264B+ 返回槽 + GC 在最后一个表达式内 | 修复的最小回归 + GC 插入点不同 |
| v04 | **槽复用**（两个局部共享栈位） | 同函数两个非重叠生命周期局部共用一槽；第二个局部在写前就有 safepoint（其零化被槽复用逻辑跳过） | goret 是入口未清零；这是**复用后未清零** |
| v05 | **条件初始化局部（interface/slice/string）** | `var s string / var sl []*T / var i any` 仅某分支赋值，GC 在**未赋值路径**上；零值必须在 GC 时可扫 | zero-point 必须支配未初始化路径上的所有 safepoint |
| v06 | **条件初始化局部（指针/聚合数组）** | 同上，但局部是 `[8]*node`/struct 数组；循环内反复 | w09 是堆对象；v06 是**栈局部** |
| v07 | **switch 分支部分初始化** | 每个 case 初始化不同字段子集，case 入口 GC | 多分支 zero-point |
| v08 | **内联边界临时槽** | 可内联小函数（指针参数 + 内部 GC 点）内联进调用方；调用方在"内联参数槽"未完全写好的边界上 GC | 内联后参数映射到调用方临时槽 |
| v09 | **循环重初始化** | 循环体顶部 GC，局部每轮重新赋值；零化点必须每轮或循环前 | 循环 zero-point |
| v10 | **方法值/闭包捕获槽** | 方法值构造（code+receiver 两字段）与闭包捕获指针的栈槽，构造后立即 GC | 捕获槽未初始化路径 |

## 探针

- 零值校验：未初始化路径上局部必须 == Go 零值（接口 nil、slice nil、string ""、指针 nil、数组元素 nil）；
- canary：已初始化路径值完整；
- 崩溃即命中（bad pointer / invalid pointer found on stack）；
- 均支持 UAF_SEED / STRESS_FIXED_ROUNDS；gcChurn 在 GOMAXPROCS=1 时让出；window profile 必跑（STW+二次标记最敏感）。

## 验收

固定轮数 + 3s soak/window + `-race` 全绿（官方 Go）；`tools/shrink.py` 可在内网失败时最小化。
