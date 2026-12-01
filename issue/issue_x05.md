# `goc` 代码生成缺陷：匿名按值返回的大结构体返回槽未零初始化，并发 GC 扫描到陈旧指针导致 UAF（`found bad pointer in Go heap`）

<!--
Please answer these questions before submitting your issue. Thanks!
-->

### What version of Go are you using (`goc --version`)?

<pre>
$ goc --version
CoreGoLLVM version 2.0.6 [LLVM version15.x]

$ go version
go version go1.24.1-htrunk7243 linux/amd64
</pre>

### Does this issue reproduce with the latest release?

**是。** 在 release **CoreGoLLVM 2.0.6** 上稳定复现：

- 压力场景 `stress/x05_goexit_panicframe` 长跑 **12h39m** 后失败（exit=134，`fatal error: found bad pointer in Go heap`）。
- 最小复现 `build/repro_x05_min4.go` 在 15 秒内 **5/5 失败**。
- `ABI=gc` 与 `ABI=gollvm`、`GOMAXPROCS=1/2`、`GOGC=off/1/100` 均可复现；`clobberfree` 不是必需。

### What operating system and processor architecture are you using (`go env`)?

<details><summary><code>go env</code> Output</summary><br><pre>
$ go env
GO111MODULE=""
GOARCH="amd64"
GOBIN=""
GOCACHE="/tmp/gocache"
GOENV="/home/z00799857/.config/go/env"
GOEXE=""
GOEXPERIMENT=""
GOFLAGS=""
GOHOSTARCH="amd64"
GOHOSTOS="linux"
GOINSECURE=""
GOMODCACHE="/home/z00799857/go/pkg/mod"
GONOPROXY=""
GONOSUMDB=""
GOOS="linux"
GOPATH="/home/z00799857/go"
GOPRIVATE=""
GOPROXY="https://proxy.golang.org,direct"
GOROOT="/mnt/d/work/4_Compiler/CoreGoLLVM-release/extracted/CoreGoLLVM2.0.6"
GOSUMDB="sum.golang.org"
GOTMPDIR=""
GOTOOLDIR="/mnt/d/work/4_Compiler/CoreGoLLVM-release/extracted/CoreGoLLVM2.0.6/tools/"
GOVCS=""
GOVERSION="go1.24.1-htrunk7243"
GCCGO="/mnt/d/work/4_Compiler/CoreGoLLVM-release/extracted/CoreGoLLVM2.0.6/bin/goc"
GOAMD64="v1"
AR="ar"
CC="clang"
CXX="clang++"
CGO_ENABLED="1"
GOMOD="/dev/null"
GOWORK=""
CGO_CFLAGS="-g -O2"
CGO_CPPFLAGS=""
CGO_CXXFLAGS="-g -O2"
CGO_FFLAGS="-g -O2"
CGO_LDFLAGS="-g -O2"
PKG_CONFIG="pkg-config"
GOGCCFLAGS="-fPIC -m64 -pthread -fno-caret-diagnostics -Qunused-arguments -fmessage-length=0 -fdebug-prefix-map=/tmp/go-build3509453874=/tmp/go-build -gno-record-gcc-switches -funwind-tables"
</pre></details>

运行环境：WSL2 `HwUbuntu-2204`，Linux 6.6.87.2-microsoft-standard-WSL2，x86_64。

### What did you do?

用一个含指针字段的大结构体 `big`（264 字节：`a[8]*node` + `b[8]*node` + `words[16]uint64` + `seq int64`），由**匿名按值返回**的函数 `makeBig` 构造；在 `big` 仍存活时由 `consumeBig` 调用 `runtime.GC()`；每轮并发 32 个 goroutine。

```bash
# 1. 构建
GR=/mnt/d/work/4_Compiler/CoreGoLLVM-release/extracted/CoreGoLLVM2.0.6
export GOROOT=$GR GCCGO=$GR/bin/goc GCCGOTOOLDIR=$GR/tools/
export PATH=$GR/tools:$GR/bin:/usr/local/bin:/usr/bin:/bin
export LD_LIBRARY_PATH=$GR/lib64 GOCACHE=/tmp/gocache
$GCCGO -o build/repro/x05_min4 build/repro_x05_min4.go

# 2. 运行
GOGC=off GOMAXPROCS=2 GODEBUG=clobberfree=1,asyncpreemptoff=0 GOTRACEBACK=crash \
  SECONDS=15 ./build/repro/x05_min4
```

完整复现源码（`build/repro_x05_min4.go`）：

```go
//go:build linux

package main

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"time"
)

const (
	bigSlots = 8
	bigWords = 16
)

type node struct {
	id  int64
	v   int64
	pad [2]uint64
}

type big struct {
	a     [bigSlots]*node
	b     [bigSlots]*node
	words [bigWords]uint64
	seq   int64
}

var checks int64

func newNode(id int64) *node {
	return &node{id: id, v: int64(uint64(id) * 0x9E3779B97F4A7C15)}
}

func makeBig(base int64) big { // ← 匿名按值返回 big
	var bv big
	bv.seq = base
	for i := 0; i < bigSlots; i++ {
		bv.a[i] = newNode(base + int64(i))
		bv.b[i] = newNode(base + int64(bigSlots+i))
	}
	for i := range bv.words {
		bv.words[i] = uint64(i+1) * 0x9E3779B97F4A7C15
	}
	return bv
}

//go:noinline
func consumeBig(bv big) int64 { // ← 按值接收 big
	sum := bv.seq
	runtime.GC() // ← big 存活期间触发 GC
	for i := 0; i < bigSlots; i++ {
		sum += bv.a[i].v + bv.b[i].v
	}
	return sum
}

//go:noinline
func worker(base int64, out chan<- int64) {
	bv := makeBig(base) // ← makeBig 的按值返回槽
	sum := consumeBig(bv)
	atomic.AddInt64(&checks, 1)
	out <- sum
}

func main() {
	seconds := 30
	if v := os.Getenv("SECONDS"); v != "" {
		if x, err := strconv.Atoi(v); err == nil {
			seconds = x
		}
	}
	out := make(chan int64, 64)
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	round := 0
	for time.Now().Before(deadline) {
		const batch = 32
		for i := 0; i < batch; i++ {
			go worker(int64(round*batch+i)*1000, out)
		}
		for i := 0; i < batch; i++ {
			<-out
		}
		round++
	}
	fmt.Printf("OK checks=%d rounds=%d\n", atomic.LoadInt64(&checks), round)
}
```

### What did you expect to see?

GC 只应把真正存活的指针当作根；`makeBig` 尚未写完的返回槽字段不应被扫描为指针。程序应正常输出：

```
OK checks=... rounds=...
```

### What did you see instead?

15 秒内稳定崩溃（5/5），典型签名：

```
runtime: marked free object in span 0x..., elemsize=32 freeindex=66
fatal error: found pointer to free object
```

或：

```
runtime: pointer 0xc0000ca200 to unallocated span span.base()=0xc0000ca000 span.limit=0xc0000cc000 span.state=0
runtime: found in object at *(0xc00003cc78+0x0)
object=0xc00003cc78 s.base()=0xc00003a000 s.limit=0xc000042000 s.spanclass=0 s.elemsize=4096 s.state=mSpanManual
fatal error: found bad pointer in Go heap (incorrect use of unsafe or cgo?)
```

`mSpanManual` + `elemsize=4096` 表示坏指针位于 **goroutine 栈**。

长跑场景 `x05_goexit_panicframe` 的 `crash.txt` 给出了直接证据：

```
runtime.badPointer(0x730b285caa88, 0xc0000645e0, 0xc0000a7ad0, 0x10)
runtime.findObject(...)
runtime.scanblock(0xc0000a7ad0, 0x108, 0x413a94, 0xc0003fb250, ...)
runtime.scanframeworker(...)
runtime.scanstack(...)
runtime.markroot.func1()
runtime.markroot(...)
runtime.gcDrain(...)
runtime.gcBgMarkWorker.func2()
```

`scanblock` 的长度 `0x108 = 264` 正好等于 `big` 的大小；`badPointer` 的偏移 `+0x10` 正是 `a[2]` 指针字段。即 GC 在扫描栈上一个 264 字节的 `big` 时，在指针字段读到陈旧值。

### 根因分析

`big` 超过寄存器返回能力，按 gc ABI 由调用方在栈上提供隐藏的**返回槽**，`makeBig` 通过该槽写回结果。调用方栈映射在该调用点把返回槽的指针字段标记为存活指针（因为返回后会被使用）。

`makeBig` 逐字段写入返回槽期间，如果**另一条 goroutine** 在 `consumeBig` 中调用 `runtime.GC()`，GC 会扫描到正在执行 `makeBig` 的这条 goroutine 的栈。此时返回槽中**尚未写入的指针字段仍是栈复用留下的旧值**（可能指向更早 GC 已释放的对象），GC 将其当作存活根 → `marked free object` / `found bad pointer`。

关键点：**匿名按值返回槽没有被零初始化**。Go 规范要求具名结果参数在函数入口零初始化；改成具名返回值后问题消失。

### 最小化二分证据

所有实验均在 `GOGC=off GOMAXPROCS=2 GODEBUG=clobberfree=1,asyncpreemptoff=0` 下运行。

| 变体 | 改动 | 结果 | 说明 |
|---|---|---|---|
| min4 | 最小复现 | 失败 5/5 | 15s 内 |
| min3 `NO_CONSUME=1` | 不调用 makeBig/consumeBig | 通过 | big 是必要条件 |
| min3 去 pick/weak/Goexit/churn | — | 仍失败 | 这些不是必要条件 |
| min6 `BATCH=1/2/4/8` | 降低并发 | 通过 | 需要多条 goroutine 同时存在 |
| min12 | barrier：所有 makeBig 完成后再统一 GC | **通过 3/3** | GC 时不能有 goroutine 正在 makeBig |
| min13 `heapret/heapfill` | makeBig 返回 `*big`（堆对象，无按值返回槽） | 通过 | 去掉按值返回槽即安全 |
| min14 `ZERO=1` | 强制清零调用方局部 `bv` 并读取 | 仍失败 | 问题不在局部变量 |
| min15 `VAR=named` | `func makeBig(...) (bv big)` 具名返回值 | **通过 2/2** | 具名结果按规范入口零初始化 |
| min15 `VAR=plain` | 匿名返回值（对照） | 失败 2/2 | — |

具名返回值一改就好，直接锁定“匿名按值返回槽未零初始化”。

### 与 `x05_goexit_panicframe` 的关系

`stress/x05_goexit_panicframe/main.go` 是同一模式：

- `func makeBig(seed uint64, baseID int64) big`（第 191 行，匿名按值返回 `big`）
- `func consumeBig(bv big, ...)`（第 207 行），内部第 216 行 `runtime.GC()`
- 调用点：第 242–243、283–284、324–325、370–371 行，均为 `bv := makeBig(...)` + `consumeBig(bv, ...)`
- 后台 `gcChurn` 持续触发 GC，worker 并发执行，正好命中“另一条 goroutine 在 makeBig 内”的窗口

该场景 2026-11-27 10:08:08 长跑失败，崩溃栈即上文 `scanblock(0x108=264B)`。

## 修复建议

1. **最小修复**：对含指针的按值返回槽，在 callee 入口生成零初始化（与具名返回值一致）。
2. **更根本**：按字段初始化进度细化栈映射，未写入的返回槽字段不标记为存活指针；或保证返回槽在“尚未写入”的 PC 上不被扫描。
3. 可对照上游 gc 编译器对“含指针返回槽”的清零处理。

## 附件

- 完整分析：`CoreGoLLVM-test/results/X05_UAF_MINIMAL_REPRO_AND_ROOTCAUSE.md`
- 最小复现：`CoreGoLLVM-test/build/repro_x05_min4.go`
- 复现脚本：`CoreGoLLVM-test/build/run_min4_final.sh`
- 具名/匿名对照：`CoreGoLLVM-test/build/repro_x05_min15.go`、`build/run_min15.sh`
- barrier 对照：`CoreGoLLVM-test/build/repro_x05_min12.go`
- 失败日志：`CoreGoLLVM-test/build/repro/min4_final1..5.log`
- 长跑崩溃现场：`CoreGoLLVM-test/build/stress/x05_goexit_panicframe.soak.1.crash.txt`
- 执行记录：`CoreGoLLVM-test/results/STRESS_EXECUTION_LOG.md`