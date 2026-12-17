package elm

import "github.com/alayacore/alayacore/internal/theme"

// The messages a model raises for itself — the ones the terminal adapter's
// Update handles rather than the loop. They live here because Msg is sealed:
// a type can only be a message in the package its isMsg is written in.
//
// Their fields are exported because the model builds and reads them from
// outside this package. That is the cost of sealing Msg elsewhere, and it is
// confined to this file: the loop itself never looks at them.

// EditorAction classifies what should happen after the editor closes.
type EditorAction int

const (
	EditorActionNone        EditorAction = iota // e.g. display viewing — no side effects
	EditorActionUpdateInput                     // update input field with editor content
)

// EditorFinishedMsg is sent when an external editor closes.
//
//   - For EditorActionNone: content is empty, no side effects.
//   - For EditorActionUpdateInput: content contains the editor's text.
type EditorFinishedMsg struct {
	Content string
	Err     error
	Action  EditorAction
}

// EditorStartMsg is sent to trigger actual editor execution (lazy temp file
// creation).
type EditorStartMsg struct {
	EditorCmd  string
	EditorArgs []string
	Action     EditorAction
	Content    string // content to write to the temp file (captured at open time)
}

// ThemePreviewMsg is sent when a theme preview should be applied.
type ThemePreviewMsg struct {
	Theme *theme.Theme
	ID    int // ID to check if this preview is still current
}

// SessionLoadedMsg is sent when the async session loading completes.
type SessionLoadedMsg struct{}

// SessionLoadingErrorMsg is sent when the async session loading fails.
type SessionLoadingErrorMsg struct {
	Err error
}

// DisplayErrorMsg carries an error message to be written to the display output
// via Terminal.Update, ensuring all OutputWriter mutations happen on the event
// loop.
type DisplayErrorMsg struct {
	Message string
}

// DisplayNoticeMsg carries a notification message to be written to the display
// output via Terminal.Update.
type DisplayNoticeMsg struct {
	Message string
}

// TickMsg is sent periodically to update the display. It is the only message
// that keeps that periodicity going: Update answers it with another tickCmd.
type TickMsg struct{}

// SubmitTickMsg is one early refresh requested by a submit (keybinds.go →
// scheduleTick). It runs the same work as TickMsg but schedules nothing, so a
// submit cannot seed a second periodic chain.
type SubmitTickMsg struct{}
