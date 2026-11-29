// Throws hostile nonsense at the code a guest can reach: the virtio registers, the queues
// and the three devices behind them. It runs the real device code against a small fake
// machine with no KVM, built with the address and undefined-behaviour sanitizers, so any
// read or write outside the guest's memory stops the run at once.
//
//   make fuzz            (or: build/fuzz_devices [iterations] [seed])
#include "../vmm/vmm.h"

#include <sys/mman.h>

struct machine M;
static uint64_t rng = 88172645463325252ULL;
static uint64_t rnd(void) {
	rng ^= rng << 13;
	rng ^= rng >> 7;
	rng ^= rng << 17;
	return rng;
}

// What the device code needs from the rest of the engine.
void irq_set(struct machine *m, int gsi, int level) {}
void irq_pulse(struct machine *m, int gsi) {}
void *gpa(struct machine *m, uint64_t addr, uint64_t len) {
	if (addr < m->low_size && len <= m->low_size - addr) return m->ram + addr;
	return NULL;
}

static void wr32(uint64_t dev, uint64_t off, uint32_t v) {
	uint8_t d[4];
	put32(d, v);
	mmio_access(&M, MMIO_BASE + dev * MMIO_STEP + off, d, 4, 1);
}

// Sets a queue up either sensibly (so the fuzzer gets past the first checks and into the
// device) or with random addresses.
static void setup_queue(int dev, int q, int sane) {
	uint64_t size = M.low_size, desc = sane ? (rnd() % (size - 0x8000)) & ~0xfULL : rnd();
	uint64_t avail = sane ? (rnd() % (size - 0x8000)) & ~1ULL : rnd(), used = sane ? (rnd() % (size - 0x8000)) & ~3ULL : rnd();
	wr32(dev, 0x030, q);
	wr32(dev, 0x038, sane ? 1u << (rnd() % 9) : (uint32_t)rnd());
	wr32(dev, 0x080, desc);
	wr32(dev, 0x084, sane ? 0 : rnd() >> 40);
	wr32(dev, 0x090, avail);
	wr32(dev, 0x094, sane ? 0 : rnd() >> 40);
	wr32(dev, 0x0a0, used);
	wr32(dev, 0x0a4, sane ? 0 : rnd() >> 40);
	wr32(dev, 0x044, 1);
	if (!sane) return;
	// Plausible descriptors: mostly inside memory, with chains, sometimes pointing anywhere.
	for (int i = 0; i < 64; i++) {
		uint8_t *d = M.ram + desc + 16 * (rnd() % 256);
		if (d + 16 > M.ram + size) continue;
		put64(d, rnd() % 8 ? rnd() % size : rnd());
		put32(d + 8, rnd() % 4 ? rnd() % 8192 : (uint32_t)rnd());
		put16(d + 12, rnd() % 4);
		put16(d + 14, rnd() % 4 ? rnd() % 256 : rnd());
	}
	put16(M.ram + avail + 2, rnd() % 600);
	for (int i = 0; i < 256 && avail + 4 + 2 * i + 2 <= size; i++) put16(M.ram + avail + 4 + 2 * i, rnd() % 4 ? rnd() % 256 : rnd());
}

int main(int argc, char **argv) {
	long iterations = argc > 1 ? atol(argv[1]) : 2000000;
	if (argc > 2) rng = strtoull(argv[2], NULL, 0) | 1;
	struct machine *m = &M;
	snprintf(m->name, sizeof m->name, "fuzz");
	pthread_mutex_init(&m->lock, NULL);
	m->console_fd = -1;
	m->ram_size = m->low_size = 4u << 20;
	m->ram = mmap(NULL, m->ram_size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
	port_init(m);
	m->pmem.dev = vdev_add(m, VDEV_PMEM, 27, 1); // a disk with nothing behind it: flushes are no-ops
	m->pmem.dev->config_len = 16;
	balloon_init(m);
	m->port.guest_open = 1;

	for (long it = 0; it < iterations; it++) {
		int dev = rnd() % (m->nvdevs + 1); // one past the end too
		switch (rnd() % 12) {
		case 0: setup_queue(dev % m->nvdevs, rnd() % MAX_QUEUES, 1); break;
		case 1: setup_queue(dev % m->nvdevs, rnd() % 8, 0); break;
		case 2:
		case 3:
		case 4: wr32(dev, 0x050, rnd() % 4 ? rnd() % MAX_QUEUES : (uint32_t)rnd()); break; // notify
		case 5: { // any register, any width
			uint8_t d[8];
			put64(d, rnd());
			static const int widths[] = {1, 2, 4, 8};
			mmio_access(m, MMIO_BASE + dev * MMIO_STEP + rnd() % 0x200, d, widths[rnd() % 4], rnd() % 2);
			break;
		}
		case 6: wr32(dev, 0x070, rnd() % 8 ? rnd() : 0); break; // status, sometimes a reset
		case 7: { // control messages a real driver sends
			uint64_t at = rnd() % (m->ram_size - 64);
			put32(m->ram + at, rnd() % 3);
			put16(m->ram + at + 4, rnd() % 8);
			put16(m->ram + at + 6, rnd() % 2);
			break;
		}
		case 8: // bytes from the host side waiting to go in
			if (m->port.h2g.len < (1u << 20)) {
				uint8_t junk[512];
				for (size_t i = 0; i < sizeof junk; i += 8) put64(junk + i, rnd());
				bytes_add(&m->port.h2g, junk, rnd() % sizeof junk);
			}
			break;
		case 9: // the host client took what was waiting
			if (m->port.g2h.len) bytes_drop(&m->port.g2h, rnd() % (m->port.g2h.len + 1));
			break;
		case 10: { // serial port
			uint8_t b = rnd();
			if (rnd() % 2)
				serial_out(m, rnd() % 8, b);
			else
				serial_in(m, rnd() % 8);
			break;
		}
		default: { // scribble over guest memory, queue structures included
			uint64_t at = rnd() % (m->ram_size - 8);
			put64(m->ram + at, rnd());
		}
		}
	}
	printf("fuzz_devices: %ld iterations, no fault\n", iterations);
	return 0;
}
