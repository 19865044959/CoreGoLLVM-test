---
id: w11_stdlib_reflect_pipeline
priority: P1
covers: [L06, L16, L05]
requires: [reflect, templates]
default_seconds: 60
max_workers: 8
---

# 场景

stdlib 深度管线：fmt/reflect、sort.Slice、text/template、regexp、encoding/json 连续作用于同一棵递归树。这些 stdlib 本身也由被测编译器编译，因此同时施压反射/接口/模板密集的代码生成路径。

每 worker 每轮新建一棵树（深度 8–12，节点 511–640，`minTreeNodes..maxTreeNodes = 400..640` 断言）：

```go
type Tree struct {
    Name    string
    ID      int64
    Depth   int64
    Payload interface{}      // 变体 A：int64/string/[]int32
    Node    *node            // 变体 B：*node/map[string]interface{}/[]interface{}（类型断言密集）
    Index   map[string]*node
    Kids    []*Tree
}
```

树由 `treeBuilder` 决定性地构造：先建最左 spine 直达 targetDepth，再补第二子节点，节点数超过 640 截断；所有 `*node` 带确定性 canary `nodeMagic(seed,id)`。

管线（每项之间 `runtime.GC()` + 全树结构/canary/类型断言复检）：

1. **fmt**：`fmt.Sprintf("%v", tree)` / `%+v`。Go 的 fmt 对指针字段只展开一层，因此另用逐节点 `fmt.Fprintf` 递归渲染**深度树字符串**（每节点都走一次 fmt 的 reflect 格式化）；校验 `&{` 前缀、`%+v` 字段名（Name/Index/Kids/Payload）、`len(%+v) > len(%v)`、深度串长度 >= 32/节点。
2. **sort.Slice**：把树摊平成 `[]*Tree`，比较器闭包**捕获 pivot 指针**（`key = (ID*131+Depth*7) ^ pivot.ID`）；排序后校验严格全序、每个元素的指针身份仍属于排序前的集合、Node canary 完好。
3. **text/template**：包级模板含递归 `{{define "walk"}}` + 嵌套 `{{range .Kids}}` + 方法调用 `Sum/Label/Magic` + `{{.Root.Label}}`。渲染结果与原生遍历构造的期望串**逐字节比较**，并累计输出 checksum。
4. **regexp**：包级 `regexp.MustCompile("n([0-9]+)-d([0-9][0-9])")` 只编译一次；对深度树串 `FindAllStringSubmatch`，匹配数必须等于节点数，且每个 id/depth 与树内 map 一致。
5. **encoding/json**：`Marshal` 后将树 `Unmarshal` 回 `Tree`；校验节点数与递归和一致、Node canary 完好；原始 JSON 与回读 JSON 各自经 `interface{}` 归一化后 `reflect.DeepEqual` 相等。

`round % 2` 切换变体 A/B；变体 B 的 interface{} payload 混合 `*node`、`map[string]interface{}`、`[]interface{}`，每次复检都执行密集类型断言。独立 `gcChurn` 持续分配 + GC；`GOMAXPROCS=1` 时 `Gosched + Sleep(1ms)` 让出。

若 CoreGoLLVM 前端尚不支持 reflect/template，`requires: [reflect, templates]` 让内网以 `CAPS` 过滤；stock Go 1.24.1 下必须全绿。

# 机制空白

- 已有场景没有把 fmt/sort/template/regexp/json 串成同一条针对递归指针结构的高频管线；
- 模板的递归 define + 嵌套 range + 方法调用是接口/反射代码生成的密集形态；
- `sort.Slice` 闭包捕针 + 排序后指针身份校验，覆盖比较器/接口调用/元素交换；
- 每项之间的 GC 把「stdlib 内部持有的临时指针/接口」与栈扫描、写屏障交错；
- 变体 B 的 interface{} 混合类型让类型断言与接口拆装持续发生。

# 不变量

1. 每轮节点数在 [400, 640]、最大深度 8–12，且沿 spine 恰好到达 targetDepth；
2. 每个 Tree：`Name == fmt("n%06d-d%02d", ID, Depth)`、`Node.ID == ID`、`Node.V == nodeMagic(seed,ID)`、`Index` 内全部 `*node` canary 正确；变体 A/B 的 payload 类型断言全部成功且值符合确定性公式；
3. fmt 阶段：`%v`/`%+v` 前缀 `&{`、含关键字段名、`%+v` 更长；深度树串长度 >= 32×节点数；
4. sort 阶段：排序后 key 严格递增；元素集合与排序前完全相同（指针身份未变），元素内容/canary 未损坏；
5. template 阶段：渲染结果与原生遍历期望串逐字节相等、不含 `<no value>`；
6. regexp 阶段：匹配数 == 节点数，每个匹配的 id/depth 与树内一致；regexp 只编译一次（包级）；
7. json 阶段：roundtrip 后节点数/递归和不变、Node canary 不变、归一化 DeepEqual 成立；
8. 每个 GC 点后全树复检无 canary 失配；
9. 固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，`started == finished`；收尾 quiesce 后 goroutine 回基线（+4 容差）；
10. 末行 `STRESS PASS w11_stdlib_reflect_pipeline`。

# 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤8，每 worker 独立建树/管线） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 随机/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 10 | `seconds=0` 时每 worker 轮数（每轮一个变体） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

# 失败判读

- `node ... canary/UAF`：某个 `*node` 内容损坏——树/回收/写屏障漏扫；
- `payload ... 断言失败`：interface{} 内类型或值被破坏（反射/接口拆装错误）；
- `fmt 前缀/长度`：fmt 输出形态异常（格式化器或字符串处理缺陷）；
- `排序后乱序` / `排序后元素身份变化`：sort.Slice 比较器/交换逻辑或闭包捕针错误；
- `template 输出与原生遍历不一致`：text/template 的 range/方法调用/字段解析错误；
- `regexp 匹配数=... want=...`：深度树串缺节点名或 regexp 编译/执行错误；
- `json roundtrip ...` / `归一化结果不一致`：encoding/json 编解码或指针字段丢失；
- `复检 count/total/depth`：GC 后树结构或递归和变化（漏扫/UAF）；
- `无 worker 进展`：watchdog 超时（卡死/饿死），附全栈；
- `goroutines baseline ... leak`：worker 未回收。

# 运行

```bash
SUITE=stress FILTER=w11 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=240 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w11 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w11 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```

# 来源

- `go/src/fmt/print.go`（reflect 格式化）、`go/src/reflect/deepequal.go`、`go/src/sort/slice.go`、`go/src/text/template`、`go/src/regexp`、`go/src/encoding/json`
- 第七批设计 `docs/research/stress_batch7_design.md` w11；既有 `stress/s05_generated_code_soak`（生成代码/JSON）、`stress/s01_service_soak`（JSON 编解码）
