# audit_stdlib_surface — stress 层 stdlib 包面覆盖审计

日期：2026-12-03
对象：`stress/*/` 89 个场景（main.go）
方法：
1. 解析全部 89 个 main.go 的 import 块，做包级全量矩阵（`awk` 提取 import 声明）。
2. 对每个清单包做功能级负向 grep（如 `io.MultiReader`、`math/big`、`EnableHTTP2`、`signal.Notify`、`StartCPUProfile`、`time.Parse` 等），确认"import 了但没用"或"根本未 import"。
3. 抽查 README 场景语义 + 关键 main.go 片段，区分**长跑负载**（判定=覆盖）与 harness 辅助（env 解析 / PASS 打印 / 错误格式化，判定≠覆盖，标注 "harness"）。
4. 汇总 runtime/reflect/debug API 调用频次（`grep -rhoE` 聚合）作为覆盖深度佐证。

判定标准：场景在热路径中真正驱动该包做重复长跑负载 = 覆盖；仅用于脚手架 = 缺口（含薄覆盖标注）。
"间接覆盖" = 该包被已覆盖的包在内部调用（如 flate 经 gzip、crypto/sha256 经 TLS 握手），但无直接断言面。

---

## 一、覆盖表

### 1. fmt / strconv / strings / bytes / bufio

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| fmt | %v/%+v 反射遍历、递归结构、error 包装 | **w11**：深度 8–12 递归树每轮 `fmt.Sprintf("%v")` / `"%+v"`（struct/interface/error 字段全遍历）；其余 89 场景 Sprintf 为 harness | 覆盖（w11 负载，其余 harness） |
| strconv | Parse/Format/Append 负载 | 89 场景仅 env 解析（Atoi/ParseInt/ParseUint）+ 计数 FormatInt | **缺口**（P3：无 ParseFloat/FormatFloat/Append 系列负载） |
| strings | Builder/Replacer/Fields 负载 | 仅 helper（Split/TrimPrefix/HasPrefix）；n08 的 strings.Builder 用于格式化输出（轻） | **缺口**（P3：无 Builder 复用/大输入 churn） |
| bytes | Buffer/Reader 负载 | **n12** 每轮变异语料经 bytes.Reader/Buffer 做 decode 基板（热路径）；n05/n06 Buffer 为 profile/子进程输出 sink | 覆盖（薄） |
| bufio | Reader/Writer/Scanner 负载 | n06 仅 2 处 `bufio.NewReader` 读子进程输出（冷路径） | **缺口**（P2：ReadSlice/ReadBytes 缓冲复用形态无负载） |

### 2. encoding/*

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| encoding/json | marshal/unmarshal/流式 | **s01**（HTTP 服务端 Decoder+Encoder、客户端 roundtrip 热循环）、**s05**（64 record 类型持续 roundtrip）、**w11**（递归树 roundtrip）、**n12**（fuzz + DeepEqual） | 覆盖（强） |
| encoding/gob | encode/decode | **n12**：gobPayload 仅定长数组/string/基本类型（无指针/接口/递归类型），fuzz decode + roundtrip | 覆盖（薄：指针/接口/递归类型路径未打） |
| encoding/xml | marshal/unmarshal/decoder | **n12**：Marshal/MarshalIndent + Decoder 逐元素遍历 + fuzz | 覆盖 |
| encoding/csv | Reader/Writer | 无 | **缺口**（P2：记录 slice 复用形态） |
| encoding/binary | Read/Write/varint | n09 WAL 定长 framing（PutUint32/Uint32，轻）、n12 BigEndian.Uint32 | 覆盖（薄；varint/struct Read/Write 无 → P3） |
| encoding/hex | Encode/Decode/流式 | 无 | **缺口**（P3） |
| encoding/base64 | Encode/Decode/流式 | 无 | **缺口**（P3） |
| encoding/ascii85 | | 无 | **缺口**（P3） |

### 3. compress/* / archive/*

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| compress/gzip | Writer/Reader | **n12**：压缩生成 + 变异 fuzz + 成功 roundtrip | 覆盖 |
| compress/flate | 直接 API | 经 gzip 间接 | 间接覆盖（直接 API P3） |
| compress/zlib | | 无（flate 内核已间接覆盖） | **缺口**（P3） |
| compress/bzip2 / lzw | | 无 | **缺口**（P3） |
| archive/tar / zip | Writer/Reader | **n12**（tar/zip 写入 + 变异 Reader fuzz） | 覆盖 |

### 4. net / net/http

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| net TCP | | **n01**：loopback TCP accept/echo/半关/过期 SetReadDeadline（热循环） | 覆盖 |
| net UDP / Unix / Pipe | | 无（grep：无 Listen("udp")/ListenUnix/net.Pipe） | **缺口**（P2：不同 netpoll/读批处理路径） |
| net/http server/client | | **s01**（httptest 服务端 + 多客户端请求风暴）、**n11**（受控 Transport） | 覆盖（HTTP/1.1 路径） |
| net/http TLS | | **n11**：TLS 服务端 + 受控 Transport + LRU ClientSessionCache + 故障注入 | 覆盖 |
| net/http h2 | | 无 EnableHTTP2/ForceAttemptHTTP2/h2c（grep 确认为零） | **缺口**（P1：frame/HPACK/流控状态机全无） |
| net/http/httputil | ReverseProxy/DumpRequest/Chunked | 无 | **缺口**（P2） |
| net/http/httptest | | s01/n11（harness） | 覆盖 |
| net/url | Parse/Values/Join | 无 | **缺口**（P2） |
| net/mail | | 无 | **缺口**（P3） |
| net/rpc | | 无 | **缺口**（P3，deprecated） |

### 5. os / io / path

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| os.File | | **u06**：临时文件 roundtrip、fd 复用跨 GC、append | 覆盖 |
| os.Pipe | | **u06**：os.Pipe 写读并发分块 checksum | 覆盖 |
| os/exec | | **n06**：自 re-exec 4 种子模式 + 并发 fork/exec（上限 10）+ pipe 校验 | 覆盖（强） |
| os.Process | | **n06**：Kill / Signal(SIGQUIT) / Wait / ExitError | 覆盖 |
| os/signal | Notify/Stop/Reset | 无（grep：os/signal 零 import；n06 用 Process.Signal 发信号，x08 用 C pthread 发 SIGURG/SIGPROF 洪水，均不经 Notify 机制） | **缺口**（P1：信号→channel 投递机制全无） |
| os Env | | 89 场景 Getenv/Setenv（harness） | 覆盖（薄；env churn 负载 P3） |
| io 基础 | ReadAll/ReadFull/Copy/Discard | n01/n05/n06/n12/u06 基础组合 | 覆盖 |
| io 组合 | MultiReader/SectionReader/TeeReader/io.Pipe/LimitedReader | 无（grep 确认零使用） | **缺口**（P2） |
| path/filepath | Walk/Glob/Join | u06 仅 Join（轻） | **缺口**（P3：Walk/Glob 递归+Symlink 无） |
| path | | 无 | **缺口**（P3，trivial） |

### 6. regexp / template / html / utf8

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| regexp | | **w11**：Compile 一次 + FindAllStringSubmatch 每轮 | 覆盖（薄：无 ReplaceAll/Longest/回溯灾难路径） |
| text/template | | **w11**：递归树模板每轮渲染 | 覆盖 |
| html/template | 上下文转义 | 无 | **缺口**（P2：转义引擎独立于 text/template） |
| html | 实体解码 | 无 | **缺口**（P3） |
| unicode/utf8 | Valid/DecodeRune/RuneCount | 无 | **缺口**（P3） |

### 7. sort / container

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| sort | | **n09**（SST 排序）、**n10**（watch 排序）、**w11**（sort.Slice 比较器闭包捕针） | 覆盖 |
| container/heap | | 无 | **缺口**（P2：接口派发 + slice 重排，真实代码热路径） |
| container/list | | 无 | **缺口**（P2：*Element 缓存复用是经典 UAF 温床） |
| container/ring | | 无 | **缺口**（P3） |

### 8. time / sync / atomic / context

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| time Timer/Ticker/Sleep/AfterFunc | | **n01**（Timer Stop/Reset 风暴 + AfterFunc 自重挂链 + ticker 双消费者）、**u11**（数十万一次性 AfterFunc 堆翻腾） | 覆盖（强） |
| time.Parse/Format/Location | | Parse 零使用；Format 仅 harness 文件名 | **缺口**（P3） |
| sync | Mutex/RWMutex/WaitGroup/Pool/Map/Once/Cond | n02（sync.Map Load/Store/Range/Delete）、u05+n03（Pool 复用/finalizer）、s06（Cond 流水线）、n01（Once）、各处 Mutex/WG/RWMutex(n02,n09) | 覆盖（OnceFunc/OnceValue/OnceValues 无 → P3） |
| sync/atomic | 全 API | 89 场景计数器 + 1 场景 atomic.Pointer | 覆盖 |
| context | WithCancel/WithDeadline/WithTimeout/树 | n01（timeout 树 + WithDeadline）、n06（CommandContext）、n11（每请求短 ctx） | 覆盖（context.AfterFunc 无 → P3） |

### 9. reflect / runtime

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| reflect | | 31 场景。API 频次：TypeOf×71、ValueOf×29、MakeFunc×7（z03 RegArgs 8/12 指针参数）、ArrayOf/SliceOf/PointerTo（y08 链式构造）、New、DeepEqual、MapKeys（n02 锁外持指针） | 覆盖（强）。缺口（P2）：StructOf/MapOf/FuncOf、Value.Pointer/UnsafeAddr/UnsafePointer（uintptr 保活形态）、Value.Set/SetPointer |
| runtime | | 全场景。频次：GC×651、KeepAlive×280、Stack×89、SetFinalizer×26、AddCleanup×11、LockOSThread×3（x04/x06）、Callers/CallersFrames（x05）、Goexit×13、ReadMemStats×95、Gosched×76 | 覆盖（强） |
| runtime/debug | | SetCrashOutput×89、FreeOSMemory×13、SetMaxStack×11、SetMemoryLimit×7、SetGCPercent×6、SetPanicOnFault×3 | 覆盖（ReadGCStats/ReadBuildInfo/Module 无 → P3） |
| runtime/metrics | | n05/u03/x07/x13 | 覆盖 |
| runtime/pprof | | **n05**：goroutine/heap/block/mutex 四 profile WriteTo 循环 | 覆盖（薄）。**缺口**（P2）：CPU profile（StartCPUProfile/StopCPUProfile）零使用——SIGPROF 采样消费路径无 |
| runtime/trace | | **n05**：Start/Stop 反复循环 | 覆盖 |

### 10. math / crypto

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| math | | n02（NaN key 边界）、u03 | 覆盖（薄，无算术负载） |
| math/big | | 无（grep：math/big 零使用） | **缺口**（P1：nat limbs 指针对象 + 别名语义） |
| math/rand | | 无（场景全部自备 xorshift） | **缺口**（P2：ChaCha8/Shuffle/lockedSource） |
| crypto/tls | | **n11**：TLS 1.3 握手风暴 + 会话缓存 + 故障注入 | 覆盖 |
| crypto/sha256、md5、hmac | | 无直接（TLS 握手内间接执行） | **缺口**（P2：直接负载与断言面无） |
| crypto/aes、cipher | | 无直接（TLS 1.3 内 AES-GCM 间接） | **缺口**（P2：AEAD Seal/Open dst 别名路径） |
| crypto/rsa | | 无（httptest 证书为 ECDSA） | **缺口**（P3） |
| crypto/ecdsa、elliptic | | TLS 间接（P-256 每会话） | 间接覆盖 |
| crypto/ed25519 | | 无 | **缺口**（P3） |
| crypto/rand、subtle | | TLS 间接（会话密钥/常数时间比较） | 间接覆盖（直接 P3） |
| crypto/x509 | | TLS 客户端证书链验证间接（每会话） | 薄覆盖（直接 Parse/Create P3） |

### 11. go/* 前端

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| go/parser、go/ast、go/token、go/types、go/printer | | **n08**：运行时生成 ~2000 行合法 Go（泛型/接口/闭包/defer/type switch）→ ParseFile → GC → types.Check（全量 Info）→ printer.Fprint，AST/typeinfo 快照跨 GC 复核 | 覆盖（强） |
| go/format | | 无（n08 直用 printer） | **缺口**（P3，薄包装） |
| go/constant | | 无直接（types 内部间接） | **缺口**（P3） |
| go/build | | 无 | **缺口**（P3，近 deprecated） |
| go/scanner | | n08 经 go/parser 间接 | 间接覆盖 |
| text/scanner | | 无 | **缺口**（P3） |

### 12. 其余 stdlib

| 包 | 功能 | 已有场景 | 缺口？ |
|---|---|---|---|
| database/sql | 池/事务/行 | 无 | **缺口**（P1：连接池状态机全无） |
| image/png | | **n12**：png.Encode + 变异 Decode fuzz | 覆盖 |
| image/jpeg、gif | | 无 | **缺口**（P3） |
| image/draw | | 无 | **缺口**（P3） |
| mime/multipart | | 无 | **缺口**（P2：part 缓冲复用形态） |
| flag | | 无（env 变量代替） | **缺口**（P3） |
| log/slog | | 无 | **缺口**（P2：Value/Attr 装箱 + handler 缓冲复用） |
| errors | Is/As/Unwrap | n01/n06/n11 | 覆盖（薄；errors.Join 无 → P3） |
| maps | | 无 | **缺口**（P3） |
| slices | | 无 | **缺口**（P2：pdqsort 内部 unsafe + 泛型实例化） |
| cmp | | 无 | **缺口**（P3） |
| iter | | **x06**：iter.Pull 双 goroutine 栈 + 嵌套 Pull + panic 跨 coro + LockOSThread | 覆盖 |
| weak | | 28 场景（Make/Pointer/Value/interior/tiny/复活） | 覆盖（强） |
| syscall | | **u06**：syscall.Syscall(SYS_READ/WRITE) 直调（经 reflect 平台适配）、**n06**：SIGQUIT/fd | 覆盖（薄） |
| unsafe | | 15 场景（指针算术/头拆装/零拷贝/守卫形态 z04/w10） | 覆盖（强） |
| debug/elf | | 无 | **缺口**（P2：工具链形态，自读二进制） |
| debug/dwarf | | 无 | **缺口**（P2） |
| debug/gosym | | 无 | **缺口**（P3） |
| plugin | | 无（需 plugin 构建模式） | N/A（CoreGoLLVM 不支持则跳过） |
| crypto/cipher | Stream/BlockMode 直接 | TLS 间接 | 间接覆盖（直接 P3） |
| hash/fnv、hash/crc32 | | **n08**（AST checksum）、**n09**（WAL 逐记录 crc32，热路径）、**n11**（响应校验） | 覆盖 |
| hash/maphash | | 无 | **缺口**（P2：分片 map 的 stdlib 标准做法） |
| internal/*（vendor 特殊包） | | — | N/A（用户代码不可 import） |

---

## 二、缺口候选清单

### P1（4 项）

**G1. net/http 的 HTTP/2（h2）路径**
- 形态：n11 变体——httptest 服务端 `EnableHTTP2=true`，客户端 `ForceAttemptHTTP2=true`（或 h2c 直连），多 worker 并发多流（每连接 8–16 并发 stream）、随机 RST_STREAM/GOAWAY/窗口更新、HPACK 动态头表增删、大响应流式读；跨 GC 保留 stream 内半读状态。
- 危险原因：h2 是完全独立于 HTTP/1.1 的二进制 frame 状态机 + 流 map + 流控 + HPACK 霍夫曼解码，指针密集（每 stream 的 state/buf 对象图）；现有全部 HTTP 负载走 1.1 的 bufio 路径，h2 的栈/堆形态零覆盖。真实面：所有现代网关/微服务默认 h2。
- P 级：P1。

**G2. math/big**
- 形态：1024-bit `big.Int` 链式运算（Mul/Exp/ModExp/GCD/Binomial/Factorial）每轮 + **别名写**（`x.Mul(x, y)` 原地）+ 结果与中间量跨 GC 后复核；配 big.Float 少量。
- 危险原因：nat 是 `[]Word`（指针对象），运算有 z==x 原地/共享语义，进位传播是大量 unsafe 内存写——typedmemmove/写屏障错一步 → 静默算术错或 limb 被回收；同一形态同时是 crypto/rsa 的底层（G 类缺口中 rsa 的载体）。
- P 级：P1。

**G3. database/sql（纯 stdlib 假 driver）**
- 形态：用 `database/sql/driver` 接口实现内存 driver（Conn/Stmt/Rows/Result），`sql.Open` 池 churn：MaxOpenConns/MaxIdleConns 边界饱和、查询中 cancel（context 取消竞态）、`Rows.Next` 跨 GC、Tx 提交/回滚交错、连接重置循环。
- 危险原因：连接池状态机 + context 取消 + rows 生命周期是真实服务最热路径之一；driver.Rows 的 userland slice 复用 + 池中 conn 对象图跨 GC 存活——漏标 → rows 缓冲/conn 被提前回收。现有 89 场景零 database/sql。
- P 级：P1。

**G4. os/signal（signal.Notify/Stop 机制）**
- 形态：`signal.Notify` 挂 SIGUSR1/SIGUSR2 + C pthread 定时发信号（沿用 x08 发信方式）+ handler 只做非阻塞计数 + 循环 Stop/Reset/重挂 Notify + GC 穿插 + 大量积压时语义校验。
- 危险原因：sighandler 在 gsignal 栈上经 runtime 信号队列向用户 channel 投递——投递帧/接收帧的栈扫描与 channel 写屏障若错 → 丢信号/重复/panic；n06（Process.Signal 发）与 x08（洪水但不 Notify）都绕过 os/signal 机制本体。
- P 级：P1。

### P2（14 项）

**G5. slices（pdqsort/Delete 泛型 unsafe 内核）**
- 形态：`slices.SortFunc`/`SortStableFunc` 于 `[]*Big`（264B+ 指针字段），比较器为函数值且在比较中途触发 GC；`slices.Delete/Insert` 重叠区间、`slices.Clone` 大切片；结果逐字段 canary。
- 危险原因：pdqsort 内部 unsafe 指针算术 + 泛型实例化，比较器是 func value 调用嵌在 buffer 重排中——栈扫描/写屏障错 → 元素丢失或双重释放；slices.Delete 走 typedmemmove（y07 手工形态的 stdlib 载体）。
- P 级：P2。

**G6. crypto 直接面（sha256/hmac/AES-GCM/rand）**
- 形态：sha256/hmac 流式 `Write` 大块之间 GC（hash.Hash 接口对象跨调用存活）+ AES-GCM `Seal/Open`（dst 与明文重叠的合法别名 API）+ `crypto/rand.Read` 周期。
- 危险原因：hash.Hash 接口装箱对象跨调用存活、AEAD 内部缓冲别名（Seal dst 重叠 in 是文档允许的）——别名写屏障/栈扫描错 → 密文明文错乱；TLS 内虽间接执行但无断言面、非负载热点。
- P 级：P2。

**G7. net UDP + Unix 域 + net.Pipe**
- 形态：UDP 对打（64B/8KB 两种包、读缓冲复用、SetReadBuffer/SetDeadline 抖动）+ unixgram socketpair 风暴 + net.Pipe 大消息（跨 GC 半读）。
- 危险原因：UDP 走不同 netpoll/读批处理路径（无握手、sockaddr 指针进 syscall 的 unsafe 包装）；Unix 域是 etcd/redis/docker 本地热路径；n01 只覆盖 TCP loopback。
- P 级：P2。

**G8. container/heap + container/list + ring**
- 形态：heap 优先队列（*node payload，Push/Pop 百万次，弹出对象跨 GC 保序校验）；list 环形复用（缓存 *Element，Remove 后重插，Next 遍历）；ring 链接。
- 危险原因：list 的 *Element 缓存复用是经典 UAF 温床——漏标 → 元素被回收 → Next 撞自由对象；heap 是接口方法派发 + slice 重排（up/down 中指针仅在临时槽位）。
- P 级：P2。

**G9. mime/multipart**
- 形态：multipart.Reader 解析嵌套多 part body（128KB 流式、部分 part 内容跨 GC 保留引用）+ Writer 输出 roundtrip + 边界变异输入恢复。
- 危险原因：Reader 内部 bufio 缓冲 slice 复用返回给调用方（ReadForm/ReadAll 后缓冲被下一 part 覆盖）——liveness 错 → part 数据被踩；web 上传热路径。
- P 级：P2。

**G10. bufio**
- 形态：`Reader.ReadSlice/ReadBytes` 循环 churn（**返回切片跨 GC 保留**——官方文档明确其指向内部缓冲）+ 缓冲尺寸抖动 + Scanner 长行/错误恢复。
- 危险原因：返回切片指向内部复用缓冲——GC 扫描/写屏障把旧缓冲清掉 → 静默数据错；n06 的 2 处 NewReader 不算负载。
- P 级：P2。

**G11. runtime/pprof CPU profile**
- 形态：负载中 StartCPUProfile/StopCPUProfile 循环（采样窗口内深递归 + 多 P + 持针），profile 数据落盘校验头。
- 危险原因：SIGPROF 采样下全栈 unwinding（含 inline/尾调用帧、cgo 帧）+ profile 缓冲写锁与 STW 交互；与 x08 裸 SIGPROF 洪水互补（x08 无 profiler 消费路径）。n05 四 profile 均非 CPU。
- P 级：P2。

**G12. math/rand（rand.ChaCha8 + Shuffle/Perm）**
- 形态：`rand.ChaCha8` 流并发 reader + Shuffle/Perm 大集合 + v1 `math/rand` lockedSource 全局竞争对照。
- 危险原因：ChaCha8 内部 8-way 块运算（别名/向量化敏感）、全局锁下分配模式；几乎所有真实程序热路径，而 89 场景全部绕开（自备 xorshift）。
- P 级：P2。

**G13. encoding/csv**
- 形态：Reader 长记录（quoted 多行、CRLF 变体）+ 逐行复用 []string 记录缓存跨 GC 保留 + Writer 输出。
- 危险原因：记录 slice 复用（同 bufio 形态，字段切片指向共享 line 缓冲）——保留上一条记录跨 GC 时被下一条覆盖 = liveness 判错显形。
- P 级：P2。

**G14. net/http/httputil（ReverseProxy）**
- 形态：ReverseProxy 本地闭环（hop-by-hop 头剥离、FlushInterval 流式、body 双向拷贝）+ DumpRequest。
- 危险原因：io.Copy 双缓冲 + 头改写 + 连接生命周期；grpc-gateway/所有网关项目热路径。
- P 级：P2。

**G15. net/url**
- 形态：url.Parse + Values 编解码 churn（含非法输入恢复）+ ResolveReference。
- 危险原因：字符串转义表与路径归一的 slice 窗口；服务端日志/路由热路径。
- P 级：P2。

**G16. hash/maphash**
- 形态：maphash.Seed 分片 map（n02 的 sharded 版本）+ Sum64/Bytes 热路径 + Seed 复用语义。
- 危险原因：内部 unsafe bytesToWords、种子生命周期（Seed 复用语义）；数据库/分片存储的标准做法。
- P 级：P2。

**G17. debug/elf + debug/dwarf**
- 形态：读自己二进制：ELF section/symbol 表 + DWARF line/CFI 表逐 entry 解码，跨 GC 保留 dwarf.Data/File。
- 危险原因：binary.Read 到 struct、压缩 DWARF 解码、byte 流状态机 off-by-one——工具链形态（gopls/delve/符号化器），本编译器产出的 ELF/DWARF 一并被验证。
- P 级：P2。

**G18. log/slog**
- 形态：slog JSON/TextHandler 高吞吐：With/Group 嵌套 attr、LevelVar 动态、error 值化、handler 缓冲复用。
- 危险原因：Attr/Value 接口装箱链与 handler 内部缓冲复用；新 stdlib 大量泛型/接口/unsafe（value.go 的字符串零拷贝）。
- P 级：P2。

### P3（一句话候选，共 22 项）

| 候选 | 形态 | 危险点 |
|---|---|---|
| strconv 负载 | ParseFloat/FormatFloat/Append 系列 churn | 表驱动，纯算术，面小 |
| strings 负载 | Builder 复用、Replacer、Fields 大输入 | 内部不安全字符串构造 |
| base64/hex 流式 | 大输入 NewEncoder/NewDecoder churn | 内部缓冲复用（同 bufio 形态） |
| zlib/lzw/bzip2 直接 | 直接 Writer/Reader（flate 内核已间接覆盖） | zlib 加 Adler32 framing |
| encoding/binary varint | PutUvarint/Read 循环 + struct 路径 | 纯字节，面小 |
| time.Parse | 大格式矩阵 + 时区 | 纯解析 |
| unicode/utf8 | Valid/DecodeRune churn | 纯字节 |
| html/template | 上下文转义（text/template 已覆盖基础） | 转义引擎独立遍历 |
| html | 实体解码 | 纯解析 |
| container/ring | ring 链接 churn | 面小 |
| path、filepath.Walk/Glob | 目录树递归 + symlink | 面小 |
| flag | 解析循环 + FlagSet 复用 | 面小 |
| maps/cmp | 泛型小工具 churn | 面小 |
| go/format、go/constant、go/build | 前端补充（n08 已强覆盖 parser/types） | 薄包装 |
| text/scanner | token 化引擎 + 错误恢复 | 面小 |
| image/jpeg/gif/draw | png 已覆盖；jpeg SIMD 解码 + gif LZW | 解码状态机 |
| net/mail、net/rpc | 文本解析 / gob-based rpc | 面小/deprecated |
| ed25519、rsa、x509 直接 | 签名 churn（rsa 底层同 G2 形态） | 经 G2/TLS 部分覆盖 |
| errors.Join、sync.OnceFunc、context.AfterFunc | 新 API 形态 | 面小 |
| reflect StructOf/MapOf/FuncOf、Value.Pointer/UnsafeAddr | y08 已覆盖 ArrayOf/SliceOf/PointerTo | uintptr 保活形态 |
| debug.ReadGCStats/ReadBuildInfo | 轻 API | 面小 |
| plugin | — | N/A（需 plugin 构建模式） |

---

## 三、结论

- **89 场景 import 全量矩阵**：通用骨架（fmt/os/runtime/debug/runtime/strconv/sync/atomic/time）为 harness 必带；负载性 stdlib 集中在 **w11**（fmt 反射遍历/sort.Slice/text/template/regexp/json）、**n08**（go 前端全家）、**n12**（编解码 fuzz 族：json/xml/gob/gzip/tar/zip/png）、**s01/s05**（json 热循环）、**n01/u11**（time 全套）、**n11**（TLS/HTTP client）、**u06/n06**（os/syscall/exec）、**x06**（iter）、**weak×28、unsafe×15、reflect×31**。
- **结构性缺口**（整族未进 stress）：h2、database/sql、os/signal 机制、math/big、slices/maps/cmp、container/*、bufio/csv（复用形态族）、crypto 直接面、multipart、slog、maphash、debug/elf+dwarf、UDP/Unix、httputil/url、math/rand、CPU profile。
- **已被"间接覆盖"但无断言面的**：flate（gzip）、sha256/hmac/aes/rand/subtle/x509/ecdsa（TLS 握手）、go/scanner（parser）——若按"使用=覆盖"放宽判定可记为半覆盖，但建议补直接负载。
- 候选缺口 P1×4、P2×14、P3×22；建议下一批场景按 G1–G4 优先，G5–G9 次之。
