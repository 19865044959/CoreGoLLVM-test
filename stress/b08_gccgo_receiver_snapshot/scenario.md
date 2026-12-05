---
id: b08_gccgo_receiver_snapshot
priority: P1
covers: [L17, L06]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

defer 方法调用 receiver 快照（gofrontend 4bdff733，2021-03-16 "copy receiver argument for go/defer of method call"）：`defer r.M(k)` 必须在 **defer 语句求值期**快照 receiver（thunk struct 拷贝）；未拷贝的实现会在语句与执行之间 receiver 变量被改写时读到新值（语义错 + 旧对象提前失活被回收）。

核心形态：`r := &bigReceiver{tag: T0, p: canaryA}` → `defer r.Mark(k)` → 随后 `r = &bigReceiver{tag: T1, p: canaryB}` → 函数续跑多轮分配+GC → return 时 defer 执行 → **必须按 T0 receiver 的 tag/p 校验**。`Mark/MarkP` 把执行期观察到的 `(tag + k, p.id)` 写入 receiver 内的 `*obsSlot`，post-call 校验（快照语义的确定性探针；defer 执行后快照副本随返回销毁、canary 随之失根，故不做 post-return canary 重读——那将是测试自身的 UAF，内容校验只经 obs 槽在执行期完成）。

七个子变体（每轮按 seed 轮换，任意连续 7 轮全覆盖，固定轮数 ≥7 断言全覆盖）：

- **a 值接收者大 struct**（528B ≥ 264B 快照拷贝）：`defer rp.Mark(k)` → 语句期 `*rp` 整体拷贝 → T0；
- **b 指针接收者**：`defer rp.MarkP(k)` → 语句期指针快照 → 执行在 T0 上；
- **c1 方法表达式值形式**：`defer bigReceiver.Mark(r0, k)` → 语句期拷贝 r0 的值（T0）；
- **c2 方法表达式指针形式**：`defer (*bigReceiver).MarkP(&r0, k)` → 快照 `&r0`（**槽地址**）→ 执行期读当前 r0 = T1——正确语义恰为 T1，与 c1 构成对偶校验；
- **d1/d2 方法值**：`mv := rp.Mark` / `pmv := rp.MarkP` → 构造期绑定接收者（值拷贝/指针）→ T0；
- **e 值接收者 + 重 GC churn**：canaryA 只经快照副本的 p 字段存活（4 轮 bodyChurn GC 后仍有效）。

## 机制

- 被探缺陷：go/defer 方法调用的 thunk 未在语句期拷贝 receiver → 执行期读改写后的 receiver 变量（新值/新对象），旧对象（及其持有的 canary）提前失活被回收。
- 双判据：obs.tag（执行期读到的 tag——T0 对 / T1 错）与 obs.pid（执行期读到的 p.id——canary 内容/存活）；`bodyChurn`（分配+GC）制造回收窗口，clobberfree/gccheckmark profile 下 stale 读即零值/崩溃。
- c2 是语义对偶锚点：同样"注册后改写 receiver"，值形式（c1）与地址形式（c2）期望相反——可区分"thunk 未拷贝"与"语义本身实现错"两类缺陷。

## 来源

- `docs/research/search_gccgo_uaf.md` 条目 4（[gofrontend 4bdff733](https://github.com/golang/gofrontend/commit/4bdff733) 2021-03-16）；
- `docs/research/search_based_batch.md` b08 行；
- receiver 求值期快照语义按 Go 规范 §Defer（"the function value and parameters to the call are evaluated as usual and saved anew"）。

## 不变量

1. 固定轮数 ≥7 时每 worker 七子变体全覆盖（`seenVariant==0x7F`）；
2. 除 c2 外所有变体：defer 执行期 obs.tag == T0tag+k、obs.pid == canaryA.id（语句期快照状态）；
3. c2（方法表达式指针形式）：obs.tag == T1tag+k、obs.pid == canaryB.id（槽地址快照 → 执行期读当前值，对偶语义）；
4. bodyChurn 返回值 == 36+r（GC 后 sink 内容完好）；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；收尾 quiesce 后 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS b08_gccgo_receiver_snapshot`——官方 Go 恒 PASS；**快照违例/canary 失配/崩溃 = 编译器 bug**。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 变体/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数（≥7 时断言全覆盖） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `defer 执行期观察 tag=... want=...（receiver 未按语句期快照）`：thunk 未拷贝 receiver → 执行期读到改写后的对象；
- `defer 执行期观察 pid=... want=...（快照副本指针字段失效/canary 被回收）`：未快照 → 旧对象/canary 提前失活被回收，stale 读；
- 进程崩溃（`found bad pointer` / `pointer to free object`）：执行期读已回收对象；
- `bigReceiver size=... want>=264`：场景自身结构退化（仅 preflight）；
- `no worker progress`：watchdog 超时（附全栈）；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `-race` 下失败：数据竞争（设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=b08 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=b08 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=b08 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```
