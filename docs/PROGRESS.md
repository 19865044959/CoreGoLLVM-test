# CoreGoVLLM-test 进度日志

## Phase 0 — 基建（完成）

- 目录按 19 维重组：`cases/L01…L19`；旧用例已删除重建。
- `run.sh` v2：递归发现、`DIMS`/`PRIORITY`/`FILTER`/`CAPS` 过滤、`UAF_SEED` 注入、oracle、golden、多 profile。
- `docs/DIMENSIONS.md`（维度定义/用例契约/验收）、`docs/SOURCES.md`（41 库）、`tools/gen_matrix.py`、`tools/fetch_lib.sh`、`templates/case/`。
- 官方对照工具链：`GOTOOLCHAIN=go1.24.1`。

## Phase 1 — L05/L13/L17/L18（完成）

- 40 用例（每维 10），来源：badger、pgx、go-redis、goccy/go-json、klauspost/compress。
- 验证：40 × 5 profile × 2 seed 全绿；10-seed 长压测（base/k8s/clobberfree，1200 次）全绿；P0 23 例冒烟 5.5s。

## Phase 2 — L02/L03/L04/L06/L07（完成）

- 50 用例（每维 10），来源新增：fasthttp、gin、echo、fiber、grpc-go、pion/webrtc、tailscale、etcd、caddy、frp、gorm；沿用 nats-server、quic-go 等调研。
- 累计：9 个维度、90 个用例。
- 验证：
  - 90 × 5 profile × 2 seed 全绿；
  - 并发三维（L02/L03/L04）30 用例 `-race` × 2 seed 全绿；
  - 10-seed 长压测（base/k8s/clobberfree）进行中/结果见下。

### Phase 2 soak 结果

- 90 用例 × 3 profile（base/k8s/clobberfree）× 10 seed 全绿（`/tmp/gcuaf_phase2_soak.log`）。

## Phase 3 — L01/L10/L11/L12/L16（完成）

- 50 用例（每维 10），来源：ent、sqlc、protobuf-go、kitex、hugo、yaegi、gitea、golangci-lint（另有 pgx/go-redis/grpc-go 等既有调研）。
- L19（新增维度）同步补齐 10 个 netpoll/定时器/信号用例。
- 验证：新增 70 用例（Phase 3 + Phase 4 基础 + L19）× 5 profile × 2 seed 全绿；全量 160 × 5 profile 回归全绿（`/tmp/gcuaf_all160.log`）。

## Phase 4 — L08/L09/L14/L15（基础完成，待扩容）

- 已落地 10 个用例：L08 asm×2（ABI0 整数/指针、FNV 汇编循环）、L09 cgo×2（纯 C 调用、C.malloc+Go 切片指针）、L14×3（traceback、内联帧、goroutine dump）、L15×3（GOOS/GOARCH/自定义 tags）。
- 工具：`tools/check_debuginfo.sh`（DWARF subprogram/行号检查；stack-map 符号在 Go 1.24 工具链不再暴露，降级为提示，由 L17 运行级用例覆盖）。
- runner 增强：`BUILD_MODE=module`（目录构建/build tag/.s）、`BUILD_ONLY=1`、`.s` 文件、`BUILD_FLAGS` 透传。
- 验证：L08/L09/L14/L15 × base/clobberfree/efence 全绿。

## stress 长跑层 — S0（完成）

- runner 增加 `SUITE=unit|stress|all`、`soak/soak-single/soak-noasync` profile、stress 标记判定、独立 cwd（core 落在 build）。
- 试点场景：`s02_heap_cycle_soak`（堆循环/FreeOSMemory/fresh 零化）、`s03_stack_churn_soak`（深递归/panic/大帧/栈收缩）。
- 验证：固定轮数 + 5s × 3 soak profile + `-race` 通过；60s × 3 profile 全绿（`/tmp/gcuaf_stress_s0.log`）。
- 调研：`docs/STRESS_RESEARCH.md`、`docs/research/stress_{go_patterns,corpus,libraries}.md`。

## stress 长跑层 — S1（完成）

- 场景：s01 服务、s02 堆循环、s03 栈 churn、s04 抢占风暴、s05 生成代码（9590 行生成物）、s06 流水线。
- 验证：6 场景 × 3 soak profile × 60s 全绿（`/tmp/gcuaf_stress_s1.log`）；固定轮数 + 各场景自测通过；全量 6 场景 `-race` 检查全绿（`/tmp/gcuaf_stress_s1_race.log`）。
- 矩阵：`docs/STRESS_MATRIX.md`（`tools/gen_stress_matrix.py` 生成）。

## stress 长跑层 — S2 工具（完成）

- 场景支持 `STRESS_CRASH_FILE`（`debug.SetCrashOutput`），runner 注入并收集 crash 文本；失败时打印 crash/core 路径。
- `stress/run_nightly.sh`：默认 6 场景 × soak × 1h，独立 `build/nightly-<stamp>/`，失败归档。
- RUNBOOK 增加 stress 长跑/差分/内网夜间跑法。
- 官方 Go 1h 基线（6/6 全部通过）：s01/s02/s03/s04/s05/s06 各 1h × soak profile，无 FAIL/panic/停滞；日志 `/tmp/stress_s0*_1h.log`。全部场景可在内网做小时级对照基线。

## Phase 5 — 规模化（进行中）

- 第一批（完成）：L05/L17/L18 各追加 10 个（→20/维），L08/L09/L14/L15 补齐到 10 个；累计 220 用例。
  验证：变更的 7 个维度 100 用例 × 5 profile × 2 seed 全绿（`/tmp/gcuaf_wave1.log`）。
- 第二批（完成）：L02/L03/L04/L06/L07/L13 各追加 10 个（→20/维）；累计 280 用例。
  验证：6 个维度 120 用例 × 5 profile × 2 seed 全绿（`/tmp/gcuaf_wave2.log`）。
- 第三批（完成）：L01/L10/L11/L12/L16/L19 各追加 10 个（→20/维）；累计 340 用例，19 维全部 ≥10（15 维 =20，L08/L09/L14/L15=10）。
  验证：6 个维度 120 用例 × 5 profile × 2 seed 全绿（`/tmp/gcuaf_wave3.log`）；全量 340 × 5 profile 回归全绿（`/tmp/gcuaf_all340.log`）。
- 第四批（完成）：L08/L09/L14/L15 各追加 10 个（→20/维）；累计 380 用例，19 维全部 =20。
  验证：L08/L09/L14/L15 共 80 用例 × 5 profile × 2 seed 全绿（`/tmp/gcuaf_final80.log`）；最终 380 × base/clobberfree/efence 回归全绿（`/tmp/gcuaf_final380.log`）。
- 并发维度 `-race`：L02/L03/L04 全绿；L19 首轮发现 `l19_afterfunc_reset` 测试自身竞态（timer 变量未同步），已用 mutex 修复，L19 `-race` 20/20 全绿。
- 第五批（完成）：19 维各追加 10 个（→30/维）；累计 570 用例。
  验证：570 × base/clobberfree/efence 全绿；并发维度 120 用例 `-race` 全绿；核心 210 用例 stress/k8s 全绿。
- 第六批（完成）：19 维各追加 10 个（→40/维）；累计 760 用例。
  验证：760 × base/clobberfree/efence 回归进行中。
- 第七批（完成）：19 维各追加 10 个（→50/维）；累计 950 用例，目标规模达成。
  验证：950 × base/clobberfree/efence 全绿（`/tmp/gcuaf_all950_final.log`）；L14 边界用例修复后 50/50 × 5 profile 全绿。
  并发维度 200 用例 `-race` 全绿；核心 350 用例 × stress/k8s 全绿。
  950 目标规模达成；长压测/差分/CI 待接入。
- 后续：长压测/差分/CI 接入。


## stress UAF 专项（u01–u12，扩充完成）

- 背景：n06（SIGQUIT 转储段错误）已提 issue；18 个既有场景未复现 UAF，u 系列对准三个未打满的机制：
  - u01 写屏障执行边界（同地址高频/A-B 交替/反向/自环/interface，GOGC 抖动）；
  - u02 抢占瞬间寄存器/未 spill 指针扫描（GOMAXPROCS 1↔2、三种挂起）；
  - u03 GC assist 路径（GOMEMLIMIT 贴近 live heap）。
- 核心探针：canary magic（分配填、访问校验、GC 前后三段）+ anchor finalizer（可达被终结即 UAF）。
- 工具：`tools/shrink.py`（失败后时长二分 + worker 削减 + seed 扫描，产出最小复现参数）。
- 验证：u01–u03 固定轮数、`-race`、21 场景 × 60s × 3 soak 全绿；n09 墓碑断言已修（`37d86ed`）。
- 第二批 u04–u12（补未覆盖维度：L07 unsafe 零拷贝、syscall/IO、Pool 身份复用、goroutine 生成/退出、panic×栈、栈收缩、多代配置、timer 堆 sift、map 生长搬迁）：
  固定轮数 16/16（含共存）、`-race` 12/12 全绿；**30 场景 × 60s × 3 soak profile 全绿**（`/tmp/stress_30_60s.log`）。

## stress b 系列（b01–b12，四路检索驱动，完成）

- 4 个检索 Agent（Go gc 25 条 / gccgo 20 条 / JVM.NET 33 条 / LLVM 19 条，WebSearch 被 403 时改用 curl 直查 tracker API）→ `docs/research/search_{gc_uaf,gccgo_uaf,jit_gc_bugs,llvm_uaf}.md`。
- 12 个不重叠缺口（b01–b12）；**b02 移除**：仅经 uintptr 读已死栈槽属 Go 规范 UB（stock 编译器有权复用槽，无法作判据），goto+标签+合法指针观察者与 v04 同族。
- 自测修复：b02 初版在官方 Go 间歇失败（栈跨 GC 移动使 uintptr 失效）→ 印证 UB 判定后移除；b03/b04 种子一致性修正。
- 验证：b 系列固定轮数 11/11（base+clobberfree）、3s soak+window、`-race` 全绿；a14 tiny 共享字断言改为只记录（实现细节非规范保证）。

## stress a 系列（a01–a14，审计驱动，完成）

- 5 个审计 Agent 按 runtime 内核/stdlib 包面/前端类型/并发调度/ABI 架构逐项核对 89 个场景 → `docs/research/audit_*.md`（每份含覆盖表+缺口候选）。
- 交叉去重产出 14 个不重叠空白：Pinner、浮点 ABI、cgo 指针跨调用、work-stealing 风暴、泛型深层形态、接口嵌入 itab、指令矩阵、gFree 尺寸复用、无锁链/atomic.Value、os/signal、math/big、panic 语义、slices 泛型、tiny/大对象位图。
- 自测修复（用例逻辑 bug，官方 Go 也暴露）：a02 转换表 1ulp 位模式（2^53+1ulp=+2）、a12 recover 后误判未 panic/计数变量错位/展开计数漂移（改结构不变量）、a13 nil 顺序检查逻辑写反 ×2、Insert 共享底层数组需先捕获指针、sort 与 final 的 off 错位 ×2、a08 每轮下限过严。
- 验证：a 系列固定轮数 14/14（base+clobberfree）、3s soak+window、`-race` 全绿；u11 在 window 下有一次偶发 watchdog 停顿（10/10 复跑通过，判定为偶发非缺陷）。

## stress v 系列（v01–v10，goret 根因族，完成）

- 依据 `docs/research/stress_batch8_design.md`：两个已修复 issue（cel-go shrinkstack 坏指针、goret 槽未初始化）同根因——**栈映射把活指针槽标为 live 但槽未初始化**；goret 只是"结果槽"一种，本批覆盖同族其余形态。
- 10 场景：v01 未命名多返回槽（GC 在最后表达式内）、v02 命名结果零值路径、v03 大结构 goret 回归强化、v04 槽复用未清零、v05 条件初始化聚合局部、v06 条件初始化指针数组、v07 switch 部分初始化、v08 内联边界临时槽、v09 循环重初始化、v10 方法值/捕获槽。
- 自测修复：v07 共享帧局部 fallthrough join 校验需按"最后写者"判定（用例 bug）。
- 验证：固定轮数 10/10（base+clobberfree）、3s soak+window 全绿、`-race` 全绿、v0（v01–v09）60s + v10 60s soak+window 全绿；**89 场景 window 3s 全量 sweep 全绿**。

## stress w 系列扩展（w09–w12，直指 pass，完成）

- 依据 `docs/research/stress_batch7_design.md`：直指 gollvm 报告 §1.2 里 pass 的生效条件。
- 4 场景：w09 堆零初始化消除（GoHeapObjAccess/GoCallocize/GoReplaceZeroAllocs）、w10 写屏障地址混淆（GoRemoveStackWriteBarriers）、w11 stdlib 深度管线（reflect/fmt/sort/template/regexp/json）、w12 512 路巨型 select（生成器 `tools/gen_select_cases.py`）。
- 验证：w 系列（12 个）固定轮数 22/22（含其他匹配）、3s soak+window 全绿、`-race` 全绿；**79 场景 window 3s 全量 sweep 全绿**。

## stress w 系列（w01–w08，机制级边界，完成）

- 依据 `docs/research/stress_batch6_design.md`：z 系列无命中后的再审视——不是"类"没覆盖，而是若干编译机制的**具体边界**从未压到。
- 8 场景：w01 ABI 参数寄存器边界（按 GOARCH 精确布点，amd64 6/arm64 8）、w02 defer 按值大拷贝、w03 大值 map 桶、w04 8MB 帧栈复制、w05 goto CFG zero-point、w06 byval 参数取址逃逸、w07 2 万 goroutine 同时扫描、w08 大值 channel 关闭。
- 自测修复（用例缺陷）：w08 早期 close/send 并发被 `-race` 正确报告为数据竞争（并用 WaitGroup Add/Wait 交错触发 hang）→ 改为 stop→等 sender→close 的 race-free 协议 + 确定性 send-after-close 探针；variantMulti 改单一 manager 避免 Add/Wait 交错。
- 验证：w 系列固定轮数 8/8（base+clobberfree）、3s soak+window 全绿、`-race` 全绿；**75 场景 window 3s 全量 sweep 全绿**；w 系列 60s × soak+window 全绿。

## stress z 系列（z01–z09，历史 UAF 生命周期类，完成）

- 前序：web 检索历史 Go 编译器 UAF 案例 → `docs/research/stress_history_bugs.md`（19 条，含 go#10353/#16249/#30476/#37688/#37782/#41816/#75477/#82865/#75778/#34684/gccgo gcstack 等），识别出 B 类（生命周期）覆盖率低的五个方向；设计见 `stress_batch5_design.md`。
- 9 场景：z01 KeepAlive liveness、z02 uintptrescapes 5 形态、z03 reflect MakeFunc RegArgs、z04 LICM 守卫内 unsafe、z05 open-coded defer 记录、z06 新 C 线程+栈增长、z07 zerorange 区间、z08 逃逸分析失败面、z09 init 期栈增长。
- 实测发现（官方 Go 行为，写进 scenario.md）：z02 中 method_value/func_value 形态允许调用期内回收，接口方法上指令被编译器拒绝；z01 形态 B 需引用链（纯 int 派生允许回收）；z04 的 uintptr 两段式需 //go:nocheckptr（checkptr 限制）。
- 验证：固定轮数 12/12（含共存）、3s soak+window 12/12、`-race` 12/12、**67 场景 window 3s 全量 sweep 全绿**、z 系列 60s × soak+window 全绿。

## stress y 系列（y01–y10，返回/参数/栈槽零化矩阵，完成）

- 背景：x05 命中"大对象+匿名按值返回槽未清零"UAF；设计见 `docs/research/stress_batch4_design.md`。
- 10 场景沿根因族展开：y01 匿名返回槽纯化（x05 最小复现+压力化）、y02 多返回并置+错误路径槽、y03 泛型返回、y04 RVO/内联消拷贝、y05 接口/尾调用返回、y06 stackObjectRecord 复用（A9 首次覆盖）、y07 typedmemmove 穷举（C17 首次覆盖）、y08 全局 gcprog（B14/B15/issue1002 首次覆盖）、y09 参数槽（A8）、y10 组合终验。
- 自测修复（官方 Go 也存在的用例缺陷）：y08 元素大小误用数组总大小（unsafe 越界 fault）、genTypeList 每次重建与写并发（-race DATA RACE→sync.Once 缓存）、checkInner 运算优先级（mode+j%3）、visit 分片不覆盖全路径、y10 类型混算/receiver tag/小轮数覆盖门槛、u08 worker 计数；
- window profile 饿死修复推广：s02/s04/s06/n01/n02/u02 共 6 处 gcChurn 无休眠 GC 循环加 GOMAXPROCS=1 让出；全 58 场景 window 3s 全绿。
- 验证：固定轮数 21/21（含共存）、soak+window 3s 58/58 全场景、`-race` 21/21、y 系列 60s × soak+window 全绿。

## stress g 系列（g01–g06，issue 形状复刻，完成）

- 依据：`issue/issue1.md`（cel-go ARM64 shrinkstack 坏指针）、`issue/issue2.md`（goret 槽未初始化 + 堆逃逸闭包晚写入）。
- 6 场景把两个 issue 的触发条件做成长跑/穷举形态：g01 goret 脏槽（issue2 核心）、g02 栈收缩坏指针（issue1 核心）、g03 defer 写入 goret、g04 逃逸结果 heapaddr、g05 多返回×深帧×分字段注入、g06 并发测试同构（t.Parallel 载体）。
- 关键修复（自测发现）：window profile（GOMAXPROCS=1+STW）下 gcChurn 无休眠 GC 循环会饿死 worker/watchdog（g02/g06/n03/n04 共四处），统一加 GOMAXPROCS=1 时 Gosched+1ms sleep；g02/g06 显式 GC 串行化到单 driver 防 GC 握手死锁。
- 验证：固定轮数 6/6、3s soak+window 6/6、`-race` 通过、60s soak+window 验收（n03/n04 修复后重跑）。

## stress x 系列（x01–x13，完成）

- 依据 `docs/research/stress_extreme_survey.md`（归因：形态错配/窗口粗/探针弱）。
- 12 场景对准报告未覆盖的 11 个风险点：FCA/byval（A4/A5）、局部数组 liveness（go#82026）、命名返回 RVO（D19）、LockOSThread/STW/oldm、Goexit/panic 帧（go#82394/#82917）、coro/iter.Pull、cgo 深栈 panic×assist、sigaltstack/gsignal、ABI0 asm stackmap（A8）、inline/尾调用 pcdata（A7/A12/D20）、穷举注入矩阵（x13）、weak/复活。
- runner 新增 profile：window（STW+gccheckmark 二次标记判漏标）/detector（efence）/finale（checkfinalizers）/layout（gcshrinkstackoff）。
- 探针升级：canary + weak.Make 强引用断言（"活着被回收"直接判据）。
- 验证：固定轮数 13/13（含 n06 共跑）、soak+window 3s 13/13、`-race` 13/13、finale/detector 单场景通过。

## stress 扩充（n01–n12，完成）

- 依据：`docs/research/stress_scenarios_survey.md`（20 候选、12 推荐、8 个并入现有场景）。
- 第一批 P0：n01 timer/netpoll、n02 map churn、n03 finalizer/weak、n04 写屏障图。
- 第二批 P1：n05 trace/pprof、n06 exec/信号、n07 cgo 回调、n08 parser/typecheck。
- 第三批 P2：n09 mini-LSM、n10 MVCC/watch/lease、n11 TLS/连接、n12 fuzz 解码。
- 12 个场景已全部落地（n01–n12），stress 层共 18 个场景；固定轮数 18/18、60s × 3 soak 18/18（`/tmp/stress_n_60s.log`）、`-race` 18/18（`/tmp/stress_n_race.log`）全绿。
- 文档重构：README/DIMENSIONS/HANDOFF/PROGRESS/stress README 去除旧仓定位，改为 CoreGoVLLM-test 全仓视角（unit + stress + 调研）。
- 每批验收：固定轮数 + 60s × 3 soak + `-race`；P0 补 1h 官方基线。
