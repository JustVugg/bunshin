# Design notes

Why bunshin is built the way it is, and what each choice costs.

## The goal

Give an agent many graphical desktops on one ordinary computer. That only works if one
more desktop is nearly free: quick to make, small while idle, gone without a trace. A
desktop that has to boot is none of those. So desktops are never booted: one template boots
once, with its windows open, and every desktop is a copy of it taken while it runs.

The whole design follows from making that copy as cheap as the operating system allows.

## Processes

```
bunshin (commands, MCP)  ──unix socket──►  bunshin daemon
                                                 │  control socket      agent socket
                                                 ▼                           ▼
                              bunshin-vmm (template) ── fork() ──► bunshin-vmm (desktop a)
                                     │                                   │
                                  guest: agent, X server, browser     guest: the same, diverging
```

- **`bunshin-vmm`**, the engine: one process per machine. It owns the guest memory, runs
  the virtual CPUs, emulates the few devices, and answers `STATUS`, `PAUSE`, `RESUME`,
  `STOP` and `CLONE name` on a control socket.
- **the agent**: the first process inside every machine. The engine carries it as bytes
  inside its own executable and hands it to the guest in an initramfs it builds in memory,
  so engine and agent are always the same version.
- **`bunshin daemon`**: holds one connection to each machine's agent, serves their
  network, pauses idle desktops, runs the console. It starts by itself and can die without
  harm: machines keep running and the next daemon adopts them.

## Live copy

A copy has to carry three things: memory, the state of the devices, and the state the host
kernel keeps for the machine (CPU registers, interrupt controllers, clock).

- **Memory** is an anonymous private mapping in the engine process. `fork()` gives the
  child the same pages, copy-on-write, in microseconds whatever the size.
- **Device state** is plain C structs in the same process: the serial port, the virtio
  queues' positions, the bytes in flight to and from the agent. The child has them because
  it has the whole address space. Nothing is serialized.
- **Kernel state** does not survive a fork: the child gets file descriptors to the
  parent's VM, which it must not use. So before forking, the parent parks its virtual CPUs
  outside `KVM_RUN` and reads their state (registers, FPU, MSRs, local APIC, pending events)
  and the VM's (interrupt controllers, timer, clock). The child closes the inherited KVM
  descriptors, creates a new VM over the same memory, and writes the state back.

Threads do not survive a fork either: only the thread that called it. The control thread
does the fork, so the child starts as a control thread and creates new CPU and port threads.
All device state is under one lock, taken across the fork, so the child never sees a device
half updated.

The parent is stopped for the time it takes to read the state and fork: 2 to 3 ms measured
with 4 CPUs. The rest of the copy (new VM, state restore, sockets) happens in the child
while the parent is already running again.

What this buys over snapshot-based cloning: no memory file to seal, no generations, no
guardian process holding a frozen view, no limit on chains of copies, and no "this machine
was not started as copyable".

What it costs: a copy lives on the same host as its origin and cannot be shipped to another
computer while it runs.

## Saving to a file

`SAVE` writes a machine to a file with the same state a copy needs, plus the pages that
matter. The engine asks the kernel which pages of the guest memory exist (`/proc/self/pagemap`)
and skips the ones never touched and the ones that are all zero; for the disk it keeps only
pages that are no longer the image's own, which is exactly what the guest wrote. Starting
again creates the same devices, lays the saved state over them and reads the pages back:
37 ms for the test machine, 0.4 s for a Firefox desktop with a 533 MB file.

A machine started from a file has private memory only: what it shared with the template is
now its own copy. The file names the disk image and remembers its size and date; if the
image has been rebuilt since, the machine refuses to start rather than run on a different
disk. After a start the host sets the guest's clock, which stood still while it was a file.

## Memory given back

A virtio balloon is offered with one feature only, free page reporting. The guest kernel
reports blocks of free memory (2 MB at a time) and the engine drops them with
`MADV_DONTNEED`: the host gets the pages back immediately, and the guest gets zero pages if
it touches them again. Nothing is inflated, so the guest never has less memory than it was
promised. Before the fleet pauses an idle desktop it asks the agent to drop the file cache
and compact memory, so scattered free pages become blocks worth reporting.

### Identity after a copy

Two copies of one machine would produce the same "random" keys and share a host name.
This is settled in two steps.

Before the copy runs anything, the engine writes a new 16-byte generation id into its
memory and raises the interrupt of a small ACPI event device. The guest kernel's `vmgenid`
driver takes that as "you have been forked" and reseeds its random generator on the spot;
the kernel log of every copy says `random: crng reseeded due to virtual machine fork`. The
same happens when a machine is started from a file.

A moment later the daemon sends the `CLONED` message with the machine's new name: the
agent sets the host name, rewrites `/etc/machine-id`, mixes in more randomness for good
measure, and drops the network connections it inherited.

### The template sleeps

Once its desktop has settled, the template is paused. A running template would keep
writing pages, and every page it writes after a copy is a page no longer shared with that
copy. A paused template is copied just as well: the copy is born paused and is resumed.

## Disk

The disk is a file mapped into the engine and shown to the guest as persistent memory
(virtio-pmem). The guest mounts it as ext4 with DAX, so reading a program maps the host's
page cache pages straight into the guest: one copy of Firefox's code in RAM for the whole
fleet, and none in each guest's own page cache.

The mapping is private. A write lands in a page that belongs to that machine alone and
never reaches the file. Copies inherit the mapping through fork, so a copy sees its origin's
disk as it was and diverges from there, with the same mechanism as memory. There is no
overlay file per desktop, and nothing to merge or compact.

The image has no journal (it would only dirty private pages) and its inode tables are
written when it is formatted (otherwise every machine would finish that job in the
background after boot, dirtying pages for nothing).

To build an image the same file is mapped shared instead, and writes do reach it.

The cost: a desktop's disk writes live in RAM. They are kept when the desktop is stopped to
a file, and lost when it is deleted.

## Devices and boot

The guest gets as little hardware as a Linux kernel will accept:

- a 16550 serial port for the kernel console (logged to `console.log`);
- three virtio devices over MMIO: a console port for the agent, the pmem disk, and a
  balloon used only to learn which memory is free;
- ACPI tables (hardware-reduced) that list the CPUs, the serial port and the virtio
  devices, and give the kernel a reset register and a power-off register.

No PCI, no legacy PIC or PIT for the guest to probe, no BIOS: the engine loads a bzImage
with the 64-bit Linux boot protocol and starts it in long mode.

## Agent port

One virtio console port carries everything between host and guest as length-prefixed
frames ([protocol.md](protocol.md)). The engine relays whole frames only, in both
directions. That matters for copies: the byte stream is part of the machine's state and is
cut at an arbitrary point by the fork; because the engine finishes any frame it had begun
and never hands half of one to a client, the new machine's first client sees a clean
stream.

## Network

There is no network device. The agent listens on `127.0.0.1:3128` inside the machine;
each connection becomes a stream on the agent port; the daemon speaks HTTP proxy at the
other end (plain requests and `CONNECT` tunnels) and opens the real connection.

- The policy is by name: an allow list, a deny list, both matching subdomains.
- The address a name resolves to is checked when the connection is made, so a public name
  pointing at a private address is refused too. Loopback, private and link-local ranges
  are closed unless `BUNSHIN_PRIVATE=1`.
- It needs no privileges on the host: no TAP device, no bridge, no firewall rules.

The cost: only programs that can use an HTTP proxy get out. Browsers, curl, apt, pip and
git over HTTPS do; ssh and anything on UDP do not.

## Screen and input

The agent talks to the X server itself, over its unix socket: `GetImage` on the root
window for screenshots, the XTEST extension for mouse and keys, and the keyboard mapping
to turn characters into key presses (borrowing a spare key for symbols the layout lacks).
A click is one request to a process that is already running, not three programs started
in sequence.

Screenshots travel as raw pixels and are encoded on the host. The agent hashes each one;
a viewer that already has that picture gets a 16-byte answer instead of 4 MB, which is what
makes the console cheap while nothing moves.

## Memory accounting

A fresh copy owns almost nothing and grows as it works. Admitting desktops by "what is
used now" would overbook the computer, and the failure would come later, as the host
killing processes. The fleet instead budgets a fixed amount per desktop and counts, for
each running desktop, the part of its budget it has not used yet as already promised.

## Confinement

The engine is the only code a guest can reach, so it gives up everything it does not need
before the machine starts, and every copy inherits the same limits through fork.

- **Landlock** restricts the files it can open to the state directory (its own machine,
  its copies, saved machines), the disk image, `/dev/kvm`, `/dev/null` and, read only,
  `/proc` for its own memory figures.
- **seccomp** allows the system calls the engine makes while a machine runs, is copied,
  saved or stopped, and answers `EPERM` to the rest. `execve` is not among them, sockets
  can only be local ones, and `connect` is not there at all: a compromised engine cannot
  reach the daemon, another machine, or any other socket of the user. (That is why
  machines mark a name as taken with a file lock, not by answering on a socket.)
- `PR_SET_NO_NEW_PRIVS` rules out gaining privileges through a setuid program.

What is left to a guest that broke the engine: the memory and disk it already had, the
files of the other machines of the same user, and KVM itself.

## Safety notes

- A desktop is a hardware virtual machine: its isolation is KVM's. The engine exposes two
  small virtio devices and a serial port, all handled in the engine process with bounds
  checks on every guest address.
- The engine and daemon run as the user, with no extra privileges; machine directories and
  sockets are private to the user. Nobody can act on the template.
- `run_command` is root inside the desktop, by design. Do not put secrets in an image.
- The console is local, token-protected and refuses cross-site requests; the MCP HTTP
  endpoint refuses to start without a token.
