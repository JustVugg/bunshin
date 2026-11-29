package connect

import (
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/JustVugg/bunshin/internal/engine"
	"github.com/JustVugg/bunshin/skills"
)

//go:embed logos/*.svg
var logos embed.FS

// App is an agent that can be opened in a terminal with bunshin already plugged in.
type App struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Logo      string `json:"logo"` // the product's own logo, as a data: address for an <img>
	Installed bool   `json:"installed"`
	Path      string `json:"path,omitempty"`

	command string   // what to run in the terminal
	target  string   // connection made by writing a file, or ""
	setup   string   // shell lines that register the MCP server with the agent's own command; {exe} is our binary
	skills  []string // extra directories, under the home, where this agent reads skills
}

func apps() []App {
	return []App{
		{ID: "claude", Name: "Claude Code", command: "claude",
			setup: `claude mcp get bunshin >/dev/null 2>&1 || claude mcp add --scope user bunshin -- {exe} mcp`, skills: []string{".claude/skills"}},
		{ID: "codex", Name: "Codex", command: "codex", target: "codex"},
		{ID: "pi", Name: "pi", command: "pi", target: "pi"},
		{ID: "hermes", Name: "Hermes", command: "hermes",
			// Hermes only speaks MCP when it was installed with that extra. Without it,
			// "mcp add" stops on a question nobody asked for, so look before asking.
			setup: `hp=$(sed -n '1s/^#! *//p' "$(command -v hermes)" 2>/dev/null | cut -d' ' -f1)
case "$hp" in *python*) "$hp" -c 'import mcp' 2>/dev/null || nomcp=1 ;; esac
if [ -n "$nomcp" ]; then
	printf 'bunshin  this Hermes was installed without MCP support, so it cannot load the desktop tools.\n'
	printf "         To add it: pip install 'hermes-agent[mcp]'. Until then Hermes can use the bunshin command through the skill.\n"
else
	hermes mcp list 2>/dev/null | grep -q bunshin || hermes mcp add bunshin --command {exe} --args mcp
fi`, skills: []string{".hermes/skills"}},
		{ID: "openclaw", Name: "OpenClaw", command: "openclaw tui", skills: []string{".openclaw/skills"}},
		{ID: "opencode", Name: "OpenCode", command: "opencode", target: "opencode"},
		{ID: "gemini", Name: "Gemini CLI", command: "gemini", target: "gemini"},
	}
}

var (
	foundMu  sync.Mutex
	foundAt  time.Time
	foundBin map[string]string
)

// installed finds the agents' commands the way a terminal would: through a login shell,
// so tools installed by nvm and the like are seen.
func installed(list []App) map[string]string {
	foundMu.Lock()
	defer foundMu.Unlock()
	if time.Since(foundAt) < 30*time.Second && foundBin != nil {
		return foundBin
	}
	var names []string
	for _, a := range list {
		names = append(names, strings.Fields(a.command)[0])
	}
	script := `for c in ` + strings.Join(names, " ") + `; do printf '%s=%s\n' "$c" "$(command -v "$c" 2>/dev/null)"; done`
	out, _ := exec.Command("bash", "-lic", script).Output()
	found := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && strings.HasPrefix(v, "/") {
			found[k] = v
		}
	}
	foundBin, foundAt = found, time.Now()
	return found
}

// Apps lists the agents that can be opened, saying which are installed.
func Apps() []App {
	list := apps()
	found := installed(list)
	for i := range list {
		if svg, err := logos.ReadFile("logos/" + list[i].ID + ".svg"); err == nil {
			// As a picture a logo is only pixels. Put in the page as markup, a file with a
			// script in it would run with the console's rights.
			list[i].Logo = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(svg)
		}
		list[i].Path = found[strings.Fields(list[i].command)[0]]
		list[i].Installed = list[i].Path != ""
	}
	return list
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Launch opens a terminal with the agent in it. Before the agent starts, bunshin is
// registered as an MCP server with it and the skill is put where it looks for skills, so
// the agent finds the desktops without anything else to set up.
func Launch(id string) (string, error) {
	var app *App
	for _, a := range Apps() {
		if a.ID == id {
			a := a
			app = &a
		}
	}
	if app == nil {
		return "", fmt.Errorf("unknown agent %q", id)
	}
	if !app.Installed {
		return "", fmt.Errorf("%s is not installed on this computer (no %q command)", app.Name, strings.Fields(app.command)[0])
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", err
	}
	home, _ := os.UserHomeDir()

	// Under WSL a command found on the Windows disk is a Windows program: it needs the
	// Windows Node, the Windows configuration and a Windows prompt.
	if win := windowsHome(); win != "" && strings.HasPrefix(app.Path, "/mnt/") {
		return launchWindows(app, win)
	}

	var notes []string
	if app.target != "" {
		if t, err := Find(app.target); err == nil {
			if err := t.Connect(); err != nil {
				notes = append(notes, err.Error())
			}
		}
	}
	for _, dir := range append([]string{".agents/skills"}, app.skills...) {
		if base := filepath.Join(home, filepath.Dir(dir)); !exists(base) && dir != ".agents/skills" {
			continue
		}
		p := filepath.Join(home, dir, "bunshin-desktops", "SKILL.md")
		if os.MkdirAll(filepath.Dir(p), 0o755) == nil {
			os.WriteFile(p, []byte(skills.Desktops), 0o644)
		}
	}

	work := filepath.Join(home, "bunshin-workspace")
	os.MkdirAll(work, 0o755)
	dir := filepath.Join(engine.Home(), "launch")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// The terminal runs this file. Everything it does is on screen, including the agent's
	// own questions the first time it meets a new MCP server.
	var b strings.Builder
	fmt.Fprintf(&b, "# written by bunshin: opens %s with the desktops plugged in\n", app.Name)
	fmt.Fprintf(&b, "export PATH=%s:\"$PATH\"\ncd %s\n", shellQuote(filepath.Dir(exe)), shellQuote(work))
	fmt.Fprintf(&b, "printf '\\033[36mbunshin\\033[0m  opening %s with the desktop tools\\n'\n", app.Name)
	if app.setup != "" {
		b.WriteString(strings.ReplaceAll(app.setup, "{exe}", shellQuote(exe)) + "\n")
	}
	fmt.Fprintf(&b, "%s\n", app.command)
	fmt.Fprintf(&b, "printf '\\n\\033[36mbunshin\\033[0m  %s has closed; this terminal stays open.\\n'\n", app.Name)
	// A shell to stay in: without it the window closes, taking any error message with it.
	b.WriteString("exec bash -i\n")
	script := filepath.Join(dir, app.ID+".sh")
	if err := os.WriteFile(script, []byte(b.String()), 0o700); err != nil {
		return "", err
	}
	inner := "source " + shellQuote(script)
	title := app.Name + " - bunshin"

	var cmd *exec.Cmd
	if distro := os.Getenv("WSL_DISTRO_NAME"); distro != "" {
		// From WSL: a Windows Terminal tab, or a plain console window if there is none.
		// Nothing here may contain ";", which Windows Terminal reads as its own separator.
		if wt, err := exec.LookPath("wt.exe"); err == nil {
			cmd = exec.Command(wt, "-w", "0", "new-tab", "--title", title, "wsl.exe", "-d", distro, "--", "bash", "-lic", inner)
		} else {
			cmd = exec.Command("/mnt/c/Windows/System32/cmd.exe", "/C", "start", title, "wsl.exe", "-d", distro, "--", "bash", "-lic", inner)
		}
		cmd.Dir = "/mnt/c/"
	} else {
		terms := [][]string{{"x-terminal-emulator", "-e"}, {"gnome-terminal", "--"}, {"ptyxis", "--"}, {"kgx", "-e"}, {"konsole", "-e"},
			{"xfce4-terminal", "-x"}, {"kitty"}, {"alacritty", "-e"}, {"wezterm", "start", "--"}, {"foot"}, {"xterm", "-e"}}
		if t := os.Getenv("TERMINAL"); t != "" {
			terms = append([][]string{{t, "-e"}}, terms...)
		}
		for _, t := range terms {
			if p, err := exec.LookPath(t[0]); err == nil {
				cmd = exec.Command(p, append(t[1:], "bash", "-lic", inner)...)
				break
			}
		}
		if cmd == nil {
			return "", errors.New("no terminal program found: run this yourself: bash -lic " + shellQuote(inner))
		}
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("cannot open a terminal: %w", err)
	}
	go cmd.Wait()
	msg := app.Name + " is opening in a terminal, with the bunshin tools"
	if len(notes) > 0 {
		msg += " (" + strings.Join(notes, "; ") + ")"
	}
	return msg, nil
}

// winPath turns /mnt/c/Users/x into C:\Users\x.
func winPath(p string) string {
	rest := strings.TrimPrefix(p, "/mnt/")
	if rest == p || len(rest) < 1 {
		return p
	}
	return strings.ToUpper(rest[:1]) + ":" + strings.ReplaceAll(rest[1:], "/", `\`)
}

// launchWindows opens an agent that is installed on the Windows side, from WSL. The agent
// reaches the desktops through wsl.exe, which its own configuration is told to run.
func launchWindows(app *App, win string) (string, error) {
	note := "it has no automatic connection yet: add bunshin to it as an MCP server by hand"
	if app.target != "" {
		if t, err := Find(app.target + "-windows"); err == nil {
			if err := t.Connect(); err != nil {
				note = err.Error()
			} else {
				note = ""
			}
		}
	}
	work := filepath.Join(win, "bunshin-workspace")
	os.MkdirAll(work, 0o755)
	title := app.Name + " - bunshin"
	// cmd /K keeps the window open after the agent ends, error message included.
	run := append([]string{"cmd.exe", "/K"}, strings.Fields(app.command)...)
	var cmd *exec.Cmd
	if wt, err := exec.LookPath("wt.exe"); err == nil {
		cmd = exec.Command(wt, append([]string{"-w", "0", "new-tab", "--title", title, "-d", winPath(work)}, run...)...)
	} else {
		cmd = exec.Command("/mnt/c/Windows/System32/cmd.exe", append([]string{"/C", "start", title, "/D", winPath(work)}, run...)...)
	}
	cmd.Dir = "/mnt/c/"
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("cannot open a terminal: %w", err)
	}
	go cmd.Wait()
	msg := app.Name + " (installed on Windows) is opening in a terminal"
	if note != "" {
		return msg + " (" + note + ")", nil
	}
	return msg + ", with the bunshin tools", nil
}
