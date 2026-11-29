# Wire protocols

## Control socket

`<home>/vms/<name>/ctl.sock`, a unix stream socket. One line in, one line out, then the
engine closes the connection. Answers start with `OK` followed by `key=value` pairs, or
with `ERR` and a message.

| Command | Answer |
|---|---|
| `STATUS` | `name pid state cpus mem_mib agent uptime_ms returned_kb` (memory figures are read by the daemon from `/proc`) |
| `PAUSE` / `RESUME` | `state=paused` / `state=running` |
| `CLONE <name>` | `name pid save_ms stopped_ms total_ms`; the copy is running (or paused, if its origin was) when this returns |
| `SAVE` | not a line: the saved machine itself, as a stream ending with an end record; the machine keeps running |
| `SEAL` | `sealed=1`; the machine is confined to its own directory for good, and can no longer be copied |
| `STOP` | `OK`, then the machine is gone |

`bunshin-vmm ctl NAME COMMAND` sends one from a shell. `bunshin-vmm restore --name NAME --file FILE`
starts a saved machine again.

## Agent port

`<home>/vms/<name>/agent.sock` on the host, `/dev/vport0p0` in the guest. One client at a
time on the host side; a new client replaces the old one.

Frame, all integers little endian:

```
u32 length      of everything after this field (5 + payload)
u8  type
u32 id          a request and its answer share it; for streams, the stream id
... payload
```

A string or byte block inside a payload is `u32 length` then the bytes.

| Type | Direction | Name | Payload |
|---|---|---|---|
| 0x01 | guest | HELLO | agent version, sent once at boot |
| 0x02 / 0x03 | host / guest | PING / PONG | echoed bytes |
| 0x10 | host | EXEC | `u32 timeout_ms, u32 flags (1 = do not wait), str user, str dir, u32 argc, str argv[], u32 envc, str env[], bytes stdin` |
| 0x11 | guest | EXEC_DONE | `i32 exit_code, bytes stdout, bytes stderr` (124 = timed out, 128+n = killed by signal n) |
| 0x12 | host | WRITE_FILE | `str path, u32 mode, bytes data` |
| 0x13 | host | READ_FILE | `str path` |
| 0x14 | guest | FILE_DATA | `u32 status, bytes data or error text` |
| 0x15 | host | FSOP | `u32 op, str path, u32 mode, u32 uid, u32 gid, u32 rdev, str target, bytes data`; ops: 1 mkdir, 2 file, 3 append, 4 symlink, 5 hard link, 6 device node, 7 remove |
| 0x1f | guest | RESULT | `u32 status (0 = ok, else an errno), str message` |
| 0x20 | host | SCREENSHOT | `u64 hash` of the picture the caller already has, or 0 |
| 0x21 | guest | FRAME | `u32 status (0 picture, 1 unchanged, 2 error), u16 width, u16 height, u64 hash`, then pixels (4 bytes each: blue, green, red, unused) or the error text |
| 0x22 | host | INPUT | a list of operations, below |
| 0x23 / 0x24 | host / guest | CURSOR / CURSOR_POS | `i16 x, i16 y, u16 width, u16 height` |
| 0x30 | guest | STREAM_OPEN | a program connected to the proxy port; `id` is the stream |
| 0x31 | both | STREAM_DATA | bytes |
| 0x32 | both | STREAM_CLOSE | |
| 0x40 | host | CLONED | `str hostname, bytes entropy` |
| 0x41 | host | TRIM | drop the file cache and gather free memory, so it can go back to the host |
| 0x42 | host | SETTIME | `u64` nanoseconds since 1970: set the clock after a start from disk |
| 0x50 | host | POWEROFF | no answer: the machine stops |

Input operations, concatenated in one INPUT payload and performed in order:

| Byte | Operation | Arguments |
|---|---|---|
| 1 | move the pointer | `i16 x, i16 y` |
| 2 | mouse button | `u8 button (1 left, 2 middle, 3 right, 4-7 wheel), u8 down` |
| 3 | key | `u32 keysym, u8 down` |
| 4 | type text | `u32 length`, UTF-8 |
| 5 | wait | `u16 milliseconds` |

## Daemon socket

`<home>/daemon.sock`, HTTP over a unix socket, JSON bodies. Used by the command line tool;
not a stable interface yet.

`POST /call` `{"tool": "...", "args": {...}, "source": "cli"}` runs one of the MCP tools
and returns `{"text": "...", "png": "<base64>", "is_error": false}`.
