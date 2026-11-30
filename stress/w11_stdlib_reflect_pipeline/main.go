// W11: stdlib 深度管线（fmt/reflect、sort.Slice、text/template、regexp、encoding/json）。
//
// 这些 stdlib 本身也由被测编译器编译，因此本场景同时覆盖反射/接口/模板密集的代码生成。
//
// 每轮构造一棵递归树（深度 8–12、节点数百）：
//
//	type Tree struct {
//	    Name    string
//	    ID      int64
//	    Depth   int64
//	    Payload interface{}      // 变体 A：标量；变体 B：*node/map/[]interface{}（类型断言密集）
//	    Node    *node            // 带 canary 的 *node
//	    Index   map[string]*node
//	    Kids    []*Tree
//	}
//
// 管线（每项之间插 runtime.GC() + 全树 canary/结构复检）：
//
//	a) fmt.Sprintf("%v", tree) / "%+v"：fmt 对 struct/interface 的反射遍历（指针字段只
//	   展开一层）；另用逐节点 fmt 递归渲染出深度树字符串（reflect 密集），校验前缀/长度。
//	b) sort.Slice(nodes, less)：比较器闭包捕获 pivot *Tree；排序后校验全序与元素指针身份未变。
//	c) text/template 递归 define + 嵌套 range + 方法调用（Sum/Label/Magic）；
//	   渲染结果与原生遍历构造的期望串逐字节比较，并累计 checksum。
//	d) regexp.Compile 一次 + FindAllStringSubmatch：匹配树字符串中的全部节点名，
//	   匹配数必须等于节点数，且每个 id/depth 与树内一致。
//	e) encoding/json Marshal/Unmarshal：roundtrip 后节点数/递归和一致，
//	   归一化（经 interface{}）后 DeepEqual，re-marshal 合法。
//
// 前端若尚不支持模板/反射，可通过 scenario.md 的 requires: [reflect, templates]
// 由 CAPS 过滤；stock Go 1.24.1 下必须全绿。
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
	"time"
)

const (
	scenarioName = "w11_stdlib_reflect_pipeline"

	minDepth     = int64(8)
	maxDepth     = int64(12)
	maxTreeNodes = int64(640)
	minTreeNodes = int64(400)

	tagYoung = int64(2)
)

type node struct {
	ID  int64  `json:"id"`
	V   uint64 `json:"v"`
	Tag int64  `json:"tag"`
}

// Tree 是递归树节点；字段故意混合 string/int64/interface{}/*node/map/slice。
type Tree struct {
	Name    string           `json:"name"`
	ID      int64            `json:"id"`
	Depth   int64            `json:"depth"`
	Payload interface{}      `json:"payload"`
	Node    *node            `json:"node"`
	Index   map[string]*node `json:"index"`
	Kids    []*Tree          `json:"kids"`
}

// 模板方法：text/template 会对 *Tree 调用这些方法。
func (t *Tree) Sum() int64 { return t.ID*131 + t.Depth*7 + int64(t.Node.V&0x3ff) }

func (t *Tree) Label() string { return "L" + t.Name }

func (t *Tree) Magic() uint64 { return t.Node.V }

var (
	treeTmpl = template.Must(template.New("tree").Parse(
		`{{define "walk"}}{{.Name}}#{{.Sum}}@{{.Magic}}{{range .Kids}}>{{template "walk" .}}{{end}}{{end}}` +
			`{{define "top"}}{{template "walk" .Root}};total={{.Total}};label={{.Root.Label}}{{end}}`))
	nameRe = regexp.MustCompile(`n([0-9]+)-d([0-9][0-9])`)
)

type worker struct {
	id   int64
	seed uint64

	nextID int64
	next   int64
	rounds int64
	checks int64
	trees  int64
	nodes  int64

	fmtBytes   int64
	sortElems  int64
	tmplBytes  int64
	tmplSum    int64
	regexMatch int64
	jsonBytes  int64
}

var (
	beats    int64
	gcCycles int64
	started  int64
	finished int64
	gSeed    uint64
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
		v = max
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

func mix64(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	return x ^ (x >> 31)
}

func nodeMagic(seed uint64, id int64) uint64 {
	return mix64(seed^(uint64(id)*0x9E3779B97F4A7C15)) | 1
}

func fnv64(s string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

// treeBuilder 构造深度 targetDepth 的二叉树；节点数超过 maxTreeNodes 时截断
// （spine 先建，因此最左路径一定达到 targetDepth）。
type treeBuilder struct {
	w           *worker
	variant     int64
	targetDepth int64
	count       int64
}

func (b *treeBuilder) nextNodeID() int64 {
	id := b.w.nextID
	b.w.nextID++
	return id
}

func (b *treeBuilder) mk(depth int64) *Tree {
	id := b.nextNodeID()
	b.count++
	v := nodeMagic(b.w.seed, id)
	t := &Tree{
		Name:  fmt.Sprintf("n%06d-d%02d", id, depth),
		ID:    id,
		Depth: depth,
		Node:  &node{ID: id, V: v, Tag: tagYoung},
		Index: map[string]*node{"self": &node{ID: id, V: v, Tag: tagYoung}},
	}
	if b.variant == 0 {
		switch id % 3 {
		case 0:
			t.Payload = id*7919 + depth
		case 1:
			t.Payload = "s" + strconv.FormatInt(id, 10)
		default:
			t.Payload = []int32{int32(id), int32(depth)}
		}
	} else {
		// 变体 B：interface{} 内混合 *node / map[string]interface{} / []interface{}，
		// 后续每次校验都走密集类型断言。
		switch id % 3 {
		case 0:
			pid := b.nextNodeID()
			t.Payload = &node{ID: pid, V: nodeMagic(b.w.seed, pid), Tag: tagYoung}
		case 1:
			t.Payload = map[string]interface{}{
				"id":    id,
				"depth": depth,
				"name":  "p" + strconv.FormatInt(id, 10),
			}
		default:
			t.Payload = []interface{}{id, "q" + strconv.FormatInt(depth, 10), id * 3}
		}
	}
	if depth < b.targetDepth {
		if b.count < maxTreeNodes {
			t.Kids = append(t.Kids, b.mk(depth+1))
		}
		if b.count < maxTreeNodes {
			t.Kids = append(t.Kids, b.mk(depth+1))
		}
	}
	return t
}

// treeScan 一次遍历完成结构/canary/payload 校验，并可收集 sort 所需的 flat/byID。
type treeScan struct {
	w       *worker
	variant int64
	where   string
	root    *Tree
	flat    []*Tree
	byID    map[int64]int64

	count    int64
	total    int64
	maxDepth int64
}

func (w *worker) checkNode(n *node, where string) {
	if n == nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: nil *node", scenarioName, where, w.id, w.seed)
	}
	if n.V != nodeMagic(w.seed, n.ID) || n.Tag != tagYoung {
		failf("scenario=%s phase=%s worker=%d seed=%d: node id=%d V=%#x want=%#x tag=%d (canary/UAF)",
			scenarioName, where, w.id, w.seed, n.ID, n.V, nodeMagic(w.seed, n.ID), n.Tag)
	}
}

func (w *worker) probePayload(t *Tree, variant int64, where string) {
	if variant == 0 {
		switch x := t.Payload.(type) {
		case int64:
			if x != t.ID*7919+t.Depth {
				failf("scenario=%s phase=%s worker=%d seed=%d: round=%d tree id=%d payload int64=%d want=%d",
					scenarioName, where, w.id, w.seed, w.next, t.ID, x, t.ID*7919+t.Depth)
			}
		case string:
			if want := "s" + strconv.FormatInt(t.ID, 10); x != want {
				failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload string=%q want=%q",
					scenarioName, where, w.id, w.seed, t.ID, x, want)
			}
		case []int32:
			if len(x) != 2 || int64(x[0]) != t.ID || int64(x[1]) != t.Depth {
				failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload []int32 损坏 len=%d",
					scenarioName, where, w.id, w.seed, t.ID, len(x))
			}
		default:
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload 类型 %T 非法",
				scenarioName, where, w.id, w.seed, t.ID, t.Payload)
		}
		return
	}
	// 变体 B：密集类型断言。
	switch x := t.Payload.(type) {
	case *node:
		w.checkNode(x, where+".payload")
	case map[string]interface{}:
		id, ok := x["id"].(int64)
		if !ok || id != t.ID {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload map id 断言失败 (%T)",
				scenarioName, where, w.id, w.seed, t.ID, x["id"])
		}
		depth, ok := x["depth"].(int64)
		if !ok || depth != t.Depth {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload map depth 断言失败",
				scenarioName, where, w.id, w.seed, t.ID)
		}
		name, ok := x["name"].(string)
		if !ok || name != "p"+strconv.FormatInt(t.ID, 10) || len(x) != 3 {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload map name/len 断言失败",
				scenarioName, where, w.id, w.seed, t.ID)
		}
	case []interface{}:
		if len(x) != 3 {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload []interface{} len=%d",
				scenarioName, where, w.id, w.seed, t.ID, len(x))
		}
		id, ok := x[0].(int64)
		if !ok || id != t.ID {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload slice[0] 断言失败",
				scenarioName, where, w.id, w.seed, t.ID)
		}
		s, ok := x[1].(string)
		if !ok || s != "q"+strconv.FormatInt(t.Depth, 10) {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload slice[1] 断言失败",
				scenarioName, where, w.id, w.seed, t.ID)
		}
		v, ok := x[2].(int64)
		if !ok || v != t.ID*3 {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload slice[2] 断言失败",
				scenarioName, where, w.id, w.seed, t.ID)
		}
	default:
		failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d payload 类型 %T 非法",
			scenarioName, where, w.id, w.seed, t.ID, t.Payload)
	}
}

func (s *treeScan) scan(t *Tree) {
	w := s.w
	if t == nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: nil *Tree", scenarioName, s.where, w.id, w.seed)
	}
	s.count++
	if t.Depth > s.maxDepth {
		s.maxDepth = t.Depth
	}
	if t.Depth > maxDepth {
		failf("scenario=%s phase=%s worker=%d seed=%d: depth=%d > max=%d", scenarioName, s.where, w.id, w.seed, t.Depth, maxDepth)
	}
	if want := fmt.Sprintf("n%06d-d%02d", t.ID, t.Depth); t.Name != want {
		failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d name=%q want=%q",
			scenarioName, s.where, w.id, w.seed, t.ID, t.Name, want)
	}
	if t.Node == nil || t.Node.ID != t.ID {
		failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d Node 缺失/ID 不符", scenarioName, s.where, w.id, w.seed, t.ID)
	}
	w.checkNode(t.Node, s.where)
	for k, v := range t.Index {
		if v == nil {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d Index[%q]=nil", scenarioName, s.where, w.id, w.seed, t.ID, k)
		}
		if v.V != nodeMagic(w.seed, v.ID) {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d Index[%q] node id=%d canary=%#x want=%#x",
				scenarioName, s.where, w.id, w.seed, t.ID, k, v.ID, v.V, nodeMagic(w.seed, v.ID))
		}
	}
	w.probePayload(t, s.variant, s.where)
	s.total += t.Sum()
	if s.flat != nil {
		s.flat = append(s.flat, t)
	}
	if s.byID != nil {
		s.byID[t.ID] = t.Depth
	}
	w.checks++
	for _, kid := range t.Kids {
		if kid == nil {
			failf("scenario=%s phase=%s worker=%d seed=%d: tree id=%d nil kid", scenarioName, s.where, w.id, w.seed, t.ID)
		}
		s.scan(kid)
	}
}

// renderDeep 逐节点经 fmt 递归渲染整棵树（fmt 对 *Tree 只展开一层，指针字段不会
// 深度解引用，所以深度树字符串由递归构造；每个节点都走一次 fmt 的 reflect 格式化）。
func (w *worker) renderDeep(t *Tree, buf *bytes.Buffer, where string) {
	if t == nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: renderDeep nil *Tree", scenarioName, where, w.id, w.seed)
	}
	fmt.Fprintf(buf, "{n=%s,i=%d,d=%d,p=%v,nd=%v,ix=", t.Name, t.ID, t.Depth, t.Payload, t.Node)
	keys := make([]string, 0, len(t.Index))
	for k := range t.Index {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		n := t.Index[k]
		if n == nil {
			failf("scenario=%s phase=%s worker=%d seed=%d: renderDeep Index[%q]=nil", scenarioName, where, w.id, w.seed, k)
		}
		fmt.Fprintf(buf, "%s:%d/%#x;", k, n.ID, n.V)
	}
	buf.WriteString(",[")
	for i, kid := range t.Kids {
		if i > 0 {
			buf.WriteByte(',')
		}
		w.renderDeep(kid, buf, where)
	}
	buf.WriteString("]}")
}

func writeWalkWant(buf *bytes.Buffer, t *Tree) {
	fmt.Fprintf(buf, "%s#%d@%d", t.Name, t.Sum(), t.Magic())
	for _, kid := range t.Kids {
		buf.WriteByte('>')
		writeWalkWant(buf, kid)
	}
}

func (w *worker) reverify(st *treeScan, where string) {
	v := &treeScan{w: w, variant: st.variant, where: where, root: st.root}
	v.scan(st.root)
	if v.count != st.count || v.total != st.total || v.maxDepth != st.maxDepth {
		failf("scenario=%s phase=%s worker=%d seed=%d: 复检 count=%d/%d total=%d/%d depth=%d/%d",
			scenarioName, where, w.id, w.seed, v.count, st.count, v.total, st.total, v.maxDepth, st.maxDepth)
	}
}

// walkJSON 校验 Unmarshal 后的树：结构与递归和一致、node canary 未被破坏。
func (w *worker) walkJSON(t *Tree, where string) (int64, int64) {
	if t == nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: JSON 回读 nil *Tree", scenarioName, where, w.id, w.seed)
	}
	w.checkNode(t.Node, where)
	count, total := int64(1), t.Sum()
	for _, kid := range t.Kids {
		c, v := w.walkJSON(kid, where)
		count += c
		total += v
	}
	return count, total
}

func (w *worker) round(r int64) {
	where := func(stage string) string {
		return fmt.Sprintf("round=%d/%s", r, stage)
	}
	variant := r % 2
	targetDepth := minDepth + int64(mix64(w.seed^uint64(r+1))%uint64(maxDepth-minDepth+1))

	b := &treeBuilder{w: w, variant: variant, targetDepth: targetDepth}
	root := b.mk(0)
	if b.count < minTreeNodes || b.count > maxTreeNodes {
		failf("scenario=%s phase=%s worker=%d seed=%d: 节点数=%d 不在 [%d,%d]",
			scenarioName, where("build"), w.id, w.seed, b.count, minTreeNodes, maxTreeNodes)
	}
	st := &treeScan{
		w:       w,
		variant: variant,
		where:   where("build"),
		root:    root,
		flat:    make([]*Tree, 0, b.count),
		byID:    make(map[int64]int64, b.count),
	}
	st.scan(root)
	if st.maxDepth != targetDepth {
		failf("scenario=%s phase=%s worker=%d seed=%d: maxDepth=%d want=%d",
			scenarioName, where("build"), w.id, w.seed, st.maxDepth, targetDepth)
	}
	runtime.GC()
	w.reverify(st, where("after_build"))

	// a) fmt：%v / %+v 的 reflect 格式化（指针字段只展开一层）+ 逐节点递归渲染深度树串。
	sV := fmt.Sprintf("%v", root)
	sP := fmt.Sprintf("%+v", root)
	if !strings.HasPrefix(sV, "&{") || !strings.HasPrefix(sP, "&{") {
		failf("scenario=%s phase=%s worker=%d seed=%d: fmt 前缀非法 v=%q p=%q",
			scenarioName, where("fmt"), w.id, w.seed, sV[:minInt(len(sV), 8)], sP[:minInt(len(sP), 8)])
	}
	if !strings.Contains(sV, root.Name) || !strings.Contains(sP, "Name:") ||
		!strings.Contains(sP, "Index:") || !strings.Contains(sP, "Kids:") || !strings.Contains(sP, "Payload:") {
		failf("scenario=%s phase=%s worker=%d seed=%d: fmt 输出缺关键字段名/根名", scenarioName, where("fmt"), w.id, w.seed)
	}
	if len(sV) < 32 || len(sP) <= len(sV) {
		failf("scenario=%s phase=%s worker=%d seed=%d: fmt 长度异常 %%v=%d %%+v=%d",
			scenarioName, where("fmt"), w.id, w.seed, len(sV), len(sP))
	}
	var deepBuf bytes.Buffer
	w.renderDeep(root, &deepBuf, where("fmt"))
	sDeep := deepBuf.String()
	if int64(len(sDeep)) < st.count*32 {
		failf("scenario=%s phase=%s worker=%d seed=%d: 深度树串长度=%d 节点数=%d 过短",
			scenarioName, where("fmt"), w.id, w.seed, len(sDeep), st.count)
	}
	w.fmtBytes += int64(len(sV) + len(sP) + len(sDeep))
	runtime.GC()
	w.reverify(st, where("after_fmt"))

	// b) sort.Slice：比较器闭包捕获 pivot 指针。
	flat := st.flat
	if int64(len(flat)) != st.count {
		failf("scenario=%s phase=%s worker=%d seed=%d: flat=%d count=%d",
			scenarioName, where("sort"), w.id, w.seed, len(flat), st.count)
	}
	if len(flat) < 2 {
		failf("scenario=%s phase=%s worker=%d seed=%d: flat 元素不足", scenarioName, where("sort"), w.id, w.seed)
	}
	pivot := flat[len(flat)/2]
	key := func(t *Tree) int64 { return (t.ID*131 + t.Depth*7) ^ (pivot.ID * 0x9E3779B1) }
	before := make(map[*Tree]struct{}, len(flat))
	for _, t := range flat {
		before[t] = struct{}{}
	}
	sort.Slice(flat, func(i, j int) bool {
		ki, kj := key(flat[i]), key(flat[j])
		if ki != kj {
			return ki < kj
		}
		return flat[i].ID < flat[j].ID
	})
	for i := 1; i < len(flat); i++ {
		if !(key(flat[i-1]) < key(flat[i])) {
			failf("scenario=%s phase=%s worker=%d seed=%d: 排序后乱序 i=%d id=%d/%d",
				scenarioName, where("sort"), w.id, w.seed, i, flat[i-1].ID, flat[i].ID)
		}
	}
	for i, t := range flat {
		if _, ok := before[t]; !ok {
			failf("scenario=%s phase=%s worker=%d seed=%d: 排序后元素身份变化 i=%d id=%d（出现陌生指针）",
				scenarioName, where("sort"), w.id, w.seed, i, t.ID)
		}
		if t.Node == nil || t.Node.ID != t.ID || t.Node.V != nodeMagic(w.seed, t.ID) {
			failf("scenario=%s phase=%s worker=%d seed=%d: 排序后元素内容损坏 i=%d id=%d",
				scenarioName, where("sort"), w.id, w.seed, i, t.ID)
		}
	}
	if len(before) != len(flat) {
		failf("scenario=%s phase=%s worker=%d seed=%d: 排序前后元素数不一致 before=%d flat=%d",
			scenarioName, where("sort"), w.id, w.seed, len(before), len(flat))
	}
	w.sortElems += int64(len(flat))
	runtime.GC()
	w.reverify(st, where("after_sort"))

	// c) text/template：递归 define + 嵌套 range + 方法调用。
	var got bytes.Buffer
	args := struct {
		Root  *Tree
		Total int64
	}{root, st.total}
	if err := treeTmpl.ExecuteTemplate(&got, "top", args); err != nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: template 执行失败: %v",
			scenarioName, where("template"), w.id, w.seed, err)
	}
	var want bytes.Buffer
	writeWalkWant(&want, root)
	fmt.Fprintf(&want, ";total=%d;label=%s", st.total, root.Label())
	if got.String() != want.String() {
		failf("scenario=%s phase=%s worker=%d seed=%d: template 输出与原生遍历不一致 got_len=%d want_len=%d",
			scenarioName, where("template"), w.id, w.seed, got.Len(), want.Len())
	}
	if strings.Contains(got.String(), "<no value>") {
		failf("scenario=%s phase=%s worker=%d seed=%d: template 输出含 <no value>", scenarioName, where("template"), w.id, w.seed)
	}
	w.tmplBytes += int64(got.Len())
	w.tmplSum += int64(fnv64(got.String()) & 0x7fffffff)
	runtime.GC()
	w.reverify(st, where("after_template"))

	// d) regexp：编译一次（包级），对深度树字符串做 FindAllStringSubmatch。
	ms := nameRe.FindAllStringSubmatch(sDeep, -1)
	if int64(len(ms)) != st.count {
		failf("scenario=%s phase=%s worker=%d seed=%d: regexp 匹配数=%d want=%d",
			scenarioName, where("regexp"), w.id, w.seed, len(ms), st.count)
	}
	for _, m := range ms {
		id, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			failf("scenario=%s phase=%s worker=%d seed=%d: regexp id=%q 解析失败", scenarioName, where("regexp"), w.id, w.seed, m[1])
		}
		depth, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			failf("scenario=%s phase=%s worker=%d seed=%d: regexp depth=%q 解析失败", scenarioName, where("regexp"), w.id, w.seed, m[2])
		}
		if d, ok := st.byID[id]; !ok || d != depth {
			failf("scenario=%s phase=%s worker=%d seed=%d: regexp 匹配 id=%d depth=%d 与树不符 ok=%v",
				scenarioName, where("regexp"), w.id, w.seed, id, depth, ok)
		}
	}
	w.regexMatch += int64(len(ms))
	runtime.GC()
	w.reverify(st, where("after_regexp"))

	// e) encoding/json：Marshal/Unmarshal roundtrip。
	raw, err := json.Marshal(root)
	if err != nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: json.Marshal: %v", scenarioName, where("json"), w.id, w.seed, err)
	}
	if !json.Valid(raw) || int64(len(raw)) < st.count*16 {
		failf("scenario=%s phase=%s worker=%d seed=%d: json 输出非法/过短 len=%d count=%d",
			scenarioName, where("json"), w.id, w.seed, len(raw), st.count)
	}
	var back Tree
	if err := json.Unmarshal(raw, &back); err != nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: json.Unmarshal: %v", scenarioName, where("json"), w.id, w.seed, err)
	}
	bc, bt := w.walkJSON(&back, where("json"))
	if bc != st.count || bt != st.total {
		failf("scenario=%s phase=%s worker=%d seed=%d: roundtrip count=%d/%d total=%d/%d",
			scenarioName, where("json"), w.id, w.seed, bc, st.count, bt, st.total)
	}
	raw2, err := json.Marshal(&back)
	if err != nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: json 二次 Marshal: %v", scenarioName, where("json"), w.id, w.seed, err)
	}
	var g1, g2 interface{}
	if err := json.Unmarshal(raw, &g1); err != nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: json 归一化 1: %v", scenarioName, where("json"), w.id, w.seed, err)
	}
	if err := json.Unmarshal(raw2, &g2); err != nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: json 归一化 2: %v", scenarioName, where("json"), w.id, w.seed, err)
	}
	if !reflect.DeepEqual(g1, g2) {
		failf("scenario=%s phase=%s worker=%d seed=%d: json roundtrip 归一化结果不一致", scenarioName, where("json"), w.id, w.seed)
	}
	w.jsonBytes += int64(len(raw) + len(raw2))
	runtime.GC()
	w.reverify(st, where("after_json"))

	w.trees++
	w.nodes += st.count
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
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
		r++
		w.next = r
	}
	runtime.GC()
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
			sink = append(sink[:0], b)
		}
		for i := range sink {
			sink[i] = nil
		}
		sink = sink[:0]
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		// window（GOMAXPROCS=1+STW/GOGC=off）下无休眠 GC 循环会饿死 worker/watchdog。
		if runtime.GOMAXPROCS(0) == 1 {
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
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
				failf("scenario=%s phase=watchdog seed=%d: 无 worker 进展 %s (beats=%d)", scenarioName, gSeed, time.Since(lastChange), cur)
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
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 10, 1, 1000000))
	gSeed = seed

	if treeTmpl.Lookup("walk") == nil || treeTmpl.Lookup("top") == nil {
		failf("scenario=%s phase=preflight: template 定义缺失", scenarioName)
	}
	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds depths=%d-%d max_nodes=%d regexp=%q\n",
		scenarioName, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		minDepth, maxDepth, maxTreeNodes, nameRe.String())

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:   int64(i),
			seed: seed*1_000_003 + uint64(i+1)*7919,
		}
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

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("scenario=%s phase=final seed=%d: started=%d finished=%d workers=%d", scenarioName, seed, s, f, workers)
	}

	var rounds, trees, nodes, checks, fmtBytes, sortElems, tmplBytes, tmplSum, regexMatch, jsonBytes int64
	for _, w := range ws {
		rounds += w.rounds
		trees += w.trees
		nodes += w.nodes
		checks += w.checks
		fmtBytes += w.fmtBytes
		sortElems += w.sortElems
		tmplBytes += w.tmplBytes
		tmplSum += w.tmplSum
		regexMatch += w.regexMatch
		jsonBytes += w.jsonBytes
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenarioName, seed, w.id, w.next, fixed)
		}
	}
	if rounds == 0 {
		failf("scenario=%s phase=final seed=%d: no rounds completed", scenarioName, seed)
	}
	if trees == 0 || nodes == 0 || fmtBytes == 0 || sortElems == 0 || tmplBytes == 0 || regexMatch == 0 || jsonBytes == 0 {
		failf("scenario=%s phase=final seed=%d: 管线未产生流量 trees=%d nodes=%d fmt=%d sort=%d tmpl=%d regex=%d json=%d",
			scenarioName, seed, trees, nodes, fmtBytes, sortElems, tmplBytes, regexMatch, jsonBytes)
	}

	runtime.GC()
	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("scenario=%s phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", scenarioName, seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d trees=%d nodes=%d checks=%d fmt_bytes=%d sort_elems=%d tmpl_bytes=%d tmpl_checksum=%d regexp_matches=%d json_bytes=%d workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		rounds, trees, nodes, checks, fmtBytes, sortElems, tmplBytes, tmplSum, regexMatch, jsonBytes, workers,
		atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenarioName)
}
