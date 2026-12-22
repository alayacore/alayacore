package terminal

// Catching up with the live edge re-attaches following.
//
// The rule is a position, not a key: a downward motion that arrives on the
// document's last line leaves the reader exactly where new output lands, which
// is the state a submit and a task start both mean. Every key that scrolls DOWN
// is a spelling of it — `↓`, `Ctrl+E`, `Ctrl+D`, `PgDn` — and the wheel is too,
// because a notch arrives as `↓`'s own bytes; `End`/`>` is the viewport's
// absolute bottom, arriving in one jump (display_view_ends_keys_test.go). No key
// that moves the window cursor is: `j` on the last window has nowhere left to
// go, and a motion that ends on a window is not an arrival at the document's
// edge. That boundary is the test below, and it is what keeps one key from
// meaning two things depending on which window the cursor happens to sit on.
//
// The state that motivates it is one the live-edge row cannot describe.
// Following off with the viewport already at the bottom hides nothing and
// follows nothing, so the row is blank while the reader sits at the one line it
// exists to talk about. One `k` at the live edge leaves exactly that state: the
// key releases following so the next streamed line cannot drag the message just
// selected out of view, and it leaves the viewport where it was.
//
// The releasing half is MarkUserScrolled, called by the same keys on the way up:
// leaving the bottom releases, arriving at it re-attaches. The doc is
// docs/tui.md → Auto-Follow.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// scrolledJustAboveTheLiveEdge is the state the rule starts from: a transcript
// taller than its viewport, following off, one line still below.
func scrolledJustAboveTheLiveEdge(t *testing.T) DisplayModel {
	t.Helper()
	m := tallTranscript(t).GotoBottom()
	m = press(m, "\x1b[A")
	if m.autoFollow {
		t.Fatal("fixture: scrolling up must release following, or nothing here is under test")
	}
	if got := m.LinesBelow(); got != 1 {
		t.Fatalf("fixture hides %d lines below the viewport, want 1", got)
	}
	return m
}

// TestScrollDownToTheLiveEdgeReattachesFollowing is the rule once per spelling of
// the motion: the one-line keys arrive from one line away, and the half-screen
// keys clamp onto the bottom from the same distance.
func TestScrollDownToTheLiveEdgeReattachesFollowing(t *testing.T) {
	for _, tc := range []struct{ name, bytes string }{
		{"down arrow", "\x1b[B"},
		{"Ctrl+E", "\x05"},
		{"Ctrl+D", "\x04"},
		{"PgDn", "\x1b[6~"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := press(scrolledJustAboveTheLiveEdge(t), tc.bytes)

			if !m.autoFollow {
				t.Error("following still off after catching up with the bottom: the next streamed line lands below the view and nothing says so")
			}
			if got := m.LinesBelow(); got != 0 {
				t.Errorf("%d lines still below the viewport after catching up", got)
			}
			if got := liveEdgeText(m.shouldFollow(), m.LinesBelow(), false); got != liveEdgeFollowing {
				t.Errorf("live edge = %q, want %q: the row is the feedback for the gesture", got, liveEdgeFollowing)
			}
			// The window cursor does not move. This is the promise the scroll
			// keys make — `Ctrl+D`/`Ctrl+E` scroll, they do not retarget the
			// pointer — and the reason following is two facts rather than one:
			// the catch-up attaches the viewport and nothing else, here and on
			// every frame after (TestCatchUpDoesNotHandThePointerToTheTick).
			if got := m.GetWindowCursor(); got != -1 {
				t.Errorf("window cursor = %d, want -1: a scroll names no window", got)
			}
		})
	}
}

// TestCatchUpCostsThePointerNothing is the way into the hole above — one `k` at
// the live edge — where the window cursor is already on the last window, so
// catching up moves nothing on screen at all.
func TestCatchUpCostsThePointerNothing(t *testing.T) {
	m := tallTranscript(t).GotoBottom().updateContent()

	m = press(m, "k")
	if m.autoFollow {
		t.Fatal("k did not release following: the selected message would be dragged away by the next line")
	}
	if !m.AtBottom() {
		t.Fatalf("fixture left the viewport %d lines above the bottom; k must not scroll", m.LinesBelow())
	}
	last := m.GetWindowCursor()
	if last != m.windowBuffer.LastVisibleIndex() {
		t.Fatalf("k landed on window %d, want the last one: the catch-up below has nothing to re-seat", last)
	}
	if got := liveEdgeText(m.shouldFollow(), m.LinesBelow(), false); got != "" {
		t.Fatalf("live edge = %q, want blank: nothing hidden, not following", got)
	}

	before := m.YOffset()
	m = press(m, "\x1b[B")

	if !m.autoFollow {
		t.Error("one notch down did not re-attach following")
	}
	if m.YOffset() != before {
		t.Errorf("the cursor was already on the live edge, but the viewport moved %d → %d", before, m.YOffset())
	}
	if m.GetWindowCursor() != last {
		t.Errorf("window cursor moved %d → %d; the catch-up had nothing to re-seat", last, m.GetWindowCursor())
	}
	if got := liveEdgeText(m.shouldFollow(), m.LinesBelow(), false); got != liveEdgeFollowing {
		t.Errorf("live edge = %q, want %q", got, liveEdgeFollowing)
	}
}

// TestArrowUpStillReleasesAfterCatchUp is the round trip: the rule must not make
// the live edge sticky.
func TestArrowUpStillReleasesAfterCatchUp(t *testing.T) {
	m := press(scrolledJustAboveTheLiveEdge(t), "\x1b[B")
	if !m.autoFollow {
		t.Fatal("fixture did not catch up")
	}

	m = press(m, "\x1b[A")

	if m.autoFollow {
		t.Error("scrolling up did not release following after a catch-up")
	}
}

// TestPointerKeysDoNotReattach draws the rule's boundary: the reader who presses
// `j` on the last window asked to move the window cursor, and the viewport being
// at the bottom is a coincidence of where that window is.
func TestPointerKeysDoNotReattach(t *testing.T) {
	m := tallTranscript(t).GotoBottom()

	// k releases following and lands on the last window, which the viewport
	// follows to the bottom because that is where the window is.
	m = press(m, "k")
	if m.autoFollow {
		t.Fatal("fixture: k must release following")
	}
	if got, want := m.GetWindowCursor(), m.windowBuffer.LastVisibleIndex(); got != want {
		t.Fatalf("fixture window cursor = %d, want the last window %d", got, want)
	}
	if !m.AtBottom() {
		t.Fatalf("fixture viewport is %d lines above the bottom; the case below would prove nothing", m.LinesBelow())
	}

	m = press(m, "j")

	if m.autoFollow {
		t.Error("j on the last window re-attached following: a pointer motion that cannot move is not a request to watch the tail")
	}

	// `L` is the pointer's own way to the bottom of the screen and the tempting
	// one to fold into the scroll's rule: it names the same place the catch-up
	// does. It ends on a window, so it is not an arrival — and on the last window
	// it is a no-op, which is exactly the shape `j` has here.
	m = press(m, "L")

	if m.autoFollow {
		t.Error("L at the bottom of the screen re-attached following")
	}
}

// TestCatchUpOnATranscriptThatFits is the rule where there is nothing to scroll:
// the whole transcript is on screen, so the bottom is where the reader already
// is, and the key that would scroll re-attaches instead of doing nothing.
func TestCatchUpOnATranscriptThatFits(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	wb.AppendOrUpdate(tagAssistantText, "w1", "one line")
	m := NewDisplayModel(wb, DefaultStyles()).WithHeight(10).updateContent()

	m = press(m, "k")
	if m.autoFollow {
		t.Fatal("fixture: k must release following")
	}
	if !m.AtBottom() || m.LinesBelow() != 0 {
		t.Fatalf("fixture: a transcript shorter than the viewport is at the bottom by definition")
	}

	m = press(m, "\x1b[B")

	if !m.autoFollow {
		t.Error("following still off: nothing here can be scrolled, so the notch asked to watch the tail")
	}
}

// TestScrollKeysNeverMoveTheWindowCursor is the promise, stated as a test: the
// pointer is the reader's, the viewport is the scroll's. A key from the second
// family may move the view anywhere — including to the bottom, where following
// comes back on — and the pointer stays exactly where the reader left it.
func TestScrollKeysNeverMoveTheWindowCursor(t *testing.T) {
	m := press(tallTranscript(t), "kkk")
	if got, want := m.GetWindowCursor(), m.windowBuffer.LastVisibleIndex()-2; got != want {
		t.Fatalf("fixture cursor = %d, want %d (two windows above the last)", got, want)
	}
	picked := m.GetWindowCursor()

	m = press(m, "\x1b[A\x1b[A") // leave the live edge: following off
	m = press(m, "\x04")         // Ctrl+D back to the bottom: the catch-up

	if !m.autoFollow {
		t.Fatal("fixture did not catch up; the case below proves nothing")
	}
	if got := m.GetWindowCursor(); got != picked {
		t.Errorf("Ctrl+D moved the window cursor %d → %d: a scroll names no window", picked, got)
	}
}

// TestScrollKeysLeaveThePointerToTheReader is the same promise for the keys
// around the edge: the pointer keeps its own motions after a catch-up, which is
// what makes `j` a motion rather than a no-op here.
func TestScrollKeysLeaveThePointerToTheReader(t *testing.T) {
	m := tallTranscript(t)
	m = press(m, "kk") // place the pointer two windows above the last
	picked := m.GetWindowCursor()

	m = press(m, "\x1b[A")       // following off
	m = press(m, "\x1b[B\x1b[B") // back down to the bottom

	if !m.autoFollow {
		t.Fatal("fixture did not catch up")
	}
	if got := m.GetWindowCursor(); got != picked {
		t.Fatalf("the scroll keys moved the window cursor %d → %d", picked, got)
	}

	m = press(m, "j")

	if got := m.GetWindowCursor(); got != picked+1 {
		t.Errorf("j after a catch-up: window cursor = %d, want %d — the pointer's own motions still move it", got, picked+1)
	}
	if m.autoFollow {
		t.Error("j kept following on: a pointer motion releases the view, as it always has")
	}
}

// TestCatchUpDoesNotHandThePointerToTheTick is the half that a one-line change
// to attachAtLiveEdge could not reach: the tick re-parks the pointer while
// following, and it must ask whether the pointer RIDES the edge, not whether the
// viewport follows it. Pinned through a real frame — the appended window and
// handleTick are what used to move the pointer a quarter-second after the
// scroll.
func TestCatchUpDoesNotHandThePointerToTheTick(t *testing.T) {
	m := newTestTerminal()
	w, ok := m.out.(*outputWriter)
	if !ok {
		t.Fatalf("fixture writer is %T, want *outputWriter", w)
	}
	for i := range 6 {
		w.WindowBuffer().AppendOrUpdate(tagAssistantText, fmt.Sprintf("w%d", i), strings.Repeat("line\n", 6))
	}
	m.display = m.display.updateContent()

	m.display = press(m.display, "kk") // -1 → the last window → the one above it
	picked := m.display.GetWindowCursor()
	if picked != w.WindowBuffer().LastVisibleIndex()-1 {
		t.Fatalf("fixture cursor = %d, want the window above the last one", picked)
	}
	m.display = press(m.display, "\x1b[A") // leave the live edge
	m.display = press(m.display, "\x1b[B") // and catch up with it
	if !m.display.autoFollow {
		t.Fatal("fixture did not catch up")
	}

	// A frame arrives. This is where following used to take the pointer.
	if _, err := m.out.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("a1", "new answer"))); err != nil {
		t.Fatalf("write frame: %v", err)
	}
	m, _ = m.handleTick()

	if got := m.display.GetWindowCursor(); got != picked {
		t.Errorf("a frame moved the window cursor %d → %d after a catch-up: following the view is not following the pointer",
			picked, got)
	}

	// `G` names a window, so it places the pointer — on the last one there is at
	// that moment. A frame after it leaves the pointer alone: only a gesture
	// moves it.
	m.display = atTheTail(m.display)
	landed := m.display.GetWindowCursor()
	if landed != w.WindowBuffer().LastVisibleIndex() {
		t.Fatalf("G left the pointer on %d, want the last window %d", landed, w.WindowBuffer().LastVisibleIndex())
	}
	if _, err := m.out.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("a2", "another answer"))); err != nil {
		t.Fatalf("write frame: %v", err)
	}
	m, _ = m.handleTick()

	if got := m.display.GetWindowCursor(); got != landed {
		t.Errorf("a frame moved the pointer %d → %d: nothing but a gesture places it", landed, got)
	}
}
