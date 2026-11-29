package tools

import (
	"encoding/binary"
	"testing"

	"github.com/JustVugg/bunshin/internal/agent"
)

// keysOf decodes the key operations of an input list: keysym and down, in order.
func keysOf(t *testing.T, keys string) []uint32 {
	t.Helper()
	in := &agent.Input{}
	if err := addKeys(in, keys); err != nil {
		t.Fatalf("addKeys(%q): %v", keys, err)
	}
	raw := agent.RawInput(in)
	var out []uint32
	for i := 0; i+6 <= len(raw); i += 6 {
		if raw[i] != 3 {
			t.Fatalf("unexpected operation %d", raw[i])
		}
		k := binary.LittleEndian.Uint32(raw[i+1:])
		if raw[i+5] == 0 {
			k |= 1 << 31 // mark releases
		}
		out = append(out, k)
	}
	return out
}

func TestChords(t *testing.T) {
	const up = 1 << 31
	cases := map[string][]uint32{
		"Return":       {0xff0d, 0xff0d | up},
		"ctrl+l":       {0xffe3, 'l', 'l' | up, 0xffe3 | up},
		"ctrl+L":       {0xffe3, 'l', 'l' | up, 0xffe3 | up},
		"ctrl+shift+t": {0xffe3, 0xffe1, 't', 't' | up, 0xffe1 | up, 0xffe3 | up},
		"ctrl++":       {0xffe3, '+', '+' | up, 0xffe3 | up},
		"alt+Left":     {0xffe9, 0xff51, 0xff51 | up, 0xffe9 | up},
		"F5 Escape":    {0xffc2, 0xffc2 | up, 0xff1b, 0xff1b | up},
		"Page_Down":    {0xff56, 0xff56 | up},
		"€":            {0x010020ac, 0x010020ac | up},
	}
	for keys, want := range cases {
		got := keysOf(t, keys)
		if len(got) != len(want) {
			t.Errorf("%q: got %x, want %x", keys, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%q: got %x, want %x", keys, got, want)
				break
			}
		}
	}
}

func TestUnknownKey(t *testing.T) {
	for _, keys := range []string{"", "NoSuchKey", "ctrl+banana"} {
		if err := addKeys(&agent.Input{}, keys); err == nil {
			t.Errorf("%q: expected an error", keys)
		}
	}
}

func TestSchemasNameTheirRequiredFields(t *testing.T) {
	if len(List) != 15 {
		t.Fatalf("expected 15 tools, found %d", len(List))
	}
	for _, tool := range List {
		props := tool.InputSchema["properties"].(map[string]any)
		for _, r := range tool.InputSchema["required"].([]string) {
			if _, ok := props[r]; !ok {
				t.Errorf("%s: required field %q has no schema", tool.Name, r)
			}
		}
	}
}
