---
id: b02_llvm_dse_lifetime_goto
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

LLVM 后端层 DSE 删活存 × goto/lifetime：gollvm（LLVM 15.x）若在「goto 回跳 + 标签早于首个 cleanup」形状下提前放置 `lifetime.end`（#241287），或在 lifetime.end 后仍存在经全局指针的读（#99887），DSE 会把「仍会被读」的写入当死存删除 → 经全局地址读回陈旧/零值槽 → canary 失配。官方 Go 为合法程序，必须全绿。

形态（每 worker 独立的 `gArr uintptr` 扮演“全局”，每轮覆盖）：

- **gotoBackLoop**：`back: { var arr [8]*node; 部分填充; gArr=&arr[0]; noinline GC; 经 gArr 读回校验; if !done { goto back } }`——标签在声明块外、块内声明（Go 合法形态），向后 goto 重入块使同一栈槽多轮写入；奇偶交替部分填充，未写槽必须保持 nil；最后一轮全量重写 + 函数尾再校验（arr 仍活）；
- **gotoFill**：`fillPartial`（noinline）填充 + 同样的 goto 回跳/全局读形状；
- **switchFall**：arr 声明在回跳点之前——同一栈对象生命周期覆盖整个循环（多轮重叠写入），switch+fallthrough 链每轮全量写 8 槽，goto 回跳 + 函数尾再校验；
- **gotoDefer**：defer 按值快照读 arr（cleanup 写之前），函数体内经全局地址读回校验。

**官方 Go 合法性的两个关键**（缺一不可）：

1. **keep 根锚**：arr 的地址以 uintptr 形式“逃逸”，官方 Go 编译器看不见经 gArr 的读（uintptr 不是指针根），因此每轮 `keep[j]=arr[j]` 并在 GC 后读取 keep——保证官方 Go 上节点在 GC 时刻仍可达；
2. **pinStack+warmStack 栈钉**：深递归常驻帧（≈200KB live）+ 临时大帧把 worker 栈稳定在 512KB 档，live 用量介于 1/4 与 3/4 之间——`shrinkstack` 的阈值（用量 < 栈/4）不满足 → 不收缩；余量 >300KB → 场景调用链（最深 ≈40KB）不触发 `morestack` → 不增长。栈不移动，跨调用持栈地址的 uintptr 才保持有效。

经 gArr 的读校验槽内容本身——DSE 删写 → 槽内容陈旧/零值 → 失配。uintptr 往返读取用 `//go:nocheckptr`（-race 的 checkptr 无法追踪跨函数 uintptr 分配基址，z02/w10 同惯例）。

## 来源 issue

- [LLVM#241287](https://github.com/llvm/llvm-project/issues/241287)（标签早于首个 cleanup 时漏记标签 → 向后 goto 仍在生命周期内却插 lifetime.end → DSE 删活存）
- [LLVM#99887](https://github.com/llvm/llvm-project/issues/99887)（lifetime.end 后经全局指针仍读该槽；DSE 凭标记判死删逃逸写）
- 调研：`docs/research/search_llvm_uaf.md` B1/B2、`docs/research/search_based_batch.md` b02

## 不变量

1. 每轮经 gArr 读回的已写槽位 `v == nodeMagic(seed,id)`；未写槽位严格 nil；任何失配立即 FAIL；
2. gotoBackLoop 尾校验：最后一轮全量重写后全部 8 槽 canary 正确；
3. switchFall 尾校验：最后一轮（n=switchK-1）的全部 8 槽 canary 正确；
4. gotoDefer：体内经全局读 + defer 执行期按值快照读均 canary 正确；cleanup 写发生在读之后；
5. 每轮根锚 `keep[0]` canary 正确（保证官方 Go 合法性：GC 时刻节点可达）；
6. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 末行 `STRESS PASS b02_llvm_dse_lifetime_goto`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/路径种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `canary 失配（DSE 删活存/陈旧槽，#241287/#99887）`：写入被 DSE 删除或 lifetime.end 提前 → 经全局读回陈旧值（`clobberfree`/`window` 下最敏感）；
- `未写槽非 nil（零化/槽复用错误）`：块重入未重新零化/槽复用残留；
- `尾校验 canary 失配`：多轮写入序列的最终值被破坏（DSE 删后续轮的写）；
- `defer 读 canary 失配` / `体内经全局读 canary 失配`：defer 快照或槽内容被破坏；
- `根锚 canary 失配`：GC 扫描/存活性错误（漏扫 → 提前回收 → clobberfree 现形）；
- `经全局地址读失败（gArr==0）`：cleanup 写顺序错误（在读之前执行）；
- `no worker progress`：watchdog 超时，附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `-race` 下失败：辅助 goroutine 与 worker 的数据竞争（当前设计无共享可写状态，正常应无报告）；
- 崩溃（bad pointer/GC 扫到垃圾指针）即命中，见 crash-output。

## 运行

```bash
SUITE=stress FILTER=b02 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=b02 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=b02 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
