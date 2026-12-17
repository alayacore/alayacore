package terminal

// Line wrapping and truncation utilities for window content rendering.
// These functions handle wrapping styled content at display width
// boundaries while preserving ANSI styles across line breaks, and
// display-width-aware truncation of PLAIN text with a "…" suffix
// (callers apply their own Style after truncating — see
// truncateWithSuffix).
//
// Used by Window.renderer.BuildInner, tool_render.go
// (RenderDiffContent), tui_status.go, model_selector.go,
// theme_selector.go, help_overlay.go, confirm_dialog.go,
// attachment_overlay.go, overlay.go, prompt_input.go, and tests.

import (
	"bytes"
	"image/color"
	"io"
	"strings"

	"github.com/alayacore/alayacore/internal/cellwidth"
	ansi "github.com/charmbracelet/x/ansi"
)

// wrapContent wraps styled content at the given display width, preserving
// ANSI styles across line breaks. Updates the wrapping strategy here to
// change how all window content is wrapped.
func wrapContent(s string, width int) string {
	if width < 1 {
		return s
	}
	// Step 1: hard-wrap at cluster boundaries (like a terminal), measured
	// with the same table cellwidth.Width uses — see cellwidth.go's header for why
	// this is not ansi.Hardwrap.
	// Step 2: re-apply ANSI styles after each inserted newline
	return restyleBreaks(cellwidth.Hardwrap(s, width))
}

// restyleBreaks re-applies the style in force across each '\n' in s. A terminal
// drops the pen at a line boundary, so a row a wrap produced would draw
// unstyled from its second row on without this.
//
// It is the half of wrapContent that a caller wanting the rows separately still
// needs, and it is width-preserving by construction: it inserts escape sequences
// and nothing else, and escapes charge no cells. It also adds no '\n', so the
// rows it returns are the rows it was given.
//
// A string the writer would hand back unchanged is handed back here instead —
// canRestyleNothing says why that is a proof and not a guess. It is the common
// case: transcript prose, tool output, most rows of most messages. A per-line
// call used to pay 38 allocations for it, one of them per byte written.
func restyleBreaks(s string) string {
	if canRestyleNothing(s) {
		return s
	}
	var buf bytes.Buffer
	// The writer copies every byte it is given, so len(s) is a lower bound on
	// what the buffer must hold; sizing it in one step spends an allocation
	// where bytes.Buffer would spend the logarithm of them doubling into place.
	// It also keeps the cost from tracking the content length at all, which is
	// what the test below reads: that test compares two lengths, and under -race
	// each of the buffer's growth steps is billed two allocations instead of
	// one, so a buffer left to grow made a ten-times-longer line look like it
	// was allocating per byte.
	buf.Grow(len(s))
	w := NewWrapWriter(&buf)
	defer w.Close()
	_, _ = io.WriteString(w, s) // bytes.Buffer.Write never fails
	return buf.String()
}

// canRestyleNothing reports whether there is nothing for the WrapWriter to
// re-apply across s's line breaks, so that restyleBreaks can skip building one.
//
// Every byte the writer adds beyond the ones it is given is guarded by the pen or
// the hyperlink being set, and only a CSI 'm' or an OSC 8 sets either. Both are
// introduced by ESC, which is the only introducer a terminal in UTF-8 mode reads,
// so the question is exactly "does s contain an ESC" — and cellwidth.HasEscape answers it.
// No ESC means the pen cannot have moved, which means there is no style to carry
// across a break, which means the writer would copy s to a buffer and hand back an
// equal string.
//
// It is deliberately not `!cellwidth.HasEscape(s) && utf8.ValidString(s)`, which is what a
// first version of this said. The reasoning there was that the escape parser
// inside the writer reads a LONE byte in 0x80..9F as a C1 introducer, so
// ill-formed content had to be sent through it. That gets the authority backwards:
// the parser is not what decides what a terminal draws, the terminal is, and tmux
// 3.7c draws a lone 0x9B as one U+FFFD and the bytes after it as text — it does
// not enter a control sequence, so the pen does not move and there is nothing to
// re-apply. Sending such a string to the writer produced SGR sequences the
// terminal had no reason to expect, recoloring the rows after the break. The
// measurements are in sanitize_test.go, and content reaching here is well-formed
// anyway (sanitize.go), so the case is one the invariant already excludes.
func canRestyleNothing(s string) bool {
	return !cellwidth.HasEscape(s)
}

// wrapRows is wrapContent returning the rows it produced and the width of each.
// The widths come from the hard-wrap walk, which charged cells to find the breaks
// in the first place, and restyleBreaks preserves them — so this is what a caller
// that has to know a row's width calls, instead of wrapping and then measuring.
//
// cells is the scratch the widths are appended to, for a caller wrapping many
// lines in a loop; pass cells[:0].
//
// It is not wrapContent with an extra return value, and the two are not one
// function, for the measured reason given on cellwidth.HardwrapWidths: a caller that
// wants one string should not pay for a rows slice and a join to get back to it.
// Expressing wrapContent as strings.Join over wrapRows costs BenchmarkWrapContent
// 5,624 B and 10 allocations per call where it now has none, and 4.02μs where it
// now takes 1.37μs.
func wrapRows(s string, width int, cells []int) (rows []string, widths []int) {
	joined, widths := cellwidth.HardwrapWidths(s, width, cells)
	rows = strings.Split(restyleBreaks(joined), "\n")
	if len(widths) != len(rows) {
		// Cannot happen: cellwidth.HardwrapWidths emits one width per row and
		// restyleBreaks adds no break of its own. Recomputing rather than
		// indexing out of range keeps a rendering path from panicking should
		// that ever stop holding, and TestWrapRowsMatchesWrapContent is what
		// says it stopped.
		widths = make([]int, len(rows))
		for i, r := range rows {
			widths[i] = cellwidth.Width(r)
		}
	}
	return rows, widths
}

// WrapWriter is a writer that writes to a buffer and keeps track of the
// current pen style for the purpose of wrapping with newlines.
//
// When it encounters a newline, it resets the style, writes the newline,
// and then reapplies the style to the next line — so every visual line is
// self-contained (SGR prefix + reset), which the soft-wrap fragment
// pipeline relies on. It is a faithful port of lipgloss v2's WrapWriter
// (which used ultraviolet's Style); the pen parsing and canonical SGR
// re-emission are byte-compatible.
//
// The ansi.Parser comes from a pool (ansi.GetParser in NewWrapWriter, returned
// to it in Close), so building a WrapWriter reuses a parser rather than
// allocating one. The writer itself, its two handler closures and the buffer
// they write into are not pooled, and building one per line is what the wrap
// does: wrapRows calls restyleBreaks once per ORIGINAL line of a message. A
// plain single-row line so paid 38 allocations to move a pen that never left
// zero — one of them per byte it wrote, which is what the scratch below is for.
// restyleBreaks now returns its input untouched when there is no escape in it,
// so that line skips the construction entirely; styled content still builds one
// per line.
type WrapWriter struct {
	w     io.Writer
	p     *ansi.Parser
	style penStyle
	link  link
	// one is the scratch a single byte is written from. Write has to hand the
	// parser every byte in turn, and []byte{b} made that one allocation per
	// byte of every line the wrap produced. An io.Writer must not retain what
	// it is given, so reusing one array for the whole stream is safe.
	one [1]byte
}

// NewWrapWriter returns a new WrapWriter.
func NewWrapWriter(w io.Writer) *WrapWriter {
	pw := &WrapWriter{w: w}
	pw.p = ansi.GetParser()
	handleCsi := func(cmd ansi.Cmd, params ansi.Params) {
		if cmd == 'm' {
			readStyle(params, &pw.style)
		}
	}
	handleOsc := func(cmd int, data []byte) {
		if cmd == 8 {
			readLink(data, &pw.link)
		}
	}
	pw.p.SetHandler(ansi.Handler{
		HandleCsi: handleCsi,
		HandleOsc: handleOsc,
	})
	return pw
}

// Write writes to the buffer.
func (w *WrapWriter) Write(p []byte) (int, error) {
	if w.p == nil {
		// The writer has been closed and its parser returned to the pool.
		// Writing after close can happen during out-of-order teardown of
		// nested writer chains; treat it as a no-op rather than panicking.
		return len(p), nil
	}
	for i := range p {
		b := p[i]
		w.p.Advance(b)
		if b == '\n' {
			if !w.style.IsZero() {
				_, _ = io.WriteString(w.w, ansi.ResetStyle)
			}
			if !w.link.IsZero() {
				_, _ = io.WriteString(w.w, ansi.ResetHyperlink())
			}
		}

		w.one[0] = b
		_, _ = w.w.Write(w.one[:])
		if b == '\n' {
			if !w.link.IsZero() {
				_, _ = io.WriteString(w.w, ansi.SetHyperlink(w.link.URL, w.link.Params))
			}
			if !w.style.IsZero() {
				_, _ = io.WriteString(w.w, w.style.String())
			}
		}
	}

	return len(p), nil
}

// Close closes the writer, resets the style and link if necessary, and
// releases its parser. Calling it is performance critical, but forgetting
// it does not cause safety issues or leaks.
func (w *WrapWriter) Close() error {
	if !w.style.IsZero() {
		_, _ = io.WriteString(w.w, ansi.ResetStyle)
	}
	if !w.link.IsZero() {
		_, _ = io.WriteString(w.w, ansi.ResetHyperlink())
	}
	if w.p != nil {
		ansi.PutParser(w.p)
		w.p = nil
	}
	return nil
}

// penStyle is the current SGR pen state (port of ultraviolet's Style).
type penStyle struct {
	Fg             color.Color
	Bg             color.Color
	UnderlineColor color.Color
	Underline      ansi.Underline
	Attrs          uint8
}

// Pen attributes (bit flags, mirroring ultraviolet's Attr constants).
const (
	penBold uint8 = 1 << iota
	penFaint
	penItalic
	penBlink
	penRapidBlink
	penReverse
	penConceal
	penStrikethrough
)

// IsZero reports whether the style is empty.
func (s penStyle) IsZero() bool {
	return s.Fg == nil && s.Bg == nil && s.UnderlineColor == nil &&
		s.Underline == ansi.UnderlineNone && s.Attrs == 0
}

// String returns the ANSI SGR sequence for the style in the canonical
// attribute order (identical to ultraviolet's Style.String()).
//
//nolint:gocyclo // canonical attribute dispatch
func (s penStyle) String() string {
	if s.IsZero() {
		return ansi.ResetStyle
	}

	var b ansi.Style
	if s.Attrs != 0 {
		if s.Attrs&penBold != 0 {
			b = b.Bold()
		}
		if s.Attrs&penFaint != 0 {
			b = b.Faint()
		}
		if s.Attrs&penItalic != 0 {
			b = b.Italic(true)
		}
		if s.Attrs&penBlink != 0 {
			b = b.Blink(true)
		}
		if s.Attrs&penRapidBlink != 0 {
			b = b.RapidBlink(true)
		}
		if s.Attrs&penReverse != 0 {
			b = b.Reverse(true)
		}
		if s.Attrs&penConceal != 0 {
			b = b.Conceal(true)
		}
		if s.Attrs&penStrikethrough != 0 {
			b = b.Strikethrough(true)
		}
	}
	switch s.Underline {
	case ansi.UnderlineSingle:
		b = b.Underline(true)
	case ansi.UnderlineDouble:
		b = b.UnderlineStyle(ansi.UnderlineDouble)
	case ansi.UnderlineCurly:
		b = b.UnderlineStyle(ansi.UnderlineCurly)
	case ansi.UnderlineDotted:
		b = b.UnderlineStyle(ansi.UnderlineDotted)
	case ansi.UnderlineDashed:
		b = b.UnderlineStyle(ansi.UnderlineDashed)
	}
	if s.Fg != nil {
		b = b.ForegroundColor(s.Fg)
	}
	if s.Bg != nil {
		b = b.BackgroundColor(s.Bg)
	}
	if s.UnderlineColor != nil {
		b = b.UnderlineColor(s.UnderlineColor)
	}

	return b.String()
}

// readStyle reads a Select Graphic Rendition (SGR) escape sequence from a
// list of parameters into pen (port of ultraviolet's ReadStyle).
//
//nolint:gocyclo // SGR parameter dispatch
func readStyle(params ansi.Params, pen *penStyle) {
	if len(params) == 0 {
		*pen = penStyle{}
		return
	}

	for i := 0; i < len(params); i++ {
		param, hasMore, _ := params.Param(i, 0)
		switch param {
		case 0: // Reset
			*pen = penStyle{}
		case 1: // Bold
			pen.Attrs |= penBold
		case 2: // Dim/Faint
			pen.Attrs |= penFaint
		case 3: // Italic
			pen.Attrs |= penItalic
		case 4: // Underline
			nextParam, _, ok := params.Param(i+1, 0)
			if hasMore && ok { // Only accept subparameters i.e. separated by ":"
				switch nextParam {
				case 0, 1, 2, 3, 4, 5:
					i++
					pen.Underline = ansi.Underline(nextParam)
				}
			} else {
				// Single Underline
				pen.Underline = ansi.UnderlineSingle
			}
		case 5: // Slow Blink
			pen.Attrs |= penBlink
		case 6: // Rapid Blink
			pen.Attrs |= penRapidBlink
		case 7: // Reverse
			pen.Attrs |= penReverse
		case 8: // Conceal
			pen.Attrs |= penConceal
		case 9: // Crossed-out/Strikethrough
			pen.Attrs |= penStrikethrough
		case 22: // Normal Intensity (not bold or faint)
			pen.Attrs &^= penBold | penFaint
		case 23: // Not italic, not Fraktur
			pen.Attrs &^= penItalic
		case 24: // Not underlined
			pen.Underline = ansi.UnderlineNone
		case 25: // Blink off
			pen.Attrs &^= penBlink | penRapidBlink
		case 27: // Positive (not reverse)
			pen.Attrs &^= penReverse
		case 28: // Reveal
			pen.Attrs &^= penConceal
		case 29: // Not crossed out
			pen.Attrs &^= penStrikethrough
		case 30, 31, 32, 33, 34, 35, 36, 37: // Set foreground
			pen.Fg = ansi.Black + ansi.BasicColor(param-30) //nolint:gosec // G115: bounded
		case 38: // Set foreground 256 or truecolor
			var c color.Color
			n := ansi.ReadStyleColor(params[i:], &c)
			if n > 0 {
				pen.Fg = c
				i += n - 1
			}
		case 39: // Default foreground
			pen.Fg = nil
		case 40, 41, 42, 43, 44, 45, 46, 47: // Set background
			pen.Bg = ansi.Black + ansi.BasicColor(param-40) //nolint:gosec // G115: bounded
		case 48: // Set background 256 or truecolor
			var c color.Color
			n := ansi.ReadStyleColor(params[i:], &c)
			if n > 0 {
				pen.Bg = c
				i += n - 1
			}
		case 49: // Default Background
			pen.Bg = nil
		case 58: // Set underline color
			var c color.Color
			n := ansi.ReadStyleColor(params[i:], &c)
			if n > 0 {
				pen.UnderlineColor = c
				i += n - 1
			}
		case 59: // Default underline color
			pen.UnderlineColor = nil
		case 90, 91, 92, 93, 94, 95, 96, 97: // Set bright foreground
			pen.Fg = ansi.BrightBlack + ansi.BasicColor(param-90) //nolint:gosec // G115: bounded
		case 100, 101, 102, 103, 104, 105, 106, 107: // Set bright background
			pen.Bg = ansi.BrightBlack + ansi.BasicColor(param-100) //nolint:gosec // G115: bounded
		}
	}
}

// link is an OSC 8 hyperlink (port of ultraviolet's Link).
type link struct {
	URL    string
	Params string
}

// IsZero reports whether the link is unset.
func (l link) IsZero() bool { return l.URL == "" && l.Params == "" }

// readLink reads an OSC 8 hyperlink sequence from a data buffer into link.
func readLink(p []byte, l *link) {
	parts := bytes.Split(p, []byte{';'})
	if len(parts) != 3 {
		return
	}
	l.Params = string(parts[1])
	l.URL = string(parts[2])
}

// visualLine is one rendered visual row of a window.
//
// Text is the row content (one terminal row's worth, no '\n' inside).
// Cont marks rows that are a soft-wrap CONTINUATION of the previous row's
// ORIGINAL line — e.g. a very long single line broken at the window
// width. Cont rows join their predecessor without a newline (the terminal
// soft-wraps them); rows where Cont is false are the start of a new
// original line and are separated from the previous row by a hard '\n'.
// This is what keeps copy-fidelity: only genuinely-long single lines
// become soft-wrap runs — ordinary multi-line content stays multi-line.
//
// Pad is the spaces a frame must append to this row so that the terminal's own
// soft wrap lands on the row boundary instead of somewhere inside the next one.
// It is non-zero only for a row the wrap broke, which is exactly the set of rows a
// frame pads: a row followed by a continuation. Every other row — a window's own
// line, a folded summary, a box rule, a row that ends its original line — leaves it
// at zero, which is the right answer rather than an absent one, and is why no
// construction site has to work out a width it does not need.
//
// The wrap fills it in for free: cellwidth.Hardwrap charges cells per cluster to find
// the breaks, so the cells a row took are known at the moment it is made and
// expensive at every point after (measuring a styled row copies it, since
// cellwidth.Width strips the escapes first). It is int32 because that fits in the padding
// Cont's bool already leaves in this struct, so carrying it costs no memory —
// 24 bytes a row either way, against 32 for an int.
//
// Pad is relative to the width the row was wrapped at, and a frame pads to the
// width it renders at. Those are the same number: buildLines is keyed on the
// buffer's width and rebuilds when it changes, and every renderer wraps at the
// width it is given (innerWidth := max(0, width)). TestRowsPadToTheWidthTheyDraw
// pins the equality rather than assuming it.
type visualLine struct {
	Text string
	// Cells is the row's display width, counted when the row was made: the wrap
	// charges cells to find its breaks and the folded builders measure the plain
	// line before styling it. Nothing in a frame measures a row — the frame asks
	// this for the two questions it has (how far to pad a soft-wrap break, and
	// whether an erase would land on the last cell it drew).
	Cells int32
	Cont  bool
}

// joinVisualLines joins visual rows the way they render: continuation
// rows (Cont) follow their predecessor without a newline; rows starting
// a new original line are separated by '\n'.
func joinVisualLines(lines []visualLine) string {
	// One row joins to itself: returning it as-is keeps a folded window's
	// Render from allocating a copy of the single row it already has.
	if len(lines) == 1 {
		return lines[0].Text
	}
	var sb strings.Builder
	// The join is exactly the rows' bytes plus one '\n' per hard break, so its
	// size is known before anything is written: growing once is the one
	// allocation the result needs, where the builder's doubling is a logarithm
	// of them. Most of what reaches here is a window's rendered rows, which is
	// both many rows and long ones.
	n := 0
	for i, l := range lines {
		n += len(l.Text)
		if i > 0 && !l.Cont {
			n++
		}
	}
	sb.Grow(n)
	for i, l := range lines {
		if i > 0 && !l.Cont {
			sb.WriteByte('\n')
		}
		sb.WriteString(l.Text)
	}
	return sb.String()
}

// wrapVisualLines wraps content into visual rows carrying continuation
// marks: each ORIGINAL line's first row has Cont=false, and rows produced
// by hard-wrapping an over-long single line have Cont=true. Cont=false
// rows must be separated by hard '\n'; Cont=true rows must join their
// predecessor (soft wrap).
func wrapVisualLines(s string, width int) []visualLine {
	return wrapVisualLinesFrom(s, width, 0)
}

// wrapVisualLinesFrom is wrapVisualLines for a string that begins partway through
// a line: `col` is the cell column the string starts at, which is the column a tab
// in it is priced from. The streaming path is the caller — it re-wraps the row it
// is appending to, and a tab in what arrives belongs to the original line's
// columns, not to that row's (lineColumn).
func wrapVisualLinesFrom(s string, width int, col int) []visualLine {
	var out []visualLine
	// One scratch for the widths of every row of every line, rather than one per
	// line: a message is many lines and most of them make one row. wrapRows fills
	// the slice it is handed and hands it back, so it survives the loop — and
	// reusing it is safe because the widths are read inside the iteration that
	// produced them, when the rows they belong to are being appended to out.
	var widths []int
	for _, part := range strings.Split(s, "\n") {
		// Unfold tabs per ORIGINAL line (the column resets at '\n', and starts at
		// `col` for a caller that is appending to a line already begun): a tab
		// draws to the next stop from the column it starts in, so the row it lands
		// on is the wrong origin once the line has been broken.
		part = expandTabsFrom(part, col)
		col = 0 // only the first part of the string begins partway through a line
		var rows []string
		switch {
		case width >= 1:
			rows, widths = wrapRows(part, width, widths[:0])
		case part != "":
			rows = []string{part}
			widths = append(widths[:0], cellwidth.Width(part))
		default:
			rows = []string{""}
			widths = append(widths[:0], 0)
		}
		for i, r := range rows {
			// A row the wrap broke is followed by one of its own continuations,
			// and is the row a frame has to pad out to the width it was broken at
			// so the terminal wraps where the row ends. The part's last row ends
			// the original line and is padded by nobody: a selection must not
			// carry trailing spaces. A row wider than the width — the unbreakable
			// cluster that gets a line to itself — pads to nothing, which is what
			// measuring it in the frame used to decide too.
			out = append(out, visualLine{Text: r, Cells: int32(widths[i]), Cont: i > 0}) //nolint:gosec // G115: bounded by width
		}
	}
	return out
}

// lineColumn is the cell column the last of these rows starts at inside its
// original line: the cells of the rows above it that are its own continuations.
// A row is a slice of the line the wrap unfolded, so those Cells add up to the
// column it begins at, and rows of one line are a run — the walk stops at the
// first row that starts a line of its own.
//
// This is what the streaming path needs: it appends to the last row, and a tab in
// the delta is priced from where the original line had reached, not from 0.
func lineColumn(lines []visualLine) int {
	col := 0
	for i := len(lines) - 1; i > 0 && lines[i].Cont; i-- {
		col += int(lines[i-1].Cells)
	}
	return col
}

// appendDeltaToVisualLines incrementally wraps a delta onto existing
// visual lines, preserving continuation marks.
func appendDeltaToVisualLines(lines []visualLine, delta string, width int) []visualLine {
	if len(lines) == 0 {
		return wrapVisualLines(delta, width)
	}
	if width <= 0 {
		last := lines[len(lines)-1]
		last.Text += delta
		// At this width no frame pads and no erase can land on a drawn cell
		// (fillsLastColumn wants a positive width), but the row still carries a
		// count, and a count that stopped matching its row would be a lie waiting
		// for a width.
		last.Cells = int32(cellwidth.Width(last.Text)) //nolint:gosec // G115: a row's width, far below the int32 ceiling
		lines[len(lines)-1] = last
		return lines
	}

	if strings.Contains(delta, "\n") {
		return appendDeltaWithNewlinesVisual(lines, delta, width)
	}

	// Append to last line and rewrap: the combined row keeps the last
	// row's continuation state (it is the tail of the same original line).
	last := lines[len(lines)-1]
	combined := last.Text + delta
	// From the column the original line had reached: this row is the tail of a
	// line whose earlier rows are not part of the string being wrapped, and a tab
	// in the delta is priced from that line's columns, not from this row's.
	newRows := wrapVisualLinesFrom(combined, width, lineColumn(lines))
	// The first rewrapped row inherits the original row's Cont state
	// (it may itself be a continuation of an earlier row); wrapVisualLines
	// marks the combined single line's first row Cont=false, so fix it.
	if len(newRows) > 0 {
		newRows[0].Cont = last.Cont
	}
	return append(lines[:len(lines)-1], newRows...)
}

// appendDeltaWithNewlinesVisual handles a delta that contains newlines.
func appendDeltaWithNewlinesVisual(lines []visualLine, delta string, width int) []visualLine {
	parts := strings.Split(delta, "\n")
	for i, part := range parts {
		if i == 0 {
			if len(lines) == 0 {
				lines = wrapVisualLines(part, width)
			} else {
				// Merge the first part onto the last row, keeping its
				// continuation state.
				lastIdx := len(lines) - 1
				combined := lines[lastIdx].Text + part
				newRows := wrapVisualLinesFrom(combined, width, lineColumn(lines))
				if len(newRows) > 0 {
					newRows[0].Cont = lines[lastIdx].Cont
				}
				lines = append(lines[:lastIdx], newRows...)
			}
		} else {
			lines = append(lines, wrapVisualLines(part, width)...)
		}
	}
	return lines
}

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

// truncateWithSuffix truncates a PLAIN (ANSI-free) string to fit within
// maxWidth display columns, appending "…" to mark the cut, and reports whether it
// cut. The result is guaranteed to be at most maxWidth display columns wide.
//
// It spends tabs itself (expandTabs, tool_render.go): a truncated string is a
// chrome row — a label, a hint, a folded summary — never a body row drawn from
// column 0, and a tab left raw there would paint nothing and leave the cells it
// crossed holding the previous frame's text (constants.go → tabStop). Callers
// need not think about it, which is the point: the rule lives here rather than in
// the fourteen callers that would each have to remember it.
//
// Styling is the caller's job, and the marker is styled apart from the text: the
// caller renders the text it got in its own Style and the marker in styles.Status
// (renderCut). That is what keeps "…" one glyph with one treatment wherever a cut
// puts it — see docs/tui.md → Folded Summary Truncation. Do NOT pass already-rendered
// ANSI strings here; strip and re-render instead.
func truncateWithSuffix(content string, maxWidth int) (string, bool) {
	if maxWidth <= 0 {
		return "", false
	}
	content = expandTabs(content)
	if cellwidth.Width(content) <= maxWidth {
		return content, false
	}
	// The marker's own cells come off the budget through the same table
	// that cuts the content — an env-tuned answer for one and a pinned one
	// for the other is exactly the off-by-one this file used to have.
	return cellwidth.Take(content, maxWidth-cellwidth.Width(cutMarker)) + cutMarker, true
}

// cutMarker is the glyph a cut appends: the one mark this UI draws for "there is
// more". It is a single cell (Neutral width, so the same cell in every terminal).
const cutMarker = "…"

// renderCut renders text that truncateWithSuffix produced: the text in style, the
// marker it appended in styles.Status. The marker takes the dim register wherever
// it appears — a status-bar segment, a selector column, a dialog title, a window's
// own label — because it is a mark about the text rather than a part of it, and one
// glyph that means one thing should not be four colors. cut is what
// truncateWithSuffix reported; a caller with no cut renders its style and nothing
// else.
func renderCut(text string, cut bool, style Style, styles *Styles) string {
	if !cut || !strings.HasSuffix(text, cutMarker) {
		// text must be what truncateWithSuffix returned when cut is true, and its
		// marker is then the last cell. A caller that says cut without it is answered
		// with its text rather than a marker invented at the end of the row.
		return style.Render(text)
	}
	return renderCuts(text, style, styles, len(text)-len(cutMarker))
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
			b.WriteString(markerStyle(styles, base).Render(line[pos : pos+len(cutMarker)]))
			pos += len(cutMarker)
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
		if i >= 0 && i+len(cutMarker) <= len(line) {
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
