---
id: b07_gccgo_direct_iface
priority: P0
covers: [L17, L06]
requires: [reflect]
default_seconds: 60
max_workers: 16
---

# 场景

direct interface（go#52870 族 + gofrontend b4274482/e3ba8828/b5ab7b41 "do more direct interfaces"、8db6b781 "歧义提升方法 stub 曾跳过"）：gccgo/gollvm 的 direct interface 布局把 pointer-shaped 值（指针/chan/map/func/单指针字段 struct）**直存接口 data word**（不堆装箱）；值方法 stub 的 typ 字段曾多加一层指针（`**T` → reflect 签名错/崩溃），歧义提升方法在 direct-iface stub 生成时曾被跳过（调用错方法）。七形态每轮全跑：

1. **ptrShape `struct{ p *node }`**：值装箱（data word 直存）与指针装箱（`*ptrShape`）；经 `getter/ider/setter` 接口调用 Get/ID/Set；断言回具体类型；空接口往返；
2. **chShape `chan *node`**：2 节点经接口 Recv/Len，空接口断言往返；
3. **mapShape**：接口 Get/Size + 空接口断言往返；
4. **fnShape**：闭包函数值经接口 Call + 空接口断言往返；
5. **strShape `struct{ s string }`**（2-word 非 pointer-shaped）：对照形态——装箱走堆，经 `lener` 调用与断言；
6. **smallInt（`type I int64` 族）**：值方法经接口调用（**值方法 stub** 路径）+ 断言回具体类型 + 空接口往返；
7. **嵌入提升**：可满足链（embOuter→embMid→embBase 提升、embShadow 自有方法遮蔽、embMid 单层提升）+ 歧义类型 ambBoth 的**显式路径** `amb.ambA.Who()/amb.ambB.Who()` 唯一可调——歧义提升形式 `var _ whoer = ambBoth{}` 是**编译期拒绝**（Go 规范 §Selectors 同深同名歧义），负向断言以注释保留在源码中。

每轮 `runtime.GC()` 后对同一批接口值全量复验派发与断言（data word/itab 跨 GC 存活）；`reflectChecks` 用 `reflect.TypeOf(ifv).Method(i).Type` 逐方法校验接收者/参数/返回签名（值方法 stub 的 typ 双重指针路径——多一层指针即失配）。

与 a06 分工：a06 打嵌入提升歧义矩阵与 itab churn（gc 工具链语义），b07 打 gccgo/gollvm 独有的 **direct interface data word 布局**（chan/map/func/单指针字段 struct 直存）与其值方法 stub/typ/歧义提升 stub 生成缺陷面。

## 来源

- `docs/research/search_gccgo_uaf.md` 条目 6（b4274482/e3ba8828/b5ab7b41、[8db6b781](https://github.com/golang/gofrontend/commit/8db6b781) fix [go#52870](https://github.com/golang/go/issues/52870)）；
- `docs/research/search_based_batch.md` b07 行；
- 歧义语义按 Go 规范 §Selectors 深度规则（同深同名歧义 → 编译期拒绝；显式嵌入路径唯一合法）。

## 不变量

1. 七形态每轮全跑：接口方法派发结果 == 确定性期望（Get/ID/Recv/Get/Call/Len/Add/Who 各按其 canary/算术）；
2. 类型断言全部成功且回自身具体类型（含空接口往返、经接口 Set 后 `pps.p` 更新生效）；
3. GC 后同一批接口值再派发/再断言结果不变（data word 与 itab 跨 GC 存活）；
4. 提升链：embOuter/embMid/embBase 的 Who()=="embBase"、embShadow=="embShadow"（遮蔽）、ambBoth 显式路径=="ambA"/"ambB"；
5. reflect：ptrShape.Get/Set、smallInt.Add、chShape.Recv、fnShape.Call、strShape.Len 的 Method(i).Type 签名与具体类型一致（接收者无多余指针层）；接口值的反射类型 == 具体类型；
6. 每轮 GC churn；young 节点全部完好（根 = 接口 data word/chan 缓冲/map/本帧 slice）；
7. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 末行 `STRESS PASS b07_gccgo_direct_iface`——官方 Go 恒 PASS；**派发错值/断言失败/签名失配/崩溃 = 编译器 bug**。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `... 派发错值/跨 GC 错值`：direct data word/itab 内容错误或方法派发错误（stub 生成缺陷）；
- `断言回 ... 失败`：data word 直存与装箱布局不一致（值/指针混淆）；
- `签名错 ...（typ 双重指针路径）`：值方法 stub 的 typ 多一层指针 → reflect 签名失配；
- `提升链 Who=...`：歧义提升方法 stub 被跳过/调用错方法；
- 进程崩溃（`found bad pointer` / 接口数据字垃圾）：data word 或 typ 损坏，GC 扫到垃圾即命中；
- `no worker progress`：watchdog 超时（附全栈）；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `-race` 下失败：数据竞争（设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=b07 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=b07 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=b07 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```
