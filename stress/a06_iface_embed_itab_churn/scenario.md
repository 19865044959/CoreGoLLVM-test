---
id: a06_iface_embed_itab_churn
priority: P0
covers: [L06, L17]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

接口嵌入/itab 矩阵（`docs/research/audit_frontend_types.md` §2 缺口：接口嵌入/方法提升/itab 缓存/接口↔接口转换/接口作 map key 全为 ✗ 或 ◐）。四个形态，每形态每轮 `gcGate()` 边界注入 + 独立 GC churn 并发施压：

1. **formEmbed——多层嵌入提升链**：
   - 接口三层嵌入 `I1{A,B} ⊂ I2{I1,C} ⊂ I3{I2,D}` + struct 三层嵌入 `E1 ⊂ E2 ⊂ S3`（含提升字段访问 `e.v`/`s.v`）；经 I3 调用 A/B/C/D 校验提升链派发（值/指针两种装箱，值 itab 与指针 itab 各一路）；
   - 接口↔接口转换矩阵：具体→I1→I2→I3 往返断言（ok）、中间层派发值校验、E1（只满足 I1）→I2/I3 断言失败、空接口↔非空接口往返、type switch 混合（I3/I2/I1/Counter/default 六值分支表）；
   - **歧义校验**（按 Go 规范深度规则——最浅深度唯一才是合法选择器）：`Ambig{AX,BY}` 同深度同名 M → 不满足 MOnly（AX/BY 各自满足）；`AmbD3{D3,D3b}`（两个 {E2} 同深）→ A/B/C 全歧义 → 不满足 I1/I2/I3；`AmbigI1{P1,P2}` A 歧义 B 唯一 → 不满足 I1 但 B 仍可直调；**合法菱形** `DiamPos{S3,E2}`——A/B/C 经更浅 E2 路径唯一提升、D 经 S3 → 满足 I3（最浅深度者胜）；
   - 嵌入字段地址 `&s.E1.v` 逃逸 + GC 后内容校验；
2. **formZoo——itab churn 动物园**：24 个不同具体类型同时满足 `Counter` 接口（手写值接收者 vh1/vh2、指针接收者 ph1/ph2、泛型实例 `vg[T]`/`pg[T]` 各 10 个 T 实例化——每个实例化是独立具体类型+独立 itab）；每轮循环：装箱（快路径）→ 断言回自身具体类型（快路径 itab）→ 错型断言（必须失败）→ 接口方法派发 Sum/Kind（每类型独立 canary：tag 唯一 + sum=base+轮次）→ 空接口慢路径断言 → 每 7 类型一次 GC + 全量跨 GC 重扫（itab 缓存查找/替换压力）；
3. **formIfaceMap——接口作 map key**：`map[any]int64` 多具体 key（*node/string/int/[2]int64/struct/bool）插入→GC→逐键验证→缺席查询→删除重插→轮次性新键+清理（hash/eq 生成 + 键对象跨 GC 存活）；
4. **formBig——接口值大结构**：约 400B 结构（24 指针 + 24 word + acc 指针）值装箱/指针装箱（自动解引用 itab）+ 断言回值/指针类型 + 跨 GC 分字段 canary 校验 + 慢路径断言。

校验：方法派发结果 == 期望（每类型独立 canary）；断言 ok/失败方向正确；崩溃即命中。

## 来源

- `docs/research/audit_based_batch.md` a06 行（frontend #2：多层嵌入提升(歧义)/数十类型单接口 itab churn+GC/接口↔接口矩阵/接口作 map key）；
- `docs/research/audit_frontend_types.md` §2 接口表（嵌入 ✗、方法提升 ✗、接口转换矩阵 ◐、接口 map key ✗、itab 缓存 ✗）、§三 G2 候选清单；
- 歧义语义按 Go 规范 §Selectors 深度规则（最浅深度唯一）实测校准：`Diam{S3,E2}` 满足 I3（浅路径胜），同深嵌入才歧义——场景同时构造两类校验；
- 手法复用 `stress/y05_iface_tailret_slot`（值/指针接收者装箱）、`stress/u02_preempt_scan_window`（nil receiver 校验）、`stress/n02_map_table_churn`（map key 轮换）。

## 不变量

1. 提升链：经 I3 的 A/B/C/D == base+1/2/3/4（值/指针装箱、往返断言、菱形路径各一路）；E1 层 I1 派发一致；
2. 歧义：Ambig/AmbD3/AmbigI1 的接口断言全部 false；AX/BY 的 M==111/222；AmbigI1.B() 直调正确；DiamPos 满足 I3 且派发 == base+48 组；
3. type switch 六值分支表逐项命中；
4. zoo：每实例每轮 Bump(1)；`Sum() == base+轮次`、`Kind() == tag`（tag 唯一）；断言回自身类型成功、错型断言失败（快/慢路径各一次）；
5. 接口 map：键值逐项匹配、删除后缺席、重插值正确、map 大小受控（≤32）；
6. big：值/指针装箱后派发与分字段 canary 正确（含 ptrs 24 项）；
7. 每轮心跳 + 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
8. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
9. 最后一行 `STRESS PASS a06_iface_embed_itab_churn`——官方 Go 恒 PASS；**崩溃 = 编译器 bug**（itab/嵌入提升/方法集错误），PASS = 本轮未触发。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 30 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径（fatal error 现场） |

## 失败判读

- 进程崩溃（`found bad pointer in Go heap` / `nil pointer dereference` / `unexpected type`）：itab 错位/方法集计算错/装箱栈图漏标——直接 FAIL；
- `I3 提升链派发错 A=... B=... C=... D=...`：提升链静默调错方法（嵌入提升错误的典型症状）；
- `断言回自身类型失败` / `错型断言意外成功` / `Kind=...`：itab 缓存串扰/断言快路径 itab 比较错；
- `应不满足 I1/I3` 类失败：方法集/深度规则计算错（歧义或浅深度解析错）；
- `canary mismatch` / `nil *node`：接口值跨 GC 被回收或复用——UAF；
- `no worker progress`：watchdog 超时（GC 卡死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 只在 `window` 失败：漏标/并发窗口；`detector` 崩溃：释放对象被再次访问（UAF）。

## 运行

```bash
SUITE=stress FILTER=a06 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
SUITE=stress FILTER=a06 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=a06 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
