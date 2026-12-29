package terminal

// What the terminal does when its reader goes away: the task in flight is
// canceled, and the input stream is closed so the session can end.
//
// Canceling is what saves the work, not a separate write. A task that unwinds
// hands processPrompt's accumulated contents back through taskResultCh and
// handleTaskDone writes them, so the steps that already ran are in the file —
// and the process ends instead of living on with nobody able to reach it. The
// terminal adapter has no other lever: with the keyboard gone there is no `c`
// to press, so waiting on a task is waiting on something the user cannot stop.

import (
	"encoding/json"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/theme"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

func TestInputEndedCancelsTheTaskThenClosesTheInput(t *testing.T) {
	cap := &captureWriteCloser{}
	m := NewTerminal(Options{
		Out: NewTerminalOutput(DefaultStyles()), Input: cap,
		Width: 80, Height: 24,
		Theme: theme.DefaultTheme(), ThemeName: "theme-dark",
	})

	// Nothing is closed by the message itself: the cancel has to be written first,
	// and closing before it would discard the cancel with the input.
	model, cmd := m.Update(elm.InputEndedMsg{})
	if model == nil {
		t.Fatal("Update returned no model")
	}
	if cap.closed {
		t.Error("the pipe was closed before the cancel was written")
	}
	if cmd == nil {
		t.Fatal("the reader ending must produce a command: cancel, then close")
	}

	if msg := cmd(); msg != nil {
		t.Errorf("the command should not produce a message, got %T", msg)
	}
	if !cap.closed {
		t.Error("the input pipe must be closed, so the session learns its stream ended")
	}

	tag, value, err := wiretest.NextFrame(cap)
	if err != nil {
		t.Fatalf("read what was written to the session: %v", err)
	}
	if tag != wire.TagCommandIn {
		t.Fatalf("tag = %s, want CI", tag)
	}
	var sent protocol.CmdMsg
	if err := json.Unmarshal([]byte(value), &sent); err != nil {
		t.Fatalf("CI payload is not CmdMsg JSON: %v", err)
	}
	if sent.Name != commands.CommandNameCancel || sent.Args != "" {
		t.Errorf("sent %+v, want name %q with no arguments", sent, commands.CommandNameCancel)
	}
}
