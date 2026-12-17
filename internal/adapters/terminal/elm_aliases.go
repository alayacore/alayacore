package terminal

// The Elm core lives in internal/adapters/terminal/elm — the loop, the message
// set, the key vocabulary and the input reader — so that the input layer can
// be a package of its own without this one. What this file holds is the names
// the adapter's model and its tests have always used for it, aliased to where
// they now live: a type alias adds no name, it carries the one that was there.
//
// The message types a model raises for itself (TickMsg, DisplayErrorMsg, …)
// are not here: their fields are exported now, so the sites that build and read
// them spell both the package and the field.

import (
	"os/exec"
	"time"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

type (
	Msg   = elm.Msg
	Cmd   = elm.Cmd
	Model = elm.Model
	View  = elm.View

	Program = elm.Program

	BatchMsg   = elm.BatchMsg
	QuitMsg    = elm.QuitMsg
	SuspendMsg = elm.SuspendMsg

	KeyMod        = elm.KeyMod
	Key           = elm.Key
	KeyMsg        = elm.KeyMsg
	KeyPressMsg   = elm.KeyPressMsg
	Chord         = elm.Chord
	PasteMsg      = elm.PasteMsg
	ScreenSizeMsg = elm.ScreenSizeMsg
	FocusMsg      = elm.FocusMsg
	BlurMsg       = elm.BlurMsg
	KeyParser     = elm.KeyParser

	EditorAction = elm.EditorAction
)

// The modifier bits and the key codes the parser decodes and the bindings
// switch on.
const (
	ModShift      = elm.ModShift
	ModAlt        = elm.ModAlt
	ModCtrl       = elm.ModCtrl
	ModMeta       = elm.ModMeta
	ModHyper      = elm.ModHyper
	ModSuper      = elm.ModSuper
	ModCapsLock   = elm.ModCapsLock
	ModNumLock    = elm.ModNumLock
	ModScrollLock = keys.ModScrollLock
	KeyExtended   = elm.KeyExtended

	KeyUp        = elm.KeyUp
	KeyDown      = elm.KeyDown
	KeyRight     = elm.KeyRight
	KeyLeft      = elm.KeyLeft
	KeyInsert    = elm.KeyInsert
	KeyDelete    = elm.KeyDelete
	KeyPgUp      = elm.KeyPgUp
	KeyPgDown    = elm.KeyPgDown
	KeyHome      = elm.KeyHome
	KeyEnd       = elm.KeyEnd
	KeyF1        = elm.KeyF1
	KeyF2        = elm.KeyF2
	KeyF3        = elm.KeyF3
	KeyF4        = elm.KeyF4
	KeyF5        = elm.KeyF5
	KeyF6        = elm.KeyF6
	KeyF7        = elm.KeyF7
	KeyF8        = elm.KeyF8
	KeyF9        = elm.KeyF9
	KeyF10       = elm.KeyF10
	KeyF11       = elm.KeyF11
	KeyF12       = elm.KeyF12
	KeyBackspace = keys.KeyBackspace
	KeyTab       = elm.KeyTab
	KeyEnter     = elm.KeyEnter
	KeyEscape    = elm.KeyEscape
	KeySpace     = elm.KeySpace

	EditorActionNone        = elm.EditorActionNone
	EditorActionUpdateInput = elm.EditorActionUpdateInput
)

// NewView builds a View with the given content.
func NewView(s string) View { return elm.NewView(s) }

// Quit is a special command that tells the program to exit.
func Quit() Msg { return elm.Quit() }

// Suspend is a special command that tells the program to suspend.
func Suspend() Msg { return elm.Suspend() }

// Batch performs a bunch of commands concurrently with no ordering guarantees.
func Batch(cmds ...Cmd) Cmd { return elm.Batch(cmds...) }

// Sequence runs the given commands one at a time, in order.
func Sequence(cmds ...Cmd) Cmd { return elm.Sequence(cmds...) }

// Tick produces a command that fires once after the given duration.
func Tick(d time.Duration, fn func(time.Time) Msg) Cmd { return elm.Tick(d, fn) }

// ForceRepaintCmd returns a Cmd that repaints the current model.
func ForceRepaintCmd() Cmd { return elm.ForceRepaintCmd() }

// ExecProcess runs the given *exec.Cmd in a blocking fashion.
func ExecProcess(c *exec.Cmd, fn func(error) Msg) Cmd { return elm.ExecProcess(c, fn) }

// Run starts the TUI program: opens the TTY, enters raw mode and the alt
// screen, runs the event loop, and restores the terminal on the way out.
func Run(model Model) (Model, error) { return elm.Run(model) }
