// bunshin-vmm: runs one virtual machine per process and answers a few commands on a
// control socket. The interesting one is CLONE: a live copy of the running machine made
// with fork(), ready in milliseconds, sharing all memory and disk with its parent.
#include "vmm.h"

#include <dirent.h>
#include <fcntl.h>
#include <signal.h>
#include <sys/socket.h>
#include <sys/file.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <termios.h>

struct machine M;

static struct vm_state saved_vm;
static struct cpu_state *saved_cpus;

// ---------------------------------------------------------------- shutdown

static struct termios tty_before;
static int tty_changed;

static void remove_sockets(void) {
	char p[512];
	vm_path(p, sizeof p, M.name, "ctl.sock");
	unlink(p);
	vm_path(p, sizeof p, M.name, "agent.sock");
	unlink(p);
	vm_path(p, sizeof p, M.name, "lock");
	unlink(p);
}

__attribute__((noreturn)) static void leave(int code) {
	if (tty_changed) tcsetattr(STDIN_FILENO, TCSANOW, &tty_before);
	remove_sockets();
	_exit(code);
}

static void on_term(int s) { leave(0); }
static void on_kick(int s) {} // only there to interrupt KVM_RUN

// ---------------------------------------------------------------- virtual CPUs

// Stops every vCPU outside KVM_RUN, where its state is complete and can be read.
static void park_all(struct machine *m) {
	pthread_mutex_lock(&m->park_lock);
	m->park_req = 1;
	for (int i = 0; i < m->ncpus; i++) {
		m->cpu[i].run->immediate_exit = 1;
		pthread_kill(m->cpu[i].thread, SIGUSR1);
	}
	while (m->parked < m->ncpus) pthread_cond_wait(&m->park_cond, &m->park_lock);
	pthread_mutex_unlock(&m->park_lock);
}

static void unpark_all(struct machine *m) {
	pthread_mutex_lock(&m->park_lock);
	m->park_req = 0;
	pthread_cond_broadcast(&m->park_cond);
	pthread_mutex_unlock(&m->park_lock);
}

static void port_io(struct machine *m, uint16_t port, int write, int size, uint8_t *data) {
	if (port >= COM1_PORT && port < COM1_PORT + 8) {
		if (write)
			serial_out(m, port - COM1_PORT, data[0]);
		else
			data[0] = serial_in(m, port - COM1_PORT);
		return;
	}
	if (write) {
		if (port == SLEEP_PORT && (data[0] & 0x20)) { // ACPI power off
			m->done = 1;
			m->exit_code = 0;
		}
		// Reset: the ACPI reset register, or the old keyboard controller pulse.
		if ((port == RESET_PORT && (data[0] & 0x04)) || (port == 0x64 && data[0] == 0xfe)) {
			m->done = 1;
			m->exit_code = 0;
		}
		return;
	}
	memset(data, 0xff, size); // nothing lives on the other ports
}

static void *vcpu_thread(void *arg) {
	struct vcpu *c = arg;
	struct machine *m = &M;
	for (;;) {
		pthread_mutex_lock(&m->park_lock);
		if (m->park_req) {
			c->run->immediate_exit = 0;
			m->parked++;
			pthread_cond_broadcast(&m->park_cond);
			while (m->park_req) pthread_cond_wait(&m->park_cond, &m->park_lock);
			m->parked--;
		}
		pthread_mutex_unlock(&m->park_lock);

		if (ioctl(c->fd, KVM_RUN, 0) < 0) {
			if (errno == EINTR || errno == EAGAIN) {
				c->run->immediate_exit = 0;
				continue;
			}
			die("KVM_RUN: %s", strerror(errno));
		}
		struct kvm_run *r = c->run;
		pthread_mutex_lock(&m->lock);
		switch (r->exit_reason) {
		case KVM_EXIT_IO: {
			uint8_t *data = (uint8_t *)r + r->io.data_offset;
			for (uint32_t i = 0; i < r->io.count; i++, data += r->io.size)
				port_io(m, r->io.port, r->io.direction == KVM_EXIT_IO_OUT, r->io.size, data);
			break;
		}
		case KVM_EXIT_MMIO: mmio_access(m, r->mmio.phys_addr, r->mmio.data, r->mmio.len, r->mmio.is_write); break;
		case KVM_EXIT_HLT: break;
		case KVM_EXIT_SHUTDOWN:
			logf_("the guest crashed (triple fault)");
			m->done = 1;
			m->exit_code = 3;
			break;
		case KVM_EXIT_FAIL_ENTRY:
			die("the virtual CPU could not start (hardware reason 0x%llx)",
			    (unsigned long long)r->fail_entry.hardware_entry_failure_reason);
		case KVM_EXIT_INTERNAL_ERROR: die("KVM internal error (code %u)", r->internal.suberror);
		default: die("unhandled KVM exit %u", r->exit_reason);
		}
		pthread_mutex_unlock(&m->lock);
		if (m->done) {
			logf_("guest stopped after %.0f ms", now_ms() - m->t_start);
			leave(m->exit_code);
		}
	}
	return NULL;
}

static void start_vcpus(struct machine *m) {
	for (int i = 0; i < m->ncpus; i++)
		if (pthread_create(&m->cpu[i].thread, NULL, vcpu_thread, &m->cpu[i]) != 0) die("cannot start a vCPU thread");
}

// ---------------------------------------------------------------- console on the terminal

static void *stdin_thread(void *arg) {
	struct machine *m = arg;
	uint8_t buf[256];
	for (;;) {
		ssize_t n = read(STDIN_FILENO, buf, sizeof buf);
		if (n <= 0) return NULL;
		for (ssize_t i = 0; i < n; i++)
			if (buf[i] == 0x1d && tty_changed) { // Ctrl+]
				logf_("closed from the keyboard");
				leave(130);
			}
		pthread_mutex_lock(&m->lock);
		serial_feed(m, buf, n);
		pthread_mutex_unlock(&m->lock);
	}
}

// ---------------------------------------------------------------- machine directory

static void open_logs(struct machine *m, int redirect_stderr) {
	char p[512];
	vm_path(p, sizeof p, m->name, NULL);
	make_dirs(p);
	vm_path(p, sizeof p, m->name, "console.log");
	m->console_fd = open(p, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0600);
	if (redirect_stderr) {
		vm_path(p, sizeof p, m->name, "vmm.log");
		int log = open(p, O_WRONLY | O_CREAT | O_TRUNC, 0600), null = open("/dev/null", O_RDONLY);
		if (log < 0 || null < 0) _exit(1);
		dup2(null, STDIN_FILENO);
		dup2(log, STDOUT_FILENO);
		dup2(log, STDERR_FILENO);
		close(null);
		close(log);
	}
}

static void write_meta(struct machine *m) {
	const char *parent = m->parent;
	char p[512], buf[1024];
	vm_path(p, sizeof p, m->name, "meta");
	int n = snprintf(buf, sizeof buf, "name=%s\npid=%d\ncpus=%d\nmem_mib=%llu\ndisk=%s\nparent=%s\n", m->name, getpid(), m->ncpus,
	                 (unsigned long long)(m->ram_size >> 20), m->pmem.path, parent);
	int fd = open(p, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0600);
	if (fd < 0 || write(fd, buf, n) < 0) logf_("cannot write %s", p);
	if (fd >= 0) close(fd);
}

// Every machine holds a lock on a file in its directory for as long as it lives. Whoever
// can take that lock knows the name is free. (It used to ask the control socket, but a
// confined engine may no longer connect to anything.)
static int lock_open(const char *name) {
	char p[512];
	vm_path(p, sizeof p, name, NULL);
	make_dirs(p);
	vm_path(p, sizeof p, name, "lock");
	return open(p, O_RDWR | O_CREAT | O_CLOEXEC, 0600);
}

static int vm_alive(const char *name) {
	int fd = lock_open(name);
	if (fd < 0) return 0;
	int taken = flock(fd, LOCK_EX | LOCK_NB) < 0;
	close(fd); // also lets go of the lock if we got it
	return taken;
}

static void take_name(struct machine *m) {
	m->lock_fd = lock_open(m->name);
	if (m->lock_fd < 0 || flock(m->lock_fd, LOCK_EX | LOCK_NB) < 0) die("a machine named %s is already running", m->name);
}

static void open_control(struct machine *m) {
	char p[512];
	vm_path(p, sizeof p, m->name, "ctl.sock");
	m->ctl_fd = unix_listen(p);
}

// ---------------------------------------------------------------- live copy
//
// The copy is a fork() of this process. The child inherits guest memory and disk as
// copy-on-write and the device state as it is; it only has to rebuild what lives in the
// host kernel (VM, CPUs, interrupt controllers) and put the saved state back.
// Returns 1 in the child, 0 in the parent.
static int do_clone(struct machine *m, const char *name, int client, char *reply, size_t n) {
	double t0 = now_ms();
	if (vm_alive(name)) {
		snprintf(reply, n, "ERR a machine named %s is already running", name);
		return 0;
	}
	int was_paused = m->paused;
	if (!was_paused) park_all(m);
	pthread_mutex_lock(&m->lock); // no other thread may be halfway through a device
	kvm_save(m, &saved_vm, saved_cpus);
	double t1 = now_ms();

	int tube[2];
	if (pipe(tube) < 0) die("pipe: %s", strerror(errno));
	char parent[64];
	snprintf(parent, sizeof parent, "%.60s", m->name);
	pid_t child = fork();
	if (child == 0) {
		// Only this thread exists here. Locks and thread bookkeeping start from scratch.
		pthread_mutex_init(&m->lock, NULL);
		pthread_mutex_init(&m->park_lock, NULL);
		pthread_cond_init(&m->park_cond, NULL);
		m->parked = 0;
		m->park_req = was_paused;
		close(tube[0]);
		close(client);
		setsid();
		tty_changed = 0;
		m->console_echo = 0;
		kvm_close(m);
		close(m->ctl_fd);
		port_child(m);
		if (m->console_fd >= 0) close(m->console_fd);
		close(m->lock_fd); // the parent's lock stays the parent's

		snprintf(m->name, sizeof m->name, "%.60s", name);
		take_name(m);
		open_logs(m, 1);
		kvm_open(m);
		kvm_restore(m, &saved_vm, saved_cpus);
		vmgenid_bump(m); // new randomness for the copy, before it runs a single instruction
		sandbox_own_core(); // and cores of its own, not its parent's
		m->t_start = now_ms();
		snprintf(m->parent, sizeof m->parent, "%s", parent);
		write_meta(m);
		start_vcpus(m);
		port_start(m);
		open_control(m);
		if (write(tube[1], "1", 1) < 0) _exit(1);
		close(tube[1]);
		return 1;
	}
	pthread_mutex_unlock(&m->lock);
	if (!was_paused) unpark_all(m);
	double t2 = now_ms();
	close(tube[1]);
	if (child < 0) {
		close(tube[0]);
		snprintf(reply, n, "ERR fork: %s", strerror(errno));
		return 0;
	}
	char ok = 0;
	ssize_t r;
	do r = read(tube[0], &ok, 1);
	while (r < 0 && errno == EINTR);
	close(tube[0]);
	if (r != 1 || ok != '1')
		snprintf(reply, n, "ERR the copy %s did not start (see its vmm.log)", name);
	else
		snprintf(reply, n, "OK name=%s pid=%d save_ms=%.2f stopped_ms=%.2f total_ms=%.2f", name, child, t1 - t0, t2 - t0,
		         now_ms() - t0);
	return 0;
}

// ---------------------------------------------------------------- saving to a file
//
// A machine saved to a file can be started again later, after this process is gone and
// even after the computer has restarted. The file holds the state KVM keeps, the device
// state, and only the pages that matter: memory the guest has touched, and the disk pages
// it has written (the rest of the disk is still in the image).

#define SAVE_MAGIC "BUNSHIN-MACHINE\x01"

struct save_head {
	char magic[16];
	uint32_t ncpus, nvdevs, has_disk, port_open;
	uint64_t ram_size, disk_file_size;
	int64_t disk_mtime;
	char disk[512], parent[64];
	uint64_t g2h_len, h2g_len, h2g_off;
	uint32_t nctrl, pad;
};

#define REC_DISK (1ULL << 63)
#define REC_END (~0ULL)

static int all_zero(const uint8_t *p) {
	static const uint8_t zero[4096];
	return memcmp(p, zero, 4096) == 0;
}

// Writes the pages of a region that are worth keeping, as runs: address, count, data.
// For memory that is every page that is not all zeros. For the disk it is every page that
// differs from the image, which is exactly what the guest wrote. Nothing here needs /proc,
// which a confined engine cannot open.
static int save_region(FILE *f, uint8_t *base, uint64_t size, uint64_t tag, int image_fd, uint64_t image_size) {
	enum { CHUNK = 256 };
	static uint8_t ref[CHUNK * 4096];
	uint64_t npages = size >> 12, run_start = 0, run_len = 0;
	for (uint64_t at = 0; at <= npages; at += CHUNK) {
		uint64_t n = npages - at < CHUNK ? npages - at : CHUNK;
		if (n && image_fd >= 0) {
			memset(ref, 0, n * 4096);
			uint64_t off = at << 12;
			size_t left = 0;
			if (off < image_size) left = image_size - off < n * 4096 ? (size_t)(image_size - off) : (size_t)(n * 4096);
			if (left > sizeof ref) left = sizeof ref;
			for (uint8_t *to = ref; left;) {
				ssize_t r = pread(image_fd, to, left, off);
				if (r < 0 && errno == EINTR) continue;
				if (r <= 0 || (size_t)r > left) return -1;
				to += r;
				off += r;
				left -= r;
			}
		}
		for (uint64_t i = 0; i <= n; i++) {
			uint64_t pg = at + i;
			int keep = 0;
			if (i < n) keep = image_fd >= 0 ? memcmp(base + (pg << 12), ref + (i << 12), 4096) != 0 : !all_zero(base + (pg << 12));
			if (keep && run_len && run_start + run_len == pg && run_len < 65536) {
				run_len++;
				continue;
			}
			if (run_len) {
				uint64_t rec[2] = {tag | (run_start << 12), run_len};
				if (fwrite(rec, 16, 1, f) != 1 || fwrite(base + (run_start << 12), 4096, run_len, f) != run_len) return -1;
				run_len = 0;
			}
			if (keep) {
				run_start = pg;
				run_len = 1;
			}
		}
		if (n < CHUNK) break;
	}
	return 0;
}

// The machine is written to the connection the request came on, never to a file of the
// engine's choosing: whoever asked decides where it goes, and can encrypt it on the way.
// The stream ends with an end record; a reader that does not find it knows it was cut.
static void do_save(struct machine *m, int out) {
	int was_paused = m->paused;
	if (!was_paused) park_all(m);
	pthread_mutex_lock(&m->lock);
	kvm_save(m, &saved_vm, saved_cpus);

	struct save_head h = {.ncpus = m->ncpus, .nvdevs = m->nvdevs, .has_disk = m->pmem.map != NULL, .port_open = m->port.guest_open,
		.ram_size = m->ram_size, .disk_file_size = m->pmem.file_size, .disk_mtime = m->pmem.file_mtime,
		.g2h_len = m->port.g2h.len, .h2g_len = m->port.h2g.len, .h2g_off = m->port.h2g_off, .nctrl = m->port.nctrl};
	memcpy(h.magic, SAVE_MAGIC, 16);
	snprintf(h.disk, sizeof h.disk, "%s", m->pmem.path);
	snprintf(h.parent, sizeof h.parent, "%s", m->parent);
	int fd = dup(out);
	FILE *f = fd >= 0 ? fdopen(fd, "wb") : NULL;
	int ok = f != NULL;
	ok = ok && fwrite(&h, sizeof h, 1, f) == 1 && fwrite(&saved_vm, sizeof saved_vm, 1, f) == 1 &&
	     fwrite(saved_cpus, sizeof *saved_cpus, m->ncpus, f) == (size_t)m->ncpus && fwrite(&m->com1, sizeof m->com1, 1, f) == 1 &&
	     fwrite(m->vdev, sizeof m->vdev, 1, f) == 1 && fwrite(m->port.ctrl, sizeof m->port.ctrl, 1, f) == 1 &&
	     (!h.g2h_len || fwrite(m->port.g2h.p, h.g2h_len, 1, f) == 1) && (!h.h2g_len || fwrite(m->port.h2g.p, h.h2g_len, 1, f) == 1);
	ok = ok && save_region(f, m->ram, m->ram_size, 0, -1, 0) == 0;
	if (ok && h.has_disk) ok = m->pmem.fd >= 0 && save_region(f, m->pmem.map, m->pmem.size, REC_DISK, m->pmem.fd, m->pmem.file_size) == 0;
	uint64_t end[2] = {REC_END, 0};
	if (ok && fwrite(end, 16, 1, f) != 1) ok = 0; // only a complete save gets its end record
	if (f) fclose(f);
	pthread_mutex_unlock(&m->lock);
	if (!was_paused) unpark_all(m);
	if (!ok) logf_("save: interrupted");
}

static void need(FILE *f, void *p, size_t n, const char *path) {
	if (n && fread(p, n, 1, f) != 1) die("%s is cut short or not a saved machine", path);
}

// Rebuilds a machine from a file written by do_save. The devices are created exactly as
// when the machine first started, then their saved state is laid over them.
static void load_saved(struct machine *m, const char *path) {
	FILE *f = strcmp(path, "-") ? fopen(path, "rb") : stdin; // "-": handed to us on standard input
	if (!f) die("cannot open %s: %s", path, strerror(errno));
	struct save_head h;
	need(f, &h, sizeof h, path);
	if (memcmp(h.magic, SAVE_MAGIC, 16) != 0) die("%s is not a saved machine (or was saved by another version)", path);
	if (h.ncpus < 1 || h.ncpus > MAX_VCPUS || h.nvdevs > MAX_VDEVS || h.nctrl > 8) die("%s: damaged header", path);
	h.disk[sizeof h.disk - 1] = h.parent[sizeof h.parent - 1] = 0;
	m->ncpus = h.ncpus;
	snprintf(m->parent, sizeof m->parent, "%s", h.parent);
	saved_cpus = calloc(m->ncpus, sizeof *saved_cpus);
	if (!saved_cpus) die("out of memory");

	ram_alloc(m, h.ram_size >> 20);
	port_init(m);
	if (h.has_disk) {
		pmem_init(m, h.disk, 0);
		if (m->pmem.file_size != h.disk_file_size || m->pmem.file_mtime != h.disk_mtime)
			die("the disk image %s has changed since this machine was saved: it cannot be started again", h.disk);
	}
	balloon_init(m);
	if ((uint32_t)m->nvdevs != h.nvdevs) die("%s was saved by a different version of the engine", path);

	need(f, &saved_vm, sizeof saved_vm, path);
	need(f, saved_cpus, sizeof *saved_cpus * m->ncpus, path);
	need(f, &m->com1, sizeof m->com1, path);
	need(f, m->vdev, sizeof m->vdev, path);
	need(f, m->port.ctrl, sizeof m->port.ctrl, path);
	// Nothing read from the file may point outside what the devices really have.
	static const int kinds[] = {VDEV_PORT, VDEV_PMEM, VDEV_BALLOON}, queues[] = {4, 1, MAX_QUEUES};
	for (int i = 0, k = 0; i < m->nvdevs; i++, k++) {
		if (i == 1 && !h.has_disk) k++;
		struct vdev *d = &m->vdev[i];
		if (d->kind != kinds[k] || d->index != i || d->nqueues != queues[k] || d->config_len < 0 || d->config_len > (int)sizeof d->config)
			die("%s: damaged device state", path);
		for (int q = 0; q < MAX_QUEUES; q++)
			if (d->q[q].num > QUEUE_SIZE) die("%s: damaged queue state", path);
	}
	m->port.nctrl = h.nctrl;
	m->port.guest_open = h.port_open;
	if (h.g2h_len > (256u << 20) || h.h2g_len > (256u << 20)) die("%s: damaged header", path);
	uint8_t *tmp = malloc((h.g2h_len > h.h2g_len ? h.g2h_len : h.h2g_len) + 1);
	need(f, tmp, h.g2h_len, path);
	bytes_add(&m->port.g2h, tmp, h.g2h_len);
	need(f, tmp, h.h2g_len, path);
	bytes_add(&m->port.h2g, tmp, h.h2g_len);
	m->port.h2g_off = h.h2g_off;
	free(tmp);

	for (;;) {
		uint64_t rec[2];
		need(f, rec, 16, path);
		if (rec[0] == REC_END) break;
		int disk = (rec[0] & REC_DISK) != 0;
		uint64_t off = rec[0] & ~REC_DISK, len = rec[1] << 12;
		uint8_t *base = disk ? m->pmem.map : m->ram;
		uint64_t limit = disk ? m->pmem.size : m->ram_size;
		if (!base || off > limit || len > limit - off) die("%s: damaged page record", path);
		need(f, base + off, len, path);
	}
	fclose(f);
}

// ---------------------------------------------------------------- control socket
//
// One line in, one line out. Commands: STATUS, CLONE <name>, PAUSE, RESUME, SEAL, STOP; and SAVE,
// whose answer is the saved machine.

static void control_loop(struct machine *m) {
	for (;;) {
		int c = accept4(m->ctl_fd, NULL, NULL, SOCK_CLOEXEC);
		if (c < 0) {
			if (errno == EINTR) continue;
			die("control socket: %s", strerror(errno));
		}
		char line[700] = "", reply[900];
		size_t n = 0;
		while (n < sizeof line - 1) {
			ssize_t r = read(c, line + n, 1);
			if (r <= 0 || line[n] == '\n') break;
			n++;
		}
		line[n] = 0;
		if (!n) { // a probe: somebody only wanted to know we are alive
			close(c);
			continue;
		}

		if (!strcmp(line, "STATUS")) {
			snprintf(reply, sizeof reply,
			         "OK name=%s pid=%d state=%s cpus=%d mem_mib=%llu agent=%d uptime_ms=%.0f returned_kb=%llu",
			         m->name, getpid(), m->paused ? "paused" : "running", m->ncpus, (unsigned long long)(m->ram_size >> 20), m->port.guest_open, now_ms() - m->t_start, (unsigned long long)(m->returned >> 10));
		} else if (!strcmp(line, "STOP")) {
			if (write(c, "OK\n", 3) < 0) { /* the client left */ }
			leave(0);
		} else if (!strcmp(line, "PAUSE")) {
			if (!m->paused) {
				park_all(m);
				m->paused = 1;
			}
			snprintf(reply, sizeof reply, "OK state=paused");
		} else if (!strcmp(line, "RESUME")) {
			if (m->paused) {
				// Tell the guest it was stopped on purpose, so its watchdogs stay quiet.
				for (int i = 0; i < m->ncpus; i++) ioctl(m->cpu[i].fd, KVM_KVMCLOCK_CTRL, 0);
				m->paused = 0;
				unpark_all(m);
			}
			snprintf(reply, sizeof reply, "OK state=running");
		} else if (!strcmp(line, "SAVE")) { // the answer is the machine itself, as a stream
			do_save(m, c);
			close(c);
			continue;
		} else if (!strcmp(line, "SEAL")) {
			if (sandbox_seal(m) < 0)
				snprintf(reply, sizeof reply, "ERR cannot seal: %s", strerror(errno));
			else
				snprintf(reply, sizeof reply, "OK sealed=1");
		} else if (!strncmp(line, "CLONE ", 6) && m->sealed) {
			snprintf(reply, sizeof reply, "ERR this machine is sealed into its own directory and cannot be copied: copy the template");
		} else if (!strncmp(line, "CLONE ", 6) && valid_name(line + 6)) {
			if (do_clone(m, line + 6, c, reply, sizeof reply)) continue; // we are the copy
		} else {
			snprintf(reply, sizeof reply, "ERR unknown command");
		}
		size_t len = strlen(reply);
		reply[len++] = '\n';
		if (write(c, reply, len) < 0) { /* the client left */ }
		close(c);
	}
}

// ---------------------------------------------------------------- commands

static void usage(void) {
	fprintf(stderr,
	        "bunshin-vmm " VMM_VERSION " - the bunshin engine\n\n"
	        "  bunshin-vmm run --name NAME --kernel BZIMAGE [options]\n"
	        "      --disk IMAGE      ext4 image used as the root disk (writes stay private)\n"
	        "      --disk-shared     writes reach the image file (to build images)\n"
	        "      --mem MIB         guest memory, default 1024\n"
	        "      --cpus N          virtual CPUs, default 2\n"
	        "      --append TEXT     extra kernel command line\n"
	        "      --initrd FILE     use this initramfs instead of the built-in agent\n"
	        "      --console         guest console on this terminal (Ctrl+] quits)\n"
	        "  bunshin-vmm restore --name NAME --file FILE   start a saved machine again (\"-\": standard input)\n"
	        "  bunshin-vmm ctl NAME STATUS|PAUSE|RESUME|STOP\n"
	        "  bunshin-vmm ctl NAME SAVE > FILE      write the machine out (it keeps running)\n"
	        "  bunshin-vmm ctl NAME SEAL             confine a machine to its own directory, for good\n"
	        "  bunshin-vmm ctl NAME CLONE NEWNAME    live copy of a running machine\n"
	        "  bunshin-vmm list                      running machines\n");
	exit(2);
}

static int send_command(const char *name, const char *cmd, int quiet) {
	char p[512], buf[512];
	vm_path(p, sizeof p, name, "ctl.sock");
	int fd = unix_connect(p);
	if (fd < 0) {
		if (!quiet) fprintf(stderr, "bunshin-vmm: no running machine named %s\n", name);
		return 1;
	}
	snprintf(buf, sizeof buf, "%s\n", cmd);
	if (write(fd, buf, strlen(buf)) < 0) return 1;
	if (!strcmp(cmd, "SAVE")) { // not a line: the machine itself
		ssize_t r;
		while ((r = read(fd, buf, sizeof buf)) > 0)
			if (fwrite(buf, 1, r, stdout) != (size_t)r) return 1;
		close(fd);
		return 0;
	}
	size_t n = 0;
	ssize_t r;
	while (n < sizeof buf - 1 && (r = read(fd, buf + n, sizeof buf - 1 - n)) > 0) n += r;
	buf[n] = 0;
	close(fd);
	fputs(buf, stdout);
	return strncmp(buf, "OK", 2) != 0;
}

static int cmd_list(void) {
	char root[300], dir[400];
	state_root(root, sizeof root);
	snprintf(dir, sizeof dir, "%s/vms", root);
	DIR *d = opendir(dir);
	if (!d) return 0;
	struct dirent *e;
	while ((e = readdir(d)))
		if (e->d_name[0] != '.' && valid_name(e->d_name)) send_command(e->d_name, "STATUS", 1);
	closedir(d);
	return 0;
}

static int cmd_run(int argc, char **argv) {
	const char *name = NULL, *kernel = NULL, *disk = NULL, *initrd = NULL, *append = "";
	int mem = 1024, cpus = 2, console = 0, shared = 0;
	for (int i = 2; i < argc; i++) {
		const char *a = argv[i], *v = i + 1 < argc ? argv[i + 1] : NULL;
		if (!strcmp(a, "--console")) {
			console = 1;
		} else if (!strcmp(a, "--disk-shared")) {
			shared = 1;
		} else if (!v) {
			usage();
		} else {
			if (!strcmp(a, "--name")) name = v;
			else if (!strcmp(a, "--kernel")) kernel = v;
			else if (!strcmp(a, "--disk")) disk = v;
			else if (!strcmp(a, "--initrd")) initrd = v;
			else if (!strcmp(a, "--append")) append = v;
			else if (!strcmp(a, "--mem")) mem = atoi(v);
			else if (!strcmp(a, "--cpus")) cpus = atoi(v);
			else usage();
			i++;
		}
	}
	if (!name || !kernel) usage();
	if (!valid_name(name)) die("invalid name '%s': lowercase letters, digits and dashes, 40 characters at most", name);
	if (mem < 64 || mem > 1024 * 1024) die("--mem must be between 64 and 1048576 MiB");
	if (cpus < 1 || cpus > MAX_VCPUS) die("--cpus must be between 1 and %d", MAX_VCPUS);
	if (vm_alive(name)) die("a machine named %s is already running", name);

	struct machine *m = &M;
	snprintf(m->name, sizeof m->name, "%.60s", name);
	m->ncpus = cpus;
	m->console_echo = console;
	m->t_start = now_ms();
	pthread_mutex_init(&m->lock, NULL);
	pthread_mutex_init(&m->park_lock, NULL);
	pthread_cond_init(&m->park_cond, NULL);
	saved_cpus = calloc(cpus, sizeof *saved_cpus);
	if (!saved_cpus) die("out of memory");

	signal(SIGPIPE, SIG_IGN);
	signal(SIGCHLD, SIG_IGN); // copies are not waited for
	struct sigaction kick = {.sa_handler = on_kick}, term = {.sa_handler = on_term};
	sigaction(SIGUSR1, &kick, NULL);
	sigaction(SIGTERM, &term, NULL);
	sigaction(SIGINT, &term, NULL);

	take_name(m);
	ram_alloc(m, mem);
	port_init(m);
	if (disk) pmem_init(m, disk, shared);
	balloon_init(m);
	open_logs(m, 0);
	kvm_open(m);

	char cmdline[CMDLINE_MAX];
	snprintf(cmdline, sizeof cmdline, "console=ttyS0 reboot=acpi panic=-1 pci=off quiet transparent_hugepage=never%s %s",
	         disk ? " bunshin.root=/dev/pmem0" : "", append);
	kvm_boot_cpus(m, load_kernel(m, kernel, initrd, cmdline));
	write_meta(m);
	if (nice(5) < 0) { /* not vital */ }
	sandbox_enter(m); // from here on this process can do little besides running the machine

	if (console && isatty(STDIN_FILENO)) {
		struct termios raw;
		tcgetattr(STDIN_FILENO, &tty_before);
		raw = tty_before;
		cfmakeraw(&raw);
		raw.c_oflag |= OPOST | ONLCR;
		tcsetattr(STDIN_FILENO, TCSANOW, &raw);
		tty_changed = 1;
	}
	if (console) {
		pthread_t t;
		if (pthread_create(&t, NULL, stdin_thread, m) == 0) pthread_detach(t);
	}
	start_vcpus(m);
	port_start(m);
	open_control(m);
	control_loop(m);
	return 0;
}

// Starts a machine again from a file written by SAVE.
static int cmd_restore(int argc, char **argv) {
	const char *name = NULL, *file = NULL;
	for (int i = 2; i + 1 < argc; i += 2) {
		if (!strcmp(argv[i], "--name")) name = argv[i + 1];
		else if (!strcmp(argv[i], "--file")) file = argv[i + 1];
		else usage();
	}
	if (!name || !file) usage();
	if (!valid_name(name)) die("invalid name '%s': lowercase letters, digits and dashes, 40 characters at most", name);
	if (vm_alive(name)) die("a machine named %s is already running", name);

	struct machine *m = &M;
	snprintf(m->name, sizeof m->name, "%s", name);
	m->t_start = now_ms();
	pthread_mutex_init(&m->lock, NULL);
	pthread_mutex_init(&m->park_lock, NULL);
	pthread_cond_init(&m->park_cond, NULL);
	signal(SIGPIPE, SIG_IGN);
	signal(SIGCHLD, SIG_IGN);
	struct sigaction kick = {.sa_handler = on_kick}, term = {.sa_handler = on_term};
	sigaction(SIGUSR1, &kick, NULL);
	sigaction(SIGTERM, &term, NULL);
	sigaction(SIGINT, &term, NULL);

	load_saved(m, file);
	take_name(m);
	open_logs(m, 0);
	kvm_open(m);
	kvm_restore(m, &saved_vm, saved_cpus);
	vmgenid_bump(m);
	write_meta(m);
	sandbox_enter(m);
	logf_("restored from %s in %.0f ms", file, now_ms() - m->t_start);
	start_vcpus(m);
	port_start(m);
	open_control(m);
	control_loop(m);
	return 0;
}

int main(int argc, char **argv) {
	if (argc < 2) usage();
	if (!strcmp(argv[1], "run")) return cmd_run(argc, argv);
	if (!strcmp(argv[1], "restore")) return cmd_restore(argc, argv);
	if (!strcmp(argv[1], "list")) return cmd_list();
	if (!strcmp(argv[1], "version")) return puts(VMM_VERSION) < 0;
	if (!strcmp(argv[1], "ctl") && argc >= 4) {
		char cmd[700];
		if (argc >= 5)
			snprintf(cmd, sizeof cmd, "%s %s", argv[3], argv[4]);
		else
			snprintf(cmd, sizeof cmd, "%s", argv[3]);
		return send_command(argv[2], cmd, 0);
	}
	usage();
}
