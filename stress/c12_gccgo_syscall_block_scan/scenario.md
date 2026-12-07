---
id: c12_gccgo_syscall_block_scan
priority: P0
covers: [L04, L17, L19]
requires: [unix]
default_seconds: 60
max_workers: 8
---

# 场景

深帧持针 × raw syscall 长阻塞 × GC 风暴（gofrontend 精确栈扫描信号通路）：goroutine 阻塞在 syscall 时栈由信号 handler 展开扫描；展开失败/放弃扫描 = 漏根 → 深帧指针引用的对象被回收。官方 Go 对 _Gsyscall 栈扫描保证不漏根（必全绿）；CoreGo 的 libgo 信号展开通路若失败 → FAIL。

形态（每 worker 独立 seed，每轮覆盖）：

reader goroutine 深递归（每层持 canary 指针数组）→ 最深帧 raw `syscall.Read(pipe)` 长阻塞 → 主侧 GC 风暴（阻塞期）→ 写 pipe 唤醒 → 逐层校验；双 reader 并发阻塞面。

## 来源 issue

- [gcc-patches 2018-12-05：Add precise stack scan support](https://inbox.sourceware.org/gcc-patches/CAOyqgcWS1nnv+pi3zGC9kDFFoj8_CnJaPa3YmuXdUZuTo9TDLQ@mail.gmail.com/) / [2019-02-19 Stop stack scan when we can't unwind](https://inbox.sourceware.org/gcc-patches/CAOyqgcXOs9cziPvGfz9Us9Aq2HTJaYQDKZdk8Y_DG52myUo0vg@mail.gmail.com/)
- 调研：`docs/research/search_gccgo_uaf.md` 条目 2、`docs/research/stress_batch9_design.md` c12

## 不变量

1. 阻塞期 GC 风暴后唤醒，每层深帧 canary 完整（信号展开扫描不漏根）；
2. scDouble：双 reader 并发阻塞各自 canary 完整；
3. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
4. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
5. 末行 `STRESS PASS c12_gccgo_syscall_block_scan`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤8） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/路径种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `深帧 canary 失配（信号展开扫描漏根）`：syscall 阻塞者栈未被展开扫描 → 对象被回收（libgo 三通路之信号通路缺陷）；
- `reader 未唤醒`：阻塞泄漏。
