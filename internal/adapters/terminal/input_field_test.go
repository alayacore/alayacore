package terminal

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

func TestInputFieldInsertion(t *testing.T) {
	f := NewInputField()
	f.WithWidth(20)

	// Simulate real app flow: call Update with KeyPressMsg
	// passed as Msg interface, the way updateFromMsg does it.
	var msg elm.Msg = elm.KeyPressMsg{Text: "h", Code: 'h'}
	f, _ = f.Update(msg)
	if f.Value() != "h" {
		t.Errorf("expected value 'h', got %q", f.Value())
	}
	if f.pos != 1 {
		t.Errorf("expected pos=1, got %d", f.pos)
	}

	msg = elm.KeyPressMsg{Text: "e", Code: 'e'}
	f, _ = f.Update(msg)
	if f.Value() != "he" {
		t.Errorf("expected value 'he', got %q", f.Value())
	}
	if f.pos != 2 {
		t.Errorf("expected pos=2, got %d", f.pos)
	}

	// Type "l", "l", "o"
	msg = elm.KeyPressMsg{Text: "l", Code: 'l'}
	f, _ = f.Update(msg)
	f, _ = f.Update(msg)
	msg = elm.KeyPressMsg{Text: "o", Code: 'o'}
	f, _ = f.Update(msg)

	if f.Value() != "hello" {
		t.Errorf("expected value 'hello', got %q", f.Value())
	}
	if f.pos != 5 {
		t.Errorf("expected pos=5, got %d", f.pos)
	}
}

func TestInputFieldBackspace(t *testing.T) {
	f := NewInputField()
	f.WithWidth(20)

	f, _ = f.Update(elm.KeyPressMsg{Text: "a", Code: 'a'})
	f, _ = f.Update(elm.KeyPressMsg{Text: "b", Code: 'b'})

	if f.Value() != "ab" || f.pos != 2 {
		t.Fatalf("expected 'ab' pos=2, got %q pos=%d", f.Value(), f.pos)
	}

	f, _ = f.Update(elm.KeyPressMsg{Text: "backspace", Code: keys.KeyBackspace})
	if f.Value() != "a" {
		t.Errorf("expected value 'a', got %q", f.Value())
	}
	if f.pos != 1 {
		t.Errorf("expected pos=1, got %d", f.pos)
	}
}

func TestInputFieldCJKInsertion(t *testing.T) {
	f := NewInputField()
	f.WithWidth(20)

	var msg elm.Msg = elm.KeyPressMsg{Text: "你", Code: '你'}
	f, _ = f.Update(msg)
	if f.Value() != "你" {
		t.Errorf("expected value '你', got %q", f.Value())
	}
	if f.pos != 1 {
		t.Errorf("expected pos=1, got %d", f.pos)
	}

	msg = elm.KeyPressMsg{Text: "好", Code: '好'}
	f, _ = f.Update(msg)
	if f.Value() != "你好" {
		t.Errorf("expected value '你好', got %q", f.Value())
	}
	if f.pos != 2 {
		t.Errorf("expected pos=2, got %d", f.pos)
	}
}

// TestInputFieldCaretCell verifies CaretCell returns the correct cell
// offset for empty values, ASCII, CJK wide characters, multiline values,
// and horizontally scrolled lines.
func TestInputFieldCaretCell(t *testing.T) {
	// Empty value: caret at cell 0.
	f := NewInputField()
	if cell := f.CaretCell(); cell != 0 {
		t.Fatalf("empty: got cell %d, want 0", cell)
	}

	// ASCII text, caret at end.
	f = NewInputField()
	f = f.WithValue("hello").CaretEnd()
	if cell := f.CaretCell(); cell != 5 {
		t.Fatalf("hello end: got cell %d, want 5", cell)
	}

	// CJK wide characters occupy 2 cells each.
	f = NewInputField()
	f = f.WithValue("你好").CaretEnd()
	if cell := f.CaretCell(); cell != 4 {
		t.Fatalf("你好 end: got cell %d, want 4", cell)
	}

	// ScreenCursor in the middle of mixed ASCII/CJK content (before the wide rune).
	f = NewInputField()
	f = f.WithValue("a你b")
	f = f.WithCaretPos(1) // between 'a' (cell 1) and '你' (cells 1-2)
	if cell := f.CaretCell(); cell != 1 {
		t.Fatalf("a你b pos1: got cell %d, want 1", cell)
	}
	// After the wide rune: cell = 1 + 2 = 3.
	f = f.WithCaretPos(2)
	if cell := f.CaretCell(); cell != 3 {
		t.Fatalf("a你b pos2: got cell %d, want 3", cell)
	}

	// Multiline: caret on the second line — the displayed line is the
	// current line, so the cell offset is relative to that line only.
	f = NewMultilineInputField()
	f = f.WithValue("first\nsecond").CaretEnd()
	if cell := f.CaretCell(); cell != 6 {
		t.Fatalf("multiline end: got cell %d, want 6", cell)
	}

	// Horizontal scroll: long line in a narrow viewport, caret at end.
	// CaretEnd runs ensureCaretVisible, so visStart > 0 and the cell is
	// measured relative to the visible window.
	f = NewInputField()
	f = f.WithWidth(5)
	f = f.WithValue("abcdefghij").CaretEnd()
	if f.visStart == 0 {
		t.Fatal("setup failed: expected horizontal scroll (visStart > 0)")
	}
	wantCell := 10 - runesWidth([]rune("abcdefghij")[:f.visStart])
	if cell := f.CaretCell(); cell != wantCell {
		t.Fatalf("scrolled end: got cell %d, want %d", cell, wantCell)
	}

	// Horizontal scroll with a wide char before the caret.
	f = NewInputField()
	f = f.WithWidth(4)
	f = f.WithValue("abcdefgh").CaretEnd()
	f = f.WithCaretPos(2) // after 'a','b' — ensureCaretVisible adjusts
	f = f.ensureCaretVisible()
	wantCell = runesWidth([]rune("ab")) - runesWidth([]rune("abcdefgh")[:f.visStart])
	if cell := f.CaretCell(); cell != wantCell {
		t.Fatalf("scrolled mid: got cell %d, want %d", cell, wantCell)
	}
}

// TestInputFieldTabCells pins the split a tab lives on: the value keeps the
// character (so the prompt that goes over the wire is the one the user pasted),
// and the field spends it as cells (a tab draws to the next TabWidth stop, which
// the width table cannot price). The caret and the painted row have to agree, or
// the real terminal cursor lands where the text is not.
func TestInputFieldTabCells(t *testing.T) {
	f := NewMultilineInputField()
	f = f.WithWidth(40)
	f = f.WithValue("\treturn").CaretEnd()
	if got := f.Value(); got != "\treturn" {
		t.Fatalf("value = %q, want the tab kept", got)
	}
	if want := text.TabWidth + len("return"); f.CaretCell() != want {
		t.Fatalf("caret cell = %d, want %d", f.CaretCell(), want)
	}
	if want := strings.Repeat(" ", text.TabWidth) + "return"; string(f.buildVisibleText()) != want {
		t.Fatalf("painted row = %q, want %q", string(f.buildVisibleText()), want)
	}

	// The stop is the line's own column, not one stop per tab: "ab\t" draws to
	// cell TabWidth, and the caret after it is there.
	f = NewInputField()
	f = f.WithWidth(40)
	f = f.WithValue("ab\t").CaretEnd()
	if cell := f.CaretCell(); cell != text.TabWidth {
		t.Fatalf("caret after \"ab\\t\" = %d, want %d", cell, text.TabWidth)
	}
	if want := "ab" + strings.Repeat(" ", text.TabWidth-2); string(f.buildVisibleText()) != want {
		t.Fatalf("painted row = %q, want %q", string(f.buildVisibleText()), want)
	}

	// A caret sitting before the tab is at the tab's first cell.
	f = f.WithCaretPos(2)
	if cell := f.CaretCell(); cell != 2 {
		t.Fatalf("caret before the tab = %d, want 2", cell)
	}

	// A pasted block arrives through the same rule: it keeps its tabs, and the
	// box still draws the indentation (the paste is where tabs come from, since
	// Tab is the focus toggle).
	f = NewMultilineInputField()
	f = f.WithWidth(40)
	f = f.handlePaste(elm.PasteMsg{Content: "if x {\n\treturn\n}\n"})
	if want := "if x {\n\treturn\n}"; f.Value() != want {
		t.Fatalf("pasted value = %q, want %q", f.Value(), want)
	}
	f = f.WithCaretPos(len([]rune("if x {\n\treturn")))
	if cell := f.CaretCell(); cell != text.TabWidth+len("return") {
		t.Fatalf("caret in the pasted line = %d, want %d", cell, text.TabWidth+len("return"))
	}
	if want := strings.Repeat(" ", text.TabWidth) + "return"; string(f.buildVisibleText()) != want {
		t.Fatalf("painted pasted line = %q, want %q", string(f.buildVisibleText()), want)
	}
}

// TestInputFieldCaretCellAlignedWithVisibleText is a regression test for a
// bug where the real terminal caret drifted onto the last character when a
// mixed CJK/ASCII line overflowed the input width.
//
// The scroll offset (in cells) could land in the middle of a wide CJK
// character: buildVisibleText rounded the start down to the character
// boundary (rendering one extra cell), while CaretCell subtracted the raw
// offset — placing the caret one cell too early, on top of the last
// character. Typing then appeared to replace the last character (display
// error only).
func TestInputFieldCaretCellAlignedWithVisibleText(t *testing.T) {
	// Exact user flow: type CJK until the line overflows, type an ASCII char,
	// then type more CJK. The scroll offset becomes odd (mid-wide-char), which
	// used to desync CaretCell from the rendered text.
	f := NewInputField()
	f = f.WithWidth(20)

	for _, r := range "你好世界你好世界你好世" {
		f, _ = f.Update(elm.KeyPressMsg{Text: string(r), Code: r})
	}
	f, _ = f.Update(elm.KeyPressMsg{Text: "a", Code: 'a'})
	f, _ = f.Update(elm.KeyPressMsg{Text: "你", Code: '你'})

	vis := f.buildVisibleText()
	if cell, want := f.CaretCell(), runesWidth(vis); cell != want {
		t.Fatalf("caret at end of line: CaretCell=%d but visible text width=%d — caret is drawn %d cell(s) too early (on the last char); value=%q visStart=%d visible=%q",
			cell, want, want-cell, f.Value(), f.visStart, string(vis))
	}

	// Sweep: for a range of widths and mixed ASCII/CJK sequences, the caret
	// must always sit exactly after the last visible character when at the end
	// of the line, and never drift onto it. (WithWidth is a value-type
	// method — the result must be assigned back, or the width silently stays
	// at the default and the sweep never exercises narrow viewports.)
	chars := []rune("a你b好c世d界e你f好g世h界")
	for width := 1; width <= 12; width++ {
		for n := 1; n <= len(chars); n++ {
			g := NewInputField()
			g = g.WithWidth(width)
			for _, r := range chars[:n] {
				g, _ = g.Update(elm.KeyPressMsg{Text: string(r), Code: r})
			}
			vis := g.buildVisibleText()
			if cell, want := g.CaretCell(), runesWidth(vis); cell != want {
				t.Fatalf("width=%d chars=%q: CaretCell=%d but visible text width=%d — caret drawn %d cell(s) too early (on the last char); visStart=%d visible=%q",
					width, string(chars[:n]), cell, want, want-cell, g.visStart, string(vis))
			}
		}
	}

	// Degenerate viewports (width 1 and 2) can push the scroll offset to the
	// end of the line; the caret must still sit after the last visible
	// character instead of on it.
	for width := 1; width <= 2; width++ {
		g := NewInputField()
		g = g.WithWidth(width)
		for _, r := range "你好世界" {
			g, _ = g.Update(elm.KeyPressMsg{Text: string(r), Code: r})
		}
		vis := g.buildVisibleText()
		if cell, want := g.CaretCell(), runesWidth(vis); cell != want {
			t.Fatalf("width=%d CJK: CaretCell=%d but visible text width=%d — caret drawn %d cell(s) off; visStart=%d visible=%q",
				width, cell, want, want-cell, g.visStart, string(vis))
		}
	}
}

// TestInputFieldCaretGetsItsOwnCellAtTheRightEdge pins the boundary the text
// first reaches when it fills the field: the caret block needs a cell of its
// own, so the window scrolls and CaretCell stays inside the field. At width it
// would be past the field, where the screen cursor is clamped onto the last
// character (docs/tui.md → Input Cursor & IME).
func TestInputFieldCaretGetsItsOwnCellAtTheRightEdge(t *testing.T) {
	// ASCII, typed one key at a time through the boundary and past it.
	for _, width := range []int{1, 2, 3, 5, 20} {
		f := NewInputField()
		f = f.WithWidth(width)
		for n := 1; n <= width+3; n++ {
			r := rune('a' + (n-1)%26)
			f, _ = f.Update(elm.KeyPressMsg{Text: string(r), Code: r})
			vis := f.buildVisibleText()
			cell := f.CaretCell()
			if cell >= width {
				t.Fatalf("width=%d n=%d: CaretCell=%d is not inside the field; visStart=%d visible=%q",
					width, n, cell, f.visStart, string(vis))
			}
			if want := runesWidth(vis); cell != want {
				t.Fatalf("width=%d n=%d: CaretCell=%d != visible width=%d — the caret is not right of the last visible character; visible=%q",
					width, n, cell, want, string(vis))
			}
		}
	}

	// Wide characters: the boundary falls on a two-cell character and the
	// window must scroll by whole clusters.
	for _, width := range []int{2, 3, 4, 6, 7} {
		f := NewInputField()
		f = f.WithWidth(width)
		for _, r := range "你好世界" {
			f, _ = f.Update(elm.KeyPressMsg{Text: string(r), Code: r})
			vis := f.buildVisibleText()
			cell := f.CaretCell()
			if cell >= width {
				t.Fatalf("width=%d after %q: CaretCell=%d is not inside the field; visStart=%d visible=%q",
					width, string(r), cell, f.visStart, string(vis))
			}
			if want := runesWidth(vis); cell != want {
				t.Fatalf("width=%d after %q: CaretCell=%d != visible width=%d; visible=%q",
					width, string(r), cell, want, string(vis))
			}
		}
	}

	// A zero-width cluster at the edge still leaves the caret block its cell:
	// before the cluster and after it, the caret sits inside the field, right
	// of what is drawn.
	for _, pos := range []int{3, 4} {
		f := NewInputField()
		f = f.WithWidth(3)
		f = f.WithValue("abc\u200b").WithCaretPos(pos) // 3 cells + a zero-width space
		vis := f.buildVisibleText()
		if cell := f.CaretCell(); cell >= 3 {
			t.Fatalf("pos=%d: CaretCell=%d is not inside the field; visStart=%d visible=%q",
				pos, cell, f.visStart, string(vis))
		}
		if cell, want := f.CaretCell(), runesWidth(vis); cell != want {
			t.Fatalf("pos=%d: CaretCell=%d != visible width=%d; visible=%q", pos, cell, want, string(vis))
		}
	}
}

// TestInputFieldWideRuneAtRightEdgeVisible is a regression test for wide (CJK)
// runes being clipped by the right edge of the viewport. When the caret sits
// right before a wide rune whose second cell falls outside the viewport, the
// viewport must scroll so the rune is fully visible.
func TestInputFieldWideRuneAtRightEdgeVisible(t *testing.T) {
	// "abcd你fg世": a0 b1 c2 d3 你4-5 f6 g7 世8-9, width=5.
	// CaretEnd -> offset=7; WithCaretPos(3) pulls the offset back to 3;
	// WithCaretPos(7) (before 世, caretCell=8) fires a scroll whose raw
	// offset (8-5+2=5) falls mid-你. Rounding it DOWN used to yield offset=4
	// (rel=4), clipping 世 at the right edge; rounding UP to the next rune
	// boundary (6) keeps 世 fully visible.
	g := NewInputField()
	g = g.WithWidth(5)
	g = g.WithValue("abcd你fg世").CaretEnd()
	g = g.WithCaretPos(3)
	g = g.WithCaretPos(7) // before 世

	vis := g.buildVisibleText()
	cell := g.CaretCell()
	if cell+2 > runesWidth(vis) {
		t.Fatalf("wide rune at caret clipped: CaretCell=%d, rune width=2, visible width=%d; visStart=%d visible=%q",
			cell, runesWidth(vis), g.visStart, string(vis))
	}
	// The rune starting at the caret cell must be the wide rune itself.
	cells, idx := 0, -1
	for i := range vis {
		if cells == cell {
			idx = i
			break
		}
		cells = runesWidth(vis[:i+1])
	}
	if idx < 0 || vis[idx] != '世' {
		t.Fatalf("rune at caret cell %d is not 世; visible=%q", cell, string(vis))
	}
}

// assertCursorRuneVisible checks the two caret/rendering invariants against
// an InputField: the caret never sits beyond the rendered visible text, and
// the rune at the caret (when there is one and it could fit in the viewport)
// is never clipped by the right edge.
func assertCursorRuneVisible(t *testing.T, g InputField) {
	t.Helper()
	vis := g.buildVisibleText()
	cell := g.CaretCell()
	if cell > runesWidth(vis) {
		t.Fatalf("CaretCell=%d beyond rendered width=%d; visStart=%d visible=%q", cell, runesWidth(vis), g.visStart, string(vis))
	}
	val := []rune(g.Value())
	if g.pos >= len(val) {
		return // end of line
	}
	// Width of the grapheme cluster at the caret (same single width source
	// as the implementation).
	w := 1
	if g.pos < len(val) && val[g.pos] != '\n' {
		ls, le := g.currentLine(g.pos)
		for _, c := range graphemeClusters(val[ls:le]) {
			if g.pos-ls >= c.start && g.pos-ls < c.end {
				w = c.width
				break
			}
		}
	}
	if w <= g.width && cell+w > runesWidth(vis) {
		t.Fatalf("rune %q at caret clipped: CaretCell=%d + w=%d > visible width=%d; visStart=%d visible=%q",
			string(val[g.pos]), cell, w, runesWidth(vis), g.visStart, string(vis))
	}
}

// TestInputFieldCaretNeverClipsWideRune sweeps every viewport width, prefix
// length, and caret position over mixed ASCII/CJK content, asserting that the
// caret never sits beyond the rendered text and a rune at the caret is never
// clipped by the right edge. ScreenCursor positions are reached both directly (via
// WithCaretPos) and through real movement sequences (CaretEnd -> move left
// to the start -> move right to the target), which exercises the path where a
// scroll offset is first pulled back and then advanced again.
func TestInputFieldCaretNeverClipsWideRune(t *testing.T) {
	chars := []rune("a你b好c世d界e你f好g世h界")
	for width := 1; width <= 12; width++ {
		for n := 1; n <= len(chars); n++ {
			val := string(chars[:n])

			// Direct caret placement.
			for pos := 0; pos <= n; pos++ {
				g := NewInputField()
				g = g.WithWidth(width)
				g = g.WithValue(val).WithCaretPos(pos)
				assertCursorRuneVisible(t, g)
			}

			// Movement walk: CaretEnd -> left to start -> right to end,
			// asserting at every step.
			g := NewInputField()
			g = g.WithWidth(width)
			g = g.WithValue(val).CaretEnd()
			assertCursorRuneVisible(t, g)
			for p := n - 1; p >= 0; p-- {
				g, _ = g.handleKeyMsg(elm.KeyPressMsg{Code: keys.KeyLeft})
				assertCursorRuneVisible(t, g)
			}
			for p := 1; p <= n; p++ {
				g, _ = g.handleKeyMsg(elm.KeyPressMsg{Code: keys.KeyRight})
				assertCursorRuneVisible(t, g)
			}
		}
	}
}

// TestInputFieldViewCursorPosition verifies that buildVisibleText returns the
// correct visible portion of the line. This test caught a bug where
// buildVisibleText was returning caretIdx=0 because the second loop
// corrupted startIdx (caretIdx is gone now, but the visible-text logic
// remains).
func TestInputFieldViewCursorPosition(t *testing.T) {
	f := NewInputField().WithWidth(20)

	// Type "hello" through Update calls
	keys := []string{"h", "e", "l", "l", "o"}
	var msg elm.Msg
	for _, k := range keys {
		msg = elm.KeyPressMsg{Text: k, Code: rune(k[0])}
		f, _ = f.Update(msg)
	}

	if f.Value() != "hello" || f.pos != 5 {
		t.Fatalf("setup failed: value=%q pos=%d", f.Value(), f.pos)
	}

	vis := f.buildVisibleText()
	if string(vis) != "hello" {
		t.Errorf("buildVisibleText visible=%q, want 'hello'", string(vis))
	}

	// View() should render the text without any painted caret cell.
	view := f.View()
	if strings.Contains(view, "\x1b[48") {
		t.Error("input view must not paint a caret cell (background color)")
	}

	// Blurred rendering must also be caret-free.
	if strings.Contains(f.WithActive(false).View(), "\x1b[48") {
		t.Error("blurred view must not paint a caret cell")
	}
}

// TestInputFieldWithValueResetsVisibleStart is a regression test: WithValue
// replaces the whole value, so the visible start must be recomputed from the
// new value. The old and new values can coincidentally share a lineStart
// (e.g. both single-line values start at 0), which the line-change detection
// alone cannot distinguish — the invalidation must be explicit.
func TestInputFieldWithValueResetsVisibleStart(t *testing.T) {
	// Scrolled single-line value...
	g := NewInputField()
	g = g.WithWidth(5)
	g = g.WithValue("abcdefghij").CaretEnd()
	if g.visStart == 0 {
		t.Fatal("setup failed: expected scrolled state (visStart > 0)")
	}
	stale := g.visStart

	// ...replaced by another single-line value (same lineStart 0).
	g = g.WithValue("ABCDEFGHIJK")
	vis := g.buildVisibleText()
	// The view must be recomputed from the new value: scrolling to the end
	// of "ABCDEFGHIJK" (11 cells, width 5, need=1 at end of line) yields
	// target = 11+1-5 = 7, so visStart = 7 ("HIJK", caret at rel 4 =
	// width-1), independent of the old value's state.
	newLine := []rune("ABCDEFGHIJK")
	wantStart, _ := firstRuneStartAtLeast(newLine, runesWidth(newLine)+1-5)
	if g.visStart != wantStart {
		t.Errorf("visStart=%d leaked from old value (was %d); want recomputed %d", g.visStart, stale, wantStart)
	}
	if string(vis) != "HIJK" {
		t.Errorf("visible=%q, want %q (stale scroll position applied to new value)", string(vis), "HIJK")
	}
	if cell := g.CaretCell(); cell != 4 {
		t.Errorf("CaretCell=%d, want 4", cell)
	}

	// Short replacement must also reset (no stale visStart).
	g = g.WithValue("界")
	if g.visStart != 0 {
		t.Errorf("visStart=%d, want 0 after short replacement", g.visStart)
	}
	if vis := g.buildVisibleText(); string(vis) != "界" {
		t.Errorf("visible=%q, want %q", string(vis), "界")
	}
}

// TestInputFieldWithValuePreservesAllContent locks down the audit §D-3
// scenario: setting a short value after a longer one must NOT lose the
// leading characters just because the previous visStart was non-zero.
func TestInputFieldWithValuePreservesAllContent(t *testing.T) {
	g := NewInputField()
	g = g.WithWidth(80)
	g = g.WithValue("abcdef").WithCaretPos(2) // caret in middle, visStart=0

	// Without the fix, visStart from prior state could survive. With the
	// fix it's explicitly reset to 0 in WithValue, so the whole new value
	// is visible.
	g = g.WithValue("xyz")
	view := g.View()
	if !strings.Contains(view, "xyz") {
		t.Errorf("View() = %q, must contain %q (stale visStart would drop leading chars)", view, "xyz")
	}
	if g.visStart != 0 {
		t.Errorf("visStart=%d after WithValue, want 0", g.visStart)
	}
}

// TestInputFieldUnifiedWidthSource verifies the full View rendering path
// with a multi-rune cluster: every width calculation (truncation, caret,
// padding) comes from the single width table in cellwidth.go, so ❤️ (a 2-cell
// cluster) can never make the view overflow or produce negative padding.
func TestInputFieldUnifiedWidthSource(t *testing.T) {
	g := NewInputField()
	g = g.WithWidth(5)
	g = g.WithValue("a❤️b").CaretEnd()

	vis := g.buildVisibleText()
	if w := runesWidth(vis); w > g.width {
		t.Fatalf("visible width=%d exceeds viewport width=%d; visible=%q", w, g.width, string(vis))
	}
	// Padding is computed from the same runesWidth: width - runesWidth(vis)
	// can never be negative (runesWidth(vis) <= width by construction).
	if w := runesWidth(vis); w < g.width {
		if got := g.View(); got == "" {
			t.Fatal("empty view")
		}
	}

	// Placeholder path (truncation + padding) must also stay consistent.
	g = g.WithValue("")
	g.Placeholder = "❤️你好"
	if got := g.View(); got == "" {
		t.Fatal("empty placeholder view")
	}
}

// TestInputFieldGraphemeWidth verifies the grapheme-aware width model: a
// cluster (❤️, ZWJ family emoji, e + combining acute) is measured and
// truncated as one unit with its terminal display width, never split.
func TestInputFieldGraphemeWidth(t *testing.T) {
	// 1. Truncation never splits a cluster: with the caret before ❤️ the
	// whole 2-cell cluster fits and b is excluded entirely.
	g := NewInputField()
	g = g.WithWidth(2)
	g = g.WithValue("❤️b").WithCaretPos(0) // before ❤️
	vis := g.buildVisibleText()
	if got := string(vis); got != "❤️" {
		t.Fatalf("visible=%q, want %q (b must be excluded, ❤️ kept whole)", got, "❤️")
	}
	if w := runesWidth(vis); w != 2 {
		t.Fatalf("visible width=%d, want 2", w)
	}

	// 2. A wide cluster at the caret must be kept fully visible: caret
	// before ❤️ scrolls so the whole 2-cell cluster fits.
	g = NewInputField()
	g = g.WithWidth(2)
	g = g.WithValue("a❤️b").WithCaretPos(1) // before ❤️
	vis = g.buildVisibleText()
	if got := string(vis); got != "❤️" {
		t.Fatalf("visible=%q, want %q (❤️ at caret must be fully visible)", got, "❤️")
	}
	if cell := g.CaretCell(); cell != 0 {
		t.Fatalf("CaretCell=%d, want 0 (caret before ❤️)", cell)
	}

	// 3. With a 1-cell cluster at the caret the view may keep the caret at
	// rel = width-1, so content before it stays visible (no over-scroll).
	g = NewInputField()
	g = g.WithWidth(3)
	g = g.WithValue("a❤️b").WithCaretPos(1) // before ❤️
	g = g.WithCaretPos(3)                   // after ❤️, before b (in-window move)
	vis = g.buildVisibleText()
	if got := string(vis); got != "❤️b" {
		t.Fatalf("visible=%q, want %q (caret at rel 2, ❤️ still visible)", got, "❤️b")
	}
	if cell := g.CaretCell(); cell != 2 {
		t.Fatalf("CaretCell=%d, want 2", cell)
	}

	// 4. ZWJ family emoji is one 2-cell cluster. The 4-cell field holds the
	// emoji, the x and the caret's own cell; at 3 cells the line fills the
	// field and the window shows only the suffix that leaves the caret a cell.
	g = NewInputField()
	g = g.WithWidth(4)
	g = g.WithValue("👨‍👩‍👧‍👦x").CaretEnd()
	vis = g.buildVisibleText()
	if got := string(vis); got != "👨‍👩‍👧‍👦x" {
		t.Fatalf("visible=%q, want the family emoji plus x (both fit in 3 cells, with a 4th for the caret)", got)
	}
	if w := runesWidth(vis); w != 3 {
		t.Fatalf("visible width=%d, want 3", w)
	}
	g = g.WithWidth(3)
	vis = g.buildVisibleText()
	if got := string(vis); got != "x" {
		t.Fatalf("visible=%q, want %q: a line exactly as wide as the field leaves the caret its own cell", got, "x")
	}
	if cell := g.CaretCell(); cell != 1 {
		t.Fatalf("CaretCell=%d, want 1 (right of the last visible character)", cell)
	}

	// 5. e + combining acute is one 1-cell cluster; a 3-cell field also holds
	// the x and the caret's own cell, a 2-cell one scrolls.
	g = NewInputField()
	g = g.WithWidth(3)
	g = g.WithValue("e\u0301x").CaretEnd()
	vis = g.buildVisibleText()
	if w := runesWidth(vis); w != 2 {
		t.Fatalf("visible %q width=%d, want 2 (e\u0301 is one 1-cell cluster)", string(vis), w)
	}
	g = g.WithWidth(2)
	vis = g.buildVisibleText()
	if w := runesWidth(vis); w != 1 {
		t.Fatalf("visible %q width=%d, want 1: a full-width line leaves the caret a cell", string(vis), w)
	}
	if cell := g.CaretCell(); cell != 1 {
		t.Fatalf("CaretCell=%d, want 1 (right of the last visible character)", cell)
	}

	// 6. Placeholder truncation must not split a cluster either.
	trunc := truncatePlaceholder("❤️你好", 2)
	if got := runesWidth([]rune(trunc)); got != 2 {
		t.Fatalf("truncated placeholder %q width=%d, want 2", trunc, got)
	}
}

// TestInputFieldGraphemeWidths verifies the grapheme-aware width model for
// multi-rune clusters. Clusters and cell counts both come from cellwidth.go's
// table — the one the rest of the adapter measures and cuts with — so an
// emoji cluster and a combining sequence are measured as one unit.
// A few edge characters (Devanagari vowel signs, keycaps) are counted
// differently by other width libraries; the values below pin this build's
// answer, not a universal one. Changing them is a change of table.
func TestInputFieldGraphemeWidths(t *testing.T) {
	cases := []struct {
		s    string
		want int // cluster width in cells (cellwidth.go's table)
	}{
		{"👧\U0001F3FB", 2},            // skin tone
		{"\u05D1\u0591", 1},           // Hebrew cantillation
		{"a\u2060b", 2},               // word joiner
		{"\u1100\u1161", 2},           // Hangul Jamo
		{"❤️", 2},                     // VS16 emoji
		{"👨\u200d👩\u200d👧\u200d👦", 2}, // ZWJ family
		{"e\u0301", 1},                // combining acute
		{"\u0915\u093F", 1},           // Devanagari Mc: this table counts the matra zero-width
		{"1\uFE0F\u20E3", 2},          // keycap: emoji presentation, two cells
		{"a你", 3},                     // plain text
	}
	for _, c := range cases {
		if got := runesWidth([]rune(c.s)); got != c.want {
			t.Errorf("runesWidth(%q)=%d, want %d (cellwidth.go cluster width)", c.s, got, c.want)
		}
	}
}

// TestInputFieldIgnoresEscapeKeys pins the half of the contract the field owns:
// a key that is not text inserts nothing, so an ESC that reaches the prompt is
// invisible rather than stored.
//
// It is worth pinning because it is easy to read the reported garbage the other
// way: that the ESC *is* in the value and merely not drawn. It cannot be — the
// field inserts only a single printable rune (handleInsertion → printableRune),
// and the two block paths filter control characters out (blockText). Whatever a
// terminal's reply did, the prompt's content is only ever what was inserted into
// it as text, so a frame's worth of `;` and digits was typed, not hidden.
func TestInputFieldIgnoresEscapeKeys(t *testing.T) {
	tests := []struct {
		name string
		key  keys.Key
	}{
		{"escape", keys.Key{Code: keys.KeyEscape}},
		{"raw ESC code", keys.Key{Code: 0x1b}},
		{"up", keys.Key{Code: keys.KeyUp}},
		{"f1", keys.Key{Code: keys.KeyF1}},
		{"alt chord", keys.Key{Code: 'a', Mod: keys.ModAlt}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := NewInputField().WithWidth(40)
			after, _ := f.Update(elm.KeyPressMsg(tt.key))
			if got := after.Value(); got != "" {
				t.Errorf("key %q inserted %q into the prompt; only printable text may be inserted",
					elm.KeyPressMsg(tt.key).String(), got)
			}
		})
	}

	// The control: a printable key still inserts, so the test above cannot pass
	// by the field ignoring everything.
	f := NewInputField().WithWidth(40)
	after, _ := f.Update(elm.KeyPressMsg{Code: 'a'})
	if after.Value() != "a" {
		t.Errorf("printable key inserted %q, want %q", after.Value(), "a")
	}
}
