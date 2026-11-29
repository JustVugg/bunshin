// bunshin engine: a small KVM virtual machine monitor in plain C, no dependencies.
//
// Two decisions shape everything here:
//  - guest memory is a PRIVATE mapping, so a live copy of a machine is a fork() of this
//    process: the copy shares every page with its parent and pays only for what it writes;
//  - device state lives in plain structs inside this process, so the copy inherits it
//    without any save/load step. Only the part KVM keeps in the host kernel (CPU
//    registers, clock, interrupt controllers) is saved and put back.
#ifndef BUNSHIN_VMM_H
#define BUNSHIN_VMM_H

#define _GNU_SOURCE
#include <errno.h>
#include <linux/kvm.h>
#include <pthread.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/types.h>
#include <sys/uio.h>
#include <unistd.h>

#define VMM_VERSION "0.1.0"

// ---- guest physical layout
#define GDT_ADDR 0x500
#define ZERO_PAGE_ADDR 0x7000
#define PML4_ADDR 0x9000
#define PDPT_ADDR 0xa000
#define PD_ADDR 0xb000 // four tables, 0xb000..0xefff: the first 4 GiB, identity mapped
#define CMDLINE_ADDR 0x20000
#define ACPI_ADDR 0xe0000
#define ACPI_SIZE 0x10000
#define KERNEL_ADDR 0x100000
#define CMDLINE_MAX 2048
#define LOW_RAM_MAX 0xc0000000ULL // RAM above 3 GiB continues at 4 GiB
#define HIGH_RAM_BASE 0x100000000ULL
#define MMIO_BASE 0xd0000000ULL // one 4 KiB window per virtio device
#define MMIO_STEP 0x1000
#define MMIO_GSI 5 // device i raises GSI 5 + i
#define GED_GSI 10 // ACPI event device: tells the guest it has been copied
#define VMGEN_ADDR (ACPI_ADDR + ACPI_SIZE - 0x100) // the machine's generation id, 16 bytes

#define COM1_PORT 0x3f8
#define COM1_GSI 4
#define RESET_PORT 0xcf9  // ACPI reset register
#define RESET_VALUE 0x06
#define SLEEP_PORT 0x604  // ACPI sleep control register (power off)
#define SLEEP_STATUS_PORT 0x605

#define MAX_VCPUS 64
#define MAX_VDEVS 4
#define MAX_QUEUES 5
#define QUEUE_SIZE 256
#define FRAME_MAX (64u << 20) // largest agent frame

// ---- serial port (16550)
struct serial {
	uint8_t ier, lcr, mcr, fcr, scr, dll, dlm;
	int thr_pending;
	uint8_t rx[4096];
	unsigned head, tail;
	int irq_level;
};

// ---- virtio over MMIO
struct vq {
	uint32_t num, ready;
	uint64_t desc, avail, used;
	uint16_t last_avail;
};

#define CHAIN_MAX 32
struct chain {
	uint16_t head;
	struct iovec out[CHAIN_MAX], in[CHAIN_MAX]; // out: guest to device, in: device to guest
	int nout, nin;
};

enum { VDEV_NONE, VDEV_PORT, VDEV_PMEM, VDEV_BALLOON };

struct vdev {
	int kind, index;
	uint32_t device_id;
	uint64_t features, driver_features;
	uint32_t features_sel, driver_features_sel, queue_sel, status, isr;
	int nqueues;
	struct vq q[MAX_QUEUES];
	uint8_t config[16];
	int config_len;
};

// ---- agent port: a virtio console port that carries length-prefixed frames between the
// agent inside the guest and one client connected to agent.sock on the host.
struct ctrl_msg {
	uint32_t id;
	uint16_t event, value;
};

struct bytes {
	uint8_t *p;
	size_t len, cap;
};

struct port {
	struct vdev *dev;
	struct bytes g2h, h2g; // byte streams in flight, each a sequence of frames
	size_t h2g_off;
	struct ctrl_msg ctrl[8];
	int nctrl;
	int guest_open;
	int listen_fd, client_fd, wake[2];
	pthread_t thread;
};

struct pmem {
	struct vdev *dev;
	uint8_t *map;
	uint64_t gpa, size, file_size;
	int64_t file_mtime;
	int shared; // writes go to the file instead of staying private
	int fd;     // the image, kept open read only: saving compares against it
	char path[512];
};

// ---- CPU and VM state kept by KVM
#define MAX_MSRS 1024
struct cpu_state {
	struct kvm_regs regs;
	struct kvm_sregs sregs;
	struct kvm_mp_state mp;
	struct kvm_vcpu_events events;
	struct kvm_debugregs debug;
	struct kvm_xcrs xcrs;
	struct kvm_lapic_state lapic;
	uint8_t xsave[16384];
	struct kvm_msr_entry msrs[MAX_MSRS];
	int nmsrs;
};

struct vm_state {
	struct kvm_irqchip pic1, pic2, ioapic;
	struct kvm_pit_state2 pit;
	struct kvm_clock_data clock;
};

struct vcpu {
	int id, fd;
	struct kvm_run *run;
	pthread_t thread;
};

struct machine {
	char name[64];
	int kvm, vm;
	size_t run_size;
	int ncpus;
	struct vcpu cpu[MAX_VCPUS];

	uint8_t *ram;
	uint64_t ram_size, low_size, high_size;

	pthread_mutex_t lock; // every device and buffer below
	struct serial com1;
	int console_fd;   // console.log
	int console_echo; // also copy the guest console to stdout
	struct vdev vdev[MAX_VDEVS];
	int nvdevs;
	struct port port;
	struct pmem pmem;
	struct vdev *balloon;
	uint64_t returned; // bytes of guest memory given back to the host
	char parent[64];
	int sealed;  // confined to its own directory: it can no longer be copied
	int lock_fd; // held for as long as the machine lives: how others know the name is taken

	// vCPU parking, used by pause and by live copy
	pthread_mutex_t park_lock;
	pthread_cond_t park_cond;
	int park_req, parked, paused;

	int ctl_fd;
	int done, exit_code;
	double t_start;
};

extern struct machine M;

// util.c
__attribute__((noreturn, format(printf, 1, 2))) void die(const char *fmt, ...);
__attribute__((format(printf, 1, 2))) void logf_(const char *fmt, ...);
double now_ms(void);
uint8_t *read_file(const char *path, size_t *n);
void bytes_add(struct bytes *b, const void *p, size_t n);
void bytes_drop(struct bytes *b, size_t n);
int valid_name(const char *n);
void state_root(char *buf, size_t n);
void vm_path(char *buf, size_t n, const char *name, const char *file);
void make_dirs(const char *p);
int unix_listen(const char *path);
int unix_connect(const char *path);
void host_memory(long *rss, long *pss, long *priv);

// kvm.c
void kvm_open(struct machine *m);
void kvm_close(struct machine *m);
void kvm_boot_cpus(struct machine *m, uint64_t entry);
void kvm_save(struct machine *m, struct vm_state *vs, struct cpu_state *cs);
void kvm_restore(struct machine *m, struct vm_state *vs, struct cpu_state *cs);
void irq_set(struct machine *m, int gsi, int level);
void irq_pulse(struct machine *m, int gsi);

// boot.c
void *gpa(struct machine *m, uint64_t addr, uint64_t len);
void ram_alloc(struct machine *m, uint64_t mib);
uint64_t load_kernel(struct machine *m, const char *kernel, const char *initrd, const char *cmdline);
void acpi_build(struct machine *m);
void vmgenid_bump(struct machine *m);

// sandbox.c
void sandbox_enter(struct machine *m);
int sandbox_seal(struct machine *m);
void sandbox_own_core(void);

// devices.c
void serial_out(struct machine *m, int reg, uint8_t v);
uint8_t serial_in(struct machine *m, int reg);
void serial_feed(struct machine *m, const uint8_t *p, size_t n);
struct vdev *vdev_add(struct machine *m, int kind, uint32_t device_id, int nqueues);
void mmio_access(struct machine *m, uint64_t addr, uint8_t *data, int len, int write);
void port_init(struct machine *m);
void port_start(struct machine *m); // open agent.sock and start the relay thread
void port_child(struct machine *m); // after fork: drop what belonged to the parent
void pmem_init(struct machine *m, const char *path, int shared);
void balloon_init(struct machine *m);

#define XIOCTL(fd, req, arg) \
	do { \
		if (ioctl(fd, req, arg) < 0) die(#req ": %s", strerror(errno)); \
	} while (0)

static inline void put16(uint8_t *p, uint16_t v) { memcpy(p, &v, 2); }
static inline void put32(uint8_t *p, uint32_t v) { memcpy(p, &v, 4); }
static inline void put64(uint8_t *p, uint64_t v) { memcpy(p, &v, 8); }
static inline uint16_t get16(const uint8_t *p) { uint16_t v; memcpy(&v, p, 2); return v; }
static inline uint32_t get32(const uint8_t *p) { uint32_t v; memcpy(&v, p, 4); return v; }
static inline uint64_t get64(const uint8_t *p) { uint64_t v; memcpy(&v, p, 8); return v; }

#endif
