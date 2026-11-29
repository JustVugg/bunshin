// Package connect plugs bunshin into the agents installed on this computer: it writes
// the MCP server entry each one expects, in the file each one reads, and can take it out
// again. A copy of every file is kept next to it before the first change.
//
// Under WSL it also finds the agents installed on the Windows side (Claude Desktop, the
// Codex and Cursor apps) and connects them through wsl.exe.
package connect

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/JustVugg/bunshin/skills"
)

// ServerName is the name bunshin is registered under everywhere.
const ServerName = "bunshin"

// Target is one place bunshin can be connected to.
type Target struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Where     string `json:"where"`     // the file that is changed
	Found     bool   `json:"found"`     // the agent seems to be installed
	Connected bool   `json:"connected"` // bunshin is already in its configuration
	Note      string `json:"note,omitempty"`

	kind    string // json, toml, claude, skill
	key     string // for json: the object holding the servers
	entry   func(command string, args []string) map[string]any
	windows bool
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// windowsHome returns the user's Windows home as seen from WSL, or "".
func windowsHome() string {
	if os.Getenv("WSL_DISTRO_NAME") == "" {
		return ""
	}
	out, err := exec.Command("/mnt/c/Windows/System32/cmd.exe", "/C", "echo %USERPROFILE%").Output()
	if err != nil {
		return ""
	}
	p := strings.TrimSpace(string(out))
	if len(p) < 3 || p[1] != ':' {
		return ""
	}
	wsl := "/mnt/" + strings.ToLower(p[:1]) + strings.ReplaceAll(p[2:], `\`, "/")
	if !exists(wsl) {
		return ""
	}
	return wsl
}

func standard(command string, args []string) map[string]any {
	return map[string]any{"command": command, "args": args}
}

// Targets lists the agents bunshin knows how to connect, installed or not.
func Targets() []*Target {
	home, _ := os.UserHomeDir()
	cfg := os.Getenv("XDG_CONFIG_HOME")
	if cfg == "" {
		cfg = filepath.Join(home, ".config")
	}
	list := []*Target{
		{ID: "claude-code", Name: "Claude Code", Where: filepath.Join(home, ".claude.json"), kind: "claude"},
		{ID: "codex", Name: "Codex (CLI, app and IDE)", Where: filepath.Join(home, ".codex", "config.toml"), kind: "toml"},
		{ID: "pi", Name: "pi", Where: filepath.Join(home, ".pi", "agent", "mcp.json"), kind: "json", key: "mcpServers", entry: standard},
		{ID: "opencode", Name: "OpenCode", Where: filepath.Join(cfg, "opencode", "opencode.json"), kind: "json", key: "mcp",
			entry: func(c string, a []string) map[string]any {
				return map[string]any{"type": "local", "command": append([]string{c}, a...), "enabled": true}
			}},
		{ID: "claude-desktop", Name: "Claude Desktop", Where: filepath.Join(cfg, "Claude", "claude_desktop_config.json"), kind: "json", key: "mcpServers", entry: standard},
		{ID: "cursor", Name: "Cursor", Where: filepath.Join(home, ".cursor", "mcp.json"), kind: "json", key: "mcpServers", entry: standard},
		{ID: "gemini", Name: "Gemini CLI", Where: filepath.Join(home, ".gemini", "settings.json"), kind: "json", key: "mcpServers", entry: standard},
		{ID: "windsurf", Name: "Windsurf", Where: filepath.Join(home, ".codeium", "windsurf", "mcp_config.json"), kind: "json", key: "mcpServers", entry: standard},
		{ID: "skill", Name: "Skill for agents", Where: filepath.Join(home, ".agents", "skills", "bunshin-desktops", "SKILL.md"), kind: "skill",
			Note: "teaches agents to use the desktops well; read by pi, Codex and others from ~/.agents/skills"},
		{ID: "skill-claude", Name: "Skill for Claude Code", Where: filepath.Join(home, ".claude", "skills", "bunshin-desktops", "SKILL.md"), kind: "skill"},
	}
	if win := windowsHome(); win != "" {
		list = append(list,
			&Target{ID: "claude-desktop-windows", Name: "Claude Desktop (Windows)", windows: true, kind: "json", key: "mcpServers", entry: standard,
				Where: filepath.Join(win, "AppData", "Roaming", "Claude", "claude_desktop_config.json")},
			&Target{ID: "codex-windows", Name: "Codex app (Windows)", windows: true, kind: "toml", Where: filepath.Join(win, ".codex", "config.toml")},
			&Target{ID: "cursor-windows", Name: "Cursor (Windows)", windows: true, kind: "json", key: "mcpServers", entry: standard,
				Where: filepath.Join(win, ".cursor", "mcp.json")},
			&Target{ID: "pi-windows", Name: "pi (Windows)", windows: true, kind: "json", key: "mcpServers", entry: standard,
				Where: filepath.Join(win, ".pi", "agent", "mcp.json")})
	}
	for _, t := range list {
		t.refresh()
	}
	return list
}

// Find returns the target with an id.
func Find(id string) (*Target, error) {
	for _, t := range Targets() {
		if t.ID == id {
			return t, nil
		}
	}
	return nil, fmt.Errorf("unknown agent %q: run 'bunshin connect' to see the list", id)
}

func (t *Target) refresh() {
	switch t.kind {
	case "claude":
		_, err := exec.LookPath("claude")
		t.Found = err == nil
		if !t.Found {
			t.Note = "the claude command is not on PATH"
		}
		data, _ := os.ReadFile(t.Where)
		var cfg struct {
			MCP map[string]any `json:"mcpServers"`
		}
		json.Unmarshal(data, &cfg)
		_, t.Connected = cfg.MCP[ServerName]
	case "skill":
		t.Found = true
		t.Connected = exists(t.Where)
	case "toml":
		t.Found = exists(filepath.Dir(t.Where))
		data, _ := os.ReadFile(t.Where)
		t.Connected = tomlSection.Match(data)
	case "json":
		// The agent counts as installed when its configuration directory is there.
		t.Found = exists(filepath.Dir(t.Where))
		if servers, _, err := t.readJSON(); err == nil {
			_, t.Connected = servers[ServerName]
		}
	}
}

// command is how this agent must start bunshin's MCP server.
func (t *Target) command() (string, []string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", nil, err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return "", nil, err
	}
	if !t.windows {
		return exe, []string{"mcp"}, nil
	}
	// A Windows program reaches into WSL through wsl.exe.
	args := []string{}
	if d := os.Getenv("WSL_DISTRO_NAME"); d != "" {
		args = append(args, "-d", d)
	}
	return "wsl.exe", append(args, "-e", exe, "mcp"), nil
}

func backup(path string) {
	if data, err := os.ReadFile(path); err == nil && !exists(path+".before-bunshin") {
		os.WriteFile(path+".before-bunshin", data, 0o600)
	}
}

func (t *Target) readJSON() (servers map[string]any, whole map[string]any, err error) {
	whole = map[string]any{}
	data, rerr := os.ReadFile(t.Where)
	if rerr == nil && len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &whole); err != nil {
			return nil, nil, fmt.Errorf("%s is not plain JSON (comments?), so it was left alone. Add this by hand under %q: %s",
				t.Where, t.key, t.snippet())
		}
	}
	servers, _ = whole[t.key].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	return servers, whole, nil
}

func (t *Target) snippet() string {
	c, a, _ := t.command()
	out, _ := json.Marshal(map[string]any{ServerName: t.entry(c, a)})
	return string(out)
}

var tomlSection = regexp.MustCompile(`(?m)^\[mcp_servers\.("bunshin"|bunshin)\][ \t]*$`)

// tomlTable matches any table header, to walk a TOML file table by table.
var tomlTable = regexp.MustCompile(`^\s*\[+\s*([^\]]+?)\s*\]+\s*$`)

// withoutSection returns a TOML text without our server's tables. With whole set it also
// drops the tables under it, such as the per-tool approvals Codex writes on its own: left
// behind without the server they belong to, they are a server with no command, and Codex
// refuses to start. Without whole only the main table goes, to be written again.
func withoutSection(text string, whole bool) string {
	var out []string
	skip := false
	for _, line := range strings.Split(text, "\n") {
		if m := tomlTable.FindStringSubmatch(line); m != nil {
			name := strings.ReplaceAll(m[1], `"`, "")
			skip = name == "mcp_servers."+ServerName || (whole && strings.HasPrefix(name, "mcp_servers."+ServerName+"."))
		}
		if !skip {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func tomlString(s string) string {
	b, _ := json.Marshal(s) // a JSON string is a valid TOML basic string
	return string(b)
}

// Connect adds bunshin to the agent's configuration. It is safe to repeat.
func (t *Target) Connect() error {
	command, args, err := t.command()
	if err != nil {
		return err
	}
	switch t.kind {
	case "claude":
		exec.Command("claude", "mcp", "remove", "--scope", "user", ServerName).Run() // replace an older entry
		out, err := exec.Command("claude", append([]string{"mcp", "add", "--scope", "user", ServerName, "--", command}, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("claude mcp add: %s", strings.TrimSpace(string(out)))
		}
	case "skill":
		if err := os.MkdirAll(filepath.Dir(t.Where), 0o755); err != nil {
			return err
		}
		return os.WriteFile(t.Where, []byte(skills.Desktops), 0o644)
	case "toml":
		data, _ := os.ReadFile(t.Where)
		backup(t.Where)
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = tomlString(a)
		}
		block := fmt.Sprintf("[mcp_servers.bunshin]\ncommand = %s\nargs = [%s]\n", tomlString(command), strings.Join(quoted, ", "))
		// The main table has to come before the tables under it, so it goes right ahead of
		// the first of them when there are any, and at the end of the file otherwise.
		text := strings.TrimRight(withoutSection(string(data), false), "\n")
		sub := regexp.MustCompile(`(?m)^\[mcp_servers\.("bunshin"|bunshin)\.`).FindStringIndex(text)
		if sub != nil {
			text = strings.TrimRight(text[:sub[0]], "\n") + "\n\n" + block + "\n" + text[sub[0]:] + "\n"
		} else {
			if text != "" {
				text += "\n\n"
			}
			text += block
		}
		if err := os.MkdirAll(filepath.Dir(t.Where), 0o755); err != nil {
			return err
		}
		return os.WriteFile(t.Where, []byte(text), 0o600)
	case "json":
		servers, whole, err := t.readJSON()
		if err != nil {
			return err
		}
		backup(t.Where)
		servers[ServerName] = t.entry(command, args)
		whole[t.key] = servers
		return t.writeJSON(whole)
	}
	return nil
}

// Disconnect takes bunshin out of the agent's configuration.
func (t *Target) Disconnect() error {
	switch t.kind {
	case "claude":
		out, err := exec.Command("claude", "mcp", "remove", "--scope", "user", ServerName).CombinedOutput()
		if err != nil {
			return fmt.Errorf("claude mcp remove: %s", strings.TrimSpace(string(out)))
		}
	case "skill":
		return os.RemoveAll(filepath.Dir(t.Where))
	case "toml":
		data, err := os.ReadFile(t.Where)
		if err != nil {
			return nil
		}
		text := strings.TrimRight(withoutSection(string(data), true), "\n") + "\n"
		return os.WriteFile(t.Where, []byte(text), 0o600)
	case "json":
		servers, whole, err := t.readJSON()
		if err != nil {
			return err
		}
		if _, ok := servers[ServerName]; !ok {
			return nil
		}
		delete(servers, ServerName)
		whole[t.key] = servers
		return t.writeJSON(whole)
	}
	return nil
}

func (t *Target) writeJSON(whole map[string]any) error {
	if !exists(filepath.Dir(t.Where)) {
		return errors.New(t.Name + " does not seem to be installed: " + filepath.Dir(t.Where) + " does not exist")
	}
	out, err := json.MarshalIndent(whole, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(t.Where, append(out, '\n'), 0o600)
}
