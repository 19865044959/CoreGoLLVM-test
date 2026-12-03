---
id: a14_tinyalloc_span_bits
priority: P1
covers: [L05, L18]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

tiny 分配器 + 大对象 span（audit_based_batch #a14，runtime_core C-2 #7）。多对象共享字部分释放后复用是 UAF 高发区；大 span 位图跨边界是扫描易错点。每 worker 每轮：

1. **真 tiny（8B 无指针，noscan && size<16）**：1024 对 `tword`，配对分配经全局互斥串行化 → 两个 8B **共享同一 16B 字**（同字断言，99% 容差防运行时内部偶发 tiny 分配）→ 丢一半 + GC（共享字部分释放后剩余对象内容必须不变）→ 再分配新 tiny 复用同字 → 新旧互不污染；
2. **8B 单指针小对象**：1024 对 `tptr`（带指针对象不进 tiny 分配器，走 8B size class span——与 tiny 同族缺陷面：span 内槽位部分释放复用），丢一半 → GC → 幸存者校验 → 复用释放槽 → 校验；
3. **不同 size class 交错**：16/24/32/48/64/96/128 七类含指针对象 ×256，全量 → 丢一半 → GC → 校验 → 再分配 → 再校验；
4. **大对象（>32KB）**：73KB `bigSpan` 单对象——指针字段精确落在 span 位图字/页边界（0/8/64/4096/8192/16384/24576/32768/65536/尾 8 字节）；`make([]bigElem, 4096)`（~4.2MB backing 大 span，指针步长 1032B 跨位图边界）——GC → 校验 → 删一半（位图部分清除）→ GC → 校验幸存者；
5. **tiny 与 finalizer 组合**：runtime 对 tiny 不保证终结时机（16B 字整体失活才终结），只做**弱断言**——持强引用期间绝不终结（硬，3×GC 后检查）+ 失活后最终终结（软，仅轮询记录，不 FAIL）。

全部对象内容 canary（`v == nodeMagic(seed,id)`）三段校验（分配后/GC 后/复用后），持续 GC churn 并行；任何失配 = UAF/槽复用污染，崩溃即命中。

## 不变量

1. 三段校验：tiny 对/幸存者/复用对象/七类 class/大对象/大 slice 全部 canary 匹配，任何失配立即 FAIL；
2. 真 tiny 配对共享同一 16B 字（same_word_pairs 精确计数打印；共享是启发式属性——运行时内部在 GC/STW 期间的 tiny 分配会拆散部分配对，实测共享率随 GC 压力在 ~45%–100% 波动，仅设 25% 底线：低于 = tiny 分配器行为异常）；
3. 大对象删除一半 + GC 后幸存者指针内容不变；位图部分清除不影响幸存槽；
4. 探针持强引用期间 3×GC 后 `probe_fired == 0`（可达不终结，硬断言）；失活后终结与否只记录（弱断言）；
5. preflight 布局断言：`sizeof(tptr)==8`、`sizeof(tword)==8`、`sizeof(bigSpan)>32KB`（场景自身退化检查）；
6. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == done == workers`；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；最后一行 `STRESS PASS a14_tinyalloc_span_bits`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 2 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 12 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

每轮规模为编译期常量（tiny 对 1024+1024、class 7×256、bigSpan 8、bigElem 4096）。

## 失败判读

- `canary mismatch ... (槽复用 UAF)`：内容被踩——`tiny.keep|post-gc|post-reuse` 指向 tiny/8B span 槽复用缺陷，`bigspan|bigelem` 指向大 span 位图/扫描缺陷；
- `id=... want=...（槽复用串位）`：幸存者与复用对象串位（指针槽互写）；
- `same-word pairs=... want>=...`：tiny 分配器未按 16B 字共享（行为异常）；
- `nil *node / nil class object`：对象被提前回收（漏标）；
- `reachable probe objects finalized`：可达对象被终结（可达性/finalizer 语义错误，硬断言）；
- `phase=watchdog`：心跳停滞（无进展），附全栈；
- `goroutine leak`：收尾 goroutine 未回基线；
- 只在 clobberfree/soak 下失败：典型的槽复用 UAF（clobberfree 会先踩释放槽再复用）；base 也失败多为场景逻辑或探针错误。

## 运行

```bash
SUITE=stress FILTER=a14 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=a14 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=a14 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
