---
id: a09_atomic_ptr_chain_value
priority: P1
covers: [L02, L07, L18]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

无锁链 + atomic.Value（audit_based_batch #a09，concurrency G2 / runtime_core C-1 #5）。atomic.Pointer 全库此前仅 x09 一处（batch sink），atomic.Value 零覆盖；本场景把两者升级为压力主体：

1. **Treiber 无锁栈**：`head atomic.Pointer[tagged]`（`(ptr,ver)` 版本对防 ABA——head 任何变动都使陈旧 CAS 失败重试；节点 `next` 本身是 atomic.Pointer 槽，摘除时绝不读取可能被并发重推节点的数据）。多 producer CAS 推入（池取/新分配，重写 canary 身份）、多 consumer CAS 摘除，**摘除后校验 canary 再放回本地池**；GC churn 并行——推入/摘除瞬间节点生命周期完全依赖 atomic.Pointer 槽被 GC 扫描。
2. **atomic.Value**：存含指针 struct（`genNode{ver, *node, interface{} 装箱槽}`），每世代多读者 Store/Load + 断言，GC 后经世代历史复核（含首次 Store 类型锁路径：av 首写固定 genNode 类型后并发 Store/Load）。
3. **变体**：atomic.Pointer 存接口装箱值（`anyBox{val any}`，装箱 `*node`/`[]*node` 交替）；LoadPointer/StorePointer 混合 raw 槽（unsafe.Pointer + KeepAlive）。
4. **ABA 压力**：节点池化推入/摘除/再推入高频轮换，版本化 CAS 保证无丢失节点。

## 不变量

1. 无锁栈最终平衡：`pushed == popped`（drain 摘空后 `head == nil`）；固定轮数时 `pushed == pushK × rounds × workers`；
2. 每次摘除（含 drain）都过 canary（`v == nodeMagic(ownerSeed, id)`，owner 按 id 编码反查）；
3. 池化复用节点重写身份后 canary 正确；终轮 GC 后池内节点复核；
4. 世代三路槽（av/ap/apn + raw）写入后立即回读断言；GC 后（周期显式 GC + churn）curGen 与历史世代复核；
5. 世代探针（偶数轮节点注册 AddCleanup）：quiesce 清空 hist/curGen/raw 引用后**必须可回收**（30s 主动 GC 轮询上限）；
6. `-race` 构建下必须干净（全部共享状态只经原子操作；节点身份写入只发生在私有期）；
7. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == done == workers`；
8. 收尾 quiesce 后 goroutine 回基线（+4 容差）；最后一行 `STRESS PASS a09_atomic_ptr_chain_value`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16）；轮值 owner 换代 |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

每轮每 worker：`pushK=64` 推入、上限 `popK=128` 摘除（摘除超额保证稳态栈不膨胀），加一轮世代变体。

## 失败判读

- `canary mismatch ... v=... want=...`：节点内容损坏——`phase=pop|drain` 指向无锁链 UAF（原子槽漏扫描/ABA 丢失节点），`av.load|anybox|raw.load|post-gc|hist.*` 指向 atomic.Value/装箱槽扫描缺陷；
- `nil *node`：原子槽被清空或对象被回收；
- `treiber balance pushed=... popped=...`：节点丢失（ABA/并发摘除缺陷——陈旧 CAS 若错误成功会丢节点，此断言直接命中）；
- `stack not empty after drain`：摘除协议缺陷；
- `atomic.Value type mismatch`：类型锁路径异常；
- `gen probe objects not collectable`：原子槽被 GC 漏扫/过度保活（生命周期反方向缺陷）；
- `phase=watchdog`：心跳停滞（无进展），附全栈；
- `goroutine leak`：收尾 goroutine 未回基线；
- 只在 clobberfree/soak 下失败：典型的槽扫描 UAF；`-race` 报告竞态 = 无锁链协议自身错误。

## 运行

```bash
SUITE=stress FILTER=a09 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=a09 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=a09 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
