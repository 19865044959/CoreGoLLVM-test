---
id: b06_gccgo_defer_closure_store
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

defer 闭包读的 store 被优化消除（gofrontend afac7d7b，2017-12-27 "make sure variables captured by defer closure live"）：defer 闭包捕获的局部被后端认为只活在 try 块，`-O1/-O2` 下对捕获变量的 store 被当死代码消除（例：`didPanic=false` 被删），finally（defer 执行）读到旧值/悬挂。

复刻 didPanic 形状：

```go
func f() { ok := true; defer func(){ if ok { ... } }(); ...函数续跑多轮分配+GC... }
```

**关键**：ok 只被 defer 闭包读、普通路径不再读（否则后端不会删）——本场景保证 defer 注册后函数体（bodyChurn 分配+GC）与提前/正常 return 两路径都不触碰被探变量；闭包内期望由 (r, seed) 独立重算（r 为参数，普通路径亦读，liveness 无关被探变量）。

三种变体（每轮按 seed 轮换，任意连续 3 轮全覆盖）：

- **varMulti 多变量**：ok(bool)/flag(int64)/phase(int64)/stub(`*node` 指针存根) 各只在 defer 闭包读；stub 指向 canary 节点，闭包内 checkNode；
- **varPtrRe 指针重赋值**：`p := canaryA` → defer 闭包读 p（按引用捕获语义必须读到**赋值后**的 canaryB）→ `p = canaryB`（此后普通路径不再读 p，该 store 是死代码消除候选）→ 多轮分配+GC；
- **varLoop 循环内 defer + 静态 defer**：`loopK` 在循环内三次重赋值（三个循环 defer 闭包共享捕获变量，执行期必须读终值——堆 defer 路径）+ `tail` 指针只被静态 defer 读（open-coded 路径）。

## 机制

- 被探缺陷：try/finally lowering 中捕获变量的 liveness 不达后端 → 后端把"只被 finally 读"的 store 判死删除。gc 工具链靠逃逸分析（捕获 → 堆 cell）天然存活；gollvm/gccgo 的 `__go_defer` + thunk 体系曾在此翻车。
- 双判据：闭包执行期期望值失配（store 被删 → 读零值/旧值/悬挂指针）；指针存根/尾指针 canary 失配或 nil（store 被删 → 对象失根被回收）。
- 闭包执行数校验：提前 return 与正常 return 都必须执行全部 defer（1 条或 4 条），计数失配即 FAIL。

## 来源

- `docs/research/search_gccgo_uaf.md` 条目 3（[gofrontend afac7d7b](https://github.com/golang/gofrontend/commit/afac7d7b) 2017-12-27）；
- `docs/research/search_based_batch.md` b06 行；
- didPanic 形状取自 gofrontend 该修复的测试用例族。

## 不变量

1. 固定轮数 ≥2 时每 worker 提前/正常 return 双路径全覆盖；≥3 时 3 变体全覆盖；
2. varMulti：闭包读到 ok==true、flag==1000+r%7、phase==r%2+1、stub canary 完好；
3. varPtrRe：闭包读到 p==canaryB（赋值后）；canaryA/canaryB 跨 GC 完好；
4. varLoop：3 个循环闭包 + 1 个静态闭包全部执行且读到 loopK 终值 7000+r*10+2、tail canary 完好；
5. 提前 return 与正常 return 下 defer 闭包执行数分别 == 1/1/4（按变体）；
6. bodyChurn 返回值 == 36+r（GC 后 sink 内容完好）；
7. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 末行 `STRESS PASS b06_gccgo_defer_closure_store`——官方 Go 恒 PASS；**脏值/悬挂 = 编译器 bug**。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 变体/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数（≥3 时断言全覆盖） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `ok=.../flag=.../phase=.../loopK=... want=...`：**捕获变量的 store 被优化消除**，defer 读到脏值；
- `canary ... / nil node`：指针存根/尾指针的 store 被删 → 对象失根被回收（确定性 UAF）；
- `defer 闭包执行数=... want=...`：defer 未全部执行（提前 return 路径漏 defer）；
- 进程崩溃（`found bad pointer` / `pointer to free object`）：闭包读到悬挂指针；
- `coverage=...`：固定轮数下变体/双 return 路径未全覆盖（场景退化）；
- `no worker progress`：watchdog 超时（附全栈）；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `-race` 下失败：数据竞争（设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=b06 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=b06 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=b06 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```
