---
id: c11_gccgo_wb_dirtyslot
priority: P0
covers: [L18, L17]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

gccgo 前端 WB × 未初始化栈槽（gofrontend 独立实现面）：WB 在前端插入，无法阻止对未初始化/垃圾栈内存的写进 WB 缓冲区 → libgo 保守扫描；漏扫 = 活对象被回收，误标 = 扫垃圾。官方 Go 必全绿（栈槽零化 + 精确 WB 判定）；CoreGo 脏槽残留 → 保守扫描误标崩溃/字段失配。

形态（每 worker 独立 seed，每轮覆盖）：

脏栈铺垫（dirtyRec 同深下降铺脏字）→ 含指针 struct 栈槽只写一个指针字段（首写即 WB 候选）→ 立即 GC → 已写字段 canary + 未写字段零值校验；脏栈后堆对象写 young（WB 缓冲面）；同栈位复用 + GC。

## 来源 issue

- [gcc-patches 2019-08-16：Scan write barrier buffer conservatively](https://inbox.sourceware.org/gcc-patches/CAOyqgcVyC4sjQanPhpLRY=04LO4_ze-Vmc2QcDGArqUkDK7Qqw@mail.gmail.com/)
- 调研：`docs/research/search_gccgo_uaf.md` 条目 1、`docs/research/stress_batch9_design.md` c11

## 不变量

1. dirtySlot：脏栈上下文部分初始化后已写字段 canary 完整、未写字段为零值；
2. dirtyHeap：脏栈上下文 WB 后 young 完整（漏标 → 回收）；
3. dirtyReuse：同栈位复用后未写槽零值、已写槽 canary；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
5. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS c11_gccgo_wb_dirtyslot`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/路径种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `已写字段失配/崩溃`：前端 WB 插入路径写垃圾栈槽 → 保守扫描误标/漏标（gccgo 独立 WB 实现面）；
- `未写字段非零`：前端零化缺失（脏槽残留）。
