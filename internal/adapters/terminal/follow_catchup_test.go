package terminal

// Catching up with the live edge re-attaches following.
//
// The rule is a position, not a key: a downward scroll that arrives on the
// document's last line leaves the reader exactly where new output lands, which
// is the state a bare `G`, a submit and a task start all mean. Every key that
// scrolls DOWN is a spelling of it — `↓`, `Ctrl+E`, `Ctrl+D`, `PgDn` — and the
// wheel is too, because a notch arrives as `↓`'s own bytes. No key that moves
// the window cursor is: `j` on the last window has nowhere left to go, and a
// motion that ends on a window is not an arrival at the document's edge. That
// boundary is the test below, and it is what keeps one key from meaning two
// things depending on which window the cursor happens to sit on.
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

import "testing"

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
			// Following parks the window cursor on the last window, here as
			// everywhere else. Pinned because it is the rule's one visible cost
			// (a highlight appears where the transcript had none) and because the
			// tick's own WithWindowCursorToLastWindow would place it on the next
			// frame anyway: doing it now makes the frame consistent instead of
			// resolving a quarter-second later.
			if got, want := m.GetWindowCursor(), m.windowBuffer.LastVisibleIndex(); got != want {
				t.Errorf("window cursor = %d, want %d: following parks it on the last window", got, want)
			}
		})
	}
}

// TestCatchUpCostsThePointerNothing is the way into the hole above — one `k` at
// the live edge — where the window cursor is already where following wants it,
// so catching up moves nothing on screen.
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
