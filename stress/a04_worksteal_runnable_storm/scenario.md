---
id: a04_worksteal_runnable_storm
priority: P0
covers: [L04, L02]
requires: []
default_seconds: 60
max_workers: 8
---

# 场景

海量一次性唤醒风暴（w07 故意分块唤醒绕开的形态）。每轮创建 N（`STRESS_GOROUTINES`，默认 20000）个 goroutine：每个持指针密集帧（32 局部槽 + 8 meta 槽 + 8 数组槽 + 16 节点环）后阻塞在各自 release channel 上；全部就绪（ready 计数 + WaitGroup 双重确认）后，**一次性 close 全部 release channel**（无 chunk、无让出）同时唤醒全部，唤醒瞬间连续 `runtime.GC()`（GC 与唤醒/退出风暴并发），GOMAXPROCS 阶段切换（显式 `STRESS_GMX`，否则初始 ≥4 自动 1↔2↔4、≥2 自动 1↔2、=1 不切保持 profile 语义）；被唤醒 goroutine 校验栈上 64 个指针槽 canary 后分批退出，退出风暴中再 GC（栈收缩/stackpool 交回）；收尾每轮 goroutine 回基线。

变体（每轮按 seed 轮转）：

- `full`：全部一次性唤醒；
- `half`：半数唤醒、半数继续阻塞（混合同步/异步抢占路径：运行中栈扫描 × 阻塞中栈扫描）；
- `deep`：唤醒后立即进入深递归（0..23 层，每帧新分配节点 + 2 指针槽，更多栈增长；抽样的叶部 GC 制造深递归进行中的扫描窗口）；
- `half+deep`：两种叠加。

来源：`audit_concurrency.md` G1（w07 注释明言"避免 N 个 goroutine 一次性同时唤醒造成调度尖峰"——该形态被有意绕开：runqueue 长度极值、work-stealing 窃取路径、sudog 一次性唤醒竞态、唤醒瞬间栈扫描窗口的群体放大、退出风暴下 stackpool/gFree 复用）。

## 不变量

1. 每个被唤醒 goroutine 的 64 个指针槽 canary + 16 节点环逐槽校验通过（+ 深递归变体的每帧 2 项校验）；
2. 全部唤醒的 goroutine 均回送结果且校验项数 == 期望值（无丢失、无卡死——watchdog 兜底）；
3. 每轮唤醒风暴期间 GOMAXPROCS 阶段切换后行为一致；
4. 每轮收尾 goroutine 回基线（+4 容差）——无泄漏、无死锁；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；
6. 最后一行 `STRESS PASS a04_worksteal_runnable_storm`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 1 | 风暴组数（≤8，按组均分 `STRESS_GOROUTINES`） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `STRESS_GOROUTINES` | 20000 | 每轮 goroutine 总数（自测用 2000） |
| `UAF_SEED` | 1 | 变体顺序种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 8 | `seconds=0` 时每 worker 轮数 |
| `STRESS_GMX` | auto | 显式 GOMAXPROCS 阶段序列（如 `1,2,4`） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `locals[i] corrupted` / `nodes[i] corrupted` 等：被唤醒 goroutine 的栈指针槽 canary 失配——唤醒瞬间/运行中栈扫描漏标，对象被回收（UAF 探针）；
- `recursion frame/slot ... corrupted`：深递归期间栈增长与 GC 扫描交互错误；
- `checks=... want=...`：goroutine 提前退出或校验路径损坏；
- `no worker progress`：watchdog 超时——唤醒风暴死锁/饿死（runqueue 极值下的调度缺陷），附全栈；
- `goroutines baseline ... after=...`：退出风暴中 goroutine 泄漏（gFree/stackpool 复用路径卡死）；
- 只在 window（GOMAXPROCS=1+STW）下失败：单 P 下海量 runnable 的扫描/调度路径；soak 也失败多为唤醒协议逻辑错误。

## 运行命令

```bash
STRESS_GOROUTINES=2000 SUITE=stress FILTER=a04 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
SUITE=stress FILTER=a04 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
STRESS_GOROUTINES=2000 BUILD_FLAGS=-race SUITE=stress FILTER=a04 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
