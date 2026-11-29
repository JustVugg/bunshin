// bunshin guest agent. It is the first process of every machine (/init in the initramfs
// the engine builds), so it is always the same version as the engine that started it.
//
// It mounts the root disk and moves into it, starts the image's own boot script, then
// serves requests coming from the host over a virtio port: run a command, read or write a
// file, grab the screen, move the mouse, type. It also carries the machine's network
// connections to a proxy on the host, since the machine has no network card of its own.
//
// Frames on the port: u32 length, then u8 type, u32 id and a payload. See docs/protocol.md.
#include "agent.h"

#include <arpa/inet.h>
#include <grp.h>
#include <stdarg.h>
#include <fcntl.h>
#include <linux/random.h>
#include <net/if.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <poll.h>
#include <signal.h>
#include <sys/ioctl.h>
#include <sys/mman.h>
#include <sys/mount.h>
#include <sys/reboot.h>
#include <sys/signalfd.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/sysmacros.h>
#include <sys/wait.h>
#include <time.h>

enum {
	T_HELLO = 0x01, T_PING = 0x02, T_PONG = 0x03,
	T_EXEC = 0x10, T_EXEC_DONE = 0x11, T_WRITE_FILE = 0x12, T_READ_FILE = 0x13, T_FILE_DATA = 0x14, T_FSOP = 0x15, T_RESULT = 0x1f,
	T_SCREENSHOT = 0x20, T_FRAME = 0x21, T_INPUT = 0x22, T_CURSOR = 0x23, T_CURSOR_POS = 0x24,
	T_STREAM_OPEN = 0x30, T_STREAM_DATA = 0x31, T_STREAM_CLOSE = 0x32,
	T_CLONED = 0x40, T_TRIM = 0x41, T_SETTIME = 0x42, T_POWEROFF = 0x50,
};

#define OUTPUT_MAX (8u << 20)  // per stream of one command
#define FRAME_MAX (64u << 20)
#define PROXY_PORT 3128
#define OUT_HIGH (4u << 20) // stop reading sockets while this much waits for the host

struct buf {
	uint8_t *p;
	size_t len, cap;
};

static void buf_add(struct buf *b, const void *p, size_t n) {
	if (b->len + n > b->cap) {
		size_t cap = b->cap ? b->cap : 4096;
		while (cap < b->len + n) cap *= 2;
		b->p = realloc(b->p, cap);
		if (!b->p) _exit(111);
		b->cap = cap;
	}
	if (n) memcpy(b->p + b->len, p, n);
	b->len += n;
}
static void buf_u32(struct buf *b, uint32_t v) { buf_add(b, &v, 4); }
static void buf_str(struct buf *b, const char *s) {
	buf_u32(b, strlen(s));
	buf_add(b, s, strlen(s));
}

static void say(const char *fmt, ...) __attribute__((format(printf, 1, 2)));
static void say(const char *fmt, ...) {
	char line[400];
	va_list ap;
	va_start(ap, fmt);
	int n = snprintf(line, sizeof line, "bunshin-agent: ");
	n += vsnprintf(line + n, sizeof line - n - 1, fmt, ap);
	va_end(ap);
	if (n > (int)sizeof line - 2) n = sizeof line - 2;
	line[n++] = '\n';
	int fd = open("/dev/console", O_WRONLY | O_NOCTTY | O_CLOEXEC);
	if (fd >= 0) {
		if (write(fd, line, n) < 0) { /* no console */ }
		close(fd);
	}
}

static int64_t now_ms(void) {
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return t.tv_sec * 1000LL + t.tv_nsec / 1000000;
}

// ---------------------------------------------------------------- port

static int port_fd = -1;
static struct buf outq, inq;
static size_t out_off;

static void send_frame(uint8_t type, uint32_t id, const void *payload, size_t n) {
	uint8_t head[9];
	put32(head, 5 + n);
	head[4] = type;
	put32(head + 5, id);
	buf_add(&outq, head, 9);
	buf_add(&outq, payload, n);
}

static void send_result(uint32_t id, int status, const char *msg) {
	struct buf b = {0};
	buf_u32(&b, status);
	buf_str(&b, msg);
	send_frame(T_RESULT, id, b.p, b.len);
	free(b.p);
}

static void port_flush(void) {
	while (out_off < outq.len) {
		size_t n = outq.len - out_off;
		if (n > 32768) n = 32768; // the port takes at most this much per write
		ssize_t r = write(port_fd, outq.p + out_off, n);
		if (r <= 0) break;
		out_off += r;
	}
	if (out_off == outq.len) {
		outq.len = out_off = 0;
		if (outq.cap > (16u << 20)) {
			free(outq.p);
			outq.p = NULL;
			outq.cap = 0;
		}
	}
}

// Payload reader: every get checks the bounds; a short payload leaves *ok at 0.
struct rd {
	const uint8_t *p;
	size_t n, at;
	int ok;
};
static uint32_t rd_u32(struct rd *r) {
	if (r->n - r->at < 4) {
		r->ok = 0;
		return 0;
	}
	uint32_t v = get32(r->p + r->at);
	r->at += 4;
	return v;
}
static const uint8_t *rd_bytes(struct rd *r, size_t *len) {
	uint32_t n = rd_u32(r);
	if (!r->ok || r->n - r->at < n) {
		r->ok = 0;
		*len = 0;
		return (const uint8_t *)"";
	}
	const uint8_t *p = r->p + r->at;
	r->at += n;
	*len = n;
	return p;
}
static char *rd_str(struct rd *r) { // a copy the caller frees
	size_t n;
	const uint8_t *p = rd_bytes(r, &n);
	char *s = malloc(n + 1);
	if (!s) _exit(111);
	memcpy(s, p, n);
	s[n] = 0;
	return s;
}

// ---------------------------------------------------------------- commands

struct proc {
	int used;
	uint32_t id;
	pid_t pid;
	int out, err;
	struct buf o, e;
	int64_t deadline;
	int exited, status, timed_out;
};
#define MAX_PROCS 64
static struct proc procs[MAX_PROCS];

static const char *default_env[] = {"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "TERM=xterm",
	"LANG=C.UTF-8", NULL};
static int display_number = 1;

// Looks a user up in /etc/passwd. This binary is static, so no getpwnam().
static int find_user(const char *name, uid_t *uid, gid_t *gid, char *home, size_t home_len) {
	FILE *f = fopen("/etc/passwd", "r");
	if (!f) return -1;
	char line[512];
	int found = -1;
	size_t nlen = strlen(name);
	while (found < 0 && fgets(line, sizeof line, f)) {
		if (strncmp(line, name, nlen) != 0 || line[nlen] != ':') continue;
		char *field[7] = {0}, *p = line;
		for (int i = 0; i < 7 && p; i++) {
			field[i] = p;
			p = strchr(p, ':');
			if (p) *p++ = 0;
		}
		if (!field[5]) continue;
		*uid = atoi(field[2]);
		*gid = atoi(field[3]);
		snprintf(home, home_len, "%s", field[5]);
		found = 0;
	}
	fclose(f);
	return found;
}

static void do_exec(uint32_t id, const uint8_t *payload, size_t n) {
	struct rd r = {payload, n, 0, 1};
	uint32_t timeout = rd_u32(&r), flags = rd_u32(&r);
	char *user = rd_str(&r), *cwd = rd_str(&r);
	uint32_t argc = rd_u32(&r);
	if (!r.ok || argc < 1 || argc > 4096) {
		send_result(id, EINVAL, "malformed exec request");
		free(user);
		free(cwd);
		return;
	}
	char **argv = calloc(argc + 1, sizeof *argv);
	for (uint32_t i = 0; i < argc; i++) argv[i] = rd_str(&r);
	uint32_t envc = rd_u32(&r);
	if (envc > 4096) envc = 0, r.ok = 0;
	char **env = calloc(envc + 8, sizeof *env);
	int ne = 0;
	for (; default_env[ne]; ne++) env[ne] = strdup(default_env[ne]);
	char disp[32], homevar[300], home[256] = "/root";
	snprintf(disp, sizeof disp, "DISPLAY=:%d", display_number);
	env[ne++] = strdup(disp);
	uid_t uid = 0;
	gid_t gid = 0;
	int user_bad = user[0] && find_user(user, &uid, &gid, home, sizeof home) < 0;
	snprintf(homevar, sizeof homevar, "HOME=%s", home);
	env[ne++] = strdup(homevar);
	for (uint32_t i = 0; i < envc; i++) env[ne++] = rd_str(&r);
	size_t in_len;
	const uint8_t *in = rd_bytes(&r, &in_len);

	struct proc *p = NULL;
	for (int i = 0; i < MAX_PROCS && !p; i++)
		if (!procs[i].used) p = &procs[i];
	int po[2] = {-1, -1}, pe[2] = {-1, -1}, background = flags & 1;
	const char *problem = NULL;
	if (!r.ok) problem = "malformed exec request";
	else if (user_bad) problem = "no such user in the machine";
	else if (!p) problem = "too many commands running";
	else if (!background && (pipe2(po, O_CLOEXEC) < 0 || pipe2(pe, O_CLOEXEC) < 0)) problem = "cannot create pipes";
	pid_t pid = problem ? -1 : fork();
	if (!problem && pid < 0) problem = "cannot fork";
	if (pid == 0) {
		setsid();
		int in_fd = memfd_create("stdin", 0);
		if (in_fd >= 0 && in_len && (write(in_fd, in, in_len) < 0 || lseek(in_fd, 0, SEEK_SET) < 0)) _exit(126);
		int null = open("/dev/null", O_RDWR);
		dup2(in_fd >= 0 ? in_fd : null, 0);
		dup2(background ? null : po[1], 1);
		dup2(background ? null : pe[1], 2);
		sigset_t none;
		sigemptyset(&none);
		sigprocmask(SIG_SETMASK, &none, NULL);
		if (gid && (setgroups(1, &gid) < 0 || setgid(gid) < 0)) _exit(126);
		if (uid && setuid(uid) < 0) _exit(126);
		if (chdir(cwd[0] ? cwd : home) < 0 && chdir("/") < 0) _exit(126);
		execvpe(argv[0], argv, env);
		dprintf(2, "%s: %s\n", argv[0], strerror(errno));
		_exit(127);
	}
	if (problem) {
		send_result(id, EIO, problem);
	} else if (background) {
		char msg[32];
		snprintf(msg, sizeof msg, "%d", pid);
		send_result(id, 0, msg);
	} else {
		close(po[1]);
		close(pe[1]);
		fcntl(po[0], F_SETFL, O_NONBLOCK);
		fcntl(pe[0], F_SETFL, O_NONBLOCK);
		*p = (struct proc){.used = 1, .id = id, .pid = pid, .out = po[0], .err = pe[0],
			.deadline = timeout ? now_ms() + timeout : 0};
	}
	if (problem && po[0] >= 0) close(po[0]), close(po[1]);
	if (problem && pe[0] >= 0) close(pe[0]), close(pe[1]);
	for (uint32_t i = 0; i < argc; i++) free(argv[i]);
	for (int i = 0; i < ne; i++) free(env[i]);
	free(argv);
	free(env);
	free(user);
	free(cwd);
}

static void proc_read(struct proc *p, int *fd, struct buf *b) {
	uint8_t tmp[65536];
	for (;;) {
		ssize_t r = read(*fd, tmp, sizeof tmp);
		if (r > 0) {
			if (b->len < OUTPUT_MAX) buf_add(b, tmp, b->len + r > OUTPUT_MAX ? OUTPUT_MAX - b->len : (size_t)r);
			continue;
		}
		if (r == 0 || (errno != EAGAIN && errno != EINTR)) {
			close(*fd);
			*fd = -1;
		}
		return;
	}
}

static void proc_finish(struct proc *p) {
	// The command is over. Whatever it left in the pipes is read now; a daemon it started
	// may keep them open forever, so we do not wait for them to close.
	if (p->out >= 0) proc_read(p, &p->out, &p->o);
	if (p->err >= 0) proc_read(p, &p->err, &p->e);
	if (p->out >= 0) close(p->out);
	if (p->err >= 0) close(p->err);
	int code = p->timed_out ? 124 : WIFEXITED(p->status) ? WEXITSTATUS(p->status) : 128 + WTERMSIG(p->status);
	struct buf b = {0};
	buf_u32(&b, code);
	buf_u32(&b, p->o.len);
	buf_add(&b, p->o.p, p->o.len);
	buf_u32(&b, p->e.len);
	buf_add(&b, p->e.p, p->e.len);
	send_frame(T_EXEC_DONE, p->id, b.p, b.len);
	free(b.p);
	free(p->o.p);
	free(p->e.p);
	memset(p, 0, sizeof *p);
}

static void reap(void) {
	int st;
	pid_t pid;
	while ((pid = waitpid(-1, &st, WNOHANG)) > 0)
		for (int i = 0; i < MAX_PROCS; i++)
			if (procs[i].used && procs[i].pid == pid) {
				procs[i].exited = 1;
				procs[i].status = st;
			}
}

// ---------------------------------------------------------------- files

static void make_parents(const char *path) {
	char tmp[1024];
	snprintf(tmp, sizeof tmp, "%s", path);
	for (char *c = tmp + 1; *c; c++)
		if (*c == '/') {
			*c = 0;
			mkdir(tmp, 0755);
			*c = '/';
		}
}

static void do_write_file(uint32_t id, const uint8_t *payload, size_t n) {
	struct rd r = {payload, n, 0, 1};
	char *path = rd_str(&r);
	uint32_t mode = rd_u32(&r);
	size_t len;
	const uint8_t *data = rd_bytes(&r, &len);
	if (!r.ok) {
		send_result(id, EINVAL, "malformed write request");
	} else {
		make_parents(path);
		int fd = open(path, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, mode & 07777);
		size_t done = 0;
		while (fd >= 0 && done < len) {
			ssize_t w = write(fd, data + done, len - done);
			if (w <= 0) break;
			done += w;
		}
		if (fd < 0 || done < len)
			send_result(id, errno ? errno : EIO, strerror(errno));
		else
			send_result(id, 0, "");
		if (fd >= 0) {
			fchmod(fd, mode & 07777);
			close(fd);
		}
	}
	free(path);
}

static void do_read_file(uint32_t id, const uint8_t *payload, size_t n) {
	struct rd r = {payload, n, 0, 1};
	char *path = rd_str(&r);
	struct buf b = {0};
	int fd = r.ok ? open(path, O_RDONLY | O_CLOEXEC) : -1;
	if (fd < 0) {
		buf_u32(&b, r.ok ? errno : EINVAL);
		buf_str(&b, r.ok ? strerror(errno) : "malformed read request");
	} else {
		buf_u32(&b, 0);
		buf_u32(&b, 0); // length, patched below
		uint8_t tmp[65536];
		ssize_t k;
		while ((k = read(fd, tmp, sizeof tmp)) > 0 && b.len < FRAME_MAX - 1024) buf_add(&b, tmp, k);
		put32(b.p + 4, b.len - 8);
		close(fd);
	}
	send_frame(T_FILE_DATA, id, b.p, b.len);
	free(b.p);
	free(path);
}

// One step of unpacking a file tree into the machine: the host reads an archive and sends
// its entries one by one. This is how disk images are built without root on the host:
// files get their real owners here, where the agent is root.
enum { FS_MKDIR = 1, FS_FILE = 2, FS_APPEND = 3, FS_SYMLINK = 4, FS_LINK = 5, FS_NODE = 6, FS_REMOVE = 7 };

static void do_fsop(uint32_t id, const uint8_t *payload, size_t n) {
	struct rd r = {payload, n, 0, 1};
	uint32_t op = rd_u32(&r);
	char *path = rd_str(&r);
	uint32_t mode = rd_u32(&r), uid = rd_u32(&r), gid = rd_u32(&r), rdev = rd_u32(&r);
	char *target = rd_str(&r);
	size_t len;
	const uint8_t *data = rd_bytes(&r, &len);
	int rc = 0;
	errno = 0;
	if (!r.ok) {
		errno = EINVAL;
		rc = -1;
	} else if (op == FS_MKDIR) {
		make_parents(path);
		if (mkdir(path, mode & 07777) < 0 && errno != EEXIST) rc = -1;
		if (!rc) rc = lchown(path, uid, gid) | chmod(path, mode & 07777);
	} else if (op == FS_FILE || op == FS_APPEND) {
		if (op == FS_FILE) {
			make_parents(path);
			unlink(path);
		}
		int fd = open(path, O_WRONLY | O_CLOEXEC | (op == FS_FILE ? O_CREAT | O_TRUNC : O_APPEND), 0600);
		size_t done = 0;
		while (fd >= 0 && done < len) {
			ssize_t w = write(fd, data + done, len - done);
			if (w <= 0) break;
			done += w;
		}
		if (fd < 0 || done < len) rc = -1;
		if (fd >= 0) {
			if (!rc) rc = fchown(fd, uid, gid) | fchmod(fd, mode & 07777); // owner first: chown clears setuid
			close(fd);
		}
	} else if (op == FS_SYMLINK) {
		make_parents(path);
		unlink(path);
		rc = symlink(target, path);
		if (!rc) rc = lchown(path, uid, gid);
	} else if (op == FS_LINK) {
		make_parents(path);
		unlink(path);
		rc = link(target, path);
	} else if (op == FS_NODE) {
		make_parents(path);
		unlink(path);
		rc = mknod(path, mode, makedev(rdev >> 16, rdev & 0xffff));
		if (!rc) rc = lchown(path, uid, gid);
	} else if (op == FS_REMOVE) {
		if (unlink(path) < 0 && rmdir(path) < 0 && errno != ENOENT) rc = -1;
	} else {
		errno = ENOSYS;
		rc = -1;
	}
	if (rc)
		send_result(id, errno ? errno : EIO, strerror(errno ? errno : EIO));
	else
		send_result(id, 0, "");
	free(path);
	free(target);
}

// ---------------------------------------------------------------- screen and input

static uint64_t hash_pixels(const uint8_t *p, size_t n) {
	uint64_t h = 0x9e3779b97f4a7c15ULL;
	for (size_t i = 0; i + 8 <= n; i += 8) {
		h ^= get64(p + i);
		h *= 0xff51afd7ed558ccdULL;
		h ^= h >> 32;
	}
	return h;
}

// Reply: u32 status (0 picture follows, 1 same as the hash sent, 2 error), u16 width,
// u16 height, u64 hash, then the pixels or the error text.
static void do_screenshot(uint32_t id, const uint8_t *payload, size_t n) {
	uint64_t known = n >= 8 ? get64(payload) : 0;
	char err[ERR_MAX] = "";
	uint8_t *px = NULL, head[16] = {0};
	int w = 0, h = 0;
	if (x11_screenshot(&px, &w, &h, err) < 0) {
		put32(head, 2);
		struct buf b = {0};
		buf_add(&b, head, 16);
		buf_add(&b, err, strlen(err));
		send_frame(T_FRAME, id, b.p, b.len);
		free(b.p);
		return;
	}
	size_t len = (size_t)w * h * 4;
	uint64_t hash = hash_pixels(px, len);
	if (!hash) hash = 1;
	put16(head + 4, w);
	put16(head + 6, h);
	put64(head + 8, hash);
	if (hash == known) {
		put32(head, 1);
		send_frame(T_FRAME, id, head, 16);
	} else {
		uint8_t fh[9];
		put32(fh, 5 + 16 + len);
		fh[4] = T_FRAME;
		put32(fh + 5, id);
		buf_add(&outq, fh, 9);
		buf_add(&outq, head, 16);
		buf_add(&outq, px, len);
	}
	free(px);
}

// ---------------------------------------------------------------- network streams
//
// Programs in the machine reach the outside through a proxy on 127.0.0.1:3128. Each
// connection accepted there becomes a stream to the host, which speaks HTTP proxy on the
// other end and decides what may pass.

struct stream {
	int used, fd;
	uint32_t id;
	struct buf out; // bytes from the host waiting to be written to the socket
	size_t off;
};
#define MAX_STREAMS 256
static struct stream streams[MAX_STREAMS];
static uint32_t next_stream = 1;
static int proxy_fd = -1;

static void stream_close(struct stream *s, int tell_host) {
	if (tell_host) send_frame(T_STREAM_CLOSE, s->id, NULL, 0);
	close(s->fd);
	free(s->out.p);
	memset(s, 0, sizeof *s);
}

static struct stream *stream_find(uint32_t id) {
	for (int i = 0; i < MAX_STREAMS; i++)
		if (streams[i].used && streams[i].id == id) return &streams[i];
	return NULL;
}

static void proxy_listen(void) {
	proxy_fd = socket(AF_INET, SOCK_STREAM | SOCK_CLOEXEC | SOCK_NONBLOCK, 0);
	int one = 1;
	setsockopt(proxy_fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof one);
	struct sockaddr_in a = {.sin_family = AF_INET, .sin_port = htons(PROXY_PORT), .sin_addr = {htonl(INADDR_LOOPBACK)}};
	if (proxy_fd < 0 || bind(proxy_fd, (struct sockaddr *)&a, sizeof a) < 0 || listen(proxy_fd, 128) < 0) {
		say("cannot listen on 127.0.0.1:%d: %s", PROXY_PORT, strerror(errno));
		if (proxy_fd >= 0) close(proxy_fd);
		proxy_fd = -1;
	}
}

static void proxy_accept(void) {
	int fd = accept4(proxy_fd, NULL, NULL, SOCK_CLOEXEC | SOCK_NONBLOCK);
	if (fd < 0) return;
	struct stream *s = NULL;
	for (int i = 0; i < MAX_STREAMS && !s; i++)
		if (!streams[i].used) s = &streams[i];
	if (!s) {
		close(fd);
		return;
	}
	int one = 1;
	setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof one);
	*s = (struct stream){.used = 1, .fd = fd, .id = next_stream++};
	send_frame(T_STREAM_OPEN, s->id, NULL, 0);
}

static void stream_write(struct stream *s) {
	while (s->off < s->out.len) {
		ssize_t r = send(s->fd, s->out.p + s->off, s->out.len - s->off, MSG_NOSIGNAL);
		if (r < 0 && (errno == EAGAIN || errno == EINTR)) return;
		if (r <= 0) {
			stream_close(s, 1);
			return;
		}
		s->off += r;
	}
	s->out.len = s->off = 0;
}

static void stream_read(struct stream *s) {
	uint8_t tmp[32768];
	ssize_t r = recv(s->fd, tmp, sizeof tmp, 0);
	if (r < 0 && (errno == EAGAIN || errno == EINTR)) return;
	if (r <= 0) {
		stream_close(s, 1);
		return;
	}
	send_frame(T_STREAM_DATA, s->id, tmp, r);
}

// ---------------------------------------------------------------- being a copy

// The host tells a fresh copy who it is: a new host name and new randomness, so that two
// copies of the same machine never produce the same keys, ids or tokens.
static void do_cloned(uint32_t id, const uint8_t *payload, size_t n) {
	struct rd r = {payload, n, 0, 1};
	char *name = rd_str(&r);
	size_t elen;
	const uint8_t *entropy = rd_bytes(&r, &elen);
	if (!r.ok) {
		send_result(id, EINVAL, "malformed clone notice");
		free(name);
		return;
	}
	if (elen > 256) elen = 256;
	int fd = open("/dev/urandom", O_WRONLY | O_CLOEXEC);
	if (fd >= 0) {
		struct {
			struct rand_pool_info info;
			uint8_t data[256];
		} e;
		e.info.entropy_count = elen * 8;
		e.info.buf_size = elen;
		memcpy(e.data, entropy, elen);
		ioctl(fd, RNDADDENTROPY, &e);
		ioctl(fd, RNDRESEEDCRNG, 0);
		close(fd);
	}
	if (name[0]) {
		if (sethostname(name, strlen(name)) < 0) say("cannot set the host name");
		fd = open("/etc/hostname", O_WRONLY | O_TRUNC | O_CLOEXEC);
		if (fd >= 0) {
			dprintf(fd, "%s\n", name);
			close(fd);
		}
	}
	if (elen >= 16) {
		fd = open("/etc/machine-id", O_WRONLY | O_TRUNC | O_CLOEXEC);
		if (fd >= 0) {
			for (int i = 0; i < 16; i++) dprintf(fd, "%02x", entropy[i]);
			dprintf(fd, "\n");
			close(fd);
		}
	}
	// Connections open at the moment of the copy belong to the parent.
	for (int i = 0; i < MAX_STREAMS; i++)
		if (streams[i].used) stream_close(&streams[i], 0);
	send_result(id, 0, "");
	free(name);
}

// ---------------------------------------------------------------- frames from the host

static void handle(uint8_t type, uint32_t id, const uint8_t *p, size_t n) {
	char err[ERR_MAX] = "";
	switch (type) {
	case T_PING: send_frame(T_PONG, id, p, n); break;
	case T_EXEC: do_exec(id, p, n); break;
	case T_WRITE_FILE: do_write_file(id, p, n); break;
	case T_READ_FILE: do_read_file(id, p, n); break;
	case T_FSOP: do_fsop(id, p, n); break;
	case T_SCREENSHOT: do_screenshot(id, p, n); break;
	case T_INPUT:
		if (x11_input(p, n, err) < 0)
			send_result(id, EIO, err);
		else
			send_result(id, 0, "");
		break;
	case T_CURSOR: {
		int x, y, w, h;
		if (x11_cursor(&x, &y, &w, &h, err) < 0) {
			send_result(id, EIO, err);
		} else {
			uint8_t b[8];
			put16(b, x);
			put16(b + 2, y);
			put16(b + 4, w);
			put16(b + 6, h);
			send_frame(T_CURSOR_POS, id, b, 8);
		}
		break;
	}
	case T_STREAM_DATA: {
		struct stream *s = stream_find(id);
		if (s) {
			buf_add(&s->out, p, n);
			stream_write(s);
		}
		break;
	}
	case T_STREAM_CLOSE: {
		struct stream *s = stream_find(id);
		if (s) stream_close(s, 0);
		break;
	}
	case T_CLONED: do_cloned(id, p, n); break;
	case T_TRIM: {
		// Let go of what can be let go: cached files, then scattered free memory gathered
		// into blocks large enough for the kernel to report them to the host as free.
		sync();
		int fd = open("/proc/sys/vm/drop_caches", O_WRONLY | O_CLOEXEC);
		if (fd >= 0 && (write(fd, "3", 1) < 0 || close(fd) < 0)) { /* best effort */ }
		fd = open("/proc/sys/vm/compact_memory", O_WRONLY | O_CLOEXEC);
		if (fd >= 0 && (write(fd, "1", 1) < 0 || close(fd) < 0)) { /* best effort */ }
		send_result(id, 0, "");
		break;
	}
	case T_SETTIME: // after a long sleep on disk the clock is behind: the host sets it
		if (n >= 8) {
			struct timespec ts = {.tv_sec = get64(p) / 1000000000ULL, .tv_nsec = get64(p) % 1000000000ULL};
			if (clock_settime(CLOCK_REALTIME, &ts) < 0) {
				send_result(id, errno, strerror(errno));
				break;
			}
		}
		send_result(id, 0, "");
		break;
	case T_POWEROFF:
		// Stop everything, put the disk in a clean state, then turn the machine off.
		kill(-1, SIGTERM);
		usleep(300000);
		kill(-1, SIGKILL);
		usleep(100000);
		sync();
		if (mount(NULL, "/", NULL, MS_REMOUNT | MS_RDONLY, NULL) < 0) say("root stays writable: %s", strerror(errno));
		sync();
		reboot(RB_POWER_OFF);
		break;
	default: send_result(id, ENOSYS, "unknown request");
	}
}

static void port_read(void) {
	uint8_t tmp[65536];
	for (;;) {
		ssize_t r = read(port_fd, tmp, sizeof tmp);
		if (r <= 0) break;
		buf_add(&inq, tmp, r);
	}
	size_t at = 0;
	while (inq.len - at >= 4) {
		uint32_t n = get32(inq.p + at);
		if (n < 5 || n > FRAME_MAX) { // nonsense: start over
			at = inq.len;
			break;
		}
		if (inq.len - at - 4 < n) break;
		handle(inq.p[at + 4], get32(inq.p + at + 5), inq.p + at + 9, n - 5);
		at += 4 + n;
	}
	memmove(inq.p, inq.p + at, inq.len - at);
	inq.len -= at;
}

// ---------------------------------------------------------------- starting up

static char cmdline[4096];

static const char *boot_option(const char *key, char *out, size_t n) {
	const char *p = cmdline;
	size_t klen = strlen(key);
	while ((p = strstr(p, key))) {
		if ((p == cmdline || p[-1] == ' ') && p[klen] == '=') {
			p += klen + 1;
			size_t i = 0;
			while (p[i] && p[i] != ' ' && p[i] != '\n' && i < n - 1) out[i] = p[i], i++;
			out[i] = 0;
			return out;
		}
		p += klen;
	}
	return NULL;
}

static void wait_for(const char *path, int ms) {
	for (int i = 0; i < ms / 5 && access(path, F_OK) < 0; i++) usleep(5000);
}

// Mounts the root disk and makes it the root of everything, keeping this process alive.
static void enter_root(const char *dev) {
	wait_for(dev, 5000);
	// DAX: files are read straight from the host's memory, with no second copy in ours.
	if (mount(dev, "/newroot", "ext4", MS_NOATIME, "dax") < 0 && mount(dev, "/newroot", "ext4", MS_NOATIME, NULL) < 0) {
		say("cannot mount %s: %s (staying in the initramfs)", dev, strerror(errno));
		return;
	}
	mkdir("/newroot/dev", 0755);
	mkdir("/newroot/proc", 0755);
	mkdir("/newroot/sys", 0755);
	mount("/dev", "/newroot/dev", NULL, MS_MOVE, NULL);
	mount("/proc", "/newroot/proc", NULL, MS_MOVE, NULL);
	mount("/sys", "/newroot/sys", NULL, MS_MOVE, NULL);
	if (chdir("/newroot") < 0 || mount(".", "/", NULL, MS_MOVE, NULL) < 0 || chroot(".") < 0 || chdir("/") < 0)
		say("cannot switch to the root disk: %s", strerror(errno));
}

static void loopback_up(void) {
	int s = socket(AF_INET, SOCK_DGRAM | SOCK_CLOEXEC, 0);
	struct ifreq r = {0};
	strcpy(r.ifr_name, "lo");
	if (s >= 0 && ioctl(s, SIOCGIFFLAGS, &r) == 0) {
		r.ifr_flags |= IFF_UP;
		ioctl(s, SIOCSIFFLAGS, &r);
	}
	if (s >= 0) close(s);
}

static void run_boot_script(void) {
	if (access("/etc/bunshin/boot", R_OK) < 0) return;
	pid_t pid = fork();
	if (pid != 0) return;
	setsid();
	sigset_t none;
	sigemptyset(&none);
	sigprocmask(SIG_SETMASK, &none, NULL);
	int con = open("/dev/console", O_RDWR), null = open("/dev/null", O_RDONLY);
	dup2(null, 0);
	dup2(con, 1);
	dup2(con, 2);
	char disp[32];
	snprintf(disp, sizeof disp, "DISPLAY=:%d", display_number);
	char *env[] = {(char *)default_env[0], (char *)default_env[1], (char *)default_env[2], "HOME=/root", disp, NULL};
	execle("/bin/sh", "sh", "/etc/bunshin/boot", NULL, env);
	_exit(127);
}

int main(void) {
	mount("devtmpfs", "/dev", "devtmpfs", 0, NULL);
	mount("proc", "/proc", "proc", 0, NULL);
	mount("sysfs", "/sys", "sysfs", 0, NULL);
	int fd = open("/proc/cmdline", O_RDONLY);
	if (fd >= 0) {
		if (read(fd, cmdline, sizeof cmdline - 1) < 0) cmdline[0] = 0;
		close(fd);
	}
	char opt[256];
	if (boot_option("bunshin.root", opt, sizeof opt)) enter_root(opt);
	if (boot_option("bunshin.display", opt, sizeof opt)) display_number = atoi(opt);
	x11_set_display(display_number);

	mkdir("/dev/pts", 0755);
	mkdir("/dev/shm", 01777);
	mount("devpts", "/dev/pts", "devpts", 0, "mode=620,ptmxmode=666");
	mount("tmpfs", "/dev/shm", "tmpfs", 0, "mode=1777");
	mount("tmpfs", "/run", "tmpfs", 0, "mode=755");
	mount("tmpfs", "/tmp", "tmpfs", 0, "mode=1777");
	loopback_up();
	const char *host = boot_option("bunshin.name", opt, sizeof opt) ? opt : "bunshin";
	if (sethostname(host, strlen(host)) < 0) say("cannot set the host name");

	sigset_t mask;
	sigemptyset(&mask);
	sigaddset(&mask, SIGCHLD);
	sigprocmask(SIG_BLOCK, &mask, NULL);
	signal(SIGPIPE, SIG_IGN);
	int sig_fd = signalfd(-1, &mask, SFD_CLOEXEC | SFD_NONBLOCK);

	wait_for("/dev/vport0p0", 5000);
	port_fd = open("/dev/vport0p0", O_RDWR | O_NONBLOCK | O_CLOEXEC);
	if (port_fd < 0) say("no agent port: %s (the host cannot reach this machine)", strerror(errno));
	proxy_listen();
	run_boot_script();
	send_frame(T_HELLO, 0, AGENT_VERSION, strlen(AGENT_VERSION));
	say("ready");

	for (;;) {
		struct pollfd fds[4 + 2 * MAX_PROCS + MAX_STREAMS];
		int n = 0, timeout = 1000;
		int room = outq.len - out_off < OUT_HIGH; // the host is keeping up
		fds[n++] = (struct pollfd){port_fd, POLLIN | (outq.len > out_off ? POLLOUT : 0), 0};
		fds[n++] = (struct pollfd){sig_fd, POLLIN, 0};
		fds[n++] = (struct pollfd){proxy_fd, room ? POLLIN : 0, 0};
		for (int i = 0; i < MAX_PROCS; i++) {
			struct proc *p = &procs[i];
			if (!p->used) continue;
			if (p->out >= 0) fds[n++] = (struct pollfd){p->out, POLLIN, 0};
			if (p->err >= 0) fds[n++] = (struct pollfd){p->err, POLLIN, 0};
			if (p->deadline) timeout = 100;
		}
		int first_stream = n;
		for (int i = 0; i < MAX_STREAMS; i++)
			if (streams[i].used)
				fds[n++] = (struct pollfd){streams[i].fd, (room ? POLLIN : 0) | (streams[i].out.len ? POLLOUT : 0), 0};
		if (poll(fds, n, timeout) < 0 && errno != EINTR) continue;

		if (fds[1].revents) {
			struct signalfd_siginfo si;
			while (read(sig_fd, &si, sizeof si) > 0) { /* drain */ }
		}
		reap();
		if (port_fd >= 0 && (fds[0].revents & POLLIN)) port_read();
		if (proxy_fd >= 0 && (fds[2].revents & POLLIN)) proxy_accept();
		// Streams: the table may have changed above, so match descriptors again.
		for (int k = first_stream; k < n; k++) {
			if (!fds[k].revents) continue;
			for (int i = 0; i < MAX_STREAMS; i++) {
				struct stream *s = &streams[i];
				if (!s->used || s->fd != fds[k].fd) continue;
				if (fds[k].revents & POLLOUT) stream_write(s);
				if (s->used && (fds[k].revents & (POLLIN | POLLHUP | POLLERR))) stream_read(s);
				break;
			}
		}
		int64_t now = now_ms();
		for (int i = 0; i < MAX_PROCS; i++) {
			struct proc *p = &procs[i];
			if (!p->used) continue;
			if (p->out >= 0) proc_read(p, &p->out, &p->o);
			if (p->err >= 0) proc_read(p, &p->err, &p->e);
			if (p->deadline && now > p->deadline && !p->timed_out && !p->exited) {
				p->timed_out = 1;
				kill(-p->pid, SIGKILL);
			}
			if (p->exited) proc_finish(p);
		}
		if (port_fd >= 0) port_flush();
	}
}
