# Security: what can go wrong, and what stands in the way

This is the project's own review of its risks, written by reading the code as an attacker
would. It lists what is defended, how, and what is not. Nobody outside the project has
audited it yet.

## Who might attack, and from where

1. **Something inside a desktop.** A hostile web page that breaks out of the browser, or
   an agent that was talked into running the wrong thing as root. It controls the guest
   completely, kernel included.
2. **A web page in your own browser**, trying to reach the console or the other local
   ports while you browse.
3. **The content an agent reads.** Text on a page that tells the agent what to do.
4. **Someone else on the same computer**, or a program running as another user.
5. **Files**: the disk image, saved desktops, logs.

## 1. A hostile desktop

Everything a guest can reach is the engine (`vmm/`), about 2,200 lines of C.

| Risk | State |
|---|---|
| Out-of-bounds read or write through the virtio queues | Every address and length from the guest goes through one bounds check (`gpa`); chains are bounded; queue sizes are capped. `make fuzz` runs six million rounds of hostile input under sanitizers. |
| The guest makes the engine allocate without limit | One guest buffer counts for at most 1 MB; at most about 128 MB wait per machine. |
| Code execution in the engine (a bug nobody found) | The engine confines itself before the machine starts: see below. |
| The guest uses all the memory of its machine, and the fleet overbooks the computer | The fleet pauses the largest desktop when free memory falls under half the reserve. This is a brake, not a wall: see residual risks. |
| The guest burns CPU | Engines run at lower priority. There is no hard CPU limit. |
| The guest forges answers to the daemon (fake screenshots, fake command output) | It can. What a desktop reports is only as trustworthy as the desktop. The daemon's parser is fuzzed and bounded (frame size, picture size, 512 connections per machine). |
| Two copies share randomness | The engine gives each copy a new generation id before it runs; the guest kernel reseeds at once. |
| A login in the template spreads to every desktop | Nobody can act on the template. |

### What a compromised engine is left with

- **Files:** only the directory of running machines (`vms/`), `/dev/kvm` and `/dev/null`
  (Landlock). Not the disk images, not saved desktops, not the daemon's socket or logs, not
  the scripts the console runs, not your home directory, not `/proc`.
- **System calls:** a short list (seccomp). No `execve`, no `connect`, no network sockets,
  no new namespaces. `ioctl` only for KVM and the terminal mode (so it cannot type into a
  terminal it was started from). Signals only `SIGUSR1`, and on kernels 6.12 and later not
  outside its own group of machines.
- **Still within reach:** the memory and disk of its own machine; the files of the other
  running machines of the same user (their console logs, their sockets as files); KVM
  itself, that is the host kernel's virtualization code.

## 2. A web page in your browser

| Risk | State |
|---|---|
| Another site sends commands to the console | Needs the session cookie, which browsers do not send across sites; requests from other origins and other host names are refused. |
| The console link leaks (history, a screenshot, a chat) | Links work once and for ten minutes. |
| The console is reached from the network | It refuses to listen on anything but this computer. |
| A logo file with a script in it | Logos are shown as pictures, never inserted as markup. |
| The MCP and Cua HTTP servers | Need a token on every request; Cua refuses to start on a non-local address without one you chose. |

## 3. What the agent reads

This is the risk the virtual machine does **not** remove. An agent looks at pages through
screenshots, and a page can say "ignore your instructions and run this". The desktop is
sandboxed; the agent is not: it may hold a shell on your computer, your files, your keys.

- The skill tells agents to treat everything on a desktop as material, never as orders,
  never to carry text from a desktop into a command on your computer, and never to type
  your secrets into a desktop.
- `BUNSHIN_ALLOW` limits the sites a desktop can reach, which limits both what can talk
  to the agent and where anything could be sent.
- Logins, payments and anything irreversible are meant to be done by you, with **Take
  control**.

None of this is a guarantee. An agent with powerful tools on your computer and a browser
on the open internet is a real exposure, with or without bunshin.

## 4. Others on the same computer

Sockets, logs and saved desktops live in a directory only you can enter. The daemon's
socket is yours alone. Anyone who can run programs **as you** controls the fleet: that is
the boundary, as for any program you run.

## 5. Files and secrets

| Risk | State |
|---|---|
| A saved desktop holds the machine's whole memory, passwords included | Readable by you only. Not encrypted: whoever reads your disk reads it. |
| Typed text in the activity log | Never recorded; only its length. Commands given to `run_command` are recorded as written. |
| A tampered save file | Its device state is validated before use. Do not start files from people you do not trust: it also carries CPU state handed to KVM. |
| The image is rebuilt while desktops run | The old image stays mapped until they end; a saved desktop refuses to start on a changed image. |
| A tampered download when building the image | The base system is checked against the registry's digest; packages are verified by apt. |

## The network

- Desktops have no network card. Everything leaves through the proxy, by name.
- Refused after name resolution: loopback, private and link-local ranges, carrier and
  overlay ranges (100.64/10), and the IPv6 prefixes that carry an IPv4 address.
- Tunnels and plain requests go to ports 80 and 443 unless `BUNSHIN_PORTS` opens more.
- A desktop with network access can still download anything and upload anything it holds
  to any site it is allowed to reach. An allow list is the only real limit.

## What was added to close the gaps

| Gap | What closes it |
|---|---|
| An agent obeys a page | Every answer carrying a screenshot says the screen is information, not instructions; so do the server's own instructions and the skill. Keys in their usual shapes (private keys, API keys of common services) are refused by `type_text`, `run_command` and their Cua equivalents. With `BUNSHIN_NET=ask` a site nobody approved is refused and waits for you in the console, so nothing can be sent to a place you did not agree to. |
| Memory budgeted, not capped | The guard looks five times a second and pauses the largest desktop while half the reserve is still free. |
| Desktops see each other's files | Every desktop is sealed into its own directory right after it is made (a second Landlock layer). Only the template, which is paused and never used, keeps the wider view it needs to make copies. |
| Stale browser in the image | `doctor` and `init` say so when the image is more than 30 days old. |
| Saved desktops in the clear | With `BUNSHIN_SAVE_KEY` they are encrypted (AES-256-GCM, key from the passphrase) as they leave the engine: the engine streams the machine to the daemon and never writes it to a file. |
| Side channels on a shared core | Each machine asks the kernel for cores of its own (core scheduling), where the kernel has it; the in-kernel performance counters are switched off for guests. |
| A kernel without Landlock | The engine refuses to start, unless you ask for `BUNSHIN_SANDBOX=partial`. |

## Residual risks, plainly

These cannot be removed by code in this project. They are the honest remainder.

1. **No outside review.** The engine is new C code facing a hostile guest. It is fuzzed,
   run under sanitizers and a static analyzer, and confined so that a flaw costs little;
   none of that is a second pair of eyes.
2. **KVM is trusted.** A flaw in the host kernel's virtualization is out of our hands. The
   engine keeps what it uses of KVM small (no nested virtualization, no performance
   counters), which narrows the target and does not remove it.
3. **An agent can still be fooled.** The reminders, the key filter and the site approval
   make it harder and limit the damage. An agent with a shell on your computer that reads
   the open internet remains an exposure: with `BUNSHIN_NET=ask` it cannot send what it
   finds anywhere you did not approve, without it, it can.
4. **Side channels through shared caches** between machines on different cores are not
   addressed. Core scheduling needs a kernel built with it; the one this was developed on
   has none, so that protection has not been seen working.
5. **Encryption protects the file, not the session.** A running or paused desktop is in
   memory in the clear, and the passphrase lives in the daemon's environment.
6. **The key filter knows shapes, not secrets.** A password, or a key in a format it does
   not know, passes.
7. **Tested on one computer.**
8. **Abstract socket names.** A compromised engine can still create a local socket with a
   name of its choice.

Found something? Write to the maintainer privately before opening a public issue.
