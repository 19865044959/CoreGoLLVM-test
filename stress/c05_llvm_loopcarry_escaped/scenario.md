---
id: c05_llvm_loopcarry_escaped
priority: P1
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

LLVM 层循环出口后使用 × lifetime（LLVM#233212 迁移，C4，**b02 命中根因的形状变体**）：LCSSA 声称保持 MemorySSA 却丢失 lifetime 标记 → MSSA 陈旧 → LICM/DSE 按"已释放"处理仍会被读的循环体 alloca。官方 Go 必全绿（同函数不逃逸 → 栈分配，出口后读最后写入）；CoreGo 循环出口 lifetime.end 提前/DSE 删最后写入 → FAIL。

形态（每 worker 独立 seed，每轮覆盖）：

循环体内声明栈对象（不逃逸出函数）+ 地址赋给循环外变量 + 循环出口后经地址读 + GC 穿插；聚合状态对象（迭代器形态）出口后字段读；嵌套循环内层 alloca 出口后读。

## 来源 issue

- [LLVM#233212 LCSSA×MemorySSA×lifetime UAF](https://github.com/llvm/llvm-project/issues/233212)
- 调研：`docs/research/search_llvm_uaf.md` C4、`docs/research/stress_batch9_design.md` c05

## 不变量

1. loopEsc：循环出口后读最后写入值（lifetime.end 必须覆盖到出口后）；
2. loopState：出口后标量+指针字段全 canary（循环内 GC 后每轮状态正确）；
3. loopNest：嵌套循环内层 alloca 出口后读正确；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
5. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS c05_llvm_loopcarry_escaped`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/路径种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `循环出口后读失配`：lifetime.end 在循环出口错误放置/DSE 删最后写入（b02 同族，#233212）；
- `出口后指针字段失配`：循环体 alloca 被按"已释放"处理（MSSA 陈旧）。
