---
id: c03_llvm_wide_store_slot
priority: P1
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

LLVM 层宽存储跨槽覆盖（.NET#138484/#135523 迁移，U2）：16B 宽存储（stp 对存/向量写）实现若槽粒度/配对错误 → 覆盖相邻局部（可能为指针槽）→ 指针槽被覆写或 GC 落半写窗口扫到损坏值。官方 Go 布局正确必全绿；CoreGo 宽写越界/错并 → FAIL。

形态（每 worker 独立 seed，每轮覆盖）：

- **adjPair**：`[4]*node` 指针数组 × `[2]int64` 标量相邻声明，各自填充 → GC → 全校验 → 标量改写 → 再 GC → 指针槽再校验（宽写配对面）；
- **structCopy**：`copyT{p *node; p2 *node; a,b int64}` 栈→栈整拷（`dst = src`）→ GC → 全字段校验 + 相邻指针局部校验（整拷宽写/memmove 路径；b10 打 WB 面，本场景打拷贝自身完整性）；
- **hdrWide**：slice 头（ptr,len,cap 三字）+ 相邻指针数组；GC 落在头部写完后 → 头/内容/相邻槽校验（半写窗口）。

## 来源 issue

- [.NET#138484 OSR 方法 16B 存储覆盖相邻局部](https://github.com/dotnet/runtime/issues/138484)
- [.NET#135523 stp 配对 spill 使槽报活过晚](https://github.com/dotnet/runtime/issues/135523)
- 调研：`docs/research/search_jit_gc_bugs.md` U2、`docs/research/stress_batch9_design.md` c03

## 不变量

1. adjPair：GC 前后指针槽 canary 完整、标量槽值正确（无宽写越界）；
2. structCopy：整拷后全字段正确（含指针字段）、相邻局部未被覆盖；
3. hdrWide：slice 头三字、内容、相邻指针槽全正确；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
5. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS c03_llvm_wide_store_slot`。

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

- `指针槽被覆写（宽写越界/配对错）`：宽写覆盖相邻指针槽（.NET#138484 同族）；
- `标量槽失配（宽写半写窗口）`：宽写半写状态被 GC 扫到（.NET#135523 同族）；
- `整拷字段失配/相邻局部被覆盖`：栈→栈整拷的宽写/memmove 路径缺陷。
