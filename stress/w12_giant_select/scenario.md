---
id: w12_giant_select
priority: P1
covers: [L02, L17, L11]
requires: []
default_seconds: 60
max_workers: 8
---

# 场景

巨型 select 代码生成 + 大消息指针 payload + race-free 关闭协议。

`selects_gen.go`（约 1040 行）由 `tools/gen_select_cases.py` 生成并入库：512 个**静态** select case，每个形如

```go
case m, ok := <-chs[0]:
    return 0, m, ok
```

Go 没有动态 select，不能反射或运行时拼接 case，因此必须静态展开。生成器固定 case 数、无随机、无时间戳，重跑输出 sha256 完全一致（`af3df5bc…`）。

每 worker 每轮：

1. 建 512 个 `chan BigMsg`，缓冲 `1 + i%4`；`BigMsg` 实测 136B（preflight 断言 >128B），含 `string`、`[2]*node`、`[]*node`、`pad [6]uint64`。
2. 8 个 producer 各按确定性 PRNG 随机选择目标 channel，发送至多 1024 条 `BigMsg`；消息自带 `ch` 索引，节点 canary 由 `(prod,seq)` 确定性导出。
3. 单 goroutine 在一个 **512 路 select 循环**里接收；每收到一个值校验 `ch == case 索引`（串道检查）、`prod/seq/round` 范围、string、节点 canary、pad。
4. 收到 `closeAt = 512*3 = 1536` 个后向 manager 发 threshold 信号：`close(stop)` → producer 从阻塞发送中退出 → `Wait` 全部退出 → 再逐个 `close` 512 个 channel。select 收到 `ok == false` 后把该 case 置 nil，直到 512 路全部关闭。
5. 关闭后缓冲区仍可读：全部排空后校验每路 `recv == delivered`、`len(ch) == 0`、每 producer `consumed == sent`、全局 `sent == recv == sum(delivered)`。
6. 每 64 次接收插入一次 `runtime.GC()`（接收/发送/close 与 GC 交错）；独立 `gcChurn` 持续 GC；`GOMAXPROCS=1` 时 `Gosched + Sleep(1ms)` 让出。

关闭协议严格 race-free（参考 w08）：消费端 select 使用 channel 数组的**私有副本**，把 case 置 nil 不会改写 producer 读取的 `chans`；`close` 发生在 `senders.Wait()` 之后，不存在 send/close 并发（直接并发 close 在 Go 内存模型里是数据竞争，`-race` 会报告）。

# 机制空白

- 现有场景最多 4 路 select（w08 变体 B），没有 512 路静态 select 的代码生成/调度压力；
- 512 个 case 的编译期展开、运行时 pollorder 构造与随机公平性；
- 大量 channel 的缓冲（1–4）与逐个 close、`ok` 处理、case 置 nil 禁用；
- >128B 指针 payload 在 512 个缓冲 channel 间的高频拷贝与 GC 扫描；
- 关闭后全部缓冲排空与 per-channel / per-producer 计数守恒。

# 不变量

1. 每轮恰有 512 路 channel 全部被 close 并观察到 `!ok`（`closedSeen == 512`）；
2. 每个被接收消息：`msg.ch == case 索引`（绝不串道）、`prod ∈ [0,8)`、`seq ∈ [0,1024)`、`round` 匹配；`a`/`sl` 节点 id 由 `(prod,seq)` 确定性导出且 canary 正确；string/pad 正确；
3. 每轮 `recv[i] == delivered[i]`（逐路）、`len(chans[i]) == 0`（排空）、`sum(recv) == sum(delivered) == totalRecv`；
4. 每 producer `consumed == sent <= 1024`；
5. 每轮 `totalRecv >= closeAt`，说明关闭协议由接收阈值触发；
6. 全局 `sent == recv > 0`；`channels_closed == rounds * 512`；
7. 固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，`started == finished`；收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 末行 `STRESS PASS w12_giant_select`。

# 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 2 | worker 数（≤8；每 worker 独立 512 channel + select 循环） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 随机/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 6 | `seconds=0` 时每 worker 轮数（每轮 = 一次完整 512 路生命周期） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

固定常量：512 个 channel（缓冲 1–4）、8 个 producer、每 producer 发送上限 1024、接收 1536 条后触发关闭。

# 失败判读

- `串道 case=... msg.ch=...`：select case 索引与消息目标 channel 不一致（生成代码/调度错误）；
- `canary ... (缓冲扫描/UAF)`：大消息中的 `*node` 损坏——channel 缓冲扫描/GC 漏标；
- `string=` / `pad[...]`：大值按值拷贝错位；
- `prod/seq 越界` / `msg.round`：消息头损坏或生成常量错误；
- `closed=... want=512`：某路 channel 未被 close 或 `!ok` 未被观察到；
- `ch[i] 排空后 len` / `recv != delivered`：关闭后缓冲未排空或丢/重；
- `total ... < close_at`：关闭阈值未达成（producer 提前退出/死锁）；
- `producer[p] consumed != sent`：全局计数不守恒；
- `无 worker 进展`：watchdog 超时（select/close/manager 死锁），附全栈；
- `goroutines baseline ... leak`：producer/manager 未回收；
- `BigMsg size ... want >128`：场景自身消息尺寸退化（preflight）。

# 运行

```bash
SUITE=stress FILTER=w12 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=240 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w12 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w12 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
# 重新生成静态 select（输出 sha 稳定）
python3 tools/gen_select_cases.py
```

# 来源

- `go/src/runtime/select.go`（selectgo/pollorder）、`go/src/runtime/chan.go`（chansend/closechan）
- 第七批设计 `docs/research/stress_batch7_design.md` w12；`stress/w08_chan_large_value_close`（大值 channel + race-free 关闭协议）
