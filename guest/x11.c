// A very small X11 client, speaking the wire protocol directly: screenshots with
// GetImage, mouse and keyboard with the XTEST extension. It lets the agent drive the
// desktop from inside its own process: no xdotool, no scrot, no libraries in the image.
#include "agent.h"

#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>

static int xfd = -1;
static uint32_t x_root;
static uint16_t x_width, x_height;
static uint8_t x_min_key, x_max_key, x_test_opcode;
static uint32_t *x_keymap; // (max - min + 1) * x_per_key keysyms
static int x_per_key;
static int x_display = 1;

void x11_set_display(int n) { x_display = n; }

static void x_close(void) {
	if (xfd >= 0) close(xfd);
	xfd = -1;
	free(x_keymap);
	x_keymap = NULL;
}

static int x_write(const void *p, size_t n) {
	const uint8_t *b = p;
	while (n) {
		ssize_t r = write(xfd, b, n);
		if (r < 0 && errno == EINTR) continue;
		if (r <= 0) return -1;
		b += r;
		n -= r;
	}
	return 0;
}

static int x_read(void *p, size_t n) {
	uint8_t *b = p;
	while (n) {
		ssize_t r = read(xfd, b, n);
		if (r < 0 && errno == EINTR) continue;
		if (r <= 0) return -1;
		b += r;
		n -= r;
	}
	return 0;
}

// Reads up to the reply of the last request, skipping events. The first 32 bytes go into
// head; extra data, if any, into a buffer the caller frees. Returns -1 on X errors.
static int x_reply(uint8_t head[32], uint8_t **extra, size_t *extra_len) {
	for (;;) {
		if (x_read(head, 32) < 0) return -1;
		if (head[0] == 0) return -1; // an error for our request
		if (head[0] != 1) continue;  // an event: not interested
		size_t n = (size_t)get32(head + 4) * 4;
		if (extra) {
			*extra = NULL;
			*extra_len = n;
		}
		if (n) {
			uint8_t *e = malloc(n);
			if (!e || x_read(e, n) < 0) {
				free(e);
				return -1;
			}
			if (extra)
				*extra = e;
			else
				free(e);
		}
		return 0;
	}
}

static int x_load_keymap(void) {
	uint8_t req[8] = {101, 0, 2, 0, x_min_key, (uint8_t)(x_max_key - x_min_key + 1)}, head[32], *data;
	size_t len;
	if (x_write(req, 8) < 0 || x_reply(head, &data, &len) < 0) return -1;
	free(x_keymap);
	x_keymap = (uint32_t *)data;
	x_per_key = head[1];
	return x_per_key > 0 ? 0 : -1;
}

static int x_open(char *err) {
	if (xfd >= 0) return 0;
	struct sockaddr_un a = {.sun_family = AF_UNIX};
	snprintf(a.sun_path, sizeof a.sun_path, "/tmp/.X11-unix/X%d", x_display);
	xfd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
	if (xfd < 0 || connect(xfd, (struct sockaddr *)&a, sizeof a) < 0) {
		snprintf(err, ERR_MAX, "no X server on display :%d (%s)", x_display, strerror(errno));
		x_close();
		return -1;
	}
	struct timeval tv = {10, 0};
	setsockopt(xfd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof tv);
	setsockopt(xfd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof tv);

	uint8_t hello[12] = {'l', 0, 11, 0, 0, 0}, head[8];
	if (x_write(hello, 12) < 0 || x_read(head, 8) < 0 || head[0] != 1) goto bad;
	size_t n = (size_t)get16(head + 6) * 4;
	uint8_t *s = malloc(n);
	if (!s || x_read(s, n) < 0) {
		free(s);
		goto bad;
	}
	size_t vendor = (get16(s + 16) + 3) & ~3u, formats = (size_t)s[21] * 8, scr = 32 + vendor + formats;
	if (scr + 40 > n) {
		free(s);
		goto bad;
	}
	x_min_key = s[26];
	x_max_key = s[27];
	x_root = get32(s + scr);
	x_width = get16(s + scr + 20);
	x_height = get16(s + scr + 22);
	free(s);

	uint8_t q[16] = {98, 0, 4, 0, 5, 0, 0, 0, 'X', 'T', 'E', 'S', 'T'}, r[32];
	if (x_write(q, 16) < 0 || x_reply(r, NULL, NULL) < 0) goto bad;
	if (!r[8]) {
		snprintf(err, ERR_MAX, "the X server has no XTEST extension");
		x_close();
		return -1;
	}
	x_test_opcode = r[9];
	if (x_load_keymap() < 0) goto bad;
	return 0;
bad:
	snprintf(err, ERR_MAX, "cannot talk to the X server on display :%d", x_display);
	x_close();
	return -1;
}

static int x_sync(void) { // a round trip: everything sent before has been processed
	uint8_t req[4] = {43, 0, 1, 0}, head[32];
	return (x_write(req, 4) < 0 || x_reply(head, NULL, NULL) < 0) ? -1 : 0;
}

static int x_fake(uint8_t type, uint8_t detail, int16_t x, int16_t y) {
	uint8_t req[36] = {x_test_opcode, 2, 9, 0, type, detail};
	put16(req + 24, (uint16_t)x);
	put16(req + 26, (uint16_t)y);
	return x_write(req, 36);
}

// Finds the key that produces a keysym. *shift is set when it sits on the shifted level.
static int x_keycode(uint32_t keysym, int *shift) {
	int nkeys = x_max_key - x_min_key + 1;
	for (int level = 0; level < 2 && level < x_per_key; level++)
		for (int k = 0; k < nkeys; k++)
			if (x_keymap[k * x_per_key + level] == keysym) {
				// A key with the same symbol on both levels needs no shift.
				*shift = level == 1 && x_keymap[k * x_per_key] != keysym;
				return x_min_key + k;
			}
	return 0;
}

// For symbols the keyboard layout lacks: borrow an unused key and give it that symbol.
static int x_borrow_key(uint32_t keysym) {
	int nkeys = x_max_key - x_min_key + 1, spare = -1;
	for (int k = nkeys - 1; k >= 0 && spare < 0; k--) {
		int empty = 1;
		for (int l = 0; l < x_per_key; l++)
			if (x_keymap[k * x_per_key + l]) empty = 0;
		if (empty) spare = k;
	}
	static int borrowed = -1;
	if (spare < 0) spare = borrowed; // every key is taken: reuse the one we borrowed before
	if (spare < 0) return 0;
	borrowed = spare;
	uint8_t req[8 + 4 * 16] = {100, 1, (uint8_t)(2 + x_per_key), 0, (uint8_t)(x_min_key + spare), (uint8_t)x_per_key};
	if (x_per_key > 16) return 0;
	for (int l = 0; l < x_per_key; l++) put32(req + 8 + 4 * l, l < 2 ? keysym : 0);
	if (x_write(req, 8 + 4 * x_per_key) < 0 || x_sync() < 0) return 0;
	x_keymap[spare * x_per_key] = 0; // still "free" for the next unknown symbol
	usleep(20000);                   // clients need a moment to learn the new mapping
	return x_min_key + spare;
}

static int x_key(uint32_t keysym, int down, int with_shift) {
	int shift = 0, code = x_keycode(keysym, &shift);
	if (!code) code = x_borrow_key(keysym);
	if (!code) return -1;
	int unused, shift_code = (shift && with_shift) ? x_keycode(0xffe1, &unused) : 0;
	if (shift_code && down && x_fake(2, shift_code, 0, 0) < 0) return -1;
	if (x_fake(down ? 2 : 3, code, 0, 0) < 0) return -1;
	if (shift_code && !down && x_fake(3, shift_code, 0, 0) < 0) return -1;
	return 0;
}

static int x_type_char(uint32_t cp) {
	uint32_t keysym = cp == '\n' ? 0xff0d : cp == '\t' ? 0xff09 : (cp >= 0x20 && cp <= 0xff && cp != 0x7f) ? cp : 0x01000000 | cp;
	int shift = 0, code = x_keycode(keysym, &shift);
	if (!code) code = x_borrow_key(keysym);
	if (!code) return -1;
	int unused, shift_code = shift ? x_keycode(0xffe1, &unused) : 0;
	if (shift_code && x_fake(2, shift_code, 0, 0) < 0) return -1;
	if (x_fake(2, code, 0, 0) < 0 || x_fake(3, code, 0, 0) < 0) return -1;
	if (shift_code && x_fake(3, shift_code, 0, 0) < 0) return -1;
	return 0;
}

// Runs a list of input operations. See protocol.md for the encoding.
int x11_input(const uint8_t *p, size_t n, char *err) {
	if (x_open(err) < 0) return -1;
	size_t i = 0;
	while (i < n) {
		uint8_t op = p[i++];
		int bad = 0;
		if (op == 1 && i + 4 <= n) { // move
			bad = x_fake(6, 0, (int16_t)get16(p + i), (int16_t)get16(p + i + 2));
			i += 4;
		} else if (op == 2 && i + 2 <= n) { // button
			bad = x_fake(p[i + 1] ? 4 : 5, p[i], 0, 0);
			i += 2;
		} else if (op == 3 && i + 5 <= n) { // key
			bad = x_key(get32(p + i), p[i + 4], 1);
			i += 5;
		} else if (op == 4 && i + 4 <= n && get32(p + i) <= n - i - 4) { // text, UTF-8
			size_t len = get32(p + i), end = i + 4 + len;
			i += 4;
			while (i < end && !bad) {
				uint32_t c = p[i++];
				int more = c >= 0xf0 ? 3 : c >= 0xe0 ? 2 : c >= 0xc0 ? 1 : 0;
				if (more) c &= 0x3f >> more;
				while (more-- && i < end) c = (c << 6) | (p[i++] & 0x3f);
				bad = x_type_char(c);
				if (!bad && (i & 15) == 0) bad = x_sync();
			}
		} else if (op == 5 && i + 2 <= n) { // delay
			if (x_sync() < 0) bad = -1;
			usleep(get16(p + i) * 1000);
			i += 2;
		} else {
			snprintf(err, ERR_MAX, "malformed input operation");
			return -1;
		}
		if (bad) {
			snprintf(err, ERR_MAX, "the X server refused an input event");
			x_close();
			return -1;
		}
	}
	if (x_sync() < 0) {
		snprintf(err, ERR_MAX, "lost the X server");
		x_close();
		return -1;
	}
	return 0;
}

int x11_cursor(int *x, int *y, int *w, int *h, char *err) {
	if (x_open(err) < 0) return -1;
	uint8_t req[8] = {38, 0, 2, 0}, head[32];
	put32(req + 4, x_root);
	if (x_write(req, 8) < 0 || x_reply(head, NULL, NULL) < 0) {
		snprintf(err, ERR_MAX, "lost the X server");
		x_close();
		return -1;
	}
	*x = (int16_t)get16(head + 16);
	*y = (int16_t)get16(head + 18);
	*w = x_width;
	*h = x_height;
	return 0;
}

// Grabs the whole screen: 4 bytes per pixel, blue green red and one unused, row by row.
int x11_screenshot(uint8_t **pixels, int *w, int *h, char *err) {
	if (x_open(err) < 0) return -1;
	uint8_t req[20] = {73, 2, 5, 0}, head[32];
	put32(req + 4, x_root);
	put16(req + 12, x_width);
	put16(req + 14, x_height);
	put32(req + 16, 0xffffffff);
	size_t len;
	*pixels = NULL;
	if (x_write(req, 20) < 0 || x_reply(head, pixels, &len) < 0 || len < (size_t)x_width * x_height * 4) {
		free(*pixels);
		snprintf(err, ERR_MAX, "the X server did not return the screen");
		x_close();
		return -1;
	}
	*w = x_width;
	*h = x_height;
	return 0;
}
