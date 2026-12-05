---
id: b11_gc_prove_ptr_rewrite
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 8
---

# 场景

prove 重写指针地址运算（search_based_batch #b11，go#71932）：prove 消掉边界检查后把 `p := &t[i*j-1]` 重写为 `q := &t[i*j]; *(q-1)=0`——重写后的 `q` 在 `i*j == len(t)` 时指向分配末端外（one-past），若 `q` 在中间 safepoint（GC）存活，GC 扫描到越界指针 → `found pointer to free object`。

五形态，全部由守卫保证实际访问界内（stock 全绿；若后端重写越界，stock 上也会崩，先排除）：

1. **数组**（fixedbugs/issue71932.go 复刻）：`new([16*16]cell)` 编译期边界，守卫 `i,j ∈ [1,16]` ⇒ `i*j-1 ∈ [0,255]` 恒界内；`j=16` 固定使 `i=16` 时 `i*j == 256` 精确触界，重写形态 `q=&t[256]` one-past，每轮 GC；
2. **切片减常数**：`t := make([]cell, 96)`，`p := &t[i*j-k]`（`k ∈ {1,2,3}` seed 派生）；守卫 `i ≥ 1 && i*j ≥ k && i*j ≤ len(t)` ⇒ `idx ∈ [0, len-1]` 恒界内；`96` 可被 `j ∈ {1..4}` 整除 ⇒ `i*j == len(t)` 精确触界；
3. **乘加**：`p := &t[i*j+off]`（`off ∈ {0,1,2}`）；守卫 `idx < len(t)` ⇒ `idx ∈ [0, len-1]` 恒界内；`idx == len-1` 时重写形态 one-past；
4. **除法取整**：`idx := (i*j)/d`（`d ∈ {1,2,3}`），访问 `&t[idx-1]`；守卫 `idx ∈ [1, len]` ⇒ `idx-1 ∈ [0, len-1]` 恒界内；`d=1` 且 `idx == len` 时重写形态 one-past；
5. **字符串字节读**：`s` 的 `[]byte` 转换（string 不可取址，转换是合法取址面），`p := &b[i*j-k]` 写读；守卫同减常数形态。

每个 probe 是 noinline 函数：守卫 → `p := &t[...]` → 写 canary → `runtime.GC()`（循环内每 N 轮，N seed 派生 2..4）→ 经 `p` 读回断言。切片/字符串形态 `j` 为 seed 派生的循环不变量、`i` 为循环变量（任务指定形态）；GC churn goroutine 持续叠加并发 GC 压力；终轮留样（slice/bytes/array 各一份）在 quiesce 后 final GC 再逐槽复核。

守卫数学（全部形态访问索引 ∈ [0, len-1]，-race/checkptr 干净）：

- minus：`0 ≤ i*j-k ≤ i*j-1 < len(t)`（`k ≥ 1`，`i*j ≤ len(t)`）；
- plus：`0 < i*j+off ≤ len(t)-1`（守卫 `idx ≥ len → return`，`i ≥ 1`）；
- div：`0 ≤ idx-1 ≤ len(t)-1`（守卫 `idx ∈ [1, len]`）；
- 触界条件（one-past 窗口）：`i*j == len(t)`（minus/div d=1）、`i*j+off == len-1`（plus）。

来源：`go/src/test/fixedbugs/issue71932.go`（go#71932，arm64 复现，2025）。

## 不变量

1. 所有 probe 的写 → GC → 读三段：`p` 解引用值 == `cellMagic(seed, idx)` / `byteCanary(seed, idx)`，任何不匹配立即 FAIL；
2. 每轮全量终验：切片/字节/数组逐槽 == 期望 canary（写入未被破坏、未写槽保持初值）；
3. 终轮留样在 quiesce 后 final GC 复核仍逐槽正确；
4. 所有访问恒界内（守卫保证；-race/checkptr 下无越界报告——越界即场景自身错误而非命中）；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == done == workers`；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 最后一行 `STRESS PASS b11_gc_prove_ptr_rewrite`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤8） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/索引派生种子（j/k/d/off 均由此派生），失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `canary mismatch ... v=... want=...`：写后读前对象被破坏——probe 三段的读面指向重写/UAF（重点看 `phase=array|slice.minus|slice.plus|slice.div|verify|final` 与索引）；
- `byte canary mismatch`：字符串字节面同样问题；
- 崩溃（`found pointer to free object` / `invalid heap pointer` / SIGSEGV）：重写形态 `q=&t[i*j]`（one-past）驻留 GC 窗口被扫描——**即命中**（window/gccheckmark 下最敏感）；
- `nil *cell`：probe 指针被清空/对象被回收；
- `phase=watchdog`：心跳停滞（无进展），附全栈；
- `goroutine leak`：收尾 goroutine 未回基线；
- -race/checkptr 报告越界访问：守卫数学错误（场景自身错误，需修正而非判定命中）；
- 只在 clobberfree/soak/window 下失败：重写越界指针/UAF；base 也失败多为 canary 逻辑错误。

## 运行

```bash
SUITE=stress FILTER=b11 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=b11 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=b11 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
