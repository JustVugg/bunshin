// The part of a machine that lives in the host kernel: the KVM VM, its interrupt
// controllers, memory slots and virtual CPUs, plus saving and restoring their state.
#include "vmm.h"

#include <fcntl.h>
#include <sys/mman.h>

#define MSR_TSC_DEADLINE 0x6e0

void irq_set(struct machine *m, int gsi, int level) {
	struct kvm_irq_level l = {.irq = gsi, .level = level};
	if (ioctl(m->vm, KVM_IRQ_LINE, &l) < 0) die("KVM_IRQ_LINE: %s", strerror(errno));
}

void irq_pulse(struct machine *m, int gsi) {
	irq_set(m, gsi, 1);
	irq_set(m, gsi, 0);
}

static void memslot(struct machine *m, int slot, uint64_t guest, uint64_t size, void *host) {
	struct kvm_userspace_memory_region r = {.slot = slot, .guest_phys_addr = guest, .memory_size = size,
		.userspace_addr = (uint64_t)host};
	if (ioctl(m->vm, KVM_SET_USER_MEMORY_REGION, &r) < 0) die("KVM_SET_USER_MEMORY_REGION %d: %s", slot, strerror(errno));
}

static int log2_ceil(unsigned n) {
	int b = 0;
	while ((1u << b) < n) b++;
	return b;
}

// The guest sees what KVM can offer on this host, minus nested virtualization (its state
// is not copied), with a CPU topology of one socket and ncpus cores.
static void set_cpuid(struct machine *m, struct vcpu *c) {
	enum { MAX = 256 };
	struct kvm_cpuid2 *id = calloc(1, sizeof *id + MAX * sizeof(struct kvm_cpuid_entry2));
	if (!id) die("out of memory");
	id->nent = MAX;
	XIOCTL(m->kvm, KVM_GET_SUPPORTED_CPUID, id);
	unsigned n = m->ncpus;
	for (uint32_t i = 0; i < id->nent; i++) {
		struct kvm_cpuid_entry2 *e = &id->entries[i];
		switch (e->function) {
		case 1:
			e->ecx &= ~(1u << 5);  // no VMX
			e->ecx |= 1u << 24;    // TSC deadline timer, provided by the in-kernel APIC
			e->ecx |= 1u << 31;    // running under a hypervisor
			e->ebx = (e->ebx & 0x0000ffff) | (n << 16) | ((uint32_t)c->id << 24);
			if (n > 1) e->edx |= 1u << 28;
			break;
		case 4:
			e->eax = (e->eax & 0x3fff) | ((n - 1) << 26); // caches are not shared between cores
			break;
		case 0xa: // no performance counters: they are a measuring tool for side channels
			e->eax = e->ebx = e->ecx = e->edx = 0;
			break;
		case 0xb:
		case 0x1f:
			e->edx = c->id;
			if (e->index == 0) {
				e->eax = 0;
				e->ebx = 1;
				e->ecx = 0x100;
			} else if (e->index == 1) {
				e->eax = log2_ceil(n);
				e->ebx = n;
				e->ecx = 0x201;
			} else {
				e->eax = e->ebx = 0;
				e->ecx = e->index;
			}
			break;
		case 0x80000001:
			e->ecx &= ~(1u << 2); // no SVM
			break;
		case 0x80000008:
			e->ecx = (e->ecx & ~0xffu) | (n - 1);
			break;
		case 0x8000001e:
			e->eax = c->id;
			e->ebx = (e->ebx & ~0xffffu) | c->id;
			break;
		}
	}
	XIOCTL(c->fd, KVM_SET_CPUID2, id);
	free(id);
}

// Guest memory must already exist: a copy reuses the mapping inherited from its parent.
void kvm_open(struct machine *m) {
	m->kvm = open("/dev/kvm", O_RDWR | O_CLOEXEC);
	if (m->kvm < 0)
		die("cannot open /dev/kvm: %s\n  KVM access is required: add your user to the kvm group\n"
		    "  (sudo usermod -aG kvm $USER) and open a new session",
		    strerror(errno));
	if (ioctl(m->kvm, KVM_GET_API_VERSION, 0) != 12) die("unsupported KVM API version");
	m->vm = ioctl(m->kvm, KVM_CREATE_VM, 0);
	if (m->vm < 0) die("KVM_CREATE_VM: %s", strerror(errno));
	XIOCTL(m->vm, KVM_SET_TSS_ADDR, 0xfffbd000UL);
	uint64_t ident = 0xfffbc000;
	XIOCTL(m->vm, KVM_SET_IDENTITY_MAP_ADDR, &ident);
	XIOCTL(m->vm, KVM_CREATE_IRQCHIP, 0);
	struct kvm_pit_config pit = {.flags = KVM_PIT_SPEAKER_DUMMY};
	XIOCTL(m->vm, KVM_CREATE_PIT2, &pit);

	// Less of KVM for the guest to talk to: no performance monitoring unit.
	struct kvm_enable_cap pmu = {.cap = KVM_CAP_PMU_CAPABILITY, .args = {KVM_PMU_CAP_DISABLE}};
	if (ioctl(m->vm, KVM_ENABLE_CAP, &pmu) < 0) { /* older KVM: the CPUID leaf is hidden anyway */ }

	memslot(m, 0, 0, m->low_size, m->ram);
	if (m->high_size) memslot(m, 1, HIGH_RAM_BASE, m->high_size, m->ram + m->low_size);
	if (m->pmem.map) memslot(m, 2, m->pmem.gpa, m->pmem.size, m->pmem.map);

	int run_size = ioctl(m->kvm, KVM_GET_VCPU_MMAP_SIZE, 0);
	if (run_size < 0) die("KVM_GET_VCPU_MMAP_SIZE: %s", strerror(errno));
	m->run_size = run_size;
	for (int i = 0; i < m->ncpus; i++) {
		struct vcpu *c = &m->cpu[i];
		c->id = i;
		c->fd = ioctl(m->vm, KVM_CREATE_VCPU, i);
		if (c->fd < 0) die("KVM_CREATE_VCPU %d: %s", i, strerror(errno));
		c->run = mmap(NULL, run_size, PROT_READ | PROT_WRITE, MAP_SHARED, c->fd, 0);
		if (c->run == MAP_FAILED) die("mmap kvm_run: %s", strerror(errno));
		set_cpuid(m, c);
	}
}

void kvm_close(struct machine *m) {
	for (int i = 0; i < m->ncpus; i++) {
		munmap(m->cpu[i].run, m->run_size);
		m->cpu[i].run = NULL;
		close(m->cpu[i].fd);
	}
	close(m->vm);
	close(m->kvm);
}

// CPU 0 starts in 64-bit mode at the kernel entry point, as the Linux boot protocol asks;
// the others wait for the guest to wake them (INIT/SIPI, handled inside KVM).
void kvm_boot_cpus(struct machine *m, uint64_t entry) {
	uint64_t *pml4 = gpa(m, PML4_ADDR, 0x6000), *pdpt = (uint64_t *)((uint8_t *)pml4 + 0x1000);
	memset(pml4, 0, 0x6000);
	pml4[0] = PDPT_ADDR | 3;
	for (int i = 0; i < 4; i++) {
		pdpt[i] = (PD_ADDR + i * 0x1000ULL) | 3;
		uint64_t *pd = (uint64_t *)((uint8_t *)pml4 + 0x2000 + i * 0x1000);
		for (int j = 0; j < 512; j++) pd[j] = (((uint64_t)i * 512 + j) << 21) | 0x83;
	}
	uint64_t *gdt = gpa(m, GDT_ADDR, 32);
	gdt[0] = gdt[1] = 0;
	gdt[2] = 0x00af9b000000ffffULL; // 64-bit code, selector 0x10
	gdt[3] = 0x00cf93000000ffffULL; // data, selector 0x18

	struct vcpu *c = &m->cpu[0];
	struct kvm_sregs s;
	XIOCTL(c->fd, KVM_GET_SREGS, &s);
	struct kvm_segment code = {.limit = 0xffffffff, .selector = 0x10, .type = 0xb, .present = 1, .s = 1, .l = 1, .g = 1};
	struct kvm_segment data = {.limit = 0xffffffff, .selector = 0x18, .type = 0x3, .present = 1, .s = 1, .db = 1, .g = 1};
	s.cs = code;
	s.ds = s.es = s.fs = s.gs = s.ss = data;
	s.gdt.base = GDT_ADDR;
	s.gdt.limit = 4 * 8 - 1;
	s.idt.base = 0;
	s.idt.limit = 0;
	s.cr0 = 0x80050033; // protected mode, paging, write protect
	s.cr3 = PML4_ADDR;
	s.cr4 = 0x20;   // PAE
	s.efer = 0x500; // long mode enabled and active
	XIOCTL(c->fd, KVM_SET_SREGS, &s);
	struct kvm_regs r = {.rip = entry, .rsi = ZERO_PAGE_ADDR, .rflags = 2};
	XIOCTL(c->fd, KVM_SET_REGS, &r);

	for (int i = 1; i < m->ncpus; i++) {
		struct kvm_mp_state mp = {.mp_state = KVM_MP_STATE_UNINITIALIZED};
		XIOCTL(m->cpu[i].fd, KVM_SET_MP_STATE, &mp);
	}
}

static int one_msr(int fd, unsigned long req, struct kvm_msr_entry *e) {
	struct {
		struct kvm_msrs head;
		struct kvm_msr_entry e;
	} b;
	memset(&b, 0, sizeof b);
	b.head.nmsrs = 1;
	b.e = *e;
	int r = ioctl(fd, req, &b);
	*e = b.e;
	return r == 1;
}

// Call with every vCPU parked. cs must hold ncpus entries.
void kvm_save(struct machine *m, struct vm_state *vs, struct cpu_state *cs) {
	static struct {
		struct kvm_msr_list head;
		uint32_t idx[MAX_MSRS];
	} list;
	if (!list.head.nmsrs) {
		list.head.nmsrs = MAX_MSRS;
		XIOCTL(m->kvm, KVM_GET_MSR_INDEX_LIST, &list);
	}
	if (ioctl(m->vm, KVM_CHECK_EXTENSION, KVM_CAP_XSAVE2) > (int)sizeof cs->xsave) die("CPU XSAVE state is too large");

	for (int i = 0; i < m->ncpus; i++) {
		int fd = m->cpu[i].fd;
		struct cpu_state *s = &cs[i];
		memset(s, 0, sizeof *s);
		// Order matters: reading the MP state makes KVM deliver pending events first.
		XIOCTL(fd, KVM_GET_MP_STATE, &s->mp);
		XIOCTL(fd, KVM_GET_REGS, &s->regs);
		XIOCTL(fd, KVM_GET_SREGS, &s->sregs);
		if (ioctl(fd, KVM_GET_XSAVE2, s->xsave) < 0) XIOCTL(fd, KVM_GET_XSAVE, s->xsave);
		XIOCTL(fd, KVM_GET_XCRS, &s->xcrs);
		XIOCTL(fd, KVM_GET_DEBUGREGS, &s->debug);
		XIOCTL(fd, KVM_GET_LAPIC, &s->lapic);
		XIOCTL(fd, KVM_GET_VCPU_EVENTS, &s->events);
		// One MSR at a time: the ones this host lacks are simply skipped.
		for (uint32_t k = 0; k < list.head.nmsrs; k++) {
			struct kvm_msr_entry e = {.index = list.idx[k]};
			if (one_msr(fd, KVM_GET_MSRS, &e)) s->msrs[s->nmsrs++] = e;
		}
	}
	memset(vs, 0, sizeof *vs);
	vs->pic1.chip_id = KVM_IRQCHIP_PIC_MASTER;
	vs->pic2.chip_id = KVM_IRQCHIP_PIC_SLAVE;
	vs->ioapic.chip_id = KVM_IRQCHIP_IOAPIC;
	XIOCTL(m->vm, KVM_GET_IRQCHIP, &vs->pic1);
	XIOCTL(m->vm, KVM_GET_IRQCHIP, &vs->pic2);
	XIOCTL(m->vm, KVM_GET_IRQCHIP, &vs->ioapic);
	XIOCTL(m->vm, KVM_GET_PIT2, &vs->pit);
	XIOCTL(m->vm, KVM_GET_CLOCK, &vs->clock);
}

void kvm_restore(struct machine *m, struct vm_state *vs, struct cpu_state *cs) {
	XIOCTL(m->vm, KVM_SET_PIT2, &vs->pit);
	struct kvm_clock_data clock = {.clock = vs->clock.clock};
	XIOCTL(m->vm, KVM_SET_CLOCK, &clock);
	XIOCTL(m->vm, KVM_SET_IRQCHIP, &vs->pic1);
	XIOCTL(m->vm, KVM_SET_IRQCHIP, &vs->pic2);
	XIOCTL(m->vm, KVM_SET_IRQCHIP, &vs->ioapic);

	for (int i = 0; i < m->ncpus; i++) {
		int fd = m->cpu[i].fd;
		struct cpu_state *s = &cs[i];
		XIOCTL(fd, KVM_SET_MP_STATE, &s->mp);
		XIOCTL(fd, KVM_SET_REGS, &s->regs);
		XIOCTL(fd, KVM_SET_SREGS, &s->sregs);
		XIOCTL(fd, KVM_SET_XSAVE, s->xsave);
		XIOCTL(fd, KVM_SET_XCRS, &s->xcrs);
		XIOCTL(fd, KVM_SET_DEBUGREGS, &s->debug);
		XIOCTL(fd, KVM_SET_LAPIC, &s->lapic);
		// The timer deadline goes last: it depends on the TSC and on the APIC state.
		struct kvm_msr_entry *deadline = NULL;
		for (int k = 0; k < s->nmsrs; k++) {
			if (s->msrs[k].index == MSR_TSC_DEADLINE) {
				deadline = &s->msrs[k];
				continue;
			}
			struct kvm_msr_entry e = s->msrs[k];
			one_msr(fd, KVM_SET_MSRS, &e); // read-only ones refuse: fine
		}
		if (deadline) {
			struct kvm_msr_entry e = *deadline;
			one_msr(fd, KVM_SET_MSRS, &e);
		}
		XIOCTL(fd, KVM_SET_VCPU_EVENTS, &s->events);
	}
}
