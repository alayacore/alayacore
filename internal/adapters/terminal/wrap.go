package terminal

// Line wrapping and truncation utilities for window content rendering.
// These functions handle wrapping styled content at display width
// boundaries while preserving ANSI styles across line breaks, and
// display-width-aware truncation of PLAIN text with a "…" suffix
// (callers apply their own Style after truncating — see
// text.TruncateWithSuffix).
//
// The measuring, cutting and breaking live in internal/cellwidth and the
// wrapping itself in internal/adapters/terminal/text; what is left here is the
// part that takes a Style (or the Styles set) and renders with it.

import (
	"image/color"
	"strings"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
	"github.com/alayacore/alayacore/internal/cellwidth"
)

// wrapLabels wraps a list of labels at word boundaries (separator "  "),
// keeping each label intact unless it is wider than the given width —
// such labels are hard-wrapped into multiple lines so the returned
// string's visual line count matches what the terminal will actually
// render after soft-wrap. Each resulting line is styled with the given
// style.
//
// Layout invariant: every line in the output has display width ≤ width,
// so callers computing line counts (PromptInput.Height,
// PromptInput.AttachmentsOffset) match the terminal's actual row usage.
func wrapLabels(labels []string, width int, style Style) string {
	if len(labels) == 0 {
		return ""
	}
	if width < 1 {
		// No usable width — cannot wrap. Join labels with separator and
		// render so we still produce some output (callers that measure
		// Height() are unaffected because none of them pass width < 1).
		var parts []string
		for _, l := range labels {
			if l != "" {
				parts = append(parts, style.Render(l))
			}
		}
		return strings.Join(parts, "  ")
	}

	var lines []string
	var currentLine strings.Builder

	flushCurrent := func() {
		if currentLine.Len() > 0 {
			lines = append(lines, style.Render(currentLine.String()))
			currentLine.Reset()
		}
	}

	for _, label := range labels {
		if label == "" {
			continue
		}
		labelWidth := cellwidth.Width(label)

		// Single label wider than width: hard-wrap it into multiple lines
		// first. Without this, the label would land on one line wider
		// than width and the terminal's soft-wrap would push every
		// subsequent row down — but Height() / AttachmentsOffset() would
		// still count just one line, so the caret position in the prompt box
		// would land on the wrong row (raw passthrough mode relies on
		// the displayed rows matching the computed row count exactly).
		if labelWidth > width {
			flushCurrent()
			for _, part := range strings.Split(cellwidth.Hardwrap(label, width), "\n") {
				if part != "" {
					lines = append(lines, style.Render(part))
				}
			}
			continue
		}

		if currentLine.Len() > 0 {
			currentWidth := cellwidth.Width(currentLine.String())
			sepWidth := 2 // "  "
			if currentWidth+sepWidth+labelWidth > width {
				flushCurrent()
				currentLine.WriteString(label)
			} else {
				currentLine.WriteString("  ")
				currentLine.WriteString(label)
			}
		} else {
			currentLine.WriteString(label)
		}
	}
	// Flush the last line. The flush must run after the loop, not inside
	// it: a trailing empty label would otherwise skip the per-item flush
	// and drop the last non-empty line.
	flushCurrent()

	return strings.Join(lines, "\n")
}

// renderCut renders text that text.TruncateWithSuffix produced: the text in style, the
// marker it appended in styles.Status. The marker takes the dim register wherever
// it appears — a status-bar segment, a selector column, a dialog title, a window's
// own label — because it is a mark about the text rather than a part of it, and one
// glyph that means one thing should not be four colors. cut is what
// text.TruncateWithSuffix reported; a caller with no cut renders its style and nothing
// else.
func renderCut(s string, cut bool, style Style, styles *Styles) string {
	if !cut || !strings.HasSuffix(s, text.CutMarker) {
		// text must be what text.TruncateWithSuffix returned when cut is true, and its
		// marker is then the last cell. A caller that says cut without it is answered
		// with its text rather than a marker invented at the end of the row.
		return style.Render(s)
	}
	return renderCuts(s, style, styles, len(s)-len(text.CutMarker))
}

// markerStyle is what a truncation marker is drawn with: the dim foreground on the
// row's own surface. The mark is not part of the text, so it takes neither the row's
// color nor its weight or underline — but it does sit on the same background, which
// the overlays' help bars have, and a marker in the bare dim style would punch a hole
// in one.
//
// A row FILLED with the dim color is the one case the register cannot serve: the mark
// would be its own background and disappear (an overlay's help bar is exactly that —
// `NewStyle().Background(ColorDim)`). There is nothing dimmer than the surface to
// recede to, so such a row keeps its own foreground for the mark and the fill is what
// separates it from the text. Any other fill still leaves the dim color visible, so
// the mark keeps it and the row keeps its surface.
func markerStyle(styles *Styles, row Style) Style {
	if sameColor(row.GetBackground(), styles.ColorDim) {
		return row
	}
	return styles.Status.Background(row.GetBackground())
}

// sameColor reports whether two colors are the same, treating nil (no color) as equal
// only to itself. RGBA() is what makes two values of different concrete types — the
// theme's parsed colors are not all one type — compare as what they draw as.
func sameColor(a, b color.Color) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ar, ag, ab, aa := a.RGBA()
	br, bg, bb, ba := b.RGBA()
	return ar == br && ag == bg && ab == bb && aa == ba
}

// renderCuts renders one plain row in style with the markers at the given BYTE
// offsets in the dim register — for a row built by concatenation (a selector's
// columns, a help row's key and description), where more than one cut can land.
// The offsets are the plain row's own, so a caller reports where its cuts landed
// rather than splitting every column into a run.
func renderCuts(line string, style Style, styles *Styles, at ...int) string {
	return renderSpan(line, style, style, 0, 0, styles, at...)
}

// renderSpan is renderSpans with one span of the row emphasized: bytes [from, to)
// take emph and the rest base, and the markers keep the dim register. It is how a
// selected list row marks what it names when what it names is one run — a help
// row's key stands out from its description this way.
func renderSpan(line string, base, emph Style, from, to int, styles *Styles, at ...int) string {
	return renderSpans(line, base, []styledSpan{{from: from, to: to, style: emph}}, styles, at...)
}

// styledSpan is a half-open range of bytes that takes a style of its own.
type styledSpan struct {
	from, to int
	style    Style
}

// renderSpans is renderCuts with runs of the row styled apart from the rest:
// bytes inside a run take that run's style, everything between runs takes base,
// and the markers keep the dim register.
//
// The runs are the text, not the cells: a selector's columns are padded to a
// width so the rows line up, and a mark that covered the padding would rule a
// line through the blank space between two fields — underlining what the row does
// not say. A byte in two runs takes the first.
func renderSpans(line string, base Style, spans []styledSpan, styles *Styles, at ...int) string {
	marks := markOffsets(line, at)
	runs := clampSpans(line, spans)
	var b strings.Builder
	for pos := 0; pos < len(line); {
		if marks[pos] {
			b.WriteString(markerStyle(styles, base).Render(line[pos : pos+len(text.CutMarker)]))
			pos += len(text.CutMarker)
			continue
		}
		next := nextBreak(line, pos, runs, marks)
		b.WriteString(spanStyleAt(runs, base, pos).Render(line[pos:next]))
		pos = next
	}
	return b.String()
}

// nextBreak is where the run of one style ends: the next run boundary or marker
// ahead of pos, or the end of the line.
func nextBreak(line string, pos int, runs []styledSpan, marks map[int]bool) int {
	next := len(line)
	for _, r := range runs {
		for _, p := range [2]int{r.from, r.to} {
			if p > pos && p < next {
				next = p
			}
		}
	}
	for m := range marks {
		if m > pos && m < next {
			next = m
		}
	}
	return next
}

// spanStyleAt is the style at one byte: the first run holding it, else base.
func spanStyleAt(runs []styledSpan, base Style, i int) Style {
	for _, r := range runs {
		if i >= r.from && i < r.to {
			return r.style
		}
	}
	return base
}

// markOffsets keeps the cuts that fall inside the row, as byte offsets.
func markOffsets(line string, at []int) map[int]bool {
	marks := make(map[int]bool, len(at))
	for _, i := range at {
		if i >= 0 && i+len(text.CutMarker) <= len(line) {
			marks[i] = true
		}
	}
	return marks
}

// clampSpans drops the runs that hold nothing and trims the rest to the row.
func clampSpans(line string, spans []styledSpan) []styledSpan {
	runs := make([]styledSpan, 0, len(spans))
	for _, s := range spans {
		from := max(0, min(s.from, len(line)))
		to := max(from, min(s.to, len(line)))
		if to > from {
			runs = append(runs, styledSpan{from: from, to: to, style: s.style})
		}
	}
	return runs
}
