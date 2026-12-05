---
id: b12_gc_atomic_result_reg
priority: P0
covers: [L02, L07, L18]
requires: [reflect]
default_seconds: 60
max_workers: 16
---

# 场景

atomic 结果寄存器窗口（search_based_batch #b12，.NET#133843 迁移）：.NET x64 JIT 在 `Interlocked.Exchange(ref object, null)` 后，返回对象只在寄存器存活但 GCInfo 直到下一指令/组边界才报告该根 → GC 落在窗口内 → 仍需要的对象被提前回收。Go 对应面：`old := slot.Swap(new)` / `slot.Load()` / CAS comparand 的结果仅存寄存器/临时槽，紧跟着的 safepoint（`runtime.GC()`）必须扫到该活槽。

五条路径全部 noinline 隔离（原子操作 → `runtime.GC()` → 解引用结果 canary），任何一条结果槽漏扫描 → 对象被回收 → canary 失配或崩溃 = 命中：

1. **Swap 窗口**（共享槽，多 worker 并发）：`old := slot.Swap(mine); runtime.GC(); checkNode(old)`；
2. **Load 窗口**（私有槽确定性）：`old := slot.Load(); runtime.GC(); checkNode(old)`，并断言 `old == mine`；
3. **CAS 重试窗口**（共享槽，contention 制造重试）：comparand 每次取当前值，成功路径 `runtime.GC()` 后解引用 comparand——CAS 重试最终成功（每轮恰 `casK` 次成功返回），`cas_attempts ≥ cas_success`；
4. **atomic.Value 窗口**：`av.Store(payload{ver, n}); v := av.Load(); runtime.GC(); pl := v.(payload); checkNode(pl.n)`；
5. **interface 装箱窗口**（共享槽）：`old := slot.Swap(mine); var i any = old; runtime.GC(); reflect.TypeOf(i) == *node; checkNode(i.(*node))`；
6. **结果丢弃窗口**（私有槽）：`_ = priv.Swap(mine); runtime.GC()` 后经槽取回断言。

节点身份（id/v）只在私有期写入（a09 池化模式：takeNode 重写身份 / recycle 放回本地池），共享只经原子槽——`-race` 必须干净；换出旧节点的 canary 检查与换入发布经同一原子槽的 release/acquire 同步。共享槽初始挂哨兵（非 nil），drain 摘空时末节点复核。

来源：dotnet/runtime#133843（x64 JIT missing GC root after Interlocked.Exchange，.NET 8.0.30/8.0.31 复现）。

## 不变量

1. 每条路径的原子结果（Swap old / Load old / CAS comparand / Value 载荷 / 装箱值）在紧随的 GC 后解引用 canary 正确，任何失配立即 FAIL；
2. CAS 重试最终成功：固定轮数时 `cas_success == casK × fixed × workers`；`cas_attempts ≥ cas_success`（contention 下严格大于）；
3. 私有槽确定性：Load/丢弃窗口 `got == mine`；
4. drain 摘空共享槽与各私有槽，末节点/池内节点 final GC 后复核 canary；
5. atomic.Value 载荷类型恒为 `payload`（首写锁定类型）；
6. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == done == workers`；
7. `-race` 构建下必须干净（全部共享状态只经原子操作）；
8. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
9. 最后一行 `STRESS PASS b12_gc_atomic_result_reg`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16）；共享槽 contention 来源 |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

每轮每 worker：`swapK=48` Swap 窗口、`casK=48` CAS 重试窗口、`loadK=48` Load 窗口、`discK=16` 丢弃窗口、`valK=16` atomic.Value 窗口、`ifaceK=48` 装箱窗口。

## 失败判读

- `canary mismatch ... v=... want=...`：对象内容损坏——`swap.old|load.old|cas.old` 指向 Swap/Load/CAS 结果槽漏扫描（对象被提前回收后复用），`av.load|iface.old` 指向 Value/装箱结果窗口；
- `nil *node`：结果槽被清空或对象被回收；
- `cas success=... want=...`：CAS 重试未全部成功（重试协议缺陷）；
- `load got=... want=...` / `slot got=... want=...`：私有槽确定性被破坏；
- `av type mismatch`：atomic.Value 类型锁路径异常；
- `boxed type ...`：装箱结果类型错误（结果槽损坏）；
- `phase=drain`（共享槽空/非 nil）：换入换出协议错误或节点丢失；
- `phase=watchdog`：心跳停滞（无进展），附全栈；
- `goroutine leak`：收尾 goroutine 未回基线；
- `-race` 报告竞态：无锁协议自身错误（共享状态越出原子通道）；
- 只在 clobberfree/soak/window 下失败：结果槽扫描窗口 UAF；base 也失败多为协议逻辑错误。

## 运行

```bash
SUITE=stress FILTER=b12 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=b12 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=b12 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
