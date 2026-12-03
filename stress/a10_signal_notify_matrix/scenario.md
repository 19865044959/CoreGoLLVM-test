---
id: a10_signal_notify_matrix
priority: P1
covers: [L19, L02]
requires: [unix]
default_seconds: 60
max_workers: 8
---

# 场景

os/signal.Notify 机制矩阵（audit_based_batch #a10，stdlib_surface P1 #4）。runtime 信号路径已有 n06（SIGQUIT 转储）/x08（SIGURG/SIGPROF 洪水）覆盖，但 **signal.Notify 的"信号 → 用户 channel 投递"机制本体**全库零覆盖；本场景打的是用户级注册链：handler 链状态机（Notify/Stop/Reset/Ignore 的运行时状态切换）+ 投递帧/接收帧的栈扫描 + channel 写屏障。

形态：`signal.Notify(ch, SIGUSR1, SIGUSR2)` 每 worker 一条通道（多通道同信号 fan-out，全部都要收）+ 一条 swap 临时通道；自进程 `syscall.Kill` 高频发，**ack 门控限速防洪**（每个 kill 等待全部注册通道的投递收齐才发下一个——同类型信号绝不双 pending → 标准信号不 coalesce → 计数精确，允许投递短暂排队于运行时队列/channel 缓冲）。每 worker 各持指针 canary，GC churn + 显式 GC 穿插在信号处理/投递期间，每次收信号后校验（指针内容跨信号投递 GC 不变）。

变体（每轮轮换）：

- `base`：32 对门控对发；
- `swap`：Notify 中途 Stop/换 channel——先挂临时通道再 Stop ch0（任一时刻至少一个通道在册，无默认处置窗口），再恢复 ch0 + Stop 临时通道，三阶段逐段精确计数；
- `ignore`：`signal.Ignore(sig)` 后发送 16 次（忽略期零投递，安全不终止）→ `signal.Reset(sig)` 恢复默认处置（窗口内不发，无终止风险）→ `Notify` 重新武装 → 对发收敛；
- `gcstorm`：对发 + 每对后显式 `runtime.GC()`（含 STW 窗口内投递）。

计数按发送-接收**总账**逐通道逐类型精确断言（不丢、不重、不串通道）。非 unix 平台直接 ALL PASS（sig_other.go 桩 + main 检测）。

## 不变量

1. 每阶段每通道每类型投递增量 == controller 期望（`assertDeltas`：丢/重/串通道立即 FAIL）；
2. 全局 `recv[t] == Σ通道 expect`、`sent[t] == delivered[t] + ignored[t]`；终态逐通道精确相等；
3. 读者（每 worker）每次收信号后 canary 校验通过（`v == nodeMagic(seed,id)`），收尾再复核；
4. 只允许 SIGUSR1/SIGUSR2 出现（其他信号 = FAIL）；
5. Stop 后该通道零增量（os/signal 保证）、Ignore 期间零投递、Reset 后 Notify 重新武装收敛；
6. 固定轮数时 controller 恰好 `STRESS_FIXED_ROUNDS` 轮（4 变体轮换）；`started == done == workers`；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；最后一行 `STRESS PASS a10_signal_notify_matrix`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 2 | worker 0=controller，其余=读者（≤8，每 worker 一条通道） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 8 | `seconds=0` 时 controller 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

限速：每 kill 均 ack 门控（15s 投递收齐上限为活锁判定，非墙钟断言）；每轮发送上限约 128 kill。

## 失败判读

- `signal ... lost: recv=... want>=...`：投递丢失（handler 链/投递帧缺陷）；
- `channel=... sig=... delta=... want=...`：投递丢/重/串通道（Stop/Ignore/Notify 状态机或 fan-out 缺陷）；
- `unexpected signal`：串入其他信号；
- `no registered channel`：注册态管理错误（默认处置窗口，防自杀断言）；
- `canary mismatch ... (信号投递路径 UAF)`：接收路径栈扫描/写屏障缺陷——对象在信号投递期间被回收；
- `phase=watchdog`：心跳停滞（无进展），附全栈；
- `goroutine leak`：收尾 goroutine 未回基线；
- 只在 soak/window 下失败：投递与 GC/STW 竞态；base 也失败多为场景逻辑错误。

## 运行

```bash
SUITE=stress FILTER=a10 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=a10 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=a10 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=4 PROFILES=base ./run.sh
```

注：本场景目录含 `BUILD_MODE=module`（多文件 + unix 构建标签，files 模式无法满足跨平台约束）；非 unix 平台构建为桩实现并直接 ALL PASS。
