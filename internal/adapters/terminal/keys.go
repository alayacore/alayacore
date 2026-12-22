package terminal

// Key bindings for the terminal UI, as structured chords (Code + Mod).
//
// A binding is a Chord, never a string: the parser produces a KeyMsg, whose
// Chord() is the key's identity, and every handler switches on that. Strings are
// for rendering and tests (Key.String), not for deciding what a key means — a
// mistyped string literal is a binding that silently never fires, which is what
// this file exists to make impossible.
//
// This is the single source of truth for the chords the UI binds.

import (
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
	"github.com/alayacore/alayacore/internal/commands"
)

// Navigation and editing keys.
var (
	keyUp        = keys.Chord{Code: keys.KeyUp}
	keyDown      = keys.Chord{Code: keys.KeyDown}
	keyLeft      = keys.Chord{Code: keys.KeyLeft}
	keyRight     = keys.Chord{Code: keys.KeyRight}
	keyTab       = keys.Chord{Code: keys.KeyTab}
	keyEnter     = keys.Chord{Code: keys.KeyEnter}
	keyEsc       = keys.Chord{Code: keys.KeyEscape}
	keySpace     = keys.Chord{Code: keys.KeySpace}
	keyHome      = keys.Chord{Code: keys.KeyHome}
	keyEnd       = keys.Chord{Code: keys.KeyEnd}
	keyPgUp      = keys.Chord{Code: keys.KeyPgUp}
	keyPgDown    = keys.Chord{Code: keys.KeyPgDown}
	keyF1        = keys.Chord{Code: keys.KeyF1}
	keyBackspace = keys.Chord{Code: keys.KeyBackspace}
	keyDelete    = keys.Chord{Code: keys.KeyDelete}
)

// Letter and punctuation keys. An uppercase letter is the chord a terminal
// reports for shift+<letter> — the modifier never reaches the program, the
// case does.
var (
	keyJ = keys.Chord{Code: 'j'}
	keyK = keys.Chord{Code: 'k'}
	keyH = keys.Chord{Code: 'H'}
	keyL = keys.Chord{Code: 'L'}
	keyM = keys.Chord{Code: 'M'}
	keyB = keys.Chord{Code: 'b'}
	keyF = keys.Chord{Code: 'f'}
	keyR = keys.Chord{Code: 'r'}
	keyY = keys.Chord{Code: 'y'}
	keyN = keys.Chord{Code: 'n'}
	keyC = keys.Chord{Code: 'c'}

	keyYCapital = keys.Chord{Code: 'Y'}
	keyNCapital = keys.Chord{Code: 'N'}
	keyCCapital = keys.Chord{Code: 'C'}

	// The pointer's two ends are `G`: bare for the last window, counted for an
	// absolute window (`1G` is the first). It is vi's own letter for the last
	// line. (The viewport's own ends are Home/End and `<`/`>` below.)
	keyG = keys.Chord{Code: 'G'}

	// The viewport's own ends, which name no window: Home and `<` go to the
	// document's first row, End and `>` to its last (docs/tui.md → Navigation).
	keyLess    = keys.Chord{Code: '<'}
	keyGreater = keys.Chord{Code: '>'}

	keyColon = keys.Chord{Code: ':'}
)

// countDigit reports the digit a chord spells, for the count prefix typed in the
// display pane. Digits are read as themselves — no chord constant per digit —
// and a modified digit is not one: Alt+<digit> arrives ESC-prefixed and is
// decoded as its own chord, which is unbound (this file has no Alt chord).
func countDigit(c keys.Chord) (int, bool) {
	if c.Mod != 0 || c.Code < '0' || c.Code > '9' {
		return 0, false
	}
	return int(c.Code - '0'), true
}

// Control combinations.
var (
	keyCtrlA = keys.Chord{Code: 'a', Mod: keys.ModCtrl}
	keyCtrlC = keys.Chord{Code: 'c', Mod: keys.ModCtrl}
	keyCtrlD = keys.Chord{Code: 'd', Mod: keys.ModCtrl}
	keyCtrlE = keys.Chord{Code: 'e', Mod: keys.ModCtrl}
	keyCtrlG = keys.Chord{Code: 'g', Mod: keys.ModCtrl}
	keyCtrlH = keys.Chord{Code: 'h', Mod: keys.ModCtrl}
	keyCtrlJ = keys.Chord{Code: 'j', Mod: keys.ModCtrl}
	keyCtrlL = keys.Chord{Code: 'l', Mod: keys.ModCtrl}
	keyCtrlO = keys.Chord{Code: 'o', Mod: keys.ModCtrl}
	keyCtrlP = keys.Chord{Code: 'p', Mod: keys.ModCtrl}
	keyCtrlR = keys.Chord{Code: 'r', Mod: keys.ModCtrl}
	keyCtrlS = keys.Chord{Code: 's', Mod: keys.ModCtrl}
	keyCtrlT = keys.Chord{Code: 't', Mod: keys.ModCtrl}
	keyCtrlU = keys.Chord{Code: 'u', Mod: keys.ModCtrl}
	keyCtrlW = keys.Chord{Code: 'w', Mod: keys.ModCtrl}
	keyCtrlX = keys.Chord{Code: 'x', Mod: keys.ModCtrl}
	keyCtrlY = keys.Chord{Code: 'y', Mod: keys.ModCtrl}
	keyCtrlZ = keys.Chord{Code: 'z', Mod: keys.ModCtrl}
)

// Command names (used with ":" prefix in input). cmdQuit and cmdCancel are
// session command names (shared constants) that the TUI intercepts to add its
// own behavior — the confirmation dialog, the exit code. A short form such as
// ":q" needs no constant of its own: handleCommand resolves it through
// commands.Canonical before this table is consulted. suspend/help are
// adapter-local controls with no session command behind them.
const (
	cmdQuit    = commands.CommandNameQuit
	cmdCancel  = commands.CommandNameCancel
	cmdSuspend = "suspend"
	cmdHelp    = "help"
)
