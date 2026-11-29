# The guest kernel

bunshin does not ship a kernel. It boots a Linux `bzImage` you provide, the same one
for every machine.

## WSL2

Nothing to do. The kernel that ships with WSL (`C:\Program Files\WSL\tools\kernel`, seen
from Linux as `/mnt/c/Program Files/WSL/tools/kernel`) has everything built in and is found
by itself. This is the only kernel bunshin has been tested with so far (version 6.18).

## Anywhere else

Point `BUNSHIN_KERNEL` at a bzImage, or copy one to `~/.local/state/bunshin/kernel`.
It must have these **built in** (`=y`, not modules, since no modules are loaded at boot):

| Option | Why |
|---|---|
| `CONFIG_ACPI`, `CONFIG_X86_LOCAL_APIC`, `CONFIG_X86_IO_APIC` | CPUs and devices are described in ACPI tables |
| `CONFIG_SMP`, `CONFIG_X86_X2APIC` | more than one CPU |
| `CONFIG_KVM_GUEST`, `CONFIG_PARAVIRT_CLOCK` | the clock, and timers without a legacy timer chip |
| `CONFIG_SERIAL_8250`, `CONFIG_SERIAL_8250_CONSOLE`, `CONFIG_SERIAL_8250_PNP` | the console |
| `CONFIG_VIRTIO_MMIO` | how devices are attached (found through ACPI; no PCI) |
| `CONFIG_VIRTIO_CONSOLE` | the agent port |
| `CONFIG_VIRTIO_PMEM`, `CONFIG_LIBNVDIMM`, `CONFIG_BLK_DEV_PMEM` | the disk |
| `CONFIG_FS_DAX`, `CONFIG_ZONE_DEVICE` | reading the disk without copying it (optional: without them the disk is mounted normally) |
| `CONFIG_EXT4_FS` | the image's filesystem |
| `CONFIG_DEVTMPFS`, `CONFIG_TMPFS`, `CONFIG_BLK_DEV_INITRD` | starting up |
| `CONFIG_UNIX`, `CONFIG_INET` | the X server socket and the loopback proxy |

Kernels packaged by distributions usually have the virtio and pmem drivers as modules, so
they will boot and then fail to find the agent port. A small kernel configuration made for
virtual machines, with virtio-pmem and DAX added, is the closest starting point. Shipping a
tested kernel configuration is on the list.

To see what a kernel says while booting, read `~/.local/state/bunshin/vms/<name>/console.log`,
or run the engine directly with `--console --append ignore_loglevel`.
