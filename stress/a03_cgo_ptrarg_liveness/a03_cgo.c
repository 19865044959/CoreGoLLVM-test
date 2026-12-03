/* A03: c_peek 系列——瞬时读 Go 指针指向的字段，绝不保留指针（合法 cgo 用法）。
 *
 * spin 循环只是放大"Go 侧并发 GC 与 C 读取并发"的窗口；读取完成后指针即弃。
 * 期望契约：调用期间指针指向的对象必须保持存活（存活靠调用方帧/寄存器的栈图，
 * 或调用方的 runtime.KeepAlive），任何字段失配都返回与期望不同的校验值。
 */
#include <stdint.h>

typedef struct {
	int64_t v;
	int64_t id;
	int64_t pad0;
	int64_t pad1;
} node_t;

static int64_t peek_fields(const node_t *p, int64_t id) {
	if (p == 0) {
		return -1;
	}
	int64_t v = p->v;
	int64_t got = p->id;
	int64_t pad = p->pad0 + p->pad1;
	return (got == id) ? (v + pad) : (v ^ (int64_t)0x5A5A5A5A5A5A5A5AULL);
}

int64_t c_peek(const node_t *p, int64_t id) {
	volatile int64_t spin = 0;
	for (int i = 0; i < 6000; i++) {
		spin += i;
	}
	return peek_fields(p, id) + (spin - spin);
}

/* iface 2 字变体：typ 是 itab 字（不透明），data 是装箱的 Go 指针。 */
int64_t c_peek_iface(uintptr_t typ, uintptr_t data, int64_t id) {
	volatile int64_t spin = 0;
	for (int i = 0; i < 6000; i++) {
		spin += i;
	}
	(void)typ;
	return peek_fields((const node_t *)data, id) + (spin - spin);
}

/* 切片变体：Go 侧传 &s[0] + idx + len；C 按 idx 读，len 越界即失配。 */
int64_t c_peek_slice(const node_t *p, int64_t idx, int64_t len, int64_t id) {
	volatile int64_t spin = 0;
	for (int i = 0; i < 6000; i++) {
		spin += i;
	}
	if (p == 0 || idx < 0 || idx >= len) {
		return -2;
	}
	return peek_fields(&p[idx], id) + (spin - spin);
}

/* noescape 对照变体：经 #cgo noescape 标注，编译器信任其不逃逸——
 * 对象在调用期间的存活完全依赖调用点的栈图（错误信任则可在调用中被回收）。 */
int64_t c_peek_noescape(const node_t *p, int64_t id) {
	volatile int64_t spin = 0;
	for (int i = 0; i < 6000; i++) {
		spin += i;
	}
	return peek_fields(p, id) + (spin - spin);
}
