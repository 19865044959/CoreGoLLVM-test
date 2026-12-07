---
id: c02_llvm_init_sink_safepoint
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

LLVM 层初始化指令移动/删除跨 GC 点（.NET#133754 + LLVM#241287 同面，**b02 命中根因的机制面延续**）：槽初始化/零化 store 被优化（if-conversion、指令调度、DSE）移动或删除，使其不再覆盖 GC 点 → GC 扫到残留陈旧指针的已报活槽，或 GC 后读回残留值 → canary 失配。官方 Go 保留单路径显式 store（必全绿）；CoreGo 若删/下沉 → FAIL。

形态（每 worker 独立 seed，每轮覆盖）：

- **condInit**：`[64]*node` 半写 canary + **显式 nil 零化其余** → 紧邻 `runtime.GC()` → 全量校验（已写=canary、零化=nil）；
- **loopInit**：循环顶声明 `[48]*node` → 半写 + 显式零化 → 循环顶 GC → 补填 → 全量校验（每轮重复，循环内 store 面）；
- **altPair**：同函数两个局部分支交替初始化 + 中间 GC + 汇合后第三局部（StackColoring 错并候选对，b01 同族）；
- **sinkAfterUse**：初始化紧贴使用点，使用后 GC → 读回（#133754 核心：初始化下沉到 safepoint 之后）。

## 来源 issue

- [.NET#133754 if-conversion 把 init 下沉过 safepoint](https://github.com/dotnet/runtime/issues/133754)
- [LLVM#241287 goto×lifetime.end miscompile](https://github.com/llvm/llvm-project/issues/241287)（b02 命中面）
- [LLVM#99887 lifetime.end×DSE wrong code](https://github.com/llvm/llvm-project/issues/99887)
- 调研：`docs/research/search_jit_gc_bugs.md` U6、`docs/research/search_llvm_uaf.md` B1/B2、`docs/research/stress_batch9_design.md` c02

## 判据安全性（三条实测教训）

1. **未写槽读回 = 残留值**：官方 Go 对部分初始化栈数组的未初始化槽不做零值保证（编译器标死槽、GC 不扫、读回残留是合法行为）——**不能**断言"未写槽 must nil"；
2. **两分支分别"全写"时官方删显式零化**：`if 全写 / else 半写+显式 nil` 形态下官方 Go 会把 else 分支的显式 nil store 当冗余删除，轮间翻转后读回残留（官方即 FAIL，实测复现）——该形态作废；
3. **单路径显式零化官方保留**（最小化验证）——本场景全部判据基于此：显式 store 的保留性 + GC 后读回一致性。

## 不变量

1. condInit：已写槽 canary 正确、零化槽为 nil（GC 后读回）；
2. loopInit：每轮循环顶零化后补填槽全 canary、零化槽 nil；
3. altPair：分支局部 canary 正确、汇合局部未被错并覆盖；
4. sinkAfterUse：GC 后全量 canary 正确；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 末行 `STRESS PASS c02_llvm_init_sink_safepoint`。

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

- `槽失配 got=非零 want=0`：显式零化 store 被删除/下沉跨 GC 点 → GC 后读回残留（b02 同面，DSE/lifetime 缺陷）；
- `已写槽为 nil`：canary store 被删除；
- `canary 失配（altPair/sinkAfterUse）`：槽被错并覆盖或 store 移动；
- `keep 根锚失配`：跨轮保活失败。
