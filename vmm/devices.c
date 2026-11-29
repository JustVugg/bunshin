// Devices the guest talks to: a 16550 serial port for the kernel console, and virtio
// devices over MMIO: the agent port and a persistent-memory disk.
//
// All state here is protected by M.lock and lives in plain structs, so a fork()ed copy of
// the machine carries on exactly where its parent was.
#include "vmm.h"

#include <fcntl.h>
#include <poll.h>
#include <signal.h>
#include <sys/mman.h>
#include <sys/socket.h>
#include <sys/stat.h>

// ---------------------------------------------------------------- serial 16550

static int serial_has_data(struct serial *s) { return s->head != s->tail; }

static void serial_irq(struct machine *m) {
	struct serial *s = &m->com1;
	int level = ((s->ier & 1) && serial_has_data(s)) || ((s->ier & 2) && s->thr_pending);
	if (level != s->irq_level) {
		s->irq_level = level;
		irq_set(m, COM1_GSI, level);
	}
}

void serial_out(struct machine *m, int reg, uint8_t v) {
	struct serial *s = &m->com1;
	int dlab = s->lcr & 0x80;
	switch (reg) {
	case 0:
		if (dlab) {
			s->dll = v;
		} else {
			if (m->console_fd >= 0 && write(m->console_fd, &v, 1) < 0) { /* log is gone: carry on */ }
			if (m->console_echo && write(STDOUT_FILENO, &v, 1) < 0) { /* same */ }
			s->thr_pending = 1;
		}
		break;
	case 1:
		if (dlab) {
			s->dlm = v;
		} else {
			if ((v & 2) && !(s->ier & 2)) s->thr_pending = 1;
			s->ier = v & 0x0f;
		}
		break;
	case 2: s->fcr = v; break;
	case 3: s->lcr = v; break;
	case 4: s->mcr = v & 0x1f; break;
	case 7: s->scr = v; break;
	}
	serial_irq(m);
}

uint8_t serial_in(struct machine *m, int reg) {
	struct serial *s = &m->com1;
	uint8_t v = 0;
	int dlab = s->lcr & 0x80;
	switch (reg) {
	case 0:
		if (dlab) {
			v = s->dll;
		} else if (serial_has_data(s)) {
			v = s->rx[s->head];
			s->head = (s->head + 1) % sizeof s->rx;
		}
		break;
	case 1: v = dlab ? s->dlm : s->ier; break;
	case 2:
		if ((s->ier & 1) && serial_has_data(s)) {
			v = 0x04;
		} else if ((s->ier & 2) && s->thr_pending) {
			v = 0x02;
			s->thr_pending = 0;
		} else {
			v = 0x01;
		}
		if (s->fcr & 1) v |= 0xc0;
		break;
	case 3: v = s->lcr; break;
	case 4: v = s->mcr; break;
	case 5: v = 0x60 | (serial_has_data(s) ? 1 : 0); break;
	case 6:
		if (s->mcr & 0x10) // loopback test: outputs come back as inputs
			v = ((s->mcr & 0x02) ? 0x10 : 0) | ((s->mcr & 0x01) ? 0x20 : 0) | ((s->mcr & 0x04) ? 0x40 : 0) |
			    ((s->mcr & 0x08) ? 0x80 : 0);
		else
			v = 0xb0;
		break;
	case 7: v = s->scr; break;
	}
	serial_irq(m);
	return v;
}

// Bytes typed on the host, delivered to the guest console. Call with M.lock held.
void serial_feed(struct machine *m, const uint8_t *p, size_t n) {
	struct serial *s = &m->com1;
	for (size_t i = 0; i < n; i++) {
		unsigned next = (s->tail + 1) % sizeof s->rx;
		if (next == s->head) break; // full: the rest is lost
		s->rx[s->tail] = p[i];
		s->tail = next;
	}
	serial_irq(m);
}

// ---------------------------------------------------------------- virtqueues

#define VRING_DESC_F_NEXT 1
#define VRING_DESC_F_WRITE 2

// Takes the next buffer chain the driver made available. Returns 1 with the chain filled
// in, 0 when the queue is empty or not usable.
static int vq_pop(struct machine *m, struct vq *q, struct chain *c) {
	if (!q->ready || !q->num) return 0;
	uint8_t *avail = gpa(m, q->avail, 6 + 2 * q->num);
	uint8_t *desc = gpa(m, q->desc, 16 * q->num);
	if (!avail || !desc) return 0;
	if (get16(avail + 2) == q->last_avail) return 0;
	uint16_t idx = get16(avail + 4 + 2 * (q->last_avail % q->num));
	c->head = idx;
	c->nout = c->nin = 0;
	for (unsigned hops = 0; hops < q->num; hops++) {
		if (idx >= q->num) return 0;
		uint8_t *d = desc + 16 * idx;
		uint32_t len = get32(d + 8);
		uint16_t flags = get16(d + 12);
		void *p = gpa(m, get64(d), len);
		if (!p) return 0;
		if (flags & VRING_DESC_F_WRITE) {
			if (c->nin < CHAIN_MAX) c->in[c->nin++] = (struct iovec){p, len};
		} else {
			if (c->nout < CHAIN_MAX) c->out[c->nout++] = (struct iovec){p, len};
		}
		if (!(flags & VRING_DESC_F_NEXT)) break;
		idx = get16(d + 14);
	}
	q->last_avail++;
	return 1;
}

static void vq_push(struct machine *m, struct vq *q, uint16_t head, uint32_t len) {
	uint8_t *used = gpa(m, q->used, 6 + 8 * q->num);
	if (!used) return;
	uint16_t idx = get16(used + 2);
	uint8_t *e = used + 4 + 8 * (idx % q->num);
	put32(e, head);
	put32(e + 4, len);
	__sync_synchronize();
	put16(used + 2, idx + 1);
	__sync_synchronize();
}

static void vdev_interrupt(struct machine *m, struct vdev *d) {
	d->isr |= 1;
	irq_pulse(m, MMIO_GSI + d->index);
}

struct vdev *vdev_add(struct machine *m, int kind, uint32_t device_id, int nqueues) {
	if (m->nvdevs == MAX_VDEVS) die("too many virtio devices");
	struct vdev *d = &m->vdev[m->nvdevs];
	memset(d, 0, sizeof *d);
	d->kind = kind;
	d->index = m->nvdevs++;
	d->device_id = device_id;
	d->nqueues = nqueues;
	d->features = 1ULL << 32; // VIRTIO_F_VERSION_1
	return d;
}

static void port_notify(struct machine *m, int queue);
static void port_reset(struct machine *m);
static void pmem_notify(struct machine *m);
static void balloon_notify(struct machine *m, int queue);

// ---------------------------------------------------------------- virtio MMIO registers

static uint32_t vdev_read(struct machine *m, struct vdev *d, uint64_t off) {
	struct vq *q = &d->q[d->queue_sel < MAX_QUEUES ? d->queue_sel : 0];
	switch (off) {
	case 0x000: return 0x74726976; // "virt"
	case 0x004: return 2;
	case 0x008: return d->device_id;
	case 0x00c: return 0x52424c43; // vendor "BNSH"
	case 0x010: return d->features_sel == 0 ? (uint32_t)d->features : d->features_sel == 1 ? (uint32_t)(d->features >> 32) : 0;
	case 0x034: return d->queue_sel < (uint32_t)d->nqueues ? QUEUE_SIZE : 0;
	case 0x044: return q->ready;
	case 0x060: return d->isr;
	case 0x070: return d->status;
	case 0x0fc: return 0;
	}
	return 0;
}

static void vdev_write(struct machine *m, struct vdev *d, uint64_t off, uint32_t v) {
	struct vq *q = &d->q[d->queue_sel < MAX_QUEUES ? d->queue_sel : 0];
	switch (off) {
	case 0x014: d->features_sel = v; break;
	case 0x020:
		if (d->driver_features_sel == 0)
			d->driver_features = (d->driver_features & ~0xffffffffULL) | v;
		else if (d->driver_features_sel == 1)
			d->driver_features = (d->driver_features & 0xffffffffULL) | ((uint64_t)v << 32);
		break;
	case 0x024: d->driver_features_sel = v; break;
	case 0x030: d->queue_sel = v; break;
	case 0x038:
		if (v <= QUEUE_SIZE) q->num = v;
		break;
	case 0x044: q->ready = v & 1; break;
	case 0x050:
		if (v < (uint32_t)d->nqueues) {
			if (d->kind == VDEV_PORT) port_notify(m, v);
			if (d->kind == VDEV_PMEM) pmem_notify(m);
			if (d->kind == VDEV_BALLOON) balloon_notify(m, v);
		}
		break;
	case 0x064: d->isr &= ~v; break;
	case 0x070:
		d->status = v;
		if (v == 0) { // device reset
			memset(d->q, 0, sizeof d->q);
			d->isr = 0;
			d->driver_features = 0;
			if (d->kind == VDEV_PORT) port_reset(m);
		}
		break;
	case 0x080: q->desc = (q->desc & ~0xffffffffULL) | v; break;
	case 0x084: q->desc = (q->desc & 0xffffffffULL) | ((uint64_t)v << 32); break;
	case 0x090: q->avail = (q->avail & ~0xffffffffULL) | v; break;
	case 0x094: q->avail = (q->avail & 0xffffffffULL) | ((uint64_t)v << 32); break;
	case 0x0a0: q->used = (q->used & ~0xffffffffULL) | v; break;
	case 0x0a4: q->used = (q->used & 0xffffffffULL) | ((uint64_t)v << 32); break;
	}
}

// Call with M.lock held.
void mmio_access(struct machine *m, uint64_t addr, uint8_t *data, int len, int write) {
	if (!write) memset(data, 0, len);
	if (addr < MMIO_BASE || addr >= MMIO_BASE + (uint64_t)m->nvdevs * MMIO_STEP) return;
	struct vdev *d = &m->vdev[(addr - MMIO_BASE) / MMIO_STEP];
	uint64_t off = (addr - MMIO_BASE) % MMIO_STEP;
	if (off >= 0x100) { // device configuration space, read only
		if (!write)
			for (int i = 0; i < len; i++)
				if (off - 0x100 + i < (uint64_t)d->config_len) data[i] = d->config[off - 0x100 + i];
		return;
	}
	if (len != 4) return;
	if (write)
		vdev_write(m, d, off, get32(data));
	else
		put32(data, vdev_read(m, d, off));
}

// ---------------------------------------------------------------- agent port
//
// A virtio console with one "multiport" port and no console on it: inside the guest it is
// the character device /dev/vport0p0, opened by the agent. Queues: 0 host to guest,
// 1 guest to host, 2 and 3 the same for control messages.
//
// The stream in each direction is a sequence of frames: a 32-bit little-endian length,
// then that many bytes. This relay never looks inside a frame, but it only hands whole
// frames to the host client and only accepts whole frames from it. So a client can come
// and go, and a copy of the machine can start with a brand new client, without anybody
// ever seeing half a frame.

#define CONSOLE_F_MULTIPORT 1
enum { CTRL_DEVICE_READY = 0, CTRL_PORT_ADD = 1, CTRL_PORT_READY = 3, CTRL_PORT_OPEN = 6 };
#define G2H_LIMIT (96u << 20)
#define PORT_WRITE_MAX (1u << 20) // the most one guest buffer may carry

static void port_wake(struct machine *m) {
	if (m->port.wake[1] >= 0 && write(m->port.wake[1], "w", 1) < 0) { /* pipe full: already awake */ }
}

static void port_ctrl_flush(struct machine *m) {
	struct port *p = &m->port;
	struct chain c;
	int sent = 0;
	while (p->nctrl && vq_pop(m, &p->dev->q[2], &c)) {
		if (c.nin && c.in[0].iov_len >= 8) {
			put32(c.in[0].iov_base, p->ctrl[0].id);
			put16((uint8_t *)c.in[0].iov_base + 4, p->ctrl[0].event);
			put16((uint8_t *)c.in[0].iov_base + 6, p->ctrl[0].value);
			vq_push(m, &p->dev->q[2], c.head, 8);
		} else {
			vq_push(m, &p->dev->q[2], c.head, 0);
		}
		memmove(p->ctrl, p->ctrl + 1, --p->nctrl * sizeof p->ctrl[0]);
		sent = 1;
	}
	if (sent) vdev_interrupt(m, p->dev);
}

static void port_ctrl_send(struct machine *m, uint16_t event, uint16_t value) {
	struct port *p = &m->port;
	if (p->nctrl < 8) p->ctrl[p->nctrl++] = (struct ctrl_msg){0, event, value};
	port_ctrl_flush(m);
}

// Moves pending host bytes into the buffers the guest offered.
static void port_rx_fill(struct machine *m) {
	struct port *p = &m->port;
	struct chain c;
	int sent = 0;
	if (!p->guest_open) return; // the guest drops what arrives before the agent opens the port
	while (p->h2g_off < p->h2g.len && vq_pop(m, &p->dev->q[0], &c)) {
		uint32_t total = 0;
		for (int i = 0; i < c.nin && p->h2g_off < p->h2g.len; i++) {
			size_t n = p->h2g.len - p->h2g_off;
			if (n > c.in[i].iov_len) n = c.in[i].iov_len;
			memcpy(c.in[i].iov_base, p->h2g.p + p->h2g_off, n);
			p->h2g_off += n;
			total += n;
		}
		vq_push(m, &p->dev->q[0], c.head, total);
		sent = 1;
	}
	if (p->h2g_off == p->h2g.len) {
		p->h2g.len = 0;
		p->h2g_off = 0;
	}
	if (sent) vdev_interrupt(m, p->dev);
}

// Takes what the guest wrote. Stops while too much is waiting for the host client.
static void port_tx_drain(struct machine *m) {
	struct port *p = &m->port;
	struct chain c;
	int got = 0;
	while (p->g2h.len < G2H_LIMIT && vq_pop(m, &p->dev->q[1], &c)) {
		// The guest chooses these lengths. One write of the port driver is at most a few
		// pages; anything larger is not a real write, and taking it would let a hostile
		// guest make this process allocate as much memory as it likes.
		for (int i = 0; i < c.nout; i++) {
			size_t len = c.out[i].iov_len;
			if (len > PORT_WRITE_MAX) len = PORT_WRITE_MAX;
			bytes_add(&p->g2h, c.out[i].iov_base, len);
		}
		vq_push(m, &p->dev->q[1], c.head, 0);
		got = 1;
	}
	if (got) {
		vdev_interrupt(m, p->dev);
		port_wake(m);
	}
}

static void port_notify(struct machine *m, int queue) {
	struct port *p = &m->port;
	struct chain c;
	switch (queue) {
	case 0: port_rx_fill(m); break;
	case 1: port_tx_drain(m); break;
	case 2: port_ctrl_flush(m); break;
	case 3:
		while (vq_pop(m, &p->dev->q[3], &c)) {
			if (c.nout && c.out[0].iov_len >= 8) {
				uint16_t event = get16((uint8_t *)c.out[0].iov_base + 4), value = get16((uint8_t *)c.out[0].iov_base + 6);
				if (event == CTRL_DEVICE_READY && value) port_ctrl_send(m, CTRL_PORT_ADD, 0);
				if (event == CTRL_PORT_READY && value) port_ctrl_send(m, CTRL_PORT_OPEN, 1);
				if (event == CTRL_PORT_OPEN) {
					p->guest_open = value;
					port_rx_fill(m);
				}
			}
			vq_push(m, &p->dev->q[3], c.head, 0);
		}
		vdev_interrupt(m, p->dev);
		break;
	}
}

static void port_reset(struct machine *m) {
	m->port.nctrl = 0;
	m->port.guest_open = 0;
}

// How many bytes at the start of the buffer are whole frames. -1 when the stream is broken.
static ssize_t whole_frames(const struct bytes *b, size_t from) {
	size_t at = from;
	while (b->len - at >= 4) {
		uint32_t n = get32(b->p + at);
		if (n > FRAME_MAX) return -1;
		if (b->len - at - 4 < n) break;
		at += 4 + n;
	}
	return at - from;
}

static int write_all(int fd, const uint8_t *p, size_t n) {
	while (n) {
		ssize_t r = send(fd, p, n, MSG_NOSIGNAL);
		if (r < 0 && errno == EINTR) continue;
		if (r <= 0) return -1;
		p += r;
		n -= r;
	}
	return 0;
}

static void *port_thread(void *arg) {
	struct machine *m = arg;
	struct port *p = &m->port;
	struct bytes in = {0}, out = {0}; // local: partial client input, frames on their way to the client
	for (;;) {
		struct pollfd fds[3] = {{p->listen_fd, POLLIN, 0}, {p->wake[0], POLLIN, 0}, {p->client_fd, POLLIN, 0}};
		if (poll(fds, p->client_fd >= 0 ? 3 : 2, -1) < 0) {
			if (errno == EINTR) continue;
			die("agent port poll: %s", strerror(errno));
		}
		if (fds[0].revents & POLLIN) { // a new client replaces the old one
			int c = accept4(p->listen_fd, NULL, NULL, SOCK_CLOEXEC);
			if (c >= 0) {
				if (p->client_fd >= 0) close(p->client_fd);
				p->client_fd = c;
				in.len = 0;
				port_wake(m); // frames may be waiting for it
			}
			continue;
		}
		if (fds[1].revents & POLLIN) {
			char junk[64];
			if (read(p->wake[0], junk, sizeof junk) < 0) { /* nothing to drain */ }
		}
		if (p->client_fd >= 0 && (fds[2].revents & (POLLIN | POLLHUP | POLLERR))) {
			uint8_t buf[65536];
			ssize_t r = recv(p->client_fd, buf, sizeof buf, 0);
			if (r <= 0 && !(r < 0 && errno == EINTR)) {
				close(p->client_fd);
				p->client_fd = -1;
				in.len = 0;
			} else if (r > 0) {
				bytes_add(&in, buf, r);
				ssize_t whole = whole_frames(&in, 0);
				if (whole < 0) { // the client sent nonsense: drop it
					close(p->client_fd);
					p->client_fd = -1;
					in.len = 0;
				} else if (whole > 0) {
					pthread_mutex_lock(&m->lock);
					bytes_add(&p->h2g, in.p, whole);
					port_rx_fill(m);
					pthread_mutex_unlock(&m->lock);
					bytes_drop(&in, whole);
				}
			}
		}
		// Guest to host: move whole frames out under the lock, then write them unlocked.
		pthread_mutex_lock(&m->lock);
		ssize_t whole = whole_frames(&p->g2h, 0);
		if (whole < 0) {
			logf_("agent port: broken frame from the guest, stream dropped");
			p->g2h.len = 0;
			whole = 0;
		}
		// With no client connected frames wait here, up to the limit; past it the oldest go.
		if (p->client_fd >= 0 || p->g2h.len >= G2H_LIMIT) {
			out.len = 0;
			if (whole) {
				bytes_add(&out, p->g2h.p, whole);
				bytes_drop(&p->g2h, whole);
				port_tx_drain(m);
			} else if (p->g2h.len >= G2H_LIMIT) {
				p->g2h.len = 0; // one frame larger than everything we may hold
			}
		} else {
			out.len = 0;
		}
		pthread_mutex_unlock(&m->lock);
		if (out.len && p->client_fd >= 0 && write_all(p->client_fd, out.p, out.len) < 0) {
			close(p->client_fd);
			p->client_fd = -1;
			in.len = 0;
		}
		if (out.len) port_wake(m); // there may be more
	}
	return NULL;
}

void port_init(struct machine *m) {
	struct port *p = &m->port;
	memset(p, 0, sizeof *p);
	p->dev = vdev_add(m, VDEV_PORT, 3, 4);
	p->dev->features |= 1ULL << CONSOLE_F_MULTIPORT;
	put32(p->dev->config + 4, 1); // max_nr_ports
	p->dev->config_len = 12;
	p->listen_fd = p->client_fd = p->wake[0] = p->wake[1] = -1;
}

void port_start(struct machine *m) {
	struct port *p = &m->port;
	char path[512];
	vm_path(path, sizeof path, m->name, "agent.sock");
	p->listen_fd = unix_listen(path);
	if (pipe2(p->wake, O_CLOEXEC | O_NONBLOCK) < 0) die("pipe: %s", strerror(errno));
	if (pthread_create(&p->thread, NULL, port_thread, m) != 0) die("cannot start the agent port thread");
	pthread_detach(p->thread);
	port_wake(m);
}

// In a fresh copy: the sockets and the pipe belong to the parent, the byte streams and the
// virtio state are ours and stay as they are.
void port_child(struct machine *m) {
	struct port *p = &m->port;
	if (p->listen_fd >= 0) close(p->listen_fd);
	if (p->client_fd >= 0) close(p->client_fd);
	if (p->wake[0] >= 0) close(p->wake[0]);
	if (p->wake[1] >= 0) close(p->wake[1]);
	p->listen_fd = p->client_fd = p->wake[0] = p->wake[1] = -1;
}

// ---------------------------------------------------------------- pmem disk
//
// The disk image is mapped into this process and shown to the guest as persistent memory
// (/dev/pmem0). The mapping is private: the guest reads straight from the host page
// cache, shared by every machine using the same image, and what it writes stays in pages
// of its own. A copy made with fork() gets the same deal for free, so there is no overlay
// file and no chain of snapshots to manage. With "shared" writes reach the image file
// instead: that is how images are built.

static void pmem_notify(struct machine *m) {
	struct pmem *pm = &m->pmem;
	struct chain c;
	int got = 0;
	while (vq_pop(m, &pm->dev->q[0], &c)) {
		uint32_t ret = 0;
		if (pm->shared && msync(pm->map, pm->file_size, MS_SYNC) < 0) ret = 1; // the only request is "flush"
		if (c.nin && c.in[0].iov_len >= 4) put32(c.in[0].iov_base, ret);
		vq_push(m, &pm->dev->q[0], c.head, 4);
		got = 1;
	}
	if (got) vdev_interrupt(m, pm->dev);
}

void pmem_init(struct machine *m, const char *path, int shared) {
	struct pmem *pm = &m->pmem;
	int fd = open(path, (shared ? O_RDWR : O_RDONLY) | O_CLOEXEC);
	if (fd < 0) die("cannot open disk image %s: %s", path, strerror(errno));
	struct stat st;
	if (fstat(fd, &st) < 0 || st.st_size < 4096) die("disk image %s is not usable", path);
	const uint64_t align = 2u << 20;
	pm->file_size = st.st_size & ~4095ULL;
	pm->file_mtime = st.st_mtime;
	pm->size = (pm->file_size + align - 1) & ~(align - 1);
	// Reserve the rounded size, then lay the file over its start.
	pm->map = mmap(NULL, pm->size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS | MAP_NORESERVE, -1, 0);
	if (pm->map == MAP_FAILED) die("mmap disk: %s", strerror(errno));
	if (mmap(pm->map, pm->file_size, PROT_READ | PROT_WRITE, (shared ? MAP_SHARED : MAP_PRIVATE) | MAP_FIXED | MAP_NORESERVE,
	         fd, 0) == MAP_FAILED)
		die("mmap disk image %s: %s", path, strerror(errno));
	pm->fd = shared ? -1 : open(path, O_RDONLY | O_CLOEXEC);
	close(fd);
	pm->shared = shared;
	snprintf(pm->path, sizeof pm->path, "%s", path);
	uint64_t top = HIGH_RAM_BASE + m->high_size;
	pm->gpa = (top + (1ULL << 30) - 1) & ~((1ULL << 30) - 1);
	pm->dev = vdev_add(m, VDEV_PMEM, 27, 1);
	put64(pm->dev->config, pm->gpa);
	put64(pm->dev->config + 8, pm->size);
	pm->dev->config_len = 16;
}

// ---------------------------------------------------------------- memory given back
//
// A virtio balloon used only for "free page reporting": the guest tells us which blocks
// of its memory are free, and we drop them. The pages go back to the host at once; if the
// guest touches them again it gets fresh zero pages. Nothing is ever inflated: the guest
// keeps all the memory it was promised, it just stops holding on to what it is not using.

#define BALLOON_F_PAGE_REPORTING 5

static void balloon_notify(struct machine *m, int queue) {
	struct vdev *d = m->balloon;
	struct chain c;
	int got = 0;
	while (vq_pop(m, &d->q[queue], &c)) {
		// Reports arrive as buffers the device may write: each one is a free block.
		// (Which queue carries them depends on the guest kernel version, so any will do.)
		for (int i = 0; i < c.nin; i++) {
			uintptr_t a = (uintptr_t)c.in[i].iov_base;
			size_t len = c.in[i].iov_len & ~4095UL;
			if ((a & 4095) || !len) continue;
			if (madvise((void *)a, len, MADV_DONTNEED) == 0) m->returned += len;
		}
		vq_push(m, &d->q[queue], c.head, 0);
		got = 1;
	}
	if (got) vdev_interrupt(m, d);
}

void balloon_init(struct machine *m) {
	m->balloon = vdev_add(m, VDEV_BALLOON, 5, MAX_QUEUES);
	m->balloon->features |= 1ULL << BALLOON_F_PAGE_REPORTING;
	m->balloon->config_len = 8; // num_pages and actual, both zero
}
