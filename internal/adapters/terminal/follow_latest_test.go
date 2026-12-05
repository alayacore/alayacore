package terminal

// What returns the view to the live edge. Three things do, and they are
// different kinds of fact:
//
//   - Sending — a gesture. Enter submits a prompt, and that prompt plus the
//     answer it asks for are exactly what the sender wants to watch. With
//     follow off they would be appended below a viewport left parked in the
//     transcript, where a silent Enter reads as a prompt that never went.
//   - A task beginning — a session fact, consumed from the idle → in-progress
//     edge. :continue and :summarize start a task without submitting anything,
//     and the adapter must not name them to know it: the edge is what the
//     status bar already reports.
//   - Arriving at the bottom by scrolling down — a position rather than a
//     gesture: the downward scroll re-attaches following when its scroll reaches
//     the transcript's last line, and follow_catchup_test.go is the rule's home.
//
// None of the three moves the pointer, and the keys that do move it (`G` with
// its count, and the pointer motions) never turn following on. The tests below
// pin both halves.
//
// Everything else must leave the view alone: an empty prompt box, a `:` command
// that produces no transcript (cancel, save, tool_confirm, …), and a focus
// change — `Tab` gives the display pane a window cursor and moves nothing else
// (TestFocusLeavesTheViewAtTheLiveEdgeAlone). The state under test is the one
// ↑/Ctrl+U leave behind.
//
// Where a task starts without a prompt, the session state is the writer's, so
// the frame-level half of that rule — the one-shot edge — is pinned in
// output_session_test.go.

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// scrolledBackTranscript is the terminal in that state: a transcript taller
// than the viewport, at home in the middle of it, auto-follow off, and lines
// still below the viewport's bottom edge.
func scrolledBackTranscript(t *testing.T) (Terminal, *outputWriter) {
	t.Helper()
	m := newTestTerminal()
	w, ok := m.out.(*outputWriter)
	if !ok {
		t.Fatalf("fixture writer is %T, want *outputWriter", m.out)
	}
	w.WindowBuffer().AppendOrUpdate(tagAssistantText, "w1", strings.Repeat("answer line\n", 40))
	m.display = m.display.updateContent()

	m.display = m.display.MarkUserScrolled().ScrollUp(5).updateContent()
	if m.display.autoFollow {
		t.Fatal("fixture kept auto-follow on; the scrolled-back view is the state under test")
	}
	if m.display.LinesBelow() == 0 {
		t.Fatal("fixture is already at the live edge; a jump would go undetected")
	}
	m.sessionPipe = bufferWriteCloser{&bytes.Buffer{}}
	return m, w
}

func TestSubmitReturnsTheViewToTheLiveEdge(t *testing.T) {
	m, _ := scrolledBackTranscript(t)
	m.promptBox = m.promptBox.WithValue("what next?")

	m, _ = m.handleSubmit()

	if !m.display.autoFollow {
		t.Error("submitting a prompt did not re-enable auto-follow")
	}
	if got := m.display.LinesBelow(); got != 0 {
		t.Errorf("%d lines still below the viewport after submitting a prompt", got)
	}
}

// TestEmptySubmitLeavesTheViewportPut guards where the jump sits in
// handleSubmit: after the empty-prompt return. Enter on an empty box sends
// nothing, so it must not drag the reader to the bottom either.
func TestEmptySubmitLeavesTheViewportPut(t *testing.T) {
	m, _ := scrolledBackTranscript(t)
	offset := m.display.YOffset()

	m, _ = m.handleSubmit()

	if m.display.autoFollow {
		t.Error("an empty submit re-enabled auto-follow")
	}
	if got := m.display.YOffset(); got != offset {
		t.Errorf("an empty submit moved the viewport: %d -> %d", offset, got)
	}
}

// TestTaskStartReturnsTheViewToTheLiveEdge covers :continue and :summarize:
// they start a task on the session side alone, so the jump rides the task
// frame's start edge through the tick — no command name reaches the adapter.
func TestTaskStartReturnsTheViewToTheLiveEdge(t *testing.T) {
	m, w := scrolledBackTranscript(t)

	w.handleSystemFrame(`{"type":"task","data":{"in_progress":true,"current_step":1,"max_steps":0}}`)
	m, _ = m.handleTick()

	if !m.display.autoFollow {
		t.Error("a task starting did not re-enable auto-follow")
	}
	if got := m.display.LinesBelow(); got != 0 {
		t.Errorf("%d lines still below the viewport after a task started", got)
	}
}

// TestFocusLeavesTheViewAtTheLiveEdgeAlone is `Tab`: focusing the display gives
// the pane a window cursor, because the pane's keys act on one, and does nothing
// else. The auto-follow table says the key never re-enables following, and the
// reason is the one the submit test states from the other side — a focus change
// is not a request to watch the tail, so it must not carry a reader who scrolled
// back to the bottom, and it must not release following either.
func TestFocusLeavesTheViewAtTheLiveEdgeAlone(t *testing.T) {
	m, _ := scrolledBackTranscript(t)
	offset := m.display.YOffset()

	m = m.toggleFocus()

	if m.display.autoFollow {
		t.Error("focusing the display re-enabled auto-follow")
	}
	if got := m.display.YOffset(); got != offset {
		t.Errorf("focusing the display moved the viewport: %d -> %d", offset, got)
	}
	if got := m.display.GetWindowCursor(); got < 0 {
		t.Error("the focused display pane has no window cursor: its keys would have nothing to act on")
	}
}

// atTheTail is the state bare `G` leaves: the pointer on the last window, and the
// view following it.
func atTheTail(d DisplayModel) DisplayModel {
	d.windowCursor = d.windowBuffer.LastVisibleIndex()
	return d.FollowView()
}

// pointerAbove is the fixture for the "the view moved, the pointer did not"
// cases: several windows, the pointer on one of them, and the viewport scrolled
// back so the pointer is the reader's own choice and not the live edge.
func pointerAbove(t *testing.T) (Terminal, *outputWriter, int) {
	t.Helper()
	m := newTestTerminal()
	w, ok := m.out.(*outputWriter)
	if !ok {
		t.Fatalf("fixture writer is %T, want *outputWriter", m.out)
	}
	for i := range 6 {
		w.WindowBuffer().AppendOrUpdate(tagAssistantText, fmt.Sprintf("w%d", i), strings.Repeat("line\n", 6))
	}
	m.display = m.display.updateContent()
	m.display = m.display.WithWindowCursor(1).EnsureWindowCursorVisible()

	if m.display.GetWindowCursor() != 1 {
		t.Fatalf("fixture cursor = %d, want window 1", m.display.GetWindowCursor())
	}
	if m.display.autoFollow {
		t.Fatal("fixture kept auto-follow on; the scrolled-back view is the state under test")
	}
	if m.display.LinesBelow() == 0 {
		t.Fatal("fixture is already at the live edge; a jump would go undetected")
	}
	m.sessionPipe = bufferWriteCloser{&bytes.Buffer{}}
	return m, w, 1
}

// TestSubmitMovesTheViewAndNotThePointer is the division of labor: Enter asks
// to see what lands, and a submit names no window. A pointer carried along
// would be a selection the reader never made — and, since the highlight is
// painted only while the display owns the keyboard (updateContent) and Enter
// only submits while the prompt does, a move nobody could even see.
func TestSubmitMovesTheViewAndNotThePointer(t *testing.T) {
	m, _, picked := pointerAbove(t)
	m.promptBox = m.promptBox.WithValue("what next?")

	m, _ = m.handleSubmit()

	if !m.display.autoFollow {
		t.Error("submitting a prompt did not re-enable auto-follow")
	}
	if got := m.display.LinesBelow(); got != 0 {
		t.Errorf("%d lines still below the viewport after submitting", got)
	}
	if got := m.display.GetWindowCursor(); got != picked {
		t.Errorf("submit moved the window cursor %d → %d: a send names no window", picked, got)
	}
}

// TestTaskStartMovesTheViewAndNotThePointer is the same rule for the session's
// own report. A task beginning is not a gesture at all, so it cannot be one that
// names a window.
func TestTaskStartMovesTheViewAndNotThePointer(t *testing.T) {
	m, w, picked := pointerAbove(t)

	w.handleSystemFrame(`{"type":"task","data":{"in_progress":true,"current_step":1,"max_steps":0}}`)
	m, _ = m.handleTick()

	if !m.display.autoFollow {
		t.Error("a task starting did not re-enable auto-follow")
	}
	if got := m.display.GetWindowCursor(); got != picked {
		t.Errorf("a task starting moved the window cursor %d → %d", picked, got)
	}
}

// TestBareGIsAJumpAndLeavesFollowing is the whole of `G`: it names the last
// window and takes the viewport to the bottom, and it does not turn following on
// — a jump is not a request to watch, the rule a counted `G` states from the
// other side. From a scrolled-back viewport the reader arrives at the bottom with
// following still off, and the next downward notch attaches it.
func TestBareGIsAJumpAndLeavesFollowing(t *testing.T) {
	m := press(tallTranscript(t), "kkk")
	if m.autoFollow {
		t.Fatal("fixture kept following on; the scrolled-back view is the state under test")
	}
	picked := m.GetWindowCursor()

	m = press(m, "G")

	if got, want := m.GetWindowCursor(), m.windowBuffer.LastVisibleIndex(); got != want {
		t.Fatalf("G left the pointer on %d, want the last window (%d); it was on %d", got, want, picked)
	}
	if got := m.LinesBelow(); got != 0 {
		t.Errorf("%d lines below the viewport after G: the view goes to the last window too", got)
	}
	if m.autoFollow {
		t.Error("G turned following on: a jump is not a request to watch")
	}

	m = press(m, "\x1b[B") // the ordinary way back to the tail

	if !m.autoFollow {
		t.Error("a downward notch at the bottom did not re-attach following")
	}
}

// TestBareGLeavesFollowingOnAtTheLiveEdge is the other half: at the tail the jump
// has nothing to change, so a reader watching output keeps watching it.
func TestBareGLeavesFollowingOnAtTheLiveEdge(t *testing.T) {
	m := atTheTail(tallTranscript(t))
	if !m.autoFollow {
		t.Fatal("fixture is not following")
	}

	m = press(m, "G")

	if !m.autoFollow {
		t.Error("G turned following off at the live edge: a jump leaves it as it found it")
	}
	if got, want := m.GetWindowCursor(), m.windowBuffer.LastVisibleIndex(); got != want {
		t.Errorf("window cursor = %d, want the last window %d", got, want)
	}
}
