---
id: b04_llvm_musttail_byval_dse
priority: P1
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

LLVM 后端层 musttail × DSE 删 byval 拷贝：gollvm（LLVM 15.x）为接口方法/方法值生成 musttail wrapper 时，wrapper 需把 >128B 的含指针实参 memcpy 进 byval 临时槽再尾调用真实方法；DSE 若按「函数尾部死」判断（无视 musttail 实参），把该 memcpy 当死写删除（LLVM#56435）→ 尾调用收到垃圾 → 被调者全字段 canary 失配、或 GC 扫到垃圾指针直接崩溃。官方 Go 为合法程序，必须全绿。

形态（`bigVal` = 264B > 128B：16 指针 + 16 字 + seq，全部确定性 canary）：

- **方法表达式 `T.M(bigVal)`**：`f := consImpl.Consume; f(consImpl{tag}, bv)`；
- **接口方法 `i.M(bigVal)`**：`var ci consumer = consImpl{tag}; ci.Consume(bv)`——itab 派发 wrapper 复制接收者后（可能 musttail）进入真实方法，bigVal 经 byval 穿透；
- **方法值 `mv(bigVal)`**：`mv := c.Consume; mv(bv)`——-fm thunk，musttail 候选形态；
- **指针 receiver 接口**：对照路径（无接收者拷贝）；
- **尾调用链** `chainA→chainB→…`（每层尾位置传 264B）+ `forwardWrap` 尾位置转发 wrapper。

校验：每个 callee **首行 `runtime.GC()`** 后立即读 bigVal 全部 33 个字段（canary）；所有路径返回同一确定性 checksum（checksum 发散 = 尾调用收到陈旧但结构完好的值）；**调用后 GC** 再校验调用方 bv 未被破坏。崩溃即命中（bad pointer/GC 扫垃圾）。

与 x10/y05 的分工：x10 打 musttail 候选的 pcdata 区间，y05 打大值返回槽——本场景专打「wrapper 的 byval temp 拷贝被 DSE 删」这一机制（#56435），不打 pcdata。

## 来源 issue

- [LLVM#56435](https://github.com/llvm/llvm-project/issues/56435)（musttail 调用时 DSE 把写入 byval 临时槽的 memcpy 当死写删除 → 尾调用收到垃圾）
- 调研：`docs/research/search_llvm_uaf.md` C1、`docs/research/search_based_batch.md` b04

## 不变量

1. 每条调用路径（方法表达式/接口方法/方法值/指针 receiver/尾调用链/转发 wrapper）的 callee 读到全部 33 字段 canary 正确；
2. 六条路径 checksum 全部一致且 == 期望（`caller.pre`）；
3. 调用后 GC 再校验：调用方 bv 全部字段 canary 正确、checksum 不变；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
5. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS b04_llvm_musttail_byval_dse`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `bigVal.a[j] canary 失配` / `bigVal.w[j]=... want=`（phase=*Consume|chain*.leaf|caller.*）：byval temp 拷贝被 DSE 删 → 被调者收垃圾（核心命中信号，#56435）；
- `checksum 发散 want= s1=... s6=`：尾调用收到陈旧但结构完整的值（上一轮 bigVal）；
- `调用方 bv 调用后损坏`：调用方帧/返回槽被破坏；
- `nil receiver`：指针 receiver 路径 itab 派发损坏；
- `no worker progress`：watchdog 超时，附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 崩溃（GC 扫到 byval temp 里的垃圾指针 → bad pointer）即命中，见 crash-output；
- `-race` 下失败：辅助 goroutine 与 worker 的数据竞争（当前设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=b04 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=b04 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=b04 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
