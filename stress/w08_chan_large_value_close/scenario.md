---
id: w08_chan_large_value_close
priority: P1
covers: [L02, L13, L18]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

大值 channel + 关闭 + 高频 GC。消息类型 `BigMsg` 实测 200B（preflight 断言 >128B），含 `string`、分散的 `[4]*node` 指针字段、`pad [8]uint64` 与 `[]*node`；值在 send/recv 时整体按值拷贝，指针字段需由 channel 缓冲/接收栈精确扫描。

关闭协议统一为 **race-free**：`sync.Once` 发 stop 信号 → sender 检查 stop/closed 后退出 → `Wait` → 再 `close(ch)`；关闭后用确定性 `sendClosedProbe` 触发并 recover `send on closed channel`（只计数）。不采用“close 与 send 直接并发”：按 Go 内存模型那是数据竞争（`-race` 会报告），且在 stock Go 1.24.1 + `GOGC=1` 下实测会触发 runtime `fatal error: found pointer to free object`（GC sweep 的 zombie 检查），无法作为 stock 基线。

每 worker 每轮按 `round % 3` 运行一个变体：

1. **有界 chan（缓冲 64）**：2 个 producer 并发发送（各自在 noinline 的 `produce` 内分配本轮 young slab），delivered 达到阈值 48 后 once 发 stop；sender 退出后在同一缓冲 chan 上做**双向往返**（收一个未消费大值并校验，再按值发回，净缓冲数不变），然后 `close(ch)` + send-after-close 探针。此时缓冲里仍有未消费值（断言 `len(ch) == delivered > 0`），`runtime.GC()`：消息中的 young 节点/string/slice 只能经 channel 缓冲存活。consumer 在关闭后才开始接收，逐值校验全部字段直至 `ok == false`，断言接收数 == delivered、缓冲排空。
2. **select 多 channel 关闭**：4 个有界 chan（缓冲 16）各配一个 producer；manager 在 delivered 总量达阈值后统一发 stop、等全部 sender 退出、再逐个 close。主 goroutine 用 4 路 `select` 接收，收到 `ok == false` 的通道置 nil 并计数直至全部关闭排空；校验每路消息的 `prod` 与通道一致、接收数 == delivered。接收过程中插入一次 `runtime.GC()`（send/recv/close 与 GC 交错）。
3. **无缓冲 chan**：2 个 producer 发无缓冲 chan，接收方收满 32 个后 once 发 stop；sender 退出后 closer 关闭 ch，接收循环在 `ok == false` 退出；随后确定性 send-after-close 探针覆盖 recover 路径（只计数）。每 16 次接收插入 `runtime.GC()`。断言 receive == delivered 且收到过足够值。

独立 GC churn goroutine 持续分配 + `runtime.GC()`；`GOMAXPROCS=1` 时 `Gosched + Sleep(1ms)` 让出。

来源：`go/src/runtime/chan.go`（chansend/closechan/缓冲区）、`go/src/runtime/mgcmark.go`（channel 缓冲扫描）、`stress/s06_queue_pipeline_soak`（关闭/排空语义参考）。

## 机制空白

现有 s06/y07 的 channel 值是中小结构；本场景专打：

- >128B 大值在 chan 缓冲区中的按值拷贝与指针扫描（含 slice header/string）；
- 关闭协议（stop → join → close）与 send-after-close panic 的确定性 recover 路径（只计数）；
- 关闭后缓冲区中未消费值跨 GC 的生命周期；
- select 多通道多路关闭的 `ok` 处理与通道禁用；
- 同一 channel 的双向收发往返；
- 无缓冲 chan 握手、stop/close 时序下不丢不重。

## 不变量

1. 每轮运行的分支与 `round % 3` 一致；`rounds > 0`；
2. 每个被接收的 `BigMsg`：`prod/seq/round/varnt` 合法；`a/b` 混合 old/young 指针的 `id` 等于确定性公式且 canary 正确；`sl` 长度 3、三个元素正确；`string` 与 `pad` 正确；
3. 变体 A：关闭前无接收者，关闭后 `len(ch) == delivered > 0`；双向往返的收/发值校验通过；关闭后读到全部缓冲值（它们跨过至少一次 GC）；收到数 == delivered；
4. 变体 B：每路消息只出现在自己的通道（`prod` 匹配）；各路接收数 == delivered，排空后 len==0；
5. 变体 C：无缓冲语义下 receive == delivered，`received >= 32`；
6. 每轮关闭后的 send-after-close 探针必须 panic（`send_on_closed` 随轮数增长，metrics 观测）；除该 panic 外的 send panic 立即 FAIL；
7. `sent == recv > 0`（全局）；`drained_after_close > 0`（确实测到关闭后读缓冲）；
8. 固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，`started == finished`；收尾 quiesce 后 goroutine 回基线（+4 容差）；
9. 末行 `STRESS PASS w08_chan_large_value_close`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 随机/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 12 | `seconds=0` 时每 worker 轮数（每轮一个变体） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `msg ... canary ... (缓冲扫描/UAF)`：channel 缓冲中的大值指针字段损坏——缓冲扫描漏扫/提前回收；
- `slice len=...` / `string=...` / `pad[...]`：大值按值拷贝错位或 header 损坏；
- `close 后缓冲 pending=0` / `pending != delivered`：关闭语义或计数错误；
- `关闭后读到 N 个值 want=M`：关闭后缓冲内容丢失/多余；
- `channel 未观察到 close`：close 未发生或接收循环未正确结束；
- `send-after-close 未 panic`：关闭语义错误（关闭后发送必须 panic）；
- `unexpected panic`：recover 捕获到非 send-on-closed 的 panic（运行时错误）；
- `duplex ... 收到底层关闭`：双向往返时 channel 被提前关闭；
- `ch%d received != delivered` / `prod=...`：多路 select 串道或丢/重；
- `received != delivered`（无缓冲）：握手值丢失（send/recv 生命周期错误）；
- `无 worker 进展`：watchdog 超时（stop/close 死锁或饿死），附全栈；
- `goroutines baseline ... leak`：producer/manager/closer 未回收。

## 运行

```bash
SUITE=stress FILTER=w08 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=w08 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=12 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=w08 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=6 PROFILES=base ./run.sh
```
