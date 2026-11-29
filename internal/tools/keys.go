package tools

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/JustVugg/bunshin/internal/agent"
)

// X11 keysyms by name. Names are the X ones (as xdotool takes them), matched without
// regard to case, plus the short forms people actually type.
var keysyms = map[string]uint32{
	"return": 0xff0d, "enter": 0xff0d, "kp_enter": 0xff8d, "tab": 0xff09, "escape": 0xff1b, "esc": 0xff1b,
	"backspace": 0xff08, "delete": 0xffff, "del": 0xffff, "insert": 0xff63, "ins": 0xff63,
	"home": 0xff50, "end": 0xff57, "page_up": 0xff55, "prior": 0xff55, "pageup": 0xff55, "pgup": 0xff55,
	"page_down": 0xff56, "next": 0xff56, "pagedown": 0xff56, "pgdn": 0xff56,
	"left": 0xff51, "up": 0xff52, "right": 0xff53, "down": 0xff54,
	"space": 0x20, "menu": 0xff67, "print": 0xff61, "pause": 0xff13, "caps_lock": 0xffe5, "num_lock": 0xff7f,
	"scroll_lock": 0xff14,
	"shift":       0xffe1, "shift_l": 0xffe1, "shift_r": 0xffe2,
	"ctrl": 0xffe3, "control": 0xffe3, "control_l": 0xffe3, "control_r": 0xffe4,
	"alt": 0xffe9, "alt_l": 0xffe9, "alt_r": 0xffea, "option": 0xffe9,
	"super": 0xffeb, "super_l": 0xffeb, "super_r": 0xffec, "meta": 0xffeb, "cmd": 0xffeb, "win": 0xffeb,
	"minus": 0x2d, "plus": 0x2b, "equal": 0x3d, "comma": 0x2c, "period": 0x2e, "slash": 0x2f, "backslash": 0x5c,
	"semicolon": 0x3b, "colon": 0x3a, "apostrophe": 0x27, "quotedbl": 0x22, "grave": 0x60, "asciitilde": 0x7e,
	"bracketleft": 0x5b, "bracketright": 0x5d, "braceleft": 0x7b, "braceright": 0x7d, "parenleft": 0x28,
	"parenright": 0x29, "less": 0x3c, "greater": 0x3e, "question": 0x3f, "exclam": 0x21, "at": 0x40,
	"numbersign": 0x23, "dollar": 0x24, "percent": 0x25, "asciicircum": 0x5e, "ampersand": 0x26, "asterisk": 0x2a,
	"underscore": 0x5f, "bar": 0x7c,
}

func init() {
	for i := uint32(1); i <= 12; i++ {
		keysyms[fmt.Sprintf("f%d", i)] = 0xffbd + i
	}
}

// Keysym returns the X11 keysym for a key name.
func Keysym(name string) (uint32, error) { return keysym(name) }

// AddKeys appends the presses for chords such as "ctrl+l Return" to an input list.
func AddKeys(in *agent.Input, keys string) error { return addKeys(in, keys) }

func keysym(name string) (uint32, error) {
	if k, ok := keysyms[strings.ToLower(name)]; ok {
		return k, nil
	}
	if utf8.RuneCountInString(name) == 1 {
		r, _ := utf8.DecodeRuneInString(name)
		if r >= 0x20 && r <= 0xff {
			return uint32(r), nil
		}
		return 0x01000000 | uint32(r), nil
	}
	return 0, fmt.Errorf("unknown key %q: use names such as Return, Tab, Escape, Page_Down, F5, or chords such as ctrl+l", name)
}

// addKeys appends to in the presses for a string such as "ctrl+l Return": chords
// separated by spaces, keys of a chord joined by "+".
func addKeys(in *agent.Input, keys string) error {
	chords := strings.Fields(keys)
	if len(chords) == 0 {
		return fmt.Errorf("no keys given")
	}
	for _, chord := range chords {
		var syms []uint32
		var parts []string
		switch {
		case chord == "+":
			parts = []string{"plus"}
		case strings.HasSuffix(chord, "++"): // "ctrl++" is ctrl and the plus key
			parts = append(strings.Split(strings.TrimSuffix(chord, "++"), "+"), "plus")
		default:
			parts = strings.Split(chord, "+")
		}
		for i, part := range parts {
			k, err := keysym(part)
			if err != nil {
				return err
			}
			// With modifiers held, a letter means its key: ctrl+L is ctrl+l.
			if i > 0 && k >= 'A' && k <= 'Z' && !hasShift(syms) {
				k += 'a' - 'A'
			}
			syms = append(syms, k)
		}
		for _, k := range syms {
			in.Key(k, true)
		}
		for i := len(syms) - 1; i >= 0; i-- {
			in.Key(syms[i], false)
		}
	}
	return nil
}

func hasShift(syms []uint32) bool {
	for _, k := range syms {
		if k == 0xffe1 || k == 0xffe2 {
			return true
		}
	}
	return false
}
