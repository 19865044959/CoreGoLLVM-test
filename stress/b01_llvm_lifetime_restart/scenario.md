---
id: b01_llvm_lifetime_restart
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

LLVM 后端层「同一 alloca 块内 lifetime.end→start 二次重启」槽错并。gollvm（LLVM 15.x）把 Go 局部变量直接交给 LLVM——alloca + `llvm.lifetime.start/end` + StackColoring 栈槽复用；若只认第一次 start（PR15707），或递归分支下 lifetime 标记顺序与支配关系错位（#57725），仍活/即将重启的槽会与另一同尺寸槽错并 → 第一段逃逸出去的指针读到新对象、被覆盖成 nil → canary 失配。

形态（全部官方 Go 1.24.1 合法程序，必须全绿）：

- **f64/f256/f1024**：三种帧尺寸（64/256/1024，按 `(round+seed)%3` 轮换）的循环内局部数组。循环每轮 `var buf [N]*node`（同一 alloca 槽 lifetime 结束又重启）→ 填充 canary（`v = nodeMagic(seed,id)`）→ noinline `recorder(&buf)`（内部两轮 GC + 把 buf[0] 存进**跨轮保留环**并返回）→ 全量校验 → 下一轮；
- **altLoop**：同函数内 `buf`/`buf2` 两个同尺寸数组隔轮交替——StackColoring 的错并候选对；
- **twoSeg**：`{var a; use(a)}; {var b; use(b)}` 兄弟作用域（同块 lifetime 重启典型），第一段逃逸指针跨第二段与两轮 GC 后仍须有效；
- **recTree**：#57725 形态——递归 + 条件分支声明同尺寸局部（a/b/c），本帧根跨递归与 GC 后仍须有效；
- **depthJitter**：循环内嵌套递归调用，按轮改变每轮帧深。

recorder 环（每 worker 独立，cap 1024）每轮全量校验：旧轮指针在后续任意轮 GC 后仍须指向原对象且 canary 正确——若槽被错并/覆盖成 nil/新对象，当场失配。

## 来源 issue

- [PR15707](https://bugs.llvm.org/show_bug.cgi?id=15707)（StackColoring 忽略同块第二次 lifetime.start；修复 d2c42d76）
- [LLVM#57725](https://github.com/llvm/llvm-project/issues/57725)（递归 + 多 alloca lifetime 标记错位 → 栈槽错并）
- 调研：`docs/research/search_llvm_uaf.md` A1/A2、`docs/research/search_based_batch.md` b01

## 不变量

1. 每轮每个 buf 槽位读取 `v == nodeMagic(seed,id)`（recorder 返回后全量/抽样校验）；任何失配立即 FAIL；
2. recorder 返回值 `== buf[0]`；
3. recorder 环中每条旧轮记录 `p != nil && p.v == want`（跨任意后续轮与 GC 后仍有效）；满 1024 清空续记；
4. twoSeg 第一段指针跨第二段与两轮 GC 后 canary 正确；
5. recTree 每帧根跨递归与 GC 后 canary 正确；
6. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 末行 `STRESS PASS b01_llvm_lifetime_restart`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/帧尺寸轮换种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `canary 失配（同块 lifetime 重启槽错并）` / `recorder 返回值与 buf[0] 不一致`：槽错并/二次写坏（重点看 `phase=f64|f256|f1024|altLoop` 与具体 j）；
- `旧轮记录指针 canary 失配 ... got= want=`：旧帧指针被覆盖成新对象；`为 nil`：槽被覆盖成 nil（错并的直接证据）；
- `twoSeg/keep` / `recTree ... 本帧根失效`：跨段/跨递归后指针损坏（#57725 形态）；
- `depthJitter ... 变帧深后 canary 失配`：帧深变化下的栈扫描/槽复用错误；
- `buf[0]==nil（槽被错并/写丢失）`：recorder GC 边界处槽内容已被破坏；
- `no worker progress`：watchdog 超时（GC/栈扫描卡死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 崩溃（bad pointer/栈扫描失败）即命中，见 crash-output；
- 只在 clobberfree/soak/window 下失败：UAF/漏扫描；base 也失败多为槽错并直接失配。

## 运行

```bash
SUITE=stress FILTER=b01 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=b01 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=b01 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
