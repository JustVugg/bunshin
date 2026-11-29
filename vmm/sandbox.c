// Confinement of the engine process. Everything the guest can reach is code in this
// program, so this program is given no more than it needs: if a flaw let a guest run code
// here, that code would find itself unable to start a program, open a network connection,
// connect to any socket, or open a file outside the directory of running machines.
//
// Two layers, both inherited by every copy made with fork():
//  - Landlock limits which files can be opened at all;
//  - a seccomp filter limits which system calls can be made. What is not on the list
//    fails with EPERM: nothing listed lets it execute a program or reach the network.
#include "vmm.h"

#include <fcntl.h>
#include <linux/audit.h>
#include <linux/filter.h>
#include <linux/landlock.h>
#include <linux/seccomp.h>
#include <signal.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/syscall.h>

static void allow_path(int ruleset, const char *path, uint64_t access) {
	int fd = open(path, O_PATH | O_CLOEXEC);
	if (fd < 0) return; // not there: nothing to allow
	struct landlock_path_beneath_attr rule = {.allowed_access = access, .parent_fd = fd};
	if (syscall(SYS_landlock_add_rule, ruleset, LANDLOCK_RULE_PATH_BENEATH, &rule, 0) < 0)
		logf_("sandbox: cannot allow %s: %s", path, strerror(errno));
	close(fd);
}

// Newer kernels can also stop a process from signalling, or connecting to, anything
// outside its own group. The headers on older systems do not know these names yet.
struct ruleset_attr {
	uint64_t handled_access_fs, handled_access_net, scoped;
};
#define SCOPE_ABSTRACT_UNIX_SOCKET 1
#define SCOPE_SIGNAL 2

static int landlock(struct machine *m) {
	int abi = syscall(SYS_landlock_create_ruleset, NULL, 0, LANDLOCK_CREATE_RULESET_VERSION);
	if (abi < 1) return -1;
	uint64_t file = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_WRITE_FILE;
	uint64_t tree = file | LANDLOCK_ACCESS_FS_READ_DIR | LANDLOCK_ACCESS_FS_REMOVE_FILE | LANDLOCK_ACCESS_FS_MAKE_DIR |
	                LANDLOCK_ACCESS_FS_MAKE_REG | LANDLOCK_ACCESS_FS_MAKE_SOCK;
	uint64_t handled = tree | LANDLOCK_ACCESS_FS_REMOVE_DIR | LANDLOCK_ACCESS_FS_EXECUTE | LANDLOCK_ACCESS_FS_MAKE_CHAR |
	                   LANDLOCK_ACCESS_FS_MAKE_FIFO | LANDLOCK_ACCESS_FS_MAKE_BLOCK | LANDLOCK_ACCESS_FS_MAKE_SYM;
	if (abi >= 2) handled |= LANDLOCK_ACCESS_FS_REFER;
	if (abi >= 3) {
		handled |= LANDLOCK_ACCESS_FS_TRUNCATE;
		tree |= LANDLOCK_ACCESS_FS_TRUNCATE;
	}
	struct ruleset_attr attr = {.handled_access_fs = handled};
	size_t size = 8;
	if (abi >= 6) {
		attr.scoped = SCOPE_ABSTRACT_UNIX_SOCKET | SCOPE_SIGNAL;
		size = sizeof attr;
	}
	int ruleset = syscall(SYS_landlock_create_ruleset, &attr, size, 0);
	if (ruleset < 0) return -1;

	// Only the directory of running machines: its own files, and room to create the
	// directory of a copy. Not the images, not saved machines, not the daemon's files, and
	// above all nothing that anybody later runs.
	char root[300], vms[400];
	state_root(root, sizeof root);
	snprintf(vms, sizeof vms, "%s/vms", root);
	allow_path(ruleset, vms, tree);
	allow_path(ruleset, "/dev/kvm", file);
	allow_path(ruleset, "/dev/null", file);
	int r = syscall(SYS_landlock_restrict_self, ruleset, 0);
	close(ruleset);
	return r;
}

// System calls the engine makes while a machine runs, is copied, saved or stopped.
static const int allowed[] = {
	SYS_read, SYS_write, SYS_readv, SYS_writev, SYS_pread64, SYS_pwrite64, SYS_close, SYS_lseek, SYS_fstat, SYS_newfstatat,
	SYS_stat, SYS_statx, SYS_access, SYS_faccessat, SYS_openat, SYS_open, SYS_fcntl, SYS_flock, SYS_ftruncate, SYS_fsync,
	SYS_fdatasync, SYS_mkdir, SYS_mkdirat, SYS_unlink, SYS_unlinkat, SYS_dup, SYS_dup2, SYS_dup3, SYS_pipe, SYS_pipe2,
	SYS_poll, SYS_ppoll,
	SYS_mmap, SYS_munmap, SYS_mremap, SYS_mprotect, SYS_madvise, SYS_msync, SYS_brk,
	SYS_bind, SYS_listen, SYS_accept, SYS_accept4, SYS_sendto, SYS_recvfrom, SYS_sendmsg, SYS_recvmsg, SYS_shutdown,
	SYS_getsockopt, SYS_setsockopt,
	SYS_fork, SYS_exit, SYS_exit_group, SYS_setsid, SYS_getpid, SYS_gettid, SYS_getpriority, SYS_setpriority,
	SYS_futex, SYS_set_robust_list, SYS_set_tid_address, SYS_rseq, SYS_sched_yield, SYS_sched_getaffinity, SYS_membarrier,
	SYS_rt_sigaction, SYS_rt_sigprocmask, SYS_rt_sigreturn, SYS_sigaltstack, SYS_restart_syscall,
	SYS_nanosleep, SYS_clock_nanosleep, SYS_clock_gettime, SYS_gettimeofday, SYS_getrandom,
	// Landlock can only take rights away: a machine uses it again to seal itself.
	SYS_landlock_create_ruleset, SYS_landlock_add_rule, SYS_landlock_restrict_self,
};

// A few calls are needed but only in one shape. Each block below loads the system call
// number, and if it is the one in question decides on its arguments.
static int seccomp(void) {
	enum { N = sizeof allowed / sizeof allowed[0] };
	static struct sock_filter prog[N + 64];
	int n = 0;
#define STMT(code, k) prog[n++] = (struct sock_filter)BPF_STMT(code, k)
#define JUMP(code, k, t, f) prog[n++] = (struct sock_filter)BPF_JUMP(code, k, t, f)
#define LOAD_NR STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, nr))
#define LOAD_ARG(i) STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, args[i]))
#define ALLOW STMT(BPF_RET | BPF_K, SECCOMP_RET_ALLOW)
#define DENY STMT(BPF_RET | BPF_K, SECCOMP_RET_ERRNO | EPERM)
	STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, arch));
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, AUDIT_ARCH_X86_64, 1, 0);
	STMT(BPF_RET | BPF_K, SECCOMP_RET_KILL_PROCESS); // another calling convention: never ours

	// socket: only the local kind, for the control and agent sockets. No network.
	LOAD_NR;
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_socket, 0, 4);
	LOAD_ARG(0);
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, AF_UNIX, 0, 1);
	ALLOW;
	DENY;

	// ioctl: KVM's own (type 0xAE) and reading or setting the terminal mode. Nothing else:
	// in particular not the one that types characters into a terminal.
	LOAD_NR;
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_ioctl, 0, 9);
	LOAD_ARG(1);
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, 0x5401, 5, 0); // TCGETS
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, 0x5402, 4, 0); // TCSETS
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, 0x5403, 3, 0); // TCSETSW
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, 0x5404, 2, 0); // TCSETSF
	STMT(BPF_ALU | BPF_AND | BPF_K, 0xff00);
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, 0xae00, 0, 1);
	ALLOW;
	DENY;

	// clone: threads and plain copies of this process. No new namespaces, where a process
	// holds privileges of its own.
	LOAD_NR;
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_clone, 0, 4);
	LOAD_ARG(0);
	JUMP(BPF_JMP | BPF_JSET | BPF_K, 0x7e020000, 0, 1);
	DENY;
	ALLOW;
	// clone3 hides its flags behind a pointer: say it does not exist, and the C library
	// falls back to clone.
	LOAD_NR;
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_clone3, 0, 1);
	STMT(BPF_RET | BPF_K, SECCOMP_RET_ERRNO | ENOSYS);

	// tgkill: only the signal used to interrupt a virtual CPU, which does nothing to a
	// process that is not one of ours listening for it... and where the kernel can scope
	// signals (see landlock), it cannot leave our group of machines at all.
	LOAD_NR;
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_tgkill, 0, 4);
	LOAD_ARG(2);
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, SIGUSR1, 0, 1);
	ALLOW;
	DENY;

	// prctl: only to ask for CPU cores of its own (see sandbox_own_core).
	LOAD_NR;
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_prctl, 0, 4);
	LOAD_ARG(0);
	JUMP(BPF_JMP | BPF_JEQ | BPF_K, 62, 0, 1);
	ALLOW;
	DENY;

	LOAD_NR;
	for (int i = 0; i < N; i++) JUMP(BPF_JMP | BPF_JEQ | BPF_K, allowed[i], N - i, 0);
	DENY;
	ALLOW;
#undef STMT
#undef JUMP
	struct sock_fprog fprog = {.len = n, .filter = prog};
	return syscall(SYS_seccomp, SECCOMP_SET_MODE_FILTER, 0, &fprog);
}

// Call once, when everything the machine needs is open and before any thread starts.
// BUNSHIN_SANDBOX=off turns it off, to find out whether a problem comes from here.
void sandbox_enter(struct machine *m) {
	const char *mode = getenv("BUNSHIN_SANDBOX");
	if (mode && !strcmp(mode, "off")) {
		logf_("sandbox: off, by request");
		return;
	}
	if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) < 0) die("sandbox: PR_SET_NO_NEW_PRIVS: %s", strerror(errno));
	if (landlock(m) < 0) {
		// Without Landlock a compromised engine could open any of the user's files. That is
		// not a state to slip into unnoticed: the user has to ask for it.
		if (!mode || strcmp(mode, "partial"))
			die("this kernel has no Landlock (5.13 or newer, with landlock in the lsm= list), so the engine's file access\n"
			    "  cannot be confined. To run anyway with the system call filter only, set BUNSHIN_SANDBOX=partial");
		logf_("sandbox: partial, by request: files are not confined, system calls are");
	}
	sandbox_own_core();
	if (seccomp() < 0) die("sandbox: seccomp: %s", strerror(errno));
}

// Seals a machine into its own directory. Until then an engine can create the directory of
// a copy, and so can see the directories of its siblings. A desktop has no copies to make:
// once sealed, breaking its engine shows an attacker that one machine's files and nothing
// of the others. Landlock layers only ever narrow, so this cannot be undone.
int sandbox_seal(struct machine *m) {
	if (m->sealed) return 0;
	struct ruleset_attr attr = {.handled_access_fs = LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_WRITE_FILE |
		LANDLOCK_ACCESS_FS_READ_DIR | LANDLOCK_ACCESS_FS_REMOVE_FILE | LANDLOCK_ACCESS_FS_REMOVE_DIR | LANDLOCK_ACCESS_FS_MAKE_DIR |
		LANDLOCK_ACCESS_FS_MAKE_REG | LANDLOCK_ACCESS_FS_MAKE_SOCK | LANDLOCK_ACCESS_FS_EXECUTE};
	int ruleset = syscall(SYS_landlock_create_ruleset, &attr, 8, 0);
	if (ruleset < 0) return -1;
	char dir[512];
	vm_path(dir, sizeof dir, m->name, NULL);
	allow_path(ruleset, dir, LANDLOCK_ACCESS_FS_READ_FILE | LANDLOCK_ACCESS_FS_WRITE_FILE | LANDLOCK_ACCESS_FS_READ_DIR |
		LANDLOCK_ACCESS_FS_REMOVE_FILE | LANDLOCK_ACCESS_FS_MAKE_REG | LANDLOCK_ACCESS_FS_MAKE_SOCK);
	int r = syscall(SYS_landlock_restrict_self, ruleset, 0);
	close(ruleset);
	if (r == 0) m->sealed = 1;
	return r;
}

// Asks the kernel never to run this machine's threads on the same physical core as anybody
// else's ("core scheduling"). Two machines then never sit on the two halves of one core,
// which is where the practical side channels between them live. Needs a kernel built with
// it; where it is missing this does nothing.
void sandbox_own_core(void) {
	if (prctl(62 /* PR_SCHED_CORE */, 1 /* create */, 0, 1 /* whole process */, 0) < 0) { /* not available here */ }
}
