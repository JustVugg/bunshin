// What the guest finds when it wakes up: memory, a Linux kernel loaded with the 64-bit
// boot protocol, an initramfs holding the bunshin agent, and ACPI tables describing the
// CPUs and the virtio devices.
#include "vmm.h"

#include <sys/mman.h>
#include <sys/random.h>

extern const uint8_t agent_start[], agent_end[]; // the guest agent, embedded at build time

void *gpa(struct machine *m, uint64_t addr, uint64_t len) {
	if (addr < m->low_size && len <= m->low_size - addr) return m->ram + addr;
	if (addr >= HIGH_RAM_BASE && addr - HIGH_RAM_BASE < m->high_size && len <= m->high_size - (addr - HIGH_RAM_BASE))
		return m->ram + m->low_size + (addr - HIGH_RAM_BASE);
	return NULL;
}

void ram_alloc(struct machine *m, uint64_t mib) {
	m->ram_size = mib << 20;
	m->low_size = m->ram_size < LOW_RAM_MAX ? m->ram_size : LOW_RAM_MAX;
	m->high_size = m->ram_size - m->low_size;
	m->ram = mmap(NULL, m->ram_size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS | MAP_NORESERVE, -1, 0);
	if (m->ram == MAP_FAILED) die("mmap guest memory: %s", strerror(errno));
}

// ---------------------------------------------------------------- initramfs

static void cpio_entry(struct bytes *b, const char *name, uint32_t mode, uint32_t rmaj, uint32_t rmin, const uint8_t *data,
                       size_t size) {
	static uint32_t ino = 1;
	char head[111];
	size_t nlen = strlen(name) + 1;
	snprintf(head, sizeof head, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x", ino++, mode, 0, 0, 1, 0,
	         (uint32_t)size, 0, 0, rmaj, rmin, (uint32_t)nlen, 0);
	bytes_add(b, head, 110);
	bytes_add(b, name, nlen);
	static const uint8_t zero[4];
	bytes_add(b, zero, (4 - (110 + nlen) % 4) % 4);
	if (size) bytes_add(b, data, size);
	bytes_add(b, zero, (4 - size % 4) % 4);
}

// The initramfs is built here, in memory: a few empty directories, /dev/console and the
// agent as /init. The agent version therefore always matches this engine.
static void build_initramfs(struct bytes *b) {
	cpio_entry(b, "dev", 040755, 0, 0, NULL, 0);
	cpio_entry(b, "proc", 040755, 0, 0, NULL, 0);
	cpio_entry(b, "sys", 040755, 0, 0, NULL, 0);
	cpio_entry(b, "tmp", 041777, 0, 0, NULL, 0);
	cpio_entry(b, "newroot", 040755, 0, 0, NULL, 0);
	cpio_entry(b, "dev/console", 020600, 5, 1, NULL, 0);
	cpio_entry(b, "init", 0100755, 0, 0, agent_start, agent_end - agent_start);
	cpio_entry(b, "TRAILER!!!", 0, 0, 0, NULL, 0);
}

// ---------------------------------------------------------------- ACPI

static uint8_t checksum(const uint8_t *p, size_t n) {
	uint8_t s = 0;
	for (size_t i = 0; i < n; i++) s += p[i];
	return (uint8_t)-s;
}

static void sdt_header(uint8_t *t, const char *sig, uint32_t len, uint8_t rev) {
	memcpy(t, sig, 4);
	put32(t + 4, len);
	t[8] = rev;
	memcpy(t + 10, "BUNSHN", 6);
	memcpy(t + 16, "BUNSHINV", 8);
	put32(t + 24, 1);
	memcpy(t + 28, "BNSH", 4);
	put32(t + 32, 1);
}

static void sdt_finish(uint8_t *t) { t[9] = checksum(t, get32(t + 4)); }

// AML package: opcode, encoded length (which counts its own bytes), body.
static void aml_pkg(struct bytes *out, const uint8_t *op, int nop, const struct bytes *body) {
	size_t len = body->len;
	uint8_t enc[3];
	int n;
	if (len + 1 < 64) {
		n = 1;
		enc[0] = len + 1;
	} else if (len + 2 < 4096) {
		n = 2;
		len += 2;
		enc[0] = 0x40 | (len & 0xf);
		enc[1] = len >> 4;
	} else {
		n = 3;
		len += 3;
		enc[0] = 0x80 | (len & 0xf);
		enc[1] = (len >> 4) & 0xff;
		enc[2] = len >> 12;
	}
	bytes_add(out, op, nop);
	bytes_add(out, enc, n);
	bytes_add(out, body->p, body->len);
}

static void aml_name_str(struct bytes *b, const char *name, const char *value) {
	bytes_add(b, "\x08", 1);
	bytes_add(b, name, 4);
	bytes_add(b, "\x0d", 1);
	bytes_add(b, value, strlen(value) + 1);
}

static void aml_name_int(struct bytes *b, const char *name, uint8_t v) {
	uint8_t x[2] = {0x0a, v};
	bytes_add(b, "\x08", 1);
	bytes_add(b, name, 4);
	bytes_add(b, x, 2);
}

// Device(name) { _HID, _UID, _CRS { optional I/O ports or memory window, one interrupt } }
static void aml_device(struct bytes *scope, const char *name, const char *hid, int uid, uint16_t io, uint32_t mem, uint32_t gsi) {
	struct bytes res = {0}, crs = {0}, dev = {0}, buf = {0};
	if (io) {
		uint8_t d[8] = {0x47, 0x01, io & 0xff, io >> 8, io & 0xff, io >> 8, 1, 8};
		bytes_add(&res, d, 8);
	}
	if (mem) {
		uint8_t d[12] = {0x86, 0x09, 0x00, 0x01};
		put32(d + 4, mem);
		put32(d + 8, MMIO_STEP);
		bytes_add(&res, d, 12);
	}
	uint8_t irq[9] = {0x89, 0x06, 0x00, 0x03, 0x01}; // consumer, edge triggered, active high, exclusive
	put32(irq + 5, gsi);
	bytes_add(&res, irq, 9);
	bytes_add(&res, "\x79\x00", 2);

	uint8_t size[2] = {0x0a, (uint8_t)res.len};
	bytes_add(&buf, size, 2);
	bytes_add(&buf, res.p, res.len);
	bytes_add(&crs, "\x08_CRS", 5);
	aml_pkg(&crs, (const uint8_t *)"\x11", 1, &buf);

	bytes_add(&dev, name, 4);
	aml_name_str(&dev, "_HID", hid);
	aml_name_int(&dev, "_UID", uid);
	bytes_add(&dev, crs.p, crs.len);
	aml_pkg(scope, (const uint8_t *)"\x5b\x82", 2, &dev);
	free(res.p);
	free(crs.p);
	free(dev.p);
	free(buf.p);
}

// The machine's "generation id": 16 random bytes at a fixed place in guest memory, and
// an event device that tells the guest when they change. The Linux driver for it reseeds
// the kernel's random generator the moment it is told. That is what makes a copy of a
// machine stop sharing its origin's randomness before it runs anything else.
//
//   Device(VGEN) { _HID "VMGENCTR", _CID "VM_GEN_COUNTER", ADDR = Package { low, high } }
//   Device(GED0) { _HID "ACPI0013", _CRS { Interrupt GED_GSI }, Method(_EVT) { Notify(VGEN, 0x80) } }
static void aml_vmgenid(struct bytes *scope) {
	struct bytes dev = {0}, pkg = {0}, res = {0}, buf = {0}, evt = {0};
	bytes_add(&dev, "VGEN", 4);
	aml_name_str(&dev, "_HID", "VMGENCTR");
	aml_name_str(&dev, "_CID", "VM_GEN_COUNTER");
	uint8_t addr[7] = {0x02, 0x0c, 0, 0, 0, 0, 0x00}; // two elements: a DWord, then Zero
	put32(addr + 2, VMGEN_ADDR);
	bytes_add(&pkg, addr, 7);
	bytes_add(&dev, "\x08" "ADDR", 5);
	aml_pkg(&dev, (const uint8_t *)"\x12", 1, &pkg);
	aml_pkg(scope, (const uint8_t *)"\x5b\x82", 2, &dev);

	dev.len = 0;
	bytes_add(&dev, "GED0", 4);
	aml_name_str(&dev, "_HID", "ACPI0013");
	aml_name_int(&dev, "_UID", 0);
	uint8_t irq[11] = {0x89, 0x06, 0x00, 0x03, 0x01, 0, 0, 0, 0, 0x79, 0x00};
	put32(irq + 5, GED_GSI);
	bytes_add(&res, irq, 11);
	uint8_t size[2] = {0x0a, (uint8_t)res.len};
	bytes_add(&buf, size, 2);
	bytes_add(&buf, res.p, res.len);
	bytes_add(&dev, "\x08_CRS", 5);
	aml_pkg(&dev, (const uint8_t *)"\x11", 1, &buf);
	bytes_add(&evt, "_EVT\x09", 5);                       // one argument, serialized
	bytes_add(&evt, "\x86\\\x2e_SB_VGEN\x0a\x80", 13);    // Notify(\_SB.VGEN, 0x80)
	aml_pkg(&dev, (const uint8_t *)"\x14", 1, &evt);
	aml_pkg(scope, (const uint8_t *)"\x5b\x82", 2, &dev);
	free(dev.p);
	free(pkg.p);
	free(res.p);
	free(buf.p);
	free(evt.p);
}

// Gives the machine a new generation id and tells the guest. Called in a fresh copy and
// in a machine started from a file, before its virtual CPUs run.
void vmgenid_bump(struct machine *m) {
	uint8_t *id = gpa(m, VMGEN_ADDR, 16);
	if (!id || getrandom(id, 16, 0) != 16) {
		logf_("cannot renew the generation id");
		return;
	}
	irq_pulse(m, GED_GSI);
}

static void gas_io(uint8_t *p, uint16_t port) { // generic address: one byte wide I/O port
	p[0] = 1;
	p[1] = 8;
	p[2] = 0;
	p[3] = 1;
	put64(p + 4, port);
}

// Hardware-reduced ACPI: no legacy PIC or PIT for the guest to look for, reset and power
// off through two I/O ports, CPUs in the MADT, serial port and virtio devices in the DSDT.
void acpi_build(struct machine *m) {
	uint8_t *base = gpa(m, ACPI_ADDR, ACPI_SIZE);
	memset(base, 0, ACPI_SIZE);
	uint64_t at = ACPI_ADDR + 64; // the RSDP sits at the start

	// DSDT
	struct bytes scope = {0}, aml = {0};
	bytes_add(&scope, "\\_SB_", 5);
	aml_device(&scope, "COM1", "PNP0501", 0, COM1_PORT, 0, COM1_GSI);
	for (int i = 0; i < m->nvdevs; i++) {
		char name[8];
		snprintf(name, sizeof name, "VR%02d", i % 100);
		aml_device(&scope, name, "LNRO0005", i, 0, MMIO_BASE + i * MMIO_STEP, MMIO_GSI + i);
	}
	aml_vmgenid(&scope);
	aml_pkg(&aml, (const uint8_t *)"\x10", 1, &scope);
	bytes_add(&aml, "\x08_S5_\x12\x06\x04\x0a\x05\x00\x00\x00", 13); // Name(_S5, Package(4){5,0,0,0})
	uint64_t dsdt = at;
	uint8_t *t = base + (at - ACPI_ADDR);
	sdt_header(t, "DSDT", 36 + aml.len, 2);
	memcpy(t + 36, aml.p, aml.len);
	sdt_finish(t);
	at += (36 + aml.len + 15) & ~15ULL;
	free(scope.p);
	free(aml.p);

	// FADT
	uint64_t fadt = at;
	t = base + (at - ACPI_ADDR);
	sdt_header(t, "FACP", 276, 6);
	put16(t + 109, 0x04 | 0x08 | 0x20);                       // no VGA, no MSI, no CMOS clock; no 8042 either
	put32(t + 112, (1u << 20) | (1u << 10) | (1u << 4) | (1u << 5)); // hardware reduced, reset register, no buttons
	gas_io(t + 116, RESET_PORT);
	t[128] = RESET_VALUE;
	t[131] = 5;
	put64(t + 140, dsdt);
	gas_io(t + 244, SLEEP_PORT);
	gas_io(t + 256, SLEEP_STATUS_PORT);
	memcpy(t + 268, "BUNSHINV", 8);
	sdt_finish(t);
	at += 288;

	// MADT
	uint64_t madt = at;
	t = base + (at - ACPI_ADDR);
	uint32_t madt_len = 44 + m->ncpus * 8 + 12;
	sdt_header(t, "APIC", madt_len, 5);
	put32(t + 36, 0xfee00000);
	uint8_t *e = t + 44;
	for (int i = 0; i < m->ncpus; i++, e += 8) {
		e[0] = 0;
		e[1] = 8;
		e[2] = i; // ACPI processor id
		e[3] = i; // APIC id
		put32(e + 4, 1);
	}
	e[0] = 1;
	e[1] = 12;
	e[2] = m->ncpus; // I/O APIC id
	put32(e + 4, 0xfec00000);
	put32(e + 8, 0);
	sdt_finish(t);
	at += (madt_len + 15) & ~15ULL;

	// XSDT
	uint64_t xsdt = at;
	t = base + (at - ACPI_ADDR);
	sdt_header(t, "XSDT", 36 + 16, 1);
	put64(t + 36, fadt);
	put64(t + 44, madt);
	sdt_finish(t);

	if (getrandom(base + (VMGEN_ADDR - ACPI_ADDR), 16, 0) != 16) die("getrandom: %s", strerror(errno));

	// RSDP
	memcpy(base, "RSD PTR ", 8);
	memcpy(base + 9, "BUNSHN", 6);
	base[15] = 2;
	put32(base + 20, 36);
	put64(base + 24, xsdt);
	base[8] = checksum(base, 20);
	base[32] = checksum(base, 36);
}

// ---------------------------------------------------------------- kernel

static void e820(uint8_t *zp, uint64_t addr, uint64_t size, uint32_t type) {
	uint8_t n = zp[0x1e8];
	uint8_t *e = zp + 0x2d0 + n * 20;
	put64(e, addr);
	put64(e + 8, size);
	put32(e + 16, type);
	zp[0x1e8] = n + 1;
}

// Loads a bzImage, the initramfs and the command line. Returns the 64-bit entry point.
// With initrd == NULL the initramfs is the built-in one holding the agent.
uint64_t load_kernel(struct machine *m, const char *kernel, const char *initrd, const char *cmdline) {
	size_t n;
	uint8_t *img = read_file(kernel, &n);
	if (n < 0x1000 || memcmp(img + 0x202, "HdrS", 4) != 0) die("%s is not a Linux bzImage", kernel);
	if (get16(img + 0x206) < 0x020c) die("%s: boot protocol too old", kernel);
	if (!(get16(img + 0x236) & 1)) die("%s: the kernel has no 64-bit entry point", kernel);

	unsigned sectors = img[0x1f1] ? img[0x1f1] : 4;
	size_t start = (sectors + 1) * 512;
	if (start >= n) die("%s: truncated bzImage", kernel);
	size_t ksize = n - start;
	uint32_t init_size = get32(img + 0x260); // memory the kernel needs to unpack itself

	struct bytes rd = {0};
	if (initrd)
		rd.p = read_file(initrd, &rd.len);
	else
		build_initramfs(&rd);
	uint64_t rd_addr = (m->low_size - rd.len) & ~0xfffULL;
	if (KERNEL_ADDR + (uint64_t)init_size > rd_addr || KERNEL_ADDR + ksize > rd_addr)
		die("not enough memory for kernel and initramfs: raise --mem");

	memcpy(m->ram + KERNEL_ADDR, img + start, ksize);
	memcpy(m->ram + rd_addr, rd.p, rd.len);
	size_t clen = strlen(cmdline);
	if (clen >= CMDLINE_MAX) die("kernel command line too long");
	memcpy(m->ram + CMDLINE_ADDR, cmdline, clen + 1);

	uint8_t *zp = m->ram + ZERO_PAGE_ADDR;
	memset(zp, 0, 4096);
	size_t hdr_end = 0x202 + img[0x201];
	memcpy(zp + 0x1f1, img + 0x1f1, hdr_end - 0x1f1);
	zp[0x210] = 0xff;          // boot loader without a registered id
	zp[0x211] |= 0x80;         // the kernel may use its heap
	put16(zp + 0x1fa, 0xffff); // "normal" video mode
	put16(zp + 0x224, 0xfe00);
	put32(zp + 0x228, CMDLINE_ADDR);
	put32(zp + 0x218, (uint32_t)rd_addr);
	put32(zp + 0x21c, (uint32_t)rd.len);
	put64(zp + 0x070, ACPI_ADDR); // where the RSDP is
	e820(zp, 0, 0x9fc00, 1);
	e820(zp, 0x9fc00, 0x400, 2);
	e820(zp, ACPI_ADDR, ACPI_SIZE, 3);
	e820(zp, KERNEL_ADDR, m->low_size - KERNEL_ADDR, 1);
	if (m->high_size) e820(zp, HIGH_RAM_BASE, m->high_size, 1);

	acpi_build(m);
	free(img);
	free(rd.p);
	return KERNEL_ADDR + 0x200;
}
