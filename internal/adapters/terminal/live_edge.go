package terminal

// The live-edge row: the transcript's closing line, drawn on the one row
// between the last message and the input box's top rule.
//
//	- following -                    new output lands right here
//	- 12 lines hidden -              you are scrolled back; that much is hidden
//	- following, steering queued -   your prompt is waiting for the running task
//
// The position is the meaning: the marker sits exactly on the line the newest
// content arrives at, so it needs no glyph that a reader has to know an
// abbreviation for. Both facts are worth the row and are comma-joined; either
// stands alone when the other is silent.
//
// Nothing is drawn when neither holds — the whole transcript is on screen with
// following off, the state a pointer key leaves when it releases following at
// the live edge. A marker that never changes is decoration.
//
// `steering queued` says the session has accepted a prompt for the running task
// and has not delivered it yet — a word, never a number. The batch is taken
// whole, so "how many" is not something a reader can act on, and a count would
// suggest a queue that drains a prompt at a time.
//
// It is here rather than in the status bar for one reason: where the eye is. A
// prompt is typed at the input box, and the status bar is the row *below* it —
// the one part of the frame a reader watching their own words has no reason to
// look at.
//
// The row says what it says at every width. Too narrow for the label cuts the
// phrase between the two hyphens, from its end, so the frame stays — without it
// the readout's content would be a function of how the user sized their window.
// A row too narrow to hold the frame and one cell of label reports nothing.
//
// Styling, all deliberate: dim, because it sits against the input box's rule and
// is on most of the time; lowercase, because uppercase here is a block heading
// and a heading would be read as one more window title; and an ASCII hyphen
// frame, because "-" is one cell in every terminal while the box-drawing rule it
// replaced was East-Asian Ambiguous and had to be billed at its worst-case width.
// "- x -" is a markdown list item, and that trade-off is accepted: this row is
// an ambient readout, not content a reader copies.
//
// The user-facing description is "Live Edge" in docs/tui.md.

import (
	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

const (
	// liveEdgeRows is the display height the layout spends on the row.
	liveEdgeRows = 1

	// liveEdgeFrame is the mark on each side of the label — one ASCII
	// hyphen, so the row reads "- following -". ASCII is one cell in every
	// terminal (constants.go), which is why the box-drawing rule the old
	// frame used is gone: it is East-Asian Ambiguous and forced the width
	// check to bill each dash at two cells.
	liveEdgeFrame = "-"

	// liveEdgeFollowing is the label while auto-follow pins the viewport to the
	// newest line. "Following" is the word docs/tui.md uses for that state, and
	// the keys that reach it are listed there (Auto-Follow) — `G` is a jump, and
	// a jump is not one of them.
	liveEdgeFollowing = "following"

	// liveEdgeSteering is the label while the session holds a prompt for the
	// running task. The phrase is the one the session reports the lifecycle
	// with — one status, one name — and it carries no number: see the note at
	// the top of this file for why a count would be a lie.
	liveEdgeSteering = "steering queued"

	// liveEdgeSeparator joins the row's two facts when both have something
	// to say. A comma, not the " | " of a chrome row's field list (the
	// status bar, the help bars): this row is a phrase, and ", " reads as
	// one. ASCII, so it is one cell in every terminal (constants.go).
	liveEdgeSeparator = ", "
)

// text.LineCountText spells a count of lines the frame did not draw out: "1 line
// hidden", "12 lines hidden". Singular for one — "1 lines hidden" is the kind of
// thing a reader notices — and shared by the three places that count such lines,
// so they cannot disagree about how to say it.
//
// They count different things and say the same true thing about each: the live
// edge counts DOCUMENT lines under the viewport (any window), the pinned row
// counts the lines of THE ONE window whose own line it is drawing (the message
// you are in the middle of), and the diff block counts unchanged lines between
// two hunks — the only one of the three where the hidden lines are known to be
// uninteresting. Which lines they are is the row's own context (see
// liveEdgeText, Window.pinnedLine0 and diffRow.text).

// liveEdgeText returns the plain label for the current display state, or "" when
// the row has nothing to report: the viewport's position and, when a prompt is
// waiting, the fact that it is, comma-joined. `following` and `linesBelow`
// describe the same fact (where the viewport is), so they never both contribute.
func liveEdgeText(following bool, linesBelow int, steeringQueued bool) string {
	position := ""
	switch {
	case following:
		position = liveEdgeFollowing
	case linesBelow > 0:
		position = text.LineCountText(linesBelow)
	}
	steering := ""
	if steeringQueued {
		steering = liveEdgeSteering
	}
	switch {
	case position == "":
		return steering
	case steering == "":
		return position
	default:
		return position + liveEdgeSeparator + steering
	}
}

// renderLiveEdge renders the live-edge row, or "" when it has nothing to
// say (the row is still reserved — see liveEdgeRows).
//
// Both facts are read at render time rather than baked into a cached string: the
// "F↓" this replaces lived inside m.statusLeft, which updateStatus rebuilds only
// when the session status version moves — while the state it shows flips on
// j/k/G/scroll, none of which move that version. That mismatch was a real
// staleness bug and needed a last-rendered-value tracker to patch; View()
// re-derives the row from the live state, so the bug cannot recur here
// (TestLiveEdgeReadsStateAtRenderTime is its regression test). The steering fact
// comes from a status snapshot per render for the same reason — it is live state,
// not a cached segment — and that snapshot takes sessionState.mu on its own,
// never nested under WindowBuffer.mu (the lock order output.go records).
func (m Terminal) renderLiveEdge() string {
	if m.screenWidth <= 0 {
		return ""
	}
	label := liveEdgeText(m.display.shouldFollow(), m.display.LinesBelow(),
		m.out.SnapshotStatus().SteeringQueued)
	if label == "" {
		return ""
	}

	// The row must not overflow its width: a soft-wrapped marker adds a row
	// to the frame and breaks the height the layout reserved. The frame is
	// never dropped and the label is never swapped for a shorter one, though:
	// what the row says must not depend on how wide the terminal is, or the
	// same session reads as a different readout at a different width. What
	// gives way is the phrase between the two hyphens — truncated like any
	// other text, with the frame still closing the row. The row is pure ASCII,
	// so there is no ambiguous-glyph allowance to bill — the box-drawing frame
	// this replaced needed one.
	line := liveEdgeFrame + " " + label + " " + liveEdgeFrame
	if Width(line) > m.screenWidth {
		// The frame costs its two hyphens and the spaces around the label; the
		// rest is the phrase's. A row with no room for the frame and one cell
		// of phrase draws nothing at all: an empty frame ("-  -") would be a
		// readout of nothing, on a row too narrow to be reading status from.
		labelBudget := m.screenWidth - 2*Width(liveEdgeFrame) - 2
		if labelBudget <= 0 {
			return ""
		}
		// The truncation ellipsis is Ambiguous — text.TruncateWithSuffix leaves it a
		// cell.
		phrase, _ := text.TruncateWithSuffix(label, labelBudget)
		line = liveEdgeFrame + " " + phrase + " " + liveEdgeFrame
	}

	// Dim in every state: it is the color of the rules and borders, and
	// this row is the input box's top rule's neighbor. An overlay dims the
	// whole background to the same color, so there is nothing to switch.
	return NewStyle().Foreground(m.styles.ColorDim).Render(line)
}
