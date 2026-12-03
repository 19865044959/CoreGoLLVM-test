---
id: a03_cgo_ptrarg_liveness
priority: P1
covers: [L09, L18]
requires: [cgo]
default_seconds: 60
max_workers: 32
---

# 场景

Go 指针跨 C 调用存活（现有 cgo 场景 n07/x07/x08/z06 的参数全是 C 标量，此形态零覆盖）。C 函数 `c_peek(const node_t* p, int64_t id)` **瞬时**读 Go 指针指向的字段（含短 spin 放大并发窗口；不保留、不存 C 内存——合法 cgo 指针用法），返回 `p->id == id ? v+pad0+pad1 : v^0x5A5A...`（失配返回必不等于期望）。Go 侧每轮创建 canary 节点（经 worker.stash 中转强制堆分配、并让调用局部成为唯一引用），**另一个 gcStorm goroutine 在 C 调用进行中高频 `runtime.GC()`**（指针存活必须靠调用方帧/寄存器栈图），多次重复；校验：`c_peek` 返回值 == Go 侧直接读的期望值；崩溃即命中。

变体（每轮按 seed 轮转全跑）：

- `direct`：*node 直传 C（`node_t*`）；
- `iface`：指针经 interface{} 装箱，cgo 桩参数是 iface 2 字（itab 字 + 数据字，数据字即 Go 指针）；
- `slice`：切片指针 `(*T)(unsafe.Pointer(&s[0]))` + idx + len 传 C；
- `noescape`：经 `#cgo noescape` 标注的 C 函数（编译器信任不逃逸——若错误信任则对象可在调用中被回收），**有意无 runtime.KeepAlive** 的对照；
- `keepalive`：同一 noescape 调用 + `runtime.KeepAlive`（有 KeepAlive 必须安全）。

来源：`audit_abi_arch.md` G3（cgo 指针/struct 参数跨边界：cgo 指针参数要求编译器在 cgo 桩/边界帧上标记指针，跨边界漏标 = 回调中 GC 直接回收，canary 精确复现）；`go/src/cmd/cgo`（#cgo noescape 语义）、`go/src/runtime/cgocall.go`（cgocall 保存调用点栈图）。

## 不变量

1. 每个变体的每次 C 调用返回值 == Go 侧直接读的期望值（`v+pad0+pad1`；id 失配时 C 侧返回异或值必不等）；
2. `noescape`（无 KeepAlive）与 `keepalive`（有 KeepAlive）变体结果一致——编译器不得把 noescape 当作"可回收调用参数"；
3. C 侧只瞬时读、不保留指针（本场景结构保证）；Go 侧每次调用后不触碰已被调用参数引用的内存（除 KeepAlive 变体）；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；
5. 收尾 quiesce 后 goroutine 回基线（+8 容差）；
6. 最后一行 `STRESS PASS a03_cgo_ptrarg_liveness`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/变体顺序种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `c_peek=... want=... (对象在 C 调用期间被回收/破坏)`：调用点栈图漏标/被错误信任，调用期间对象被并发 GC 回收——确定性 UAF（soak/clobberfree 下最敏感）；
- `c_peek_noescape=... (noescape 被错误信任→调用中回收)`：noescape 标注被编译器错误实现（把参数视为调用后可死）；
- `c_peek_noescape=... (KeepAlive 未保活?)`：KeepAlive 语义本身失效（对照变体也失败 = 更基础的问题）；
- `c_peek_iface=...` / `c_peek_slice(idx=...)=...`：iface 2 字或切片指针路径失配（数据字/首元素指针被调包或对象被回收）；
- 崩溃（fatal/segfault）：C 侧解引用悬挂指针即命中；crash 文本落 `STRESS_CRASH_FILE`；
- `no worker progress`：watchdog 超时（cgo 调用卡死），附全栈；
- `goroutine baseline exceeded`：收尾 goroutine 泄漏；
- preflight 失败：cgo 链接/指针规则基本路径问题（构建环境缺 C 工具链等）。

## 运行命令

```bash
CGO_ENABLED=1 SUITE=stress FILTER=a03 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
CGO_ENABLED=1 SUITE=stress FILTER=a03 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree ./run.sh
CGO_ENABLED=1 BUILD_FLAGS=-race SUITE=stress FILTER=a03 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```

注：`#cgo noescape` 生成的桩带 `//go:noescape`；若 -race/checkptr 对该桩误报（编译器无法识别 cgo 桩语义），用 `//go:nocheckptr` 标注相关调用并说明——当前实现未触发误报，故未标注。
