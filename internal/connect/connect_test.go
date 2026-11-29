package connect

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setup(t *testing.T) string {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("WSL_DISTRO_NAME", "")
	return home
}

func TestCodexKeepsTheRestOfTheFile(t *testing.T) {
	home := setup(t)
	path := filepath.Join(home, ".codex", "config.toml")
	before := "model = \"x\"\n\n[projects.\"/a\"]\ntrust_level = \"trusted\"\n"
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(before), 0o600)
	target, err := Find("codex")
	if err != nil || !target.Found || target.Connected {
		t.Fatalf("codex should be found and not connected: %+v %v", target, err)
	}
	for i := 0; i < 2; i++ { // connecting twice must not add two tables
		if err := target.Connect(); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(path)
	if strings.Count(string(data), "[mcp_servers.bunshin]") != 1 || !strings.HasPrefix(string(data), before) {
		t.Fatalf("after connecting:\n%s", data)
	}
	if again, _ := Find("codex"); !again.Connected {
		t.Error("codex should now read as connected")
	}
	// A table added after ours must survive our removal.
	os.WriteFile(path, append(data, []byte("\n[other]\nargs = [\"a\", \"b\"]\n")...), 0o600)
	if err := target.Disconnect(); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "bunshin") || !strings.Contains(string(data), "[other]\nargs = [\"a\", \"b\"]") ||
		!strings.HasPrefix(string(data), before) {
		t.Fatalf("after disconnecting:\n%s", data)
	}
	if saved, _ := os.ReadFile(path + ".before-bunshin"); string(saved) != before {
		t.Errorf("the copy made before the first change is wrong: %q", saved)
	}
}

func TestJSONKeepsOtherServers(t *testing.T) {
	home := setup(t)
	path := filepath.Join(home, ".cursor", "mcp.json")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte(`{"mcpServers":{"other":{"command":"x"}},"theme":"dark"}`), 0o600)
	target, _ := Find("cursor")
	if err := target.Connect(); err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	data, _ := os.ReadFile(path)
	json.Unmarshal(data, &cfg)
	servers := cfg["mcpServers"].(map[string]any)
	ours := servers[ServerName].(map[string]any)
	if servers["other"] == nil || cfg["theme"] != "dark" || ours["args"].([]any)[0] != "mcp" {
		t.Fatalf("after connecting: %s", data)
	}
	if err := target.Disconnect(); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), ServerName) || !strings.Contains(string(data), `"other"`) {
		t.Fatalf("after disconnecting: %s", data)
	}
}

func TestFilesWithCommentsAreLeftAlone(t *testing.T) {
	home := setup(t)
	path := filepath.Join(home, ".config", "opencode", "opencode.json")
	os.MkdirAll(filepath.Dir(path), 0o755)
	text := "{\n  // my settings\n  \"theme\": \"x\"\n}\n"
	os.WriteFile(path, []byte(text), 0o600)
	target, _ := Find("opencode")
	if err := target.Connect(); err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Fatalf("expected advice to add the entry by hand, got %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != text {
		t.Error("a file that could not be parsed must not be touched")
	}
}

func TestAnAgentThatIsNotInstalledIsNotInvented(t *testing.T) {
	home := setup(t)
	target, _ := Find("gemini")
	if target.Found {
		t.Fatal("gemini should not be found in an empty home")
	}
	if err := target.Connect(); err == nil {
		t.Error("connecting an agent that is not installed should fail")
	}
	if _, err := os.Stat(filepath.Join(home, ".gemini")); err == nil {
		t.Error("no directory should have been created")
	}
}

// Codex writes tables of its own under a server's table (which tools were approved).
// Removing the server must take them along: left alone they name a server with no command
// and Codex refuses to start at all.
func TestCodexSubTablesGoWithTheServer(t *testing.T) {
	home := setup(t)
	path := filepath.Join(home, ".codex", "config.toml")
	os.MkdirAll(filepath.Dir(path), 0o755)
	os.WriteFile(path, []byte("model = \"x\"\n"), 0o600)
	target, _ := Find("codex")
	if err := target.Connect(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	approvals := "\n[mcp_servers.bunshin.tools.screenshot]\napproval_mode = \"approve\"\n\n[mcp_servers.bunshin.tools.click]\napproval_mode = \"approve\"\n\n[tui]\nx = 1\n"
	os.WriteFile(path, append(data, []byte(approvals)...), 0o600)

	if err := target.Connect(); err != nil { // connecting again keeps the approvals and stays valid
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	text := string(data)
	if strings.Count(text, "[mcp_servers.bunshin]") != 1 || !strings.Contains(text, "tools.screenshot") ||
		strings.Index(text, "[mcp_servers.bunshin]") > strings.Index(text, "[mcp_servers.bunshin.tools.screenshot]") {
		t.Fatalf("after connecting again:\n%s", text)
	}
	if err := target.Disconnect(); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "mcp_servers") || !strings.Contains(string(data), "[tui]\nx = 1") || !strings.Contains(string(data), "model = \"x\"") {
		t.Fatalf("after disconnecting:\n%s", data)
	}
}
