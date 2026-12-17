package keys

// The key vocabulary: what a key is — its code, its modifiers and the
// identity a binding switches on. The parser that decodes bytes into these
// (internal/adapters/terminal/elm → key_parser.go) and the messages that
// carry them (KeyPressMsg) live one layer up, with the loop: a message type
// can only be a message in the package that seals Msg.

import (
	"strings"
	"unicode"
)

// KeyMod represents modifier keys.
type KeyMod int

// Modifier bits. Values mirror ultraviolet's KeyMod so that any code
// comparing them keeps working.
const (
	ModShift KeyMod = 1 << iota
	ModAlt
	ModCtrl
	ModMeta
	ModHyper
	ModSuper
	ModCapsLock
	ModNumLock
	ModScrollLock
)

// Contains reports whether m contains all bits of mods.
func (m KeyMod) Contains(mods KeyMod) bool { return m&mods == mods }

// Special key codes. Values mirror ultraviolet's Key constants so tests
// constructing Key{Code: KeyEnter} etc. keep working.
const (
	// KeyExtended is a special key code used to signify that a key event
	// contains multiple runes.
	KeyExtended = unicode.MaxRune + 1

	// Special keys.
	KeyUp rune = KeyExtended + iota + 1
	KeyDown
	KeyRight
	KeyLeft
	KeyInsert
	KeyDelete
	KeyPgUp
	KeyPgDown
	KeyHome
	KeyEnd
	KeyF1
	KeyF2
	KeyF3
	KeyF4
	KeyF5
	KeyF6
	KeyF7
	KeyF8
	KeyF9
	KeyF10
	KeyF11
	KeyF12

	// Special names in C0/G0 (real control characters).
	KeyBackspace = rune(0x7f) // DEL
	KeyTab       = rune(0x09) // HT
	KeyEnter     = rune(0x0d) // CR
	KeyEscape    = rune(0x1b) // ESC
	KeySpace     = rune(0x20) // SP
)

// Key represents a key press. Text is populated only for printable
// characters (e.g. "A" for shift+a); Mod holds the modifiers; Code is the
// key code (a special key constant or a rune).
type Key struct {
	Text string
	Mod  KeyMod
	Code rune
}

// String returns the textual representation of the key. It returns the
// printable text when present (so shift+a gives "A", not "shift+a"),
// otherwise the keystroke representation ("enter", "ctrl+a", "shift+up").
func (k Key) String() string {
	if len(k.Text) > 0 && k.Text != " " {
		return k.Text
	}
	return k.Keystroke()
}

// Keystroke returns the modifier-prefixed representation of the key
// ("ctrl+shift+a", "shift+up", "pgdown", ...).
func (k Key) Keystroke() string {
	var sb strings.Builder
	if k.Mod.Contains(ModCtrl) {
		sb.WriteString("ctrl+")
	}
	if k.Mod.Contains(ModAlt) {
		sb.WriteString("alt+")
	}
	if k.Mod.Contains(ModShift) {
		sb.WriteString("shift+")
	}

	if kt, ok := keyTypeString[k.Code]; ok {
		sb.WriteString(kt)
	} else {
		switch k.Code {
		case KeyExtended:
			// Multiple runes: use the text.
			sb.WriteString(k.Text)
		default:
			sb.WriteRune(k.Code)
		}
	}
	return sb.String()
}

var keyTypeString = map[rune]string{
	KeyEnter:     "enter",
	KeyTab:       "tab",
	KeyBackspace: "backspace",
	KeyEscape:    "esc",
	KeySpace:     "space",
	KeyUp:        "up",
	KeyDown:      "down",
	KeyLeft:      "left",
	KeyRight:     "right",
	KeyInsert:    "insert",
	KeyDelete:    "delete",
	KeyPgUp:      "pgup",
	KeyPgDown:    "pgdown",
	KeyHome:      "home",
	KeyEnd:       "end",
	KeyF1:        "f1",
	KeyF2:        "f2",
	KeyF3:        "f3",
	KeyF4:        "f4",
	KeyF5:        "f5",
	KeyF6:        "f6",
	KeyF7:        "f7",
	KeyF8:        "f8",
	KeyF9:        "f9",
	KeyF10:       "f10",
	KeyF11:       "f11",
	KeyF12:       "f12",
}

// Chord is a key's identity: its code and modifier set, and nothing else.
// Comparable, so it can be a switch/`case` value and a map key.
type Chord struct {
	Code rune
	Mod  KeyMod
}

// Chord returns the key's identity (Code + Mod).
func (k Key) Chord() Chord { return Chord{Code: k.Code, Mod: k.Mod} }

// String renders the chord the way a key with no text would render: "ctrl+a",
// "shift+up", "enter". For display and test names; binding still compares Code
// and Mod, never this string.
func (c Chord) String() string { return Key{Code: c.Code, Mod: c.Mod}.String() }
