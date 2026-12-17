package terminal

// A row carries the padding a frame appends after it, counted by the pass that
// broke it. renderVirtual trusts that number where it pads a row for the terminal
// to soft-wrap, and a row that asks for the wrong number of spaces draws the break
// in the wrong place: the terminal wraps where the padding put it, not where the
// row ends, and every row after that one is a terminal row out.
//
// So the number is checked against a measurement of the text it describes, at
// every point a row is made. The measurement is the oracle and it is deliberately
// the expensive one — cellwidth.Width strips a styled row's escapes and walks what is
// left, which is exactly what a frame used to do per padded row per frame. Paying
// it here is the point of not paying it there.
//
// The rule being checked is the one the frame used to compute for itself:
//
//	pad == max(0, width - cellwidth.Width(text))   for a row a continuation follows
//	pad == 0                                 for every other row
//
// Stated that way it also pins the assumption Pad makes — that a row was wrapped
// at the width the frame renders at. A row wrapped narrower would satisfy neither
// branch.

import (
	"fmt"
	"image/color"
	"strings"
	"testing"
	"unsafe"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/protocol"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

// rowPadCorpus is what a row can be made of: plain ASCII, text that wraps and text
// that does not, wide characters whose clusters are two cells, a cluster wider than
// the narrowest widths below, combining marks, tabs, empty lines, and styled text
// whose escapes must charge nothing.
var rowPadCorpus = []string{
	"",
	"a",
	"abcdefghij",
	"content that is long enough to wrap at any of the widths under test",
	strings.Repeat("x", 300),
	"你你你你你你你你你你你你",
	"a你b好c世d界e",
	"e\u0301e\u0301e\u0301",
	"❤️❤️x",
	"👨\u200d👩\u200d👧\u200d👦ab",
	"1️⃣2️⃣3️⃣",
	"one\ttwo\tthree",
	"\t\tindented",
	"line\nline\nline",
	"\n\n",
	"trailing\n",
	DefaultStyles().Body.Render("styled body text that is long enough to wrap at a narrow width"),
	"\x1b[31mred\x1b[0m and \x1b[1mbold\x1b[0m and plain, long enough to wrap too",
}

// rowPadWidths are the widths rows are built at. The narrow ones matter most: a
// width of 1 or 2 is where a cluster wider than the row gets a line to itself, and
// where an off-by-one in the count moves a break by a whole row.
var rowPadWidths = []int{1, 2, 3, 5, 8, 13, 40, 80}

// wantPad is the arithmetic the frame does, restated: the spaces that bring a row
// up to width, and none for a row already at or past it.
func wantPad(cells, width int) int {
	return max(0, width-cells)
}

// checkPaddedRows requires the carried width to be the one the frame's padding
// needs — the row's real width, checked against the text — and requires the frame
// to be told no padding for a row no continuation follows.
func checkPaddedRows(t *testing.T, where string, rows []text.VisualLine, width int) {
	t.Helper()
	for i, vl := range rows {
		if got, want := int(vl.Cells), cellwidth.Width(vl.Text); got != want {
			t.Errorf("%s: row %d carries %d cells, want %d: %q", where, i, got, want, vl.Text)
		}
		followed := i+1 < len(rows) && rows[i+1].Cont
		if followed && wantPad(int(vl.Cells), width) == 0 && int(vl.Cells) < width {
			t.Errorf("%s: row %d is followed by a continuation but carries %d cells of %d", where, i, vl.Cells, width)
		}
	}
}

// TestRowsPadToTheWidthTheyDraw is the check on the wrap, which is where the bulk
// of rows come from and the only place padding is counted rather than measured.
func TestRowsPadToTheWidthTheyDraw(t *testing.T) {
	checked := 0
	for _, width := range rowPadWidths {
		for _, s := range rowPadCorpus {
			rows := text.WrapVisualLines(s, width)
			checkPaddedRows(t, fmt.Sprintf("text.WrapVisualLines(width=%d, %q)", width, s), rows, width)
			checked += len(rows)
		}
	}
	// Without this the test can pass by producing no rows at all, which is what an
	// empty corpus or a width guard that skips everything would look like.
	if checked < 1000 {
		t.Fatalf("only %d rows were checked; the sweep is not exercising what it claims", checked)
	}
	t.Logf("checked %d rows", checked)
}

// TestHardwrapWidthsMatchTheRowsItBroke pins the two halves of the wrap to each
// other: cellwidth.HardwrapWidths must break exactly where cellwidth.Hardwrap does, and
// report one width per row it made. The break rule lives in hardwrapWalk and is
// shared, but "is shared" is a claim about the code and this is a claim about the
// output.
func TestHardwrapWidthsMatchTheRowsItBroke(t *testing.T) {
	for _, width := range rowPadWidths {
		for _, s := range rowPadCorpus {
			joined, cells := cellwidth.HardwrapWidths(s, width, nil)
			if want := cellwidth.Hardwrap(s, width); joined != want {
				t.Fatalf("width %d, %q: cellwidth.HardwrapWidths broke differently from cellwidth.Hardwrap:\n got %q\nwant %q",
					width, s, joined, want)
			}
			rows := strings.Split(joined, "\n")
			if len(cells) != len(rows) {
				t.Fatalf("width %d, %q: %d widths for %d rows", width, s, len(cells), len(rows))
			}
			for i, r := range rows {
				if got, want := cells[i], cellwidth.Width(r); got != want {
					t.Errorf("width %d, %q: row %d reports %d cells but measures %d: %q",
						width, s, i, got, want, r)
				}
			}
		}
	}
}

// TestWrapRowsMatchesWrapContent is the same claim one level up: the rows text.WrapRows
// returns, rejoined, are the string text.WrapContent returns — so a caller that switches
// from one to the other changes what it knows and not what it draws.
func TestWrapRowsMatchesWrapContent(t *testing.T) {
	for _, width := range rowPadWidths {
		for _, s := range rowPadCorpus {
			rows, cells := text.WrapRows(s, width, nil)
			if len(cells) != len(rows) {
				t.Fatalf("width %d, %q: %d widths for %d rows", width, s, len(cells), len(rows))
			}
			if got, want := strings.Join(rows, "\n"), text.WrapContent(s, width); got != want {
				t.Errorf("width %d, %q: text.WrapRows and text.WrapContent disagree:\n got %q\nwant %q",
					width, s, got, want)
			}
			for i, r := range rows {
				if got, want := cells[i], cellwidth.Width(r); got != want {
					t.Errorf("width %d, %q: row %d reports %d cells but measures %d: %q",
						width, s, i, got, want, r)
				}
			}
		}
	}
}

// TestWindowRowsPadToTheBufferWidth is the check on what a frame actually reads:
// every row of every window, in both fold states, under both style registers, at
// several widths — including row 0 after windowFragment swaps it for the cursor's
// register, and including the dimmed register, where a row's text is a recolored
// copy that carries its padding across rather than earning it again.
//
// There are two such copies and a sweep has to reach both. A text window's body is
// recolored by bodyStyled, which caches the copy; a user window's and a tool
// window's plain rows are recolored by styleBodyLines, per frame. Neither runs at
// all in the normal register, where Body has no foreground and the rows come back
// as they were, so a padded row exercises a copy only under the dimmed one — and
// only if the window holding it is wide enough to have one. The tally at the bottom
// is the part that says this sweep did.
func TestWindowRowsPadToTheBufferWidth(t *testing.T) {
	long := "content that is long enough to wrap at any of the widths below "
	// Wide content, because an ASCII row that a hard wrap broke is exactly the
	// width and so asks for no padding at all: the count is non-zero only where a
	// cluster is wider than the space left at the break.
	wide := strings.Repeat("你好世界中文", 20)

	padded := 0
	dimmedPadded := map[string]int{}
	for _, width := range []int{12, 13, 24, 25, 40, 41, 80} {
		for _, blocked := range []bool{false, true} {
			styles := DefaultStyles()
			if blocked {
				styles = styles.Dimmed()
			}
			wb := NewWindowBuffer(width, styles)
			wb.AppendOrUpdate("AT", "text", strings.Repeat(long, 6))
			wb.AppendOrUpdate("UT", "user", strings.Repeat(long, 6))
			wb.AppendOrUpdate("AT", "wide", wide)
			wb.AppendOrUpdate("UT", "wideuser", wide)
			wb.HandleToolInputEvent(protocol.ToolInputData{
				CallID: "t1", Name: "edit-file", Input: []byte(strings.Repeat(long+"\n", 6)),
			}, 1)
			// Not edit-file: that name goes through RenderDiffContent, whose rows
			// carry escapes, and styleBodyLines hands an escaped row back untouched.
			// A diff tool never reaches the copy this sweep exists to check.
			wb.HandleToolInputEvent(protocol.ToolInputData{
				CallID: "t2", Name: "write-file", Input: []byte(wide),
			}, 1)

			for _, folded := range []bool{false, true} {
				for i := range wb.windows {
					w := wb.WindowAt(i)
					w.Folded = folded
					w.Invalidate()
					w.buildLines(width, styles, blocked)
					kind := rendererKind(w)
					where := fmt.Sprintf("built rows (width=%d blocked=%v folded=%v window=%d %s)", width, blocked, folded, i, kind)
					checkPaddedRows(t, where, w.cache.lines, width)
					n := countPadded(w.cache.lines, width)
					padded += n
					if blocked && n > 0 {
						dimmedPadded[kind] += n
					}

					// The cursor's register: row 0 replaced by a recolored copy.
					frag := wb.windowFragment(w, 0, len(w.cache.lines), true, blocked)
					checkPaddedRows(t, "cursor "+where, frag, width)
					if want := w.cursorLine0(); frag[0].Text != want {
						t.Errorf("%s: the fragment's row 0 is not the cursor register's row:\n got  %q\n want %q", where, frag[0].Text, want)
					}
				}
			}
		}
	}
	// A sweep over windows that never soft-wrap would check the padding of nothing.
	if padded == 0 {
		t.Fatal("no row in the sweep asked for padding, so the rule was never exercised")
	}
	// And a sweep whose padded rows all sit in one kind of window has checked one of
	// the two recolored copies. Dropping the padding from the other is silent: the
	// row draws short, the terminal wraps where the row ended rather than where the
	// frame meant, and every row after it is one terminal row out.
	for _, kind := range []string{"text", "user", "tool"} {
		if dimmedPadded[kind] == 0 {
			t.Errorf("no dimmed %s window had a row asking for padding, so the copy that recolors %s rows was never checked", kind, kind)
		}
	}
	t.Logf("%d rows asked for padding; dimmed, by renderer: %v", padded, dimmedPadded)
}

// rendererKind names the renderer a window draws with, for a tally that has to
// tell the two recolored-copy paths apart.
func rendererKind(w *Window) string {
	switch w.renderer.(type) {
	case *textRenderer:
		return "text"
	case *userRenderer:
		return "user"
	case *toolRenderer:
		return "tool"
	default:
		return fmt.Sprintf("%T", w.renderer)
	}
}

// TestDeltaRowsPadToTheWidthTheyDraw covers the streaming path, where rows are not
// rebuilt but appended to and the last one re-wrapped — so a row's successor
// changes underneath it, which is the one way the "followed by a continuation"
// half of the rule could come apart from the padding counted when the row was made.
// Width 0 and negative are here too: that branch grows a row's text in place, the
// only place a row is edited rather than replaced.
func TestDeltaRowsPadToTheWidthTheyDraw(t *testing.T) {
	deltas := []string{"hello ", "world", " and more text until it wraps", "\n", "a new line", "你", "好", "\t", "x"}
	for _, width := range append(rowPadWidths, 0, -1) {
		var rows []text.VisualLine
		for n, d := range deltas {
			rows = text.AppendDeltaToVisualLines(rows, d, width)
			checkPaddedRows(t, fmt.Sprintf("appendDeltaToVisualLines delta %d (width=%d)", n, width), rows, width)
		}
		var withBreaks []text.VisualLine
		for n, d := range []string{"a\nb", "c", "\nd\ne", "f"} {
			withBreaks = text.AppendDeltaWithNewlinesVisual(withBreaks, d, width)
			checkPaddedRows(t, fmt.Sprintf("text.AppendDeltaWithNewlinesVisual delta %d (width=%d)", n, width), withBreaks, width)
		}
	}
}

// TestOpenBoxRowsAskForNoPadding covers the floating surfaces. Nothing in a box is
// a soft-wrap predecessor — a box brackets content whose rows each end their own
// original line, and its one caller flattens the result to a string without a frame
// reading it — so the zero every row here carries is the answer, not an omission.
func TestOpenBoxRowsAskForNoPadding(t *testing.T) {
	styles := DefaultStyles()
	border := color.RGBA{R: 0x88, G: 0x88, B: 0x88, A: 0xff}
	for _, width := range []int{1, 12, 40, 80} {
		content := text.WrapVisualLines("a content row\nand another", width)
		box := styles.RenderOpenBoxLines(content, width, border)
		if len(box) != len(content)+2 {
			t.Fatalf("width %d: the box has %d rows, want %d", width, len(box), len(content)+2)
		}
		for i, vl := range []text.VisualLine{box[0], box[len(box)-1]} {
			if got := wantPad(int(vl.Cells), width); got != 0 || vl.Cont {
				t.Errorf("width %d: box rule %d asks for %d spaces and continues=%v; a rule fills its width and is padded by nobody",
					width, i, got, vl.Cont)
			}
		}
		if box[0].Text != box[len(box)-1].Text {
			t.Errorf("width %d: the box's two rules differ", width)
		}
	}
}

// TestVisualLineCarriesItsPaddingForFree pins the claim text.VisualLine's doc makes: the
// count rides in the bytes Cont's bool already left unused, so carrying it costs no
// memory. A 128 KB message is some ~2,600 of these rows held in a window's cache,
// and 8 bytes each would be 20 KB a window that a performance change has no business
// adding — which is why the field is int32 and not int.
func TestVisualLineCarriesItsPaddingForFree(t *testing.T) {
	const withPadding = 24 // a string (16) and a bool, rounded up to the alignment
	if got := unsafe.Sizeof(struct {
		Text string
		Cont bool
	}{}); got != withPadding {
		t.Fatalf("a row without its padding is %d bytes, not %d, so the premise of this check has changed", got, withPadding)
	}
	if got := unsafe.Sizeof(text.VisualLine{}); got != withPadding {
		t.Errorf("text.VisualLine is %d bytes; the count was meant to fit in the padding the bool already leaves, and at %d bytes it does not", got, withPadding)
	}
}

// countPadded is the number of rows that ask for padding.
func countPadded(rows []text.VisualLine, width int) int {
	n := 0
	for _, vl := range rows {
		if wantPad(int(vl.Cells), width) > 0 {
			n++
		}
	}
	return n
}

// TestFrameWritesThePaddingARowAsksFor is the frame-level half. The checks above
// are about the rows a window holds; this one is about the bytes a frame sends, and
// it needs content wide enough that the count is not zero.
//
// An ASCII row that a hard wrap broke is exactly the width, so it asks for no
// padding — which is why TestWindowCursorFramePadsTheRowsItDraws, whose fixture is ASCII,
// passes whether the frame reads the count a row carries or ignores it. Two cells
// against an odd width cannot divide evenly, and then a frame that stopped
// consulting the count draws a short row and every row after it lands one terminal
// row out.
//
// It runs over the three kinds of window and both registers, because the row a frame
// reads is not always the row the wrap made: under an overlay a body row's text is a
// recolored copy, made by bodyStyled for a text window and by styleBodyLines for a
// user or tool window's plain rows. A copy that did not carry the count across
// would leave the frame writing no spaces after a row that still needs them, and the
// row-level checks above would not see it — they check the rows a window holds, and
// the copy is what the frame holds.
// wantTailErase is the test's own statement of when the frame erases after a row:
// only when the row has a tail to erase. A row that already reaches the last
// column does not — and the EL would land on the cell the row just drew, which
// conhost erases (screen/screen.go → FillsLastColumn). Written from the measurement here
// rather than by calling the frame's helper, so the rule is stated twice.
func wantTailErase(row string, width int) string {
	if w := cellwidth.Width(row); w > 0 && w%width == 0 {
		return ""
	}
	return "\x1b[K"
}

func TestFrameWritesThePaddingARowAsksFor(t *testing.T) {
	// Odd, so a two-cell cluster straddles the break and the row before it asks
	// for the one space that brings it up to the width.
	const width = 41
	wide := strings.Repeat("你好世界中文", 20)

	kinds := []struct {
		name  string
		build func(wb *WindowBuffer)
	}{
		{"text", func(wb *WindowBuffer) { wb.AppendOrUpdate("AT", "wide", wide) }},
		{"user", func(wb *WindowBuffer) { wb.AppendOrUpdate("UT", "wide", wide) }},
		// Not edit-file: that name goes through RenderDiffContent, whose rows carry
		// escapes, and styleBodyLines hands an escaped row back untouched.
		{"tool", func(wb *WindowBuffer) {
			wb.HandleToolInputEvent(protocol.ToolInputData{
				CallID: "t1", Name: "write-file", Input: []byte(wide),
			}, 1)
		}},
	}

	for _, blocked := range []bool{false, true} {
		register := "normal"
		if blocked {
			register = "dimmed"
		}
		for _, kind := range kinds {
			t.Run(register+"/"+kind.name, func(t *testing.T) {
				styles := DefaultStyles()
				if blocked {
					styles = styles.Dimmed()
				}
				wb := NewWindowBuffer(width, styles)
				kind.build(wb)

				// A tool window folds by default, and a folded window is one summary
				// row, which ends its own line and so asks for no padding at all.
				w := wb.WindowAt(0)
				w.Folded = false
				w.Invalidate()

				_ = wb.GetAll(-1, blocked) // full render populates the rows
				rows := append([]text.VisualLine(nil), w.cache.lines...)
				if countPadded(rows, width) == 0 {
					t.Fatalf("no %s row at width %d asks for padding, so this case cannot check what a frame writes", kind.name, width)
				}

				wb.SetViewportPosition(0, len(rows))
				frame := wb.GetAll(-1, blocked)

				// Rebuilt from the rows and a measurement of their text — not from the
				// counts the rows carry — so a count the frame trusted too far shows up
				// here. The branch structure mirrors renderVirtual's: a row a
				// continuation follows is padded to the width, a row ending its original
				// line is erased instead so a selection carries no trailing spaces, and
				// the fragment's last row is erased once after the loop.
				var b strings.Builder
				for i, vl := range rows {
					if i > 0 && !vl.Cont {
						b.WriteString("\n")
					}
					b.WriteString(vl.Text)
					switch {
					case i < len(rows)-1 && rows[i+1].Cont:
						// Measured, not read from the row: this rebuilds the frame
						// from the text, so a count the frame trusted too far shows.
						b.WriteString(strings.Repeat(" ", wantPad(cellwidth.Width(vl.Text), width)))
					case i < len(rows)-1:
						b.WriteString(wantTailErase(vl.Text, width))
					}
				}
				b.WriteString(wantTailErase(rows[len(rows)-1].Text, width))
				want := b.String()

				if !strings.HasPrefix(frame, want) {
					t.Errorf("the frame is not the rows with the padding they ask for:\n got  %q\n want %q", frame, want)
				}
			})
		}
	}
}
