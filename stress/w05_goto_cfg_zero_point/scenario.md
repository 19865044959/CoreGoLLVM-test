---
id: w05_goto_cfg_zero_point
priority: P1
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

单个 `//go:noinline` 大函数（`gotoCFG`）内声明多种带指针局部：多个 `*node`、`string`、`[]*node`、`interface{}`、两个 `[64]*node` 大数组，以及块作用域内的小数组/指针/string/slice。控制流由 goto/标签/switch fallthrough 构成：

- **(a) 向后 goto 到声明之前的标签**：标签位于块之前，块内再声明局部；每次 `goto backLoop` 重入块，块内局部都必须重新零初始化。Go 禁止跳入块或跳过同作用域声明，因此用“标签在块外、块内声明”的合法形态得到等价效果（奇数次重入保持零值、偶数次初始化）。
- **(b) 循环等价 goto**：`backLoop: { ... } ... if iter < 4 { goto backLoop }`，共 4 次进入（2 次初始化、2 次零值）。
- **(c) switch fallthrough 链**：`entry = combo&3` 决定从哪层进入，case 0→1→2→3 逐层初始化 `p0/s0/sl0/p1/if0`；case 3 标签处 `runtime.GC()`（zero point 调整错误的敏感点）。
- **(d) 不可约区域**：`irrA`/`irrB` 互为回边、两个入口由 combo bit2 选择；收敛标签 `irrDone` 处 `runtime.GC()`。
- **(e) 前向 goto 跳过初始化块**：跳过时 `p2`/`keep` 必须保持零值；未跳过时向老 backing 写 16 个 young 指针（写屏障）并在 GC 后校验。

每轮 `combo = (round + seed) & 7` 选择 8 种路径组合（全部可达；固定轮数 ≥8 时断言每个 worker 8 种全覆盖）。每次调用前先执行 `dirtyStack`（noinline，用指针填满栈帧后返回），增加栈槽出现脏值的概率。函数内多个标签处与返回后均执行 `runtime.GC()`，校验：

- 已初始化局部 canary（节点 `v == nodeMagic(seed,id)`、`id`/`tag` 精确）；
- 未走分支/未初始化局部的零值（合法读取：nil 指针、空 string、nil slice）；
- 部分初始化的 `[64]*node` 数组中未写元素保持 nil；
- young 节点在函数内 GC（仅栈根）和返回后 GC（外层 slice 根）后内容不变。

来源：gollvm `adjustZeroPoint`/alloca 零初始化点、`go/src/cmd/compile/internal/ssagen`（栈对象零初始化与 liveness）、`stress/x13_safepoint_matrix`（safepoint 矩阵思路）。

## 机制空白

现有 x/y 系列覆盖返回槽、参数槽与帧布局，但没有 **goto/switch fallthrough 构造的复杂 CFG 中 alloca zero point 的精确位置**：

- 块重入时局部是否在正确点重新清零（栈槽复用脏值会现形）；
- 未执行的分支局部在后续 GC 后是否仍为零值；
- 不可约 CFG 与多标签收敛处 safepoint/GC 的栈映射；
- `[64]*node` 大数组的稀疏初始化与整体零化边界。

## 不变量

1. 每轮 `combo` 与预期一致；固定轮数 ≥8 时每 worker 覆盖全部 8 种组合；
2. switch fallthrough：按 `entry` 决定已初始化局部可读且 canary 正确，未执行 case 的局部严格零值；
3. 前向跳过分支：`p2 == nil && keep == nil`；未跳过时 16 个 young 指针全部正确；
4. 不可约区域两条入口路径的 `q0/q1/q2` 均正确，且 `x==y==1`；
5. 向后重入块的偶数次进入：`blkNode/blkNode2/blkStr/blkSl/blkArr` 全正确；奇数次进入：全部零值；
6. 最终 GC 后复验以上全部状态 + 两个大数组的“已写正确、未写为零”；
7. 固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，`started == finished`；收尾 goroutine 回基线（+4 容差）；
8. 末行 `STRESS PASS w05_goto_cfg_zero_point`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 路径/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数（≥8 时断言组合全覆盖） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `未初始化局部非零 ... (zero point/栈槽未清零)`：alloca 零初始化点错误或栈槽复用未清零；
- `local canary ... (漏扫描/UAF)`：已初始化局部指针在 GC 后损坏（栈扫描/zero point 覆盖写）；
- `entry=... 未走 case ... 但 p0/s0/sl0/p1 ...`：fallthrough 链的局部状态错误；
- `前向跳过的分支未保持零值`：前向 goto 跨块后局部被写脏；
- `back.zero ...`：块重入未重新清零；
- `q0/q1/q2` / `x=... y=...`：不可约区域跳转路径错误；
- `combo coverage=...`：固定轮数下路径组合未全覆盖（场景退化）；
- `无 worker 进展`：watchdog 超时，附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `-race` 下失败：辅助 goroutine 与 worker 的数据竞争（当前设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=w05 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=w05 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=20 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=w05 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
