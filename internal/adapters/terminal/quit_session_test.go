package terminal

// The TUI's own quit path, as of C2d: confirming :quit asks the session to
// end and waits for its terminal frame. Exiting on the confirmation instead
// would orphan the tool processes of a task still running (they are in their
// own session and receive no terminal signal) and skip the auto-save at the
// end of that task.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/theme"
	"github.com/alayacore/alayacore/internal/wire"
)

// captureWriteCloser records what the Terminal writes to the session's input
// pipe, and whether that pipe was closed.
type captureWriteCloser struct {
	bytes.Buffer
	closed bool
}

func (c *captureWriteCloser) Close() error {
	c.closed = true
	return nil
}

// quitConfirmTerminal returns a Terminal with ":q" typed and the quit dialog
// open, wired to a capture writer for its input pipe.
func quitConfirmTerminal(t *testing.T) (Terminal, *captureWriteCloser) {
	t.Helper()
	cap := &captureWriteCloser{}
	m := NewTerminal(Options{
		Out: NewTerminalOutput(DefaultStyles()), Input: cap,
		Width: 80, Height: 24,
		Theme: theme.DefaultTheme(), ThemeName: "theme-dark",
	})
	m.promptBox = m.promptBox.WithValue(":q")
	m = m.focusPrompt()

	model, _ := m.Update(elm.KeyPressMsg(keys.Key{Code: keys.KeyEnter}))
	m = model.(Terminal)
	if !m.confirmOverlay.IsOpen() {
		t.Fatal(":q should open the quit confirmation dialog")
	}
	return m, cap
}

// Confirming quit sends the session's quit command and leaves the input pipe
// open: the session still has to finish whatever it is doing before it ends.
func TestConfirmQuitSendsQuitCommand(t *testing.T) {
	m, cap := quitConfirmTerminal(t)

	model, cmd := m.Update(elm.KeyPressMsg(keys.Key{Code: 'y'}))
	m = model.(Terminal)

	if !m.quitting {
		t.Error("confirming quit should mark the terminal as quitting")
	}
	if cmd == nil {
		t.Fatal("confirming quit should emit the quit command")
	}
	if cap.closed {
		t.Error("the input pipe must stay open until the session ends")
	}

	if msg := cmd(); msg != nil {
		t.Errorf("the quit command should not produce a message, got %T", msg)
	}
	tag, value, err := wiretest.NextFrame(cap)
	if err != nil {
		t.Fatalf("read the emitted command: %v", err)
	}
	if tag != wire.TagCommandIn {
		t.Fatalf("tag = %s, want CI", tag)
	}
	var sent protocol.CmdMsg
	if err := json.Unmarshal([]byte(value), &sent); err != nil {
		t.Fatalf("CI payload is not CmdMsg JSON: %v", err)
	}
	if sent.Name != commands.CommandNameQuit || sent.Args != "" {
		t.Errorf("sent %+v, want name %q with no arguments", sent, commands.CommandNameQuit)
	}
}

// The session's terminal frame is what ends the TUI: the tick handler flushes
// the last task's output, releases the input pipe, and returns Quit.
func TestSessionClosedFrameEndsTheProgram(t *testing.T) {
	m := newTestTerminal()
	cap := &captureWriteCloser{}
	m.sessionPipe = cap

	// Nothing has been announced yet: the tick keeps the program alive.
	if _, cmd := m.handleTick(); cmd == nil {
		t.Fatal("a tick with no terminal frame must schedule the next tick")
	}

	// Now a streaming delta is still pending (a later tick would flush it, but
	// the session ends first). The exit must not lose it: the terminal frame is
	// itself an authoritative frame, so the outputWriter flushed the delta when
	// the frame arrived — this pins that the session's last words are in the
	// WindowBuffer by the time the program leaves.
	if _, err := m.out.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", ""))); err != nil {
		t.Fatalf("write block start frame: %v", err)
	}
	if _, err := m.out.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "bye"))); err != nil {
		t.Fatalf("write delta frame: %v", err)
	}
	m.out.Write(frameBytes(wire.TagSystemMsg, `{"type":"session","data":{"state":"closed"}}`)) // test frame

	after, cmd := m.handleTick()
	if cmd == nil {
		t.Fatal("the session's terminal frame should end the program")
	}
	if _, ok := cmd().(elm.QuitMsg); !ok {
		t.Errorf("the tick should return Quit, got %T", cmd())
	}
	if !cap.closed {
		t.Error("the input pipe should be closed once the session is over")
	}
	if wb := after.out.WindowBuffer(); wb.WindowCount() == 0 {
		t.Error("the pending delta should have been flushed into a window")
	}
}

// While the session finishes the task that :quit asked about, the terminal
// shows a wait window instead of leaving silently — and 'c' cancels that task
// so the exit can happen now.
func TestQuitWaitingOverlayOffersCancel(t *testing.T) {
	m := newTestTerminal()
	m = m.updateComponentSizes(80, 24) // as the constructor does; overlays wrap at Width
	cap := &captureWriteCloser{}
	m.sessionPipe = cap
	m.quitting = true

	// A task in progress, as the session reports it.
	m.out.Write(frameBytes(wire.TagSystemMsg,
		`{"type":"task","data":{"in-progress":true,"current-step":3,"max-steps":10,"context-tokens":100}}`)) // test frame

	after, cmd := m.handleTick()
	m = after
	if cmd == nil {
		t.Fatal("the tick must keep the program alive while the session runs")
	}
	if !m.confirmOverlay.IsOpen() || m.confirmOverlay.Kind() != ConfirmQuitWaiting {
		t.Fatalf("a pending quit with a task running should show the wait window: open=%v kind=%v",
			m.confirmOverlay.IsOpen(), m.confirmOverlay.Kind())
	}
	body := stripANSI(m.confirmOverlay.View().Content)
	for _, want := range []string{"Step 3/10", "Press c to cancel the task and exit now."} {
		if !strings.Contains(body, want) {
			t.Errorf("wait window is missing %q:\n%s", want, body)
		}
	}

	// 'c' cancels the task and the session ends on its own from there.
	model, cmd := m.Update(elm.KeyPressMsg{Code: 'c'})
	m = model.(Terminal)
	if cmd == nil {
		t.Fatal("'c' should emit the cancel command")
	}
	cmd()
	tag, value, err := wiretest.NextFrame(cap)
	if err != nil {
		t.Fatalf("read the emitted command: %v", err)
	}
	if tag != wire.TagCommandIn {
		t.Fatalf("tag = %s, want CI", tag)
	}
	var sent protocol.CmdMsg
	if err := json.Unmarshal([]byte(value), &sent); err != nil {
		t.Fatalf("CI payload is not CmdMsg JSON: %v", err)
	}
	if sent.Name != commands.CommandNameCancel {
		t.Errorf("sent %q, want %q", sent.Name, commands.CommandNameCancel)
	}
	if !m.quitting {
		t.Error("canceling the task must not un-quit: the quit is already sent")
	}
}

// An idle session has nothing to wait for, so the window never appears: the
// session's terminal frame arrives at once and the program leaves.
func TestQuitWaitingOverlayStaysHiddenWhenIdle(t *testing.T) {
	m := newTestTerminal()
	m.sessionPipe = &captureWriteCloser{}
	m.quitting = true

	if _, cmd := m.handleTick(); cmd == nil {
		t.Fatal("no terminal frame yet: the tick must keep the program alive")
	}
	if m.confirmOverlay.IsOpen() {
		t.Errorf("an idle session needs no wait window, got kind %v", m.confirmOverlay.Kind())
	}
}

// After 'c' is sent, the window must not come back offering 'c' again: the
// cancel is done, and the only thing left is for the task to stop and the
// session to end. It returns in a phase that takes no keys.
func TestQuitWaitingWindowAfterCancel(t *testing.T) {
	m := newTestTerminal()
	m = m.updateComponentSizes(80, 24)
	m.sessionPipe = &captureWriteCloser{}
	m.quitting = true
	m.out.Write(frameBytes(wire.TagSystemMsg,
		`{"type":"task","data":{"in-progress":true,"current-step":3,"max-steps":10,"context-tokens":100}}`)) // test frame

	after, _ := m.handleTick()
	m = after

	// 'c' cancels and closes the dialog.
	model, cmd := m.Update(elm.KeyPressMsg{Code: 'c'})
	m = model.(Terminal)
	if cmd == nil {
		t.Fatal("'c' should emit :cancel")
	}
	if m.confirmOverlay.IsOpen() {
		t.Fatal("'c' should close the window it answered")
	}

	// The task is still in flight — the session has not processed :cancel yet —
	// so the next tick shows the canceling phase rather than reopening the same
	// window.
	after, _ = m.handleTick()
	m = after
	if !m.confirmOverlay.IsOpen() || m.confirmOverlay.Kind() != ConfirmQuitCanceling {
		t.Fatalf("expected the canceling window, got open=%v kind=%v",
			m.confirmOverlay.IsOpen(), m.confirmOverlay.Kind())
	}
	body := stripANSI(m.confirmOverlay.View().Content)
	if strings.Contains(body, "Press c to cancel") {
		t.Errorf("the canceling window must not offer c again:\n%s", body)
	}
	if !strings.Contains(body, "The task is being stopped.") {
		t.Errorf("the canceling window should say what is happening:\n%s", body)
	}
	// The step it is waiting on is still shown: it is what has to finish moving.
	if !strings.Contains(body, "Step 3/10") {
		t.Errorf("the canceling window should still show the step:\n%s", body)
	}

	// And it takes no keys: a second 'c' (or anything else) does nothing.
	for _, key := range []elm.KeyPressMsg{{Code: 'c'}, {Code: keys.KeyEscape}, {Code: 'y'}} {
		next, c := m.Update(key)
		m = next.(Terminal)
		if c != nil {
			t.Errorf("key %v produced a command in the canceling phase", key)
		}
		if !m.confirmOverlay.IsOpen() || m.confirmOverlay.Kind() != ConfirmQuitCanceling {
			t.Errorf("key %v changed the canceling window: open=%v kind=%v",
				key, m.confirmOverlay.IsOpen(), m.confirmOverlay.Kind())
		}
	}
	if !m.quitting {
		t.Error("the quit must stay accepted")
	}
}
