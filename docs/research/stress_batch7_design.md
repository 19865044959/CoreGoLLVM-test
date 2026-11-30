# 第七批（w09–w12）：直指 gollvm pass 本身的形态

> 前六批覆盖了"语言/运行时机制"，但 gollvm 报告 §1.2 里几个 **pass 的生效条件** 从未被专门构造：
> GoHeapObjAccess（零初始化消除）、GoCallocize（calloc 化）、GoRemoveStackWriteBarriers（地址判定）、
> 以及 stdlib 深度管线（fmt/reflect/sort/template）与巨型 select。

| ID | 场景 | 直指的 pass/代码路径 | 构造要点 |
|---|---|---|---|
| w09 | heap_zero_elim | GoHeapObjAccess + GoCallocize + GoReplaceZeroAllocs | 新分配立即"部分字段覆盖 + GC + 再写其余"，未写字段必须为零；大 makeslice 后立刻 GC；条件分支跳过初始化 |
| w10 | wb_addr_obfuscation | GoRemoveStackWriteBarriers + GoWriteBarrier 的地址判定 | old→young 写入经 **地址混淆链**（uintptr 加偏移、*byte 视图、嵌套 struct 字段指针算术、interface 拆装），GC 后 young 必须存活 |
| w11 | stdlib_reflect_pipeline | 编译器产出的 stdlib（reflect/fmt/sort/template/regexp） | 递归结构体 `%v` 格式化、sort.Slice 比较器闭包捕针、text/template 渲染、regexp 大批量；GC 穿插 |
| w12 | giant_select | 巨型 select 代码生成 | 512 路 channel select × 指针 payload × 关闭协议（race-free）× GC |

## 验收

固定轮数 + 3s soak/window + `-race`；w09/w10 在 window（STW+gccheckmark）下最关键；
w11 标 `requires: [reflect,templates]`（前端能力未知时可用 CAPS 过滤）。
