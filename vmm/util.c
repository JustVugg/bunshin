// Small helpers shared by the engine: errors, files, state directory, unix sockets.
#include "vmm.h"

#include <fcntl.h>
#include <stdarg.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/un.h>
#include <time.h>

// Messages go out with a single write(): after a fork() from a threaded process stdio
// locks cannot be trusted.
static void vmsg(const char *fmt, va_list ap) {
	char buf[1024];
	int n = snprintf(buf, sizeof buf, "bunshin-vmm[%s]: ", M.name[0] ? M.name : "-");
	n += vsnprintf(buf + n, sizeof buf - n - 1, fmt, ap);
	if (n > (int)sizeof buf - 2) n = sizeof buf - 2;
	buf[n++] = '\n';
	if (write(STDERR_FILENO, buf, n) < 0) { /* nowhere left to complain */ }
}

void die(const char *fmt, ...) {
	va_list ap;
	va_start(ap, fmt);
	vmsg(fmt, ap);
	va_end(ap);
	_exit(1);
}

void logf_(const char *fmt, ...) {
	va_list ap;
	va_start(ap, fmt);
	vmsg(fmt, ap);
	va_end(ap);
}

double now_ms(void) {
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return t.tv_sec * 1000.0 + t.tv_nsec / 1e6;
}

uint8_t *read_file(const char *path, size_t *n) {
	int fd = open(path, O_RDONLY | O_CLOEXEC);
	if (fd < 0) die("cannot open %s: %s", path, strerror(errno));
	struct stat st;
	if (fstat(fd, &st) < 0) die("fstat %s: %s", path, strerror(errno));
	uint8_t *buf = malloc(st.st_size ? st.st_size : 1);
	if (!buf) die("out of memory reading %s", path);
	size_t done = 0;
	while (done < (size_t)st.st_size) {
		ssize_t r = read(fd, buf + done, st.st_size - done);
		if (r < 0) die("read %s: %s", path, strerror(errno));
		if (r == 0) break;
		done += r;
	}
	close(fd);
	*n = done;
	return buf;
}

void bytes_add(struct bytes *b, const void *p, size_t n) {
	if (!n) return;
	if (b->len + n > b->cap) {
		size_t cap = b->cap ? b->cap : 4096;
		while (cap < b->len + n) cap *= 2;
		b->p = realloc(b->p, cap);
		if (!b->p) die("out of memory");
		b->cap = cap;
	}
	if (n) memcpy(b->p + b->len, p, n);
	b->len += n;
}

void bytes_drop(struct bytes *b, size_t n) {
	if (!n || !b->p) return;
	if (n > b->len) n = b->len;
	memmove(b->p, b->p + n, b->len - n);
	b->len -= n;
	if (b->len == 0 && b->cap > (1u << 20)) { // give big buffers back once drained
		free(b->p);
		b->p = NULL;
		b->cap = 0;
	}
}

int valid_name(const char *n) {
	size_t l = strlen(n);
	if (l < 1 || l > 40 || n[0] == '-' || n[l - 1] == '-') return 0;
	for (size_t i = 0; i < l; i++)
		if (!((n[i] >= 'a' && n[i] <= 'z') || (n[i] >= '0' && n[i] <= '9') || n[i] == '-')) return 0;
	return 1;
}

// Every running machine owns a directory: <root>/vms/<name>/ with its control socket,
// agent socket and logs. The root is $BUNSHIN_HOME or ~/.local/state/bunshin.
void state_root(char *buf, size_t n) {
	const char *e = getenv("BUNSHIN_HOME"), *home = getenv("HOME");
	if (e && *e)
		snprintf(buf, n, "%s", e);
	else
		snprintf(buf, n, "%s/.local/state/bunshin", home ? home : "/tmp");
}

void vm_path(char *buf, size_t n, const char *name, const char *file) {
	char r[300];
	state_root(r, sizeof r);
	if (file)
		snprintf(buf, n, "%s/vms/%s/%s", r, name, file);
	else
		snprintf(buf, n, "%s/vms/%s", r, name);
}

void make_dirs(const char *p) {
	char tmp[512];
	snprintf(tmp, sizeof tmp, "%s", p);
	for (char *c = tmp + 1; *c; c++) {
		if (*c != '/') continue;
		*c = 0;
		mkdir(tmp, 0700);
		*c = '/';
	}
	if (mkdir(tmp, 0700) < 0 && errno != EEXIST) die("cannot create %s: %s", tmp, strerror(errno));
}

int unix_listen(const char *path) {
	struct sockaddr_un a = {.sun_family = AF_UNIX};
	if (strlen(path) >= sizeof a.sun_path) die("socket path too long: %s", path);
	strcpy(a.sun_path, path);
	unlink(path);
	int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
	if (fd < 0 || bind(fd, (struct sockaddr *)&a, sizeof a) < 0 || listen(fd, 16) < 0)
		die("socket %s: %s", path, strerror(errno));
	return fd;
}

int unix_connect(const char *path) {
	struct sockaddr_un a = {.sun_family = AF_UNIX};
	if (strlen(path) >= sizeof a.sun_path) return -1;
	strcpy(a.sun_path, path);
	int fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
	if (fd < 0) return -1;
	if (connect(fd, (struct sockaddr *)&a, sizeof a) < 0) {
		close(fd);
		return -1;
	}
	return fd;
}

static long kb_line(const char *text, const char *key) {
	const char *p = strstr(text, key);
	return p ? strtol(p + strlen(key), NULL, 10) : -1;
}

// Host memory used by this process. Pss divides shared pages by the number of processes
// sharing them, so it is the honest cost of one machine among its copies; the private
// part is what this machine alone has written.
void host_memory(long *rss, long *pss, long *priv) { // used by nothing in the engine any more; kept for debugging builds
	char buf[4096] = "";
	int fd = open("/proc/self/smaps_rollup", O_RDONLY | O_CLOEXEC);
	if (fd >= 0) {
		ssize_t n = read(fd, buf, sizeof buf - 1);
		if (n > 0) buf[n] = 0;
		close(fd);
	}
	*rss = kb_line(buf, "\nRss:");
	*pss = kb_line(buf, "\nPss:");
	long pd = kb_line(buf, "\nPrivate_Dirty:"), pc = kb_line(buf, "\nPrivate_Clean:");
	*priv = (pd < 0 || pc < 0) ? -1 : pd + pc;
}
