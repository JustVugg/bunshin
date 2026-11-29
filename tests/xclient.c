// Test program for the integration tests: a window covering the screen that writes every
// key and mouse event it receives to /tmp/xclient.log. It speaks X11 directly, so the
// test image needs nothing but an X server.
#define _GNU_SOURCE
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

static int fd;
static void put16(uint8_t *p, uint16_t v) { memcpy(p, &v, 2); }
static void put32(uint8_t *p, uint32_t v) { memcpy(p, &v, 4); }
static uint16_t get16(const uint8_t *p) { uint16_t v; memcpy(&v, p, 2); return v; }
static uint32_t get32(const uint8_t *p) { uint32_t v; memcpy(&v, p, 4); return v; }
static void rd(void *p, size_t n) {
	uint8_t *b = p;
	while (n) {
		ssize_t r = read(fd, b, n);
		if (r <= 0) exit(1);
		b += r;
		n -= r;
	}
}
static void wr(const void *p, size_t n) {
	if (write(fd, p, n) != (ssize_t)n) exit(1);
}

int main(int argc, char **argv) {
	struct sockaddr_un a = {.sun_family = AF_UNIX};
	snprintf(a.sun_path, sizeof a.sun_path, "/tmp/.X11-unix/X%s", argc > 1 ? argv[1] : "1");
	fd = socket(AF_UNIX, SOCK_STREAM, 0);
	if (connect(fd, (struct sockaddr *)&a, sizeof a) < 0) return 1;
	uint8_t hello[12] = {'l', 0, 11, 0, 0, 0}, head[8];
	wr(hello, 12);
	rd(head, 8);
	if (head[0] != 1) return 1;
	size_t n = get16(head + 6) * 4;
	uint8_t *s = malloc(n);
	rd(s, n);
	uint32_t base = get32(s + 4), win = base | 1;
	uint8_t min_key = s[26], max_key = s[27];
	size_t scr = 32 + ((get16(s + 16) + 3) & ~3u) + s[21] * 8;
	uint32_t root = get32(s + scr);
	uint16_t w = get16(s + scr + 20), h = get16(s + scr + 22);

	uint8_t km[8] = {101, 0, 2, 0, min_key, (uint8_t)(max_key - min_key + 1)}, r[32];
	wr(km, 8);
	rd(r, 32);
	int per = r[1];
	uint32_t *map = malloc(get32(r + 4) * 4);
	rd(map, get32(r + 4) * 4);

	uint8_t cw[40] = {1, 0, 10, 0};
	put32(cw + 4, win);
	put32(cw + 8, root);
	put16(cw + 16, w);
	put16(cw + 18, h);
	put16(cw + 22, 1);                    // InputOutput
	put32(cw + 28, 0x0002 | 0x0800);      // background pixel, event mask
	put32(cw + 32, 0x0038c6c6);
	put32(cw + 36, 1 | 2 | 4 | 8);        // key and button press and release
	wr(cw, 40);
	uint8_t mw[8] = {8, 0, 2, 0};
	put32(mw + 4, win);
	wr(mw, 8);
	uint8_t sf[12] = {42, 2, 3, 0};
	put32(sf + 4, win);
	wr(sf, 12);

	FILE *log = fopen("/tmp/xclient.log", "w");
	int waiting = 0; // a keyboard mapping request is on its way
	for (;;) {
		uint8_t e[32];
		rd(e, 32);
		int type = e[0] & 0x7f;
		if (type == 1) { // the keyboard mapping we asked for
			per = e[1];
			map = realloc(map, get32(e + 4) * 4 + 4);
			rd(map, get32(e + 4) * 4);
			waiting = 0;
			continue;
		}
		if (type == 34) { // the keyboard mapping changed: fetch it again, losing no event
			if (!waiting) wr(km, 8);
			waiting = 1;
			continue;
		}
		if (type < 2 || type > 5) continue;
		int x = (int16_t)get16(e + 20), y = (int16_t)get16(e + 22), state = get16(e + 28);
		if (type <= 3) {
			int level = (state & 1) ? 1 : 0;
			uint32_t sym = map[(e[1] - min_key) * per + level];
			if (!sym) sym = map[(e[1] - min_key) * per];
			fprintf(log, "key %s 0x%x\n", type == 2 ? "down" : "up", sym);
		} else {
			fprintf(log, "button %s %d at %d %d\n", type == 4 ? "down" : "up", e[1], x, y);
		}
		fflush(log);
	}
}
