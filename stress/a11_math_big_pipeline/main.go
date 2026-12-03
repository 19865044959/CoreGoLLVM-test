// A11: math/big 管线（P1，stdlib 审计 G2）。
// 目标：把 math/big 的 limbs（nat 是 []Word 指针对象）逼到 GC 注入压力下——
// 1024/2048-bit big.Int 链式 Mul/Exp(ModExp)/GCD/DivMod，别名写 x.Mul(x,y) / a.GCD(nil,nil,a,b) / b.Div(b,d)
// 同一接收者写读，操作之间显式 runtime.GC()；结果与独立参考（用户级二进制平方-乘 modpow、
// 分裂指数/Bezout/整除恒等式）复核，数字经 Text 逐位比较。配 big.Rat/big.Float 链、
// SetBytes/Text 往返、ProbablyPrime 大素数候选、int64↔big 转换边界（1<<62）、
// 多 goroutine 共享同一 big.Int 只读 + GC（写则各自副本）。
// limbs 是指针对象：别名写若写屏障错一步 → 静默算术错或 limb 被回收，此处当场现形。
package main

import (
	"fmt"
	"math/big"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenario = "a11_math_big_pipeline"

	bits1024 = 1024
	bits2048 = 2048
)

// 1000 以内素数表（试除校验用）。
var smallPrimes = []int64{
	2, 3, 5, 7, 11, 13, 17, 19, 23, 29, 31, 37, 41, 43, 47, 53, 59, 61, 67, 71,
	73, 79, 83, 89, 97, 101, 103, 107, 109, 113, 127, 131, 137, 139, 149, 151,
	157, 163, 167, 173, 179, 181, 191, 193, 197, 199, 211, 223, 227, 229, 233,
	239, 241, 251, 257, 263, 269, 271, 277, 281, 283, 293, 307, 311, 313, 317,
	331, 337, 347, 349, 353, 359, 367, 373, 379, 383, 389, 397, 401, 409, 419,
	421, 431, 433, 439, 443, 449, 457, 461, 463, 467, 479, 487, 491, 499, 503,
	509, 521, 523, 541, 547, 557, 563, 569, 571, 577, 587, 593, 599, 601, 607,
	613, 617, 619, 631, 641, 643, 647, 653, 659, 661, 673, 677, 683, 691, 701,
	709, 719, 727, 733, 739, 743, 751, 757, 761, 769, 773, 787, 797, 809, 811,
	821, 823, 827, 829, 839, 853, 857, 859, 863, 877, 881, 883, 887, 907, 911,
	919, 929, 937, 941, 947, 953, 967, 971, 977, 983, 991, 997,
}

var (
	beats     int64
	bigOps    int64
	gcInjects int64
	started   int64
	finished  int64
	gSeed     uint64

	// 全局共享只读对象：所有 worker 并发读取（写则各自副本）。
	gPrime *big.Int
	gGen   *big.Int
)

func failf(format string, args ...interface{}) {
	fmt.Printf("FAIL: "+format+"\n", args...)
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	fmt.Fprintf(os.Stderr, "%s", buf[:n])
	os.Exit(1)
}

func envInt(key string, def, min, max int) int {
	s := os.Getenv(key)
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < min {
		return def
	}
	if v > max {
		return max
	}
	return v
}

func envSeed(def uint64) uint64 {
	s := os.Getenv("UAF_SEED")
	if s == "" {
		return def
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 {
		return def
	}
	return v
}

type rng64 struct{ s uint64 }

func (r *rng64) next() uint64 {
	x := r.s
	x ^= x << 13
	x ^= x >> 7
	x ^= x << 17
	r.s = x
	return x
}

// randBits 返回 [0, 2^bits) 的确定性非负大整数。
func randBits(r *rng64, bits int) *big.Int {
	n := (bits + 7) / 8
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = byte(r.next())
	}
	x := new(big.Int).SetBytes(buf)
	if n*8 > bits {
		x.Rsh(x, uint(n*8-bits))
	}
	return x
}

func mersenne(k int) *big.Int {
	return new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), uint(k)), big.NewInt(1))
}

func freshProd(x, y *big.Int) *big.Int {
	return new(big.Int).Mul(new(big.Int).Set(x), new(big.Int).Set(y))
}

func intCmp(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// modpowRef 是独立参考实现：只用 Mul/Mod 的二进制平方-乘组合（与 Exp 内部窗口化路径不同）。
func modpowRef(base, exp, mod *big.Int) *big.Int {
	r := new(big.Int).SetInt64(1)
	b := new(big.Int).Set(base)
	b.Mod(b, mod)
	e := new(big.Int).Set(exp)
	for e.Sign() > 0 {
		if e.Bit(0) == 1 {
			r.Mul(r, b)
			r.Mod(r, mod)
		}
		e.Rsh(e, 1)
		b.Mul(b, b)
		b.Mod(b, mod)
	}
	return r
}

type worker struct {
	id        int64
	seed      uint64
	rounds    int64
	next      int64
	checks    int64
	lastR     int64
	lastProd  *big.Int
	lastPow   *big.Int
	lastGcd   *big.Int
	lastQuo   *big.Int
	lastRem   *big.Int
	lastPrime *big.Int
	snapProd  string
	snapPow   string
	snapGcd   string
	snapQuo   string
	snapRem   string
	snapPrime string
}

func (w *worker) checkInt(got, want *big.Int, r int64, tag string) {
	if got.Cmp(want) != 0 {
		failf("phase=%s worker=%d round=%d seed=%d: got(%d bits)=%s... want(%d bits)=%s...",
			tag, w.id, r, w.seed, got.BitLen(), got.Text(16), want.BitLen(), want.Text(16))
	}
	w.checks++
	atomic.AddInt64(&bigOps, 1)
	atomic.AddInt64(&beats, 1)
}

// checkGcd：g 整除 a、b，且 Bezout 恒等式 x*a + y*b == g（独立新对象计算）。
func (w *worker) checkGcd(g, a, b *big.Int, r int64, tag string) {
	if g.Sign() < 0 {
		failf("phase=%s worker=%d round=%d seed=%d: gcd negative", tag, w.id, r, w.seed)
	}
	ra := new(big.Int).Mod(a, g)
	rb := new(big.Int).Mod(b, g)
	if ra.Sign() != 0 || rb.Sign() != 0 {
		failf("phase=%s worker=%d round=%d seed=%d: gcd does not divide inputs", tag, w.id, r, w.seed)
	}
	g2 := new(big.Int)
	x := new(big.Int)
	y := new(big.Int)
	g2.GCD(x, y, a, b)
	if g2.Cmp(g) != 0 {
		failf("phase=%s worker=%d round=%d seed=%d: gcd mismatch", tag, w.id, r, w.seed)
	}
	t := new(big.Int).Mul(x, a)
	t.Add(t, new(big.Int).Mul(y, b))
	if t.Cmp(g) != 0 {
		failf("phase=%s worker=%d round=%d seed=%d: bezout identity broken", tag, w.id, r, w.seed)
	}
	w.checks++
	atomic.AddInt64(&bigOps, 1)
	atomic.AddInt64(&beats, 1)
}

// checkDivMod：q*b + rem == a、|rem| < |b|、截断除法余数符号与 a 一致。
func (w *worker) checkDivMod(q, rem, a, b *big.Int, r int64, tag string) {
	t := new(big.Int).Mul(q, b)
	t.Add(t, rem)
	if t.Cmp(a) != 0 {
		failf("phase=%s worker=%d round=%d seed=%d: q*b+r != a", tag, w.id, r, w.seed)
	}
	if rem.CmpAbs(b) >= 0 {
		failf("phase=%s worker=%d round=%d seed=%d: |rem| >= |b|", tag, w.id, r, w.seed)
	}
	if rem.Sign() != 0 && rem.Sign() != a.Sign() {
		failf("phase=%s worker=%d round=%d seed=%d: rem sign mismatch", tag, w.id, r, w.seed)
	}
	w.checks++
	atomic.AddInt64(&bigOps, 1)
	atomic.AddInt64(&beats, 1)
}

// roundtripInt：Text(2/10/16/36) → SetString、Bytes → SetBytes，数字逐位一致。
func (w *worker) roundtripInt(x *big.Int, r int64, tag string) {
	for _, base := range []int{2, 10, 16, 36} {
		s := x.Text(base)
		y, ok := new(big.Int).SetString(s, base)
		if !ok || y.Cmp(x) != 0 {
			failf("phase=%s worker=%d round=%d seed=%d: Text/SetString roundtrip broken base=%d", tag, w.id, r, w.seed, base)
		}
	}
	bs := x.Bytes()
	y := new(big.Int).SetBytes(bs)
	if y.Cmp(x) != 0 {
		failf("phase=%s worker=%d round=%d seed=%d: Bytes/SetBytes roundtrip broken", tag, w.id, r, w.seed)
	}
	w.checks++
	atomic.AddInt64(&bigOps, 1)
	atomic.AddInt64(&beats, 1)
}

// gcInject 在 big 操作之间制造显式 GC 窗口（操作结果此刻只被堆/接收者对象持有）。
//
//go:noinline
func (w *worker) gcInject(tag string) {
	tmp := make([]*big.Int, 24)
	for i := range tmp {
		tmp[i] = big.NewInt(int64(i)*7919 + 1)
	}
	runtime.GC()
	atomic.AddInt64(&gcInjects, 1)
	atomic.AddInt64(&beats, 1)
	runtime.KeepAlive(tmp)
	_ = tag
}

// chainOps：链式 Mul → 平方 → ModExp → Exp+Mod → GCD → DivMod，每步间 GC + 独立参考复核。
func (w *worker) chainOps(r int64, bits int, rng *rng64) (*big.Int, *big.Int, *big.Int, *big.Int, *big.Int) {
	a := randBits(rng, bits)
	b := randBits(rng, bits)
	if b.Sign() == 0 {
		b.SetInt64(1)
	}
	p := randBits(rng, bits)
	p.Or(p, big.NewInt(1)) // 奇模数
	e := randBits(rng, bits/2)
	eSmall := new(big.Int).SetUint64(rng.next() % 2048) // 小指数值（无模 Exp 路径，结果规模可控）

	c := new(big.Int).Mul(a, b)
	w.gcInject("chain.mul")
	w.checkInt(c, freshProd(a, b), r, "chain.mul")

	c.Mul(c, c)
	w.gcInject("chain.square")
	ab := freshProd(a, b)
	w.checkInt(c, freshProd(ab, ab), r, "chain.square")

	d := new(big.Int).Exp(c, e, p) // ModExp 路径
	w.gcInject("chain.modexp")
	w.checkInt(d, modpowRef(c, e, p), r, "chain.modexp")

	// 分裂指数恒等式：ModExp(c,e,p) == ModExp(c,e1,p)*ModExp(c,e2,p) mod p（e1+e2==e）。
	half := new(big.Int).Rsh(new(big.Int).Set(e), 1)
	e2 := new(big.Int).Sub(e, half)
	d1 := new(big.Int).Exp(c, half, p)
	d2 := new(big.Int).Exp(c, e2, p)
	d12 := new(big.Int).Mul(d1, d2)
	d12.Mod(d12, p)
	w.gcInject("chain.modexp.split")
	w.checkInt(d, d12, r, "chain.modexp.split")

	d3 := new(big.Int).Exp(c, eSmall, nil)
	d3.Mod(d3, p)
	w.gcInject("chain.expmod")
	w.checkInt(d3, modpowRef(c, eSmall, p), r, "chain.expmod")

	g := new(big.Int).GCD(nil, nil, a, b)
	w.gcInject("chain.gcd")
	w.checkGcd(g, a, b, r, "chain.gcd")

	q, rem := new(big.Int).QuoRem(a, b, new(big.Int))
	w.gcInject("chain.divmod")
	w.checkDivMod(q, rem, a, b, r, "chain.divmod")

	return c, d, g, q, rem
}

// aliasOps：同一接收者写读的别名写形态，每个操作间 GC。
func (w *worker) aliasOps(r int64, bits int, rng *rng64) {
	a := randBits(rng, bits)
	b := randBits(rng, bits)
	if b.Sign() == 0 {
		b.SetInt64(1)
	}

	// x.Mul(x, y)：接收者与左操作数同一对象。
	x := new(big.Int).Set(a)
	x.Mul(x, b)
	w.gcInject("alias.mul")
	w.checkInt(x, freshProd(a, b), r, "alias.mul")

	// a.GCD(nil, nil, a, b)：接收者与操作数同一对象。
	ag := new(big.Int).Set(a)
	bg := new(big.Int).Set(b)
	g := ag.GCD(nil, nil, ag, bg)
	w.gcInject("alias.gcd")
	w.checkGcd(g, a, b, r, "alias.gcd")

	// b.Div(b, d)：接收者与左操作数同一对象。
	dq := new(big.Int).Set(a)
	dq.Div(dq, b)
	w.gcInject("alias.div")
	w.checkInt(dq, new(big.Int).Div(new(big.Int).Set(a), new(big.Int).Set(b)), r, "alias.div")

	// QuoRem 全别名（z==x），余数独立。
	qr := new(big.Int).Set(a)
	rr := new(big.Int)
	qr.QuoRem(qr, b, rr)
	w.gcInject("alias.quorem")
	w.checkDivMod(qr, rr, a, b, r, "alias.quorem")

	// Add/Sub 往返（别名 + 恒等式）。
	s := new(big.Int).Set(a)
	s.Add(s, b)
	s.Sub(s, b)
	w.gcInject("alias.addsub")
	w.checkInt(s, a, r, "alias.addsub")

	// Sqrt 别名（完全平方 → 精确回原）。
	sq := new(big.Int).Mul(a, a)
	sq.Sqrt(sq)
	w.gcInject("alias.sqrt")
	w.checkInt(sq, a, r, "alias.sqrt")

	// 共享/别名混合：r2 := a; r2.Mul(r2, b) 与 c := Mul(a,b) 一致（同值不同对象）。
	sh := new(big.Int)
	sh.Mul(new(big.Int).Set(a), new(big.Int).Set(b))
	w.checkInt(sh, x, r, "alias.sharedvalue")
}

// invOps：模逆恒等式 x*inv(x) mod p == 1（固定素数 2^127-1，必有逆）+ 别名/负数变体。
func (w *worker) invOps(r int64, rng *rng64) {
	p := mersenne(127)
	a := randBits(rng, 120)
	a.Mod(a, p)
	if a.Sign() == 0 {
		a.SetInt64(1)
	}

	inv := new(big.Int).ModInverse(a, p)
	if inv == nil {
		failf("phase=modinv worker=%d round=%d seed=%d: ModInverse returned nil", w.id, r, w.seed)
	}
	w.gcInject("modinv.new")
	t := new(big.Int).Mul(new(big.Int).Set(a), inv)
	t.Mod(t, p)
	if t.Cmp(big.NewInt(1)) != 0 {
		failf("phase=modinv worker=%d round=%d seed=%d: x*inv(x) mod p != 1", w.id, r, w.seed)
	}
	w.checks++
	atomic.AddInt64(&bigOps, 1)

	// 别名：z.ModInverse(z, p)。
	ai := new(big.Int).Set(a)
	ai.ModInverse(ai, p)
	w.gcInject("modinv.alias")
	w.checkInt(ai, inv, r, "modinv.alias")

	// 负数：(-a) 的逆 == -(a 的逆) mod p。
	na := new(big.Int).Neg(a)
	ni := new(big.Int).ModInverse(na, p)
	expect := new(big.Int).Neg(inv)
	expect.Mod(expect, p)
	w.checkInt(ni, expect, r, "modinv.neg")
}

func (w *worker) checkRat(got, want *big.Rat, r int64, tag string) {
	if got.Cmp(want) != 0 {
		failf("phase=%s worker=%d round=%d seed=%d: rat mismatch got=%s want=%s", tag, w.id, r, w.seed, got.RatString(), want.RatString())
	}
	w.checks++
	atomic.AddInt64(&bigOps, 1)
	atomic.AddInt64(&beats, 1)
}

// ratOps：big.Rat 链（*Int 指针字段），含别名写、文本往返与负数分母归一。
func (w *worker) ratOps(r int64, rng *rng64) {
	a := randBits(rng, 512)
	b := randBits(rng, 512)
	if b.Sign() == 0 {
		b.SetInt64(1)
	}

	ra := new(big.Rat).SetFrac(a, b)
	rb := new(big.Rat).SetFrac(b, a)
	prod := new(big.Rat).Mul(new(big.Rat).Set(ra), new(big.Rat).Set(rb))
	w.gcInject("rat.mul")
	if prod.Cmp(big.NewRat(1, 1)) != 0 {
		failf("phase=rat.mul worker=%d round=%d seed=%d: (a/b)*(b/a) != 1", w.id, r, w.seed)
	}
	w.checks++

	sumRef := new(big.Rat).Add(new(big.Rat).SetFrac(a, b), new(big.Rat).SetFrac(b, a))
	sum := new(big.Rat).Add(new(big.Rat).Set(ra), new(big.Rat).Set(rb))
	w.checkRat(sum, sumRef, r, "rat.add")

	// 别名：ra.Add(ra, rb)。
	alias := new(big.Rat).SetFrac(a, b)
	alias.Add(alias, new(big.Rat).Set(rb))
	w.checkRat(alias, sumRef, r, "rat.add.alias")

	// 别名：ri.Inv(ri)。
	ri := new(big.Rat).SetFrac(a, b)
	ri.Inv(ri)
	invRef := new(big.Rat).Inv(new(big.Rat).SetFrac(a, b))
	w.checkRat(ri, invRef, r, "rat.inv.alias")

	// RatString 往返（精确）。
	rs := ri.RatString()
	r2, ok := new(big.Rat).SetString(rs)
	if !ok || r2.Cmp(ri) != 0 {
		failf("phase=rat.text worker=%d round=%d seed=%d: RatString roundtrip broken", w.id, r, w.seed)
	}
	// FloatString(20)：20 位小数就近舍入 → 与精确值差 ≤ 10^-20。
	fs := ri.FloatString(20)
	r3, ok := new(big.Rat).SetString(fs)
	if !ok {
		failf("phase=rat.text worker=%d round=%d seed=%d: FloatString unparsable", w.id, r, w.seed)
	}
	diff := new(big.Rat).Sub(r3, new(big.Rat).Set(ri))
	diff.Abs(diff)
	bound := new(big.Rat).SetFrac(big.NewInt(1), new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil))
	if diff.Cmp(bound) > 0 {
		failf("phase=rat.text worker=%d round=%d seed=%d: FloatString rounding out of bound", w.id, r, w.seed)
	}
	w.gcInject("rat.text")

	// 负数分母归一：Denom 恒正、值一致。
	neg := new(big.Rat).SetFrac(new(big.Int).Neg(a), b)
	if neg.Denom().Sign() <= 0 {
		failf("phase=rat.neg worker=%d round=%d seed=%d: denom sign", w.id, r, w.seed)
	}
	negRef := new(big.Rat).Neg(new(big.Rat).SetFrac(a, b))
	w.checkRat(neg, negRef, r, "rat.neg")

	// 与 int 混合：ra - a/b == 0。
	d := new(big.Rat).Sub(new(big.Rat).Set(ra), new(big.Rat).SetFrac(a, b))
	if d.Sign() != 0 {
		failf("phase=rat.mixed worker=%d round=%d seed=%d: subtraction not zero", w.id, r, w.seed)
	}
}

// floatOps：big.Float 链——只用精确恒等式与文本往返（避免浮点容差断言）。
func (w *worker) floatOps(r int64, rng *rng64) {
	const prec = 256

	// 精确恒等式：小整数乘加在 256 位内精确（v1*v2 < 2^82，参考经 big.Int 计算避免 int64 溢出）。
	v1 := int64(rng.next()%(1<<40)) + (1 << 40)
	v2 := int64(rng.next()%(1<<40)) + 3
	prodRef := new(big.Int).Mul(big.NewInt(v1), big.NewInt(v2))
	f := new(big.Float).SetPrec(prec).SetInt64(v1)
	f.Mul(f, new(big.Float).SetPrec(prec).SetInt64(v2))
	w.gcInject("float.mul.exact")
	if f.Cmp(new(big.Float).SetPrec(prec).SetInt(prodRef)) != 0 {
		failf("phase=float.mul.exact worker=%d round=%d seed=%d", w.id, r, w.seed)
	}
	f.Add(f, new(big.Float).SetPrec(prec).SetInt(new(big.Int).Neg(prodRef)))
	if f.Sign() != 0 {
		failf("phase=float.zero worker=%d round=%d seed=%d: exact add did not reach zero", w.id, r, w.seed)
	}
	w.checks++
	atomic.AddInt64(&bigOps, 1)

	// 精确开方：sqrt(2^60) == 2^30，平方回原。
	s := new(big.Float).SetPrec(prec).SetInt64(1 << 60)
	s.Sqrt(s)
	w.gcInject("float.sqrt.exact")
	if s.Cmp(new(big.Float).SetPrec(prec).SetInt64(1<<30)) != 0 {
		failf("phase=float.sqrt.exact worker=%d round=%d seed=%d", w.id, r, w.seed)
	}
	s.Mul(s, s)
	if s.Cmp(new(big.Float).SetPrec(prec).SetInt64(1<<60)) != 0 {
		failf("phase=float.sqrt.sq worker=%d round=%d seed=%d", w.id, r, w.seed)
	}

	// sqrt(2) 非精确值（负值覆盖）：Text('g', 320) → Parse 精确往返。
	f2 := new(big.Float).SetPrec(prec).Sqrt(big.NewFloat(2))
	f2.Neg(f2)
	txt := f2.Text('g', 320)
	f3, _, err := big.ParseFloat(txt, 10, prec, big.ToNearestEven)
	if err != nil || f3.Cmp(f2) != 0 {
		failf("phase=float.text worker=%d round=%d seed=%d: Text/Parse roundtrip broken err=%v", w.id, r, w.seed, err)
	}
	w.gcInject("float.text")

	// 别名：q.Quo(q, g) 精确（整除）。
	q := new(big.Float).SetPrec(prec).SetMantExp(big.NewFloat(1), 100)
	q.Quo(q, new(big.Float).SetPrec(prec).SetInt64(1<<50))
	if q.Cmp(new(big.Float).SetPrec(prec).SetInt64(1<<50)) != 0 {
		failf("phase=float.quo.alias worker=%d round=%d seed=%d", w.id, r, w.seed)
	}

	// 1024 位大整数 SetInt(a) 往返（经 320 位文本）。
	a := randBits(rng, 1024)
	fi := new(big.Float).SetPrec(prec).SetInt(a)
	txt2 := fi.Text('g', 320)
	fi2, _, err2 := big.ParseFloat(txt2, 10, prec, big.ToNearestEven)
	if err2 != nil || fi2.Cmp(fi) != 0 {
		failf("phase=float.setint worker=%d round=%d seed=%d: err=%v", w.id, r, w.seed, err2)
	}
	w.gcInject("float.setint")
}

var mersennePrimes = []int{61, 89, 107, 127, 521, 607}

// primeOps：ProbablyPrime 大素数候选——固定梅森素数必真、确定性搜索、
// 合数必假（BPSW 决定 → 无随机基依赖）。
func (w *worker) primeOps(r int64, rng *rng64) *big.Int {
	for _, k := range mersennePrimes {
		m := mersenne(k)
		if !m.ProbablyPrime(20) {
			failf("phase=prime.mersenne worker=%d round=%d seed=%d: 2^%d-1 reported composite", w.id, r, w.seed, k)
		}
	}
	w.gcInject("prime.mersenne")

	// 候选搜索限定 [2^63, 2^64)：BPSW 在此区间无伪素数 → 结果与随机基无关，完全确定。
	var found *big.Int
	base := new(big.Int).Lsh(big.NewInt(1), 63)
	off := new(big.Int).SetUint64(rng.next())
	off.And(off, new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 63), big.NewInt(1)))
	cand := new(big.Int).Add(base, off)
	if cand.Bit(0) == 0 {
		cand.Add(cand, big.NewInt(1))
	}
	for i := 0; i < 512; i++ {
		if cand.ProbablyPrime(20) {
			found = new(big.Int).Set(cand)
			break
		}
		cand.Add(cand, big.NewInt(2))
	}
	if found == nil {
		failf("phase=prime.search worker=%d round=%d seed=%d: search exhausted", w.id, r, w.seed)
	}
	// BPSW-only（确定性）+ 小素数试除 + 奇数 + 位宽。
	if !found.ProbablyPrime(0) {
		failf("phase=prime.search worker=%d round=%d seed=%d: BPSW rejected candidate", w.id, r, w.seed)
	}
	for _, q := range smallPrimes {
		if new(big.Int).Mod(new(big.Int).Set(found), big.NewInt(q)).Sign() == 0 {
			failf("phase=prime.search worker=%d round=%d seed=%d: candidate divisible by %d", w.id, r, w.seed, q)
		}
	}
	if found.BitLen() < 63 || found.BitLen() > 64 {
		failf("phase=prime.search worker=%d round=%d seed=%d: bitlen=%d", w.id, r, w.seed, found.BitLen())
	}
	w.gcInject("prime.search")

	// 合数必判非素数。
	for _, cs := range []string{"3215031751", "18446744073709551615", "18446744073709551614"} {
		c, ok := new(big.Int).SetString(cs, 10)
		if !ok {
			failf("phase=prime.composite worker=%d round=%d seed=%d: bad literal", w.id, r, w.seed)
		}
		if c.ProbablyPrime(20) {
			failf("phase=prime.composite worker=%d round=%d seed=%d: composite %s reported prime", w.id, r, w.seed, cs)
		}
	}
	pq := new(big.Int).Mul(mersenne(61), mersenne(89))
	if pq.ProbablyPrime(20) {
		failf("phase=prime.composite worker=%d round=%d seed=%d: (2^61-1)(2^89-1) reported prime", w.id, r, w.seed)
	}
	psq := new(big.Int).Mul(mersenne(127), mersenne(127))
	if psq.ProbablyPrime(20) {
		failf("phase=prime.composite worker=%d round=%d seed=%d: (2^127-1)^2 reported prime", w.id, r, w.seed)
	}
	w.gcInject("prime.composite")
	return found
}

// int64Ops：int64↔big 转换边界（1<<62、±(1<<63)、IsInt64/IsUint64）+ int64 算术交叉校验。
func (w *worker) int64Ops(r int64, rng *rng64) {
	for _, v := range []int64{0, 1, -1, 1 << 62, -(1 << 62), 1<<63 - 1, -(1 << 63)} {
		b := big.NewInt(v)
		if b.Int64() != v || !b.IsInt64() {
			failf("phase=int64.bounds worker=%d round=%d seed=%d: roundtrip broken v=%d", w.id, r, w.seed, v)
		}
	}
	w.gcInject("int64.bounds")

	u := new(big.Int).Lsh(big.NewInt(1), 63)
	if u.IsInt64() || !u.IsUint64() || u.Uint64() != 1<<63 {
		failf("phase=int64.uint worker=%d round=%d seed=%d: 1<<63 flags", w.id, r, w.seed)
	}
	u2 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 64), big.NewInt(1))
	if u2.IsInt64() || !u2.IsUint64() {
		failf("phase=int64.uint worker=%d round=%d seed=%d: 1<<64-1 flags", w.id, r, w.seed)
	}
	neg := new(big.Int).Neg(new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 63), big.NewInt(1)))
	if neg.IsInt64() || neg.IsUint64() {
		failf("phase=int64.uint worker=%d round=%d seed=%d: -(2^63+1) flags", w.id, r, w.seed)
	}
	w.gcInject("int64.uint")

	// 62 位值往返 + int64 算术交叉校验（am、bm 均非负，和无溢出）。
	k := randBits(rng, 62)
	kv := k.Int64()
	if new(big.Int).SetInt64(kv).Cmp(k) != 0 {
		failf("phase=int64.arith worker=%d round=%d seed=%d: 62-bit roundtrip", w.id, r, w.seed)
	}
	m := int64(1<<62) - 3
	a := randBits(rng, 1024)
	b := randBits(rng, 1024)
	am := new(big.Int).Mod(new(big.Int).Set(a), big.NewInt(m)).Int64()
	bm := new(big.Int).Mod(new(big.Int).Set(b), big.NewInt(m)).Int64()
	sm := new(big.Int).Add(a, b)
	sm.Mod(sm, big.NewInt(m))
	w.gcInject("int64.arith")
	want := (am + bm) % m
	if sm.Int64() != want {
		failf("phase=int64.arith worker=%d round=%d seed=%d: big mod != int64 mod (got %d want %d)", w.id, r, w.seed, sm.Int64(), want)
	}
}

// sharedOps：多 goroutine 共享同一 big.Int 只读 + 并发 GC；写结果进各自新对象。
func (w *worker) sharedOps(r int64, rng *rng64) {
	k1 := randBits(rng, 62)
	k2 := randBits(rng, 62)
	e1 := new(big.Int).Exp(gGen, k1, gPrime)
	w.gcInject("shared.mod1")
	e2 := new(big.Int).Exp(gGen, k2, gPrime)
	k12 := new(big.Int).Add(k1, k2)
	ec := new(big.Int).Exp(gGen, k12, gPrime)
	w.gcInject("shared.mod2")
	// 恒等式：(g^k1 * g^k2) mod p == g^(k1+k2) mod p。
	t := new(big.Int).Mul(e1, e2)
	t.Mod(t, gPrime)
	w.checkInt(t, ec, r, "shared.identity")
	// 共享对象未被并发读/GC 破坏。
	if gPrime.Cmp(mersenne(127)) != 0 {
		failf("phase=shared worker=%d round=%d seed=%d: shared gPrime corrupted", w.id, r, w.seed)
	}
	if gGen.Cmp(big.NewInt(3)) != 0 {
		failf("phase=shared worker=%d round=%d seed=%d: shared gGen corrupted", w.id, r, w.seed)
	}
}

func (w *worker) round(r int64) {
	rng := &rng64{s: w.seed ^ (uint64(r)+1)*0x9E3779B97F4A7C15}
	bits := bits1024
	if r&1 == 1 {
		bits = bits2048
	}

	prod, pow, gcd, quo, rem := w.chainOps(r, bits, rng)
	w.aliasOps(r, bits, rng)
	w.invOps(r, rng)
	w.ratOps(r, rng)
	w.floatOps(r, rng)
	found := w.primeOps(r, rng)
	w.int64Ops(r, rng)
	w.sharedOps(r, rng)

	// 结果保留在 worker 堆字段 + Text 快照，final 阶段跨 GC 复核。
	w.lastProd = prod
	w.lastPow = pow
	w.lastGcd = gcd
	w.lastQuo = quo
	w.lastRem = rem
	w.lastPrime = found
	w.snapProd = prod.Text(16)
	w.snapPow = pow.Text(16)
	w.snapGcd = gcd.Text(16)
	w.snapQuo = quo.Text(16)
	w.snapRem = rem.Text(16)
	w.snapPrime = found.Text(10)
	w.lastR = r
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)

	r := int64(0)
	for {
		if seconds > 0 {
			if time.Now().After(deadline) {
				break
			}
		} else if r >= fixed {
			break
		}
		w.round(r)
		w.next = r + 1
		r++
	}
}

// finalVerify：主 goroutine 收尾——GC 后对最后一轮结果做快照复核。
func (w *worker) finalVerify() {
	if w.rounds == 0 {
		failf("phase=final worker=%d seed=%d: no rounds completed", w.id, w.seed)
	}
	runtime.GC()
	if w.lastProd.Text(16) != w.snapProd {
		failf("phase=final worker=%d seed=%d: prod limbs changed across GC", w.id, w.seed)
	}
	if w.lastPow.Text(16) != w.snapPow {
		failf("phase=final worker=%d seed=%d: pow limbs changed across GC", w.id, w.seed)
	}
	if w.lastGcd.Text(16) != w.snapGcd {
		failf("phase=final worker=%d seed=%d: gcd limbs changed across GC", w.id, w.seed)
	}
	if w.lastQuo.Text(16) != w.snapQuo {
		failf("phase=final worker=%d seed=%d: quo limbs changed across GC", w.id, w.seed)
	}
	if w.lastRem.Text(16) != w.snapRem {
		failf("phase=final worker=%d seed=%d: rem limbs changed across GC", w.id, w.seed)
	}
	if w.lastPrime.Text(10) != w.snapPrime {
		failf("phase=final worker=%d seed=%d: prime limbs changed across GC", w.id, w.seed)
	}
	w.roundtripInt(w.lastProd, w.lastR, "final.rt")
	if !w.lastPrime.ProbablyPrime(20) {
		failf("phase=final worker=%d seed=%d: stored prime degraded", w.id, w.seed)
	}
}

func gcChurn(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	var sink [][]byte
	for {
		select {
		case <-stop:
			return
		default:
		}
		for i := 0; i < 8; i++ {
			b := make([]byte, 2048)
			b[0] = byte(i)
			sink = append(sink, b)
		}
		for i := range sink {
			sink[i] = nil
		}
		sink = sink[:0]
		runtime.GC()
		atomic.AddInt64(&gcInjects, 1)
		atomic.AddInt64(&beats, 1)
		// GOMAXPROCS=1（window profile）下也必须让出：Gosched + Sleep。
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
}

func watchdog(interval time.Duration, stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	last := atomic.LoadInt64(&beats)
	lastChange := time.Now()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			cur := atomic.LoadInt64(&beats)
			if cur != last {
				last = cur
				lastChange = time.Now()
				continue
			}
			if time.Since(lastChange) > 6*interval {
				failf("phase=watchdog seed=%d: no worker progress for %s (beats=%d)", gSeed, time.Since(lastChange), cur)
			}
		}
	}
}

func waitGoroutines(base int, grace time.Duration) int {
	giveUp := time.Now().Add(grace)
	for {
		n := runtime.NumGoroutine()
		if n <= base || time.Now().After(giveUp) {
			return n
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func setupCrashOutput() {
	p := os.Getenv("STRESS_CRASH_FILE")
	if p == "" {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_ = debug.SetCrashOutput(f, debug.CrashOptions{})
}

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 8)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 16, 1, 1000000))
	gSeed = seed

	if !mersenne(127).ProbablyPrime(20) {
		failf("phase=preflight seed=%d: 2^127-1 not prime (math/big regression?)", seed)
	}
	if big.NewInt(1<<62).Int64() != 1<<62 {
		failf("phase=preflight seed=%d: 1<<62 roundtrip failed", seed)
	}
	gPrime = mersenne(127)
	gGen = big.NewInt(3)

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds bits=%d/%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, bits1024, bits2048)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: int64(i), seed: seed*1_000_003 + uint64(i+1)*7919}
	}

	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	var wg sync.WaitGroup
	for _, w := range ws {
		wg.Add(1)
		go func(w *worker) {
			defer wg.Done()
			w.run(seconds, deadline, fixed)
		}(w)
	}
	wg.Wait()
	close(stop)
	aux.Wait()

	for _, w := range ws {
		w.finalVerify()
	}

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("phase=final seed=%d: started=%d finished=%d workers=%d", seed, s, f, workers)
	}
	var roundsTotal, checksTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		checksTotal += w.checks
		if seconds == 0 && w.next != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d checks=%d big_ops=%d gc_injects=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, checksTotal, atomic.LoadInt64(&bigOps), atomic.LoadInt64(&gcInjects),
		m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
