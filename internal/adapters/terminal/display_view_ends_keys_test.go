package terminal

// Home/End and `<`/`>` are the viewport's absolute ends: they name no window, so
// the window cursor stays put; `1G` shows a tall first message's tail while
// `Home` shows its first row; `End` arrives on the live edge and re-attaches
// following (docs/tui.md → Navigation, → Auto-Follow).
//
// Pressed as raw bytes: Home and End arrive as the escape sequences a host
// actually writes, and `<`/`>` are printable runes with no modifier bit — a
// chord assembled by hand could match a key the parser never produces.

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

// TestHomeScrollsToTheDocumentTopWithoutMovingThePointer checks both spellings:
// the viewport lands on row 0 and the window cursor is left where it was.
func TestHomeScrollsToTheDocumentTopWithoutMovingThePointer(t *testing.T) {
	for _, tc := range []struct{ name, bytes string }{
		{"Home", "\x1b[H"},
		{"<", "<"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// `k` places a pointer (and releases following), then two notches
			// up leave the viewport short of the top with the pointer set.
			m := press(tallTranscript(t), "k\x1b[A\x1b[A")
			pointer := m.GetWindowCursor()
			if pointer < 0 {
				t.Fatal("fixture: no pointer to check")
			}
			if m.YOffset() == 0 {
				t.Fatal("fixture: already at the top")
			}

			m = press(m, tc.bytes)

			if got := m.YOffset(); got != 0 {
				t.Errorf("YOffset = %d, want 0 (the document's first row)", got)
			}
			if got := m.GetWindowCursor(); got != pointer {
				t.Errorf("window cursor = %d, want %d: a viewport end names no window", got, pointer)
			}
			if m.autoFollow {
				t.Error("auto-follow on after scrolling to the top")
			}
		})
	}
}

// TestHomeReachesTheTopThatOneGDoesNot pins the gap `Home` closes: `1G` follows
// the pointer placement rule, so a first message taller than the viewport is
// shown from its tail; `Home` is the viewport's own top and shows its first row.
func TestHomeReachesTheTopThatOneGDoesNot(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	wb.AppendOrUpdate(tagAssistantText, "first", strings.Repeat("line\n", 40))
	m := NewDisplayModel(wb, DefaultStyles()).WithHeight(10).WithDisplayFocused(true)

	// `G` takes the viewport to the bottom; counted `1G` lands on the pointer's
	// first window and leaves the view where the placement rule puts it.
	m = press(m, "G1G")
	if m.YOffset() == 0 {
		t.Fatal("fixture: `1G` already shows the top; the case under test is its tail")
	}
	pointer := m.GetWindowCursor()
	if pointer != 0 {
		t.Fatalf("fixture: pointer on window %d, want the first", pointer)
	}

	m = press(m, "\x1b[H")

	if got := m.YOffset(); got != 0 {
		t.Errorf("Home: YOffset = %d, want 0 (the document's first row)", got)
	}
	if got := m.GetWindowCursor(); got != pointer {
		t.Errorf("Home moved the window cursor %d → %d: a viewport end names no window", pointer, got)
	}
}

// TestEndScrollsToTheLiveEdgeWithoutMovingThePointer checks both spellings: the
// viewport reaches the last line, following is re-attached, and the window cursor
// stays where it was.
func TestEndScrollsToTheLiveEdgeWithoutMovingThePointer(t *testing.T) {
	for _, tc := range []struct{ name, bytes string }{
		{"End", "\x1b[F"},
		{">", ">"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := press(tallTranscript(t), "k\x1b[A\x1b[A")
			pointer := m.GetWindowCursor()
			if pointer < 0 {
				t.Fatal("fixture: no pointer to check")
			}
			if m.LinesBelow() == 0 {
				t.Fatal("fixture: already at the bottom")
			}
			if m.autoFollow {
				t.Fatal("fixture: following still on")
			}

			m = press(m, tc.bytes)

			if got := m.LinesBelow(); got != 0 {
				t.Errorf("LinesBelow = %d, want 0 (the live edge)", got)
			}
			if !m.autoFollow {
				t.Error("End arrived at the live edge but did not re-attach following")
			}
			if got := m.GetWindowCursor(); got != pointer {
				t.Errorf("window cursor = %d, want %d: a viewport end names no window", got, pointer)
			}
		})
	}
}

// TestEndReattachesFollowingAtTheBottom is the state one `k` at the live edge
// leaves: the viewport already shows the last line but following is off. End is
// a downward motion arriving there, so it restores following without moving.
func TestEndReattachesFollowingAtTheBottom(t *testing.T) {
	m := press(tallTranscript(t), "k")
	if m.autoFollow {
		t.Fatal("fixture: k did not release following")
	}
	if m.LinesBelow() != 0 {
		t.Fatalf("fixture: %d lines below, want 0", m.LinesBelow())
	}
	pointer, offset := m.GetWindowCursor(), m.YOffset()

	m = press(m, "\x1b[F")

	if !m.autoFollow {
		t.Error("End at the bottom did not re-attach following")
	}
	if m.YOffset() != offset {
		t.Errorf("End moved the viewport %d → %d; it was already at the live edge", offset, m.YOffset())
	}
	if m.GetWindowCursor() != pointer {
		t.Errorf("End moved the window cursor %d → %d", pointer, m.GetWindowCursor())
	}
}

// TestViewEndsSpendACount: an absolute edge has no ordinal, so a count is spent
// and dropped rather than changing where the end lands.
func TestViewEndsSpendACount(t *testing.T) {
	m := press(tallTranscript(t), "kkk")
	m = pressWithCount(t, m, 7, keys.Key{Code: keys.KeyHome})
	if got := m.YOffset(); got != 0 {
		t.Errorf("`7Home`: YOffset = %d, want 0", got)
	}
	m = pressWithCount(t, m, 7, keys.Key{Code: keys.KeyEnd})
	if got := m.LinesBelow(); got != 0 {
		t.Errorf("`7End`: LinesBelow = %d, want 0", got)
	}
	if !m.autoFollow {
		t.Error("`7End` did not re-attach following; the count must not change the motion")
	}
}

// TestHomeOnAFittingTranscriptKeepsFollowing: when the whole transcript fits,
// the top is also the live edge; Home has nowhere to move, so it changes
// nothing — following stays on.
func TestHomeOnAFittingTranscriptKeepsFollowing(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	wb.AppendOrUpdate(tagAssistantText, "only", "body")
	m := NewDisplayModel(wb, DefaultStyles()).WithHeight(10).WithDisplayFocused(true).updateContent()
	if !m.autoFollow {
		t.Fatal("fixture: display does not open following")
	}

	m = press(m, "\x1b[H")

	if !m.autoFollow {
		t.Error("Home on a transcript that fits turned following off; it had nowhere to move")
	}
	if got := m.YOffset(); got != 0 {
		t.Errorf("YOffset = %d, want 0", got)
	}
}

// TestViewEndsAtTheirEdgeDoNotRerender keeps the frequent case cheap: End while
// following (the viewport is already at the bottom) and Home while already at
// the top are inert and must not mark the content dirty — a rebuild would
// produce the same frame.
func TestViewEndsAtTheirEdgeDoNotRerender(t *testing.T) {
	m := tallTranscript(t)
	if m.contentDirty {
		t.Fatal("fixture: content dirty after updateContent")
	}

	m = press(m, "\x1b[F")
	if m.contentDirty {
		t.Error("End at the live edge marked the content dirty")
	}
	if !m.autoFollow || m.LinesBelow() != 0 {
		t.Error("End at the live edge moved the display")
	}

	m = press(m, "\x1b[H")
	if m.contentDirty {
		t.Fatal("fixture: Home left the content dirty")
	}
	if got := m.YOffset(); got != 0 {
		t.Fatalf("Home: YOffset = %d, want 0", got)
	}

	m = press(m, "\x1b[H")
	if m.contentDirty {
		t.Error("Home at the top marked the content dirty")
	}
}
