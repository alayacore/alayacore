package terminal

// Overlay rendering for selectors and overlay lifecycle helpers.
// Shared logic for positioning overlay content centered horizontally with
// a consistent bottom alignment, plus trackOverlay for managing open/close state.

import (
	"fmt"
	"strings"

	"github.com/alayacore/alayacore/internal/cellwidth"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

// overlayCloseTracker tracks whether an overlay was open before key handling,
// so the caller can restore focus if it closed itself.
type overlayCloseTracker struct {
	wasOpen bool
}

// trackOverlay records whether the overlay was open at the start of handling.
func trackOverlay(ov interface{ IsOpen() bool }) overlayCloseTracker {
	return overlayCloseTracker{wasOpen: ov.IsOpen()}
}

// JustClosed returns true if the overlay was open before and is now closed.
func (t overlayCloseTracker) JustClosed(ov interface{ IsOpen() bool }) bool {
	return t.wasOpen && !ov.IsOpen()
}

// renderOverlay positions a content box centered horizontally, with its bottom
// edge aligned at a consistent vertical position, plus a yOffset adjustment.
//
// RAW (soft-wrap) mode: the base content is written verbatim to the terminal
// and soft-wrapped, so an overlay cannot be composited by line (the base
// "lines" are continuous fragments, not rows). Instead each box row is
// written at its absolute screen position with a CUP sequence, padded to
// the box width so it fully covers the base content beneath.
//
// Every row this function emits is bounded by the columns the box actually has
// on screen, so none of them reaches the terminal wider than the pane and none
// soft-wraps. A box wider than the terminal — a narrow pane, or one row no
// component clamped, like the model selector's "No models match your search." —
// cannot be centered, so it starts at column 0 and its rows are cut at the
// right edge. Why an overlay row must not wrap is screen.DiffFrameRows' skip rule.
//
// The bound is this function's, not the frame's: ConfirmDialog.RenderOverlay
// has a second path that emits two of its rows as ONE continuous write wider
// than the pane, deliberately, so a long command copies without a fake newline
// in the middle. That is the one overlay soft-wrap run, and it is the run the
// skip rule has to handle.
func renderOverlay(baseContent string, box string, screenWidth, screenHeight int, yOffset int) string {
	x, y := overlayOrigin(box, screenWidth, screenHeight)
	y = max(0, y+yOffset)

	boxWidth := Width(box)
	boxHeight := Height(box)
	// The columns the box has from its origin to the right edge of the
	// screen: the box width, or less when the box does not fit.
	avail := max(0, screenWidth-x)
	target := min(boxWidth, avail)

	var sb strings.Builder
	sb.Grow(len(baseContent) + len(box) + boxHeight*12)
	sb.WriteString(baseContent)

	rows := strings.Split(box, "\n")
	for i, row := range rows {
		rowY := y + i
		if rowY >= screenHeight {
			break
		}
		// Bound the row to the space available, then pad to it so the row
		// fully covers the base content beneath. cellwidth.Keep preserves the
		// escapes past the cut, so a truncated row keeps its SGR reset.
		if w := cellwidth.Width(row); w > target {
			row = cellwidth.Keep(row, target)
		}
		if w := cellwidth.Width(row); w < target {
			row += strings.Repeat(" ", target-w)
		}
		// Absolute cursor position (1-based rows/cols).
		fmt.Fprintf(&sb, "\x1b[%d;%dH", rowY+1, x+1)
		sb.WriteString(row)
	}
	return sb.String()
}

// helpHint is one key/action pair a help bar shows: the key in bold, the action in the
// same muted color, and a dim space between them. Weight is the whole difference — an
// accent spent on a row of hints made the quietest row of the box the loudest thing on
// the screen, and a hint bar is chrome rather than a call to action.
type helpHint struct{ key, action string }

// helpRun is one styled run of a hint row: a key, its action, or a separator.
type helpRun struct {
	text  string
	style Style
}

// renderHelpBar renders the hints as the overlay's bottom rule, inset at its left: a
// dim rule, the pairs, then the rule running on to the box's edge. There is no fill —
// the hints are text on the page like the rows above them, where a band filled with
// the dim color and written in the muted one was the least readable row of the box.
//
// The hint row is cut to the box like any other: too wide for the terminal, it ends in
// the marker, which is the whole answer for a row the reader cannot make room in. A
// terminal is a resizable window, so the marker says the one useful thing — drag it
// wider — and says it in the register every other truncation marker takes.
func renderHelpBar(hints []helpHint, boxWidth int, styles *Styles) string {
	if boxWidth <= 0 {
		return ""
	}
	rule := styles.Status
	key := styles.System.Bold(true)
	budget := boxWidth - 3 // the opening rule and its space, and the space after

	runs := make([]helpRun, 0, 3*len(hints))
	var plain strings.Builder
	for i, h := range hints {
		if i > 0 {
			runs = append(runs, helpRun{helpHintsSeparator, rule})
			plain.WriteString(helpHintsSeparator)
		}
		runs = append(runs, helpRun{h.key, key}, helpRun{" " + h.action, styles.System})
		plain.WriteString(h.key + " " + h.action)
	}

	var body strings.Builder
	used := cellwidth.Width(plain.String())
	if used <= budget {
		for _, r := range runs {
			body.WriteString(r.style.Render(r.text))
		}
	} else {
		// Too wide for the terminal: keep what fits, end with the marker, and leave a
		// cell for the rule that closes the row. A terminal is a resizable window, so
		// the marker is the useful instruction — drag it wider.
		rest := cellwidth.Take(plain.String(), max(0, budget-cellwidth.Width(text.CutMarker)-1))
		used = 0
		for _, r := range runs {
			if rest == "" {
				break
			}
			if strings.HasPrefix(rest, r.text) {
				body.WriteString(r.style.Render(r.text))
				used += cellwidth.Width(r.text)
				rest = rest[len(r.text):]
				continue
			}
			if r.text == helpHintsSeparator {
				// A separator cut short says nothing — no dangling "|" before the
				// marker: one space ends the hints instead.
				body.WriteString(rule.Render(" "))
				used++
				break
			}
			body.WriteString(r.style.Render(rest))
			used += cellwidth.Width(rest)
			break
		}
		if budget-used >= cellwidth.Width(text.CutMarker) {
			body.WriteString(markerStyle(styles, rule).Render(text.CutMarker))
			used += cellwidth.Width(text.CutMarker)
		}
	}

	var row strings.Builder
	row.WriteString(rule.Render("─ "))
	row.WriteString(body.String())
	row.WriteString(" ")
	row.WriteString(rule.Render(strings.Repeat("─", max(0, budget-used))))
	return row.String()
}

// helpHintsSeparator stands between two hints. An ASCII hyphen, not the "·" that reads
// more like a separator: U+00B7 is East_Asian_Width=A, so a terminal that draws
// Ambiguous glyphs double-width would charge it two cells while this table charges one,
// and every separator would push the row past the box. The rule this row opens with is
// already a box-drawing glyph under waiver (glyphs_test.go); a separator has an ASCII
// alternative, so it takes it. Hyphen rather than "|": the bar is a rule with hints on
// it, and a pipe reads as a field divider (which is what the status bar uses it for).
const helpHintsSeparator = " - "

// overlayOrigin returns the top-left screen position of an overlay box:
// centered horizontally, bottom edge aligned at 60% down the terminal.
// Mirrors renderOverlay's geometry so cursor positioning stays in sync with
// where the overlay content is actually drawn.
func overlayOrigin(box string, screenWidth, screenHeight int) (x, y int) {
	boxWidth := Width(box)
	boxHeight := Height(box)

	// Center horizontally
	x = max(0, (screenWidth-boxWidth)/2)

	// Align the bottom of all overlays at 60% down the terminal
	bottomY := screenHeight * 3 / 5
	y = max(0, bottomY-boxHeight)
	return x, y
}
