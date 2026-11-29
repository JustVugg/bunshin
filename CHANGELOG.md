# Changelog

## 0.1.0

First release. Experimental: it has run on one computer (Intel, WSL2, Linux 6.18), and
nobody outside the project has reviewed the engine yet. Read
[docs/security.md](docs/security.md) before you rely on it.

### What is in it

- **Engine** (`bunshin-vmm`): a microVM monitor in C on KVM with no dependencies. A new
  desktop is a live copy of a running one, made with `fork()`, so it starts in tens of
  milliseconds and shares its memory with the original until it writes.
- **Desktops**: a Debian image with Firefox, built without root by `bunshin image build`.
  Desktops pause when idle, save to disk when stopped and come back where they were.
- **Tools for agents**: 15 MCP tools (screenshot, click, type, keys, scroll, drag, shell,
  files) over stdio or HTTP, and a server that speaks the Cua computer-server API.
- **One command to connect** Claude Code, Codex, pi, opencode, Claude Desktop, Cursor,
  Gemini CLI and Windsurf, or to install the skill.
- **Console**: a local web page to watch the desktops, take control of one, approve
  sites and open an agent in a terminal already connected.
- **Safety**: the engine runs under Landlock and seccomp, each desktop is sealed in its
  own directory, the network leaves only through a filtering proxy that refuses private
  addresses, saved desktops can be encrypted, and key-shaped text is kept out of desktops.

### Requirements

x86-64 Linux with KVM (`/dev/kvm`), a host kernel with Landlock for the
sandbox, and a guest kernel as described in [docs/kernel.md](docs/kernel.md). On WSL2
the kernel that ships with WSL works as it is.

### Known limits

- Tested on one machine only; AMD and bare-metal Linux are untried.
- Most agent connections are checked at the configuration level, not with each agent
  driving a desktop.
- No ready-made desktop image: the first `bunshin image build` downloads Debian packages
  and takes about ten minutes.
