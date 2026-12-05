---
id: b03_llvm_itab_load_hoist
priority: P1
covers: [L17, L06, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

LLVM 后端层「load 提升过 lifetime.start 读复用槽」：gollvm（LLVM 15.x）的 LICM 若把循环不变量 load（接口 itab）提升出循环并越过槽复用点，槽复用后读到旧 itab → 调用旧实现 → 返回值 magic 错（LLVM#235544 的 Go 等价形态：无 vtable，接口值的 itab 字段是同一类可被提升的 load）。官方 Go 为合法程序，必须全绿。

形态：

- **hoistLoop**：循环内 `var i any` / `var s fmt.Stringer` 两个接口局部交替装箱不同实现（implA/implB/implC 三实现按 `(r+i)%3` 轮转，`String()` 返回 `implX:<tag>` 确定性串），每轮两次 `s.String()`（两个 itab load）+ any 拆箱回读，全部与本轮实现期望逐字比对；循环内每 4 轮 noinline GC；`i==0` 时先读 nil（**首轮空槽**：新接口局部必须为 nil，旧 itab 残留现形）；
- **splitLoop**：循环内两个**不重叠接口局部**（s/t 相邻生命周期 + 中间 GC 边界）——槽复用后旧 itab 被读 → 调错方法的经典形状；
- **bigLoop**：接口方法返回大值（`bigRes` 264B > 128B，16 指针 + 16 字 + seq），A/B 双实现内容可区分（w 字 +1、seq +1e9），全字段 canary 校验——大值返回槽 + 接口派发双重路径。

## 来源 issue

- [LLVM#235544](https://github.com/llvm/llvm-project/issues/235544)（LICM 把 vptr load 提升到 lifetime.start/构造之前 → 槽复用后读到另一对象 vptr）
- 调研：`docs/research/search_llvm_uaf.md` B4、`docs/research/search_based_batch.md` b03

## 不变量

1. 每轮 `s.String()` 返回值 == 本轮实现期望串（`implName:r*1000+i`）；两次调用均逐字比对；
2. any 拆箱回读 == 相邻实现期望串；类型断言失败（意外类型）立即 FAIL；
3. 首轮空槽：新声明的两个接口局部必须为 nil；
4. splitLoop 两个相邻生命周期的接口局部各自返回值正确；
5. bigLoop 大值返回的 16 指针 + 16 字 + seq 全字段 canary 正确（含实现可区分内容）；
6. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 末行 `STRESS PASS b03_llvm_itab_load_hoist`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 实现轮转/期望串种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `s.String()=... want=...（itab load 提升过槽复用点读旧实现）`：调用旧实现——itab 提升/槽复用错（核心命中信号，重点看 `impl=` 与 `got/want` 前缀）；
- `any 拆箱结果=... want=...（数据字/itab 错位）`：itab 与数据字错配；
- `新接口局部非 nil（槽未清零/旧 itab 残留）`：首轮空槽被旧 itab 污染；
- `bigRes.a[j] canary 失配` / `bigRes.w[j]=... want=` / `bigRes.seq=... want=`：大值返回路径调错实现或返回槽损坏；
- `意外类型 %T（itab/数据字损坏）`：itab 损坏/间接调用错；
- `no worker progress`：watchdog 超时，附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 崩溃（nil itab 间接调用/bad pointer）即命中，见 crash-output；
- `-race` 下失败：辅助 goroutine 与 worker 的数据竞争（当前设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=b03 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=b03 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=b03 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
