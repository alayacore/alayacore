package terminal

// Tests for the cursor highlight and, with it, the styles a window's row is
// assembled from.
//
// At rest the row's text — the label and the arrival timestamp — is painted with
// lineStyleForTag's style (bold, one color). The fold marker in front of it is a
// mark about the row rather than a name, so it takes the chrome register — the
// dim color, bold (chromeStyle) — in every window type and stays there while the
// cursor is on the row: the gutter never takes a tag's color (the error color on
// a ERROR row included) and never takes the accent. The cursor register
// is the same object with the label (and error) colors swapped for the accent
// color and underlined (Styles.Selected()).
//
// What the highlight must NOT touch: the fold marker, the pinned row's
// ` | ` and the pinned row's count (structure and measurement, the chrome
// register in both registers — chromeStyle), the folded line's content summary
// (content, not chrome), anything below row 0, and a tool window's name — which
// is the row's payload and takes toolNameStyle in both fold states, the
// invariant TestToolNameIsIdenticalFoldedAndUnfolded pins.

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/protocol"
)

// lineStyle is the style a window line's TEXT is drawn in for the styles
// given, derived the way the renderer derives it (a non-user, non-error
// window: the label color, bold). The expectations below build rows out of
// this one object for the label and the timestamp, and out of chromeLine for
// the fold marker.
func lineStyle(styles *Styles) Style { return styles.Label.Bold(true) }

// chromeLine is the style a window's structural marks — the fold marker, the
// pinned row's ` | ` and its count — are drawn in: the dim color, bold
// (chromeStyle). The same object on every window type and in both registers.
func chromeLine(styles *Styles) Style { return styles.Status.Bold(true) }

// cursorLineStyle is the same style in the cursor's register.
func cursorLineStyle(styles *Styles) Style { return styles.Selected().Label.Bold(true) }

// toolRow returns the transcript row belonging to the tool window (the one
// carrying "TOOL CALL"), whatever its index — the window above it may be
// unfolded and push it down.
func toolRow(out string) string {
	for _, row := range strings.Split(out, "\n") {
		if strings.Contains(stripANSI(row), "TOOL CALL") {
			return row
		}
	}
	return ""
}

// TestWindowLineIsOneStyle: at rest the unfolded row's text — label,
// timestamp — is painted with a single style and the fold marker takes the dim
// register. Under the cursor the label and the timestamp take the register,
// while the marker stays dim, so the highlight starts at the text. The plain
// case builds the text fields from one style, so any glyph of them in a
// different color or weight fails there.
func TestWindowLineIsOneStyle(t *testing.T) {
	const width = 60
	styles := DefaultStyles()
	wb := NewWindowBuffer(width, styles)
	idx := wb.AppendOrUpdate(tagAssistantText, "at-1", "hello there")
	pinCreatedAt(wb)

	label, stamp := "ASSISTANT", pinnedTime.Format(timeStampLayout)
	gap := strings.Repeat(" ", width-foldedPrefixWidth-len(label)-timeStampWidth)

	rowWith := func(marker, text Style) string {
		return marker.Render(unfoldArrow) + " " + text.Render(label) + gap + text.Render(stamp)
	}
	line := lineStyle(styles)
	if got, want := firstRow(wb.GetAll(-1, false)), rowWith(chromeLine(styles), line); got != want {
		t.Errorf("plain window line:\n  got:  %q\n  want: %q", got, want)
	}
	if got, want := firstRow(wb.GetAll(idx, false)), rowWith(chromeLine(styles), cursorLineStyle(styles)); got != want {
		t.Errorf("cursor window line:\n  got:  %q\n  want: %q", got, want)
	}
}

// TestUserPromptFoldedLabelColumnIsPlain: a folded user row builds its label
// column the same way — the label in the row's register, the padding to the
// column outside it — so the cursor's underline marks "USER PROMPT" and stops,
// and the summary behind it keeps the muted style. The marker is dim.
func TestUserPromptFoldedLabelColumnIsPlain(t *testing.T) {
	const width = 60
	styles := DefaultStyles()
	wb := NewWindowBuffer(width, styles)
	idx := wb.AppendOrUpdate(tagUserText, "u-1", "what is lisp?")
	pinCreatedAt(wb)
	wb.ToggleFold(idx)

	// The marker takes the chrome register; the label takes the row's register.
	row := firstRow(wb.GetAll(idx, false))
	cursor := cursorLineStyle(styles)
	if want := chromeLine(styles).Render(foldArrow) + " " + columnLabel(cursor, "USER PROMPT"); !strings.HasPrefix(row, want) {
		t.Errorf("folded user row:\n  got:  %q\n  want prefix: %q", row, want)
	}
	if !strings.Contains(row, styles.System.Render("what is lisp?")) {
		t.Errorf("folded user row: the summary behind the label should stay muted: %q", row)
	}
}

// TestWindowLineFoldedIsOneStyle: at rest the folded row's label is painted
// with the line's style and the marker takes the chrome register; the content
// summary behind the label is the exception by design — it is content, and it
// keeps the muted color even under the cursor. Under the cursor the label takes
// the register and the marker stays dim.
func TestWindowLineFoldedIsOneStyle(t *testing.T) {
	const width = 60
	styles := DefaultStyles()
	wb := NewWindowBuffer(width, styles)
	idx := wb.AppendOrUpdate(tagAssistantText, "at-1", "hello there")
	pinCreatedAt(wb)
	wb.ToggleFold(idx)

	rowWith := func(marker, text Style) string {
		return marker.Render(foldArrow) + " " + columnLabel(text, "ASSISTANT") + styles.System.Render("hello there")
	}
	line := lineStyle(styles)
	if got, want := firstRow(wb.GetAll(-1, false)), rowWith(chromeLine(styles), line); got != want {
		t.Errorf("plain folded line:\n  got:  %q\n  want: %q", got, want)
	}
	if got, want := firstRow(wb.GetAll(idx, false)), rowWith(chromeLine(styles), cursorLineStyle(styles)); got != want {
		t.Errorf("cursor folded line:\n  got:  %q\n  want: %q", got, want)
	}
}

// TestCursorRegisterIsColorAndUnderline: the register is the accent color and the
// same fact for a terminal that cannot tell that color from the row's own — a
// monochrome theme, a remapped palette. Naming both here is what keeps the second
// half from being dropped as decoration.
func TestCursorRegisterIsColorAndUnderline(t *testing.T) {
	styles := DefaultStyles()
	want := lineStyle(styles).Foreground(styles.ColorAccent).Underline(true).Render("ASSISTANT")
	if got := cursorLineStyle(styles).Render("ASSISTANT"); got != want {
		t.Errorf("cursor register:\n  got:  %q\n  want: %q", got, want)
	}
}

// TestFocusedErrorRowKeepsTheErrorColor: the cursor's register underlines the
// label and the timestamp and recolors the label to the accent — except on a
// ERROR row, whose label is red because the row is an error. The error
// color says what the row is, the underline says where the cursor is, and the
// register erases neither: the red stays and the underline is the mark. The
// marker keeps the chrome register either way.
func TestFocusedErrorRowKeepsTheErrorColor(t *testing.T) {
	const width = 80
	styles := DefaultStyles()
	wb := NewWindowBuffer(width, styles)
	idx := wb.AppendOrUpdate(TagWindowSE, "se-1", "session failed")
	pinCreatedAt(wb)

	const label = "SYS ERROR"
	errorText := styles.Error.Bold(true)
	focused := errorText.Underline(true)
	accented := errorText.Foreground(styles.ColorAccent).Underline(true)

	check := func(state, row string, marker string) {
		t.Helper()
		if got, want := styleRun(row, label), focused.Render(label); got != want {
			t.Errorf("%s: the focused error label should keep the error color under the underline:\n"+
				"  got:  %q\n  want: %q", state, got, want)
		}
		if strings.Contains(row, accented.Render(label)) || strings.Contains(row, cursorLineStyle(styles).Render(label)) {
			t.Errorf("%s: the focused error label must not take the accent color: %q", state, row)
		}
		if !strings.HasPrefix(row, chromeLine(styles).Render(marker)+" ") {
			t.Errorf("%s: the marker keeps the chrome register: %q", state, row)
		}
	}

	// ERROR arrives folded; the folded row carries the label alone.
	if !wb.WindowAt(idx).Folded {
		t.Fatal("fixture: a system error window should arrive folded")
	}
	check("folded", firstRow(wb.GetAll(idx, false)), foldArrow)
	if plain := firstRow(wb.GetAll(-1, false)); !strings.Contains(plain, errorText.Render(label)) {
		t.Errorf("the plain error label should be the error color, unlined: %q", plain)
	}

	// Unfolded it also carries the timestamp, in the same register.
	wb.ToggleFold(idx)
	row := firstRow(wb.GetAll(idx, false))
	check("unfolded", row, unfoldArrow)
	stamp := pinnedTime.Format(timeStampLayout)
	if got, want := styleRun(row, stamp), focused.Render(stamp); got != want {
		t.Errorf("the focused error timestamp should take the same register:\n  got:  %q\n  want: %q", got, want)
	}
}

// TestOverlayTakesTheUnderlineWithTheColor: an overlay dims the accent to the dim
// color, which is how the highlight disappears while a modal owns the screen. The
// underline is not a color, so it has to be dropped on purpose — a mark that
// outlived the accent would put the cursor back in front of the modal.
func TestOverlayTakesTheUnderlineWithTheColor(t *testing.T) {
	const width = 60
	styles := DefaultStyles()
	wb := NewWindowBuffer(width, styles)
	idx := wb.AppendOrUpdate(tagAssistantText, "at-1", "hello there")
	pinCreatedAt(wb)

	if got, want := firstRow(wb.GetAll(idx, true)), firstRow(wb.GetAll(-1, true)); got != want {
		t.Errorf("the cursor row differs from the plain row under an overlay:\n  cursor: %q\n  plain:  %q", got, want)
	}
	if got, want := firstRow(wb.GetAll(idx, false)), firstRow(wb.GetAll(-1, false)); got == want {
		t.Error("the cursor row carries no mark at all, so the overlay case proves nothing")
	}
}

// columnLabel renders a folded row's label column the way the row now assembles
// it: the label text in its register, then the padding to the fixed column
// outside the styled run — which is what lets the cursor's underline stop at the
// text instead of ruling the column (renderFoldedLineWithEllipsis,
// foldedRow.style).
func columnLabel(st Style, label string) string {
	return st.Render(label) + strings.Repeat(" ", FoldedLabelWidth-cellwidth.Width(label))
}

// styleRun returns the escape-delimited run a plain token is painted with
// inside a rendered row — "\x1b[1;38;2;108;112;134mexecute_command\x1b[m" —
// or "" when the token is not there. Comparing runs is how the tests below
// ask "same style?" without naming the style: two rows that paint a token
// the same way have the same run.
func styleRun(row, token string) string {
	i := strings.Index(row, token)
	if i < 0 {
		return ""
	}
	start := strings.LastIndex(row[:i], "\x1b[")
	if start < 0 {
		return ""
	}
	end := strings.Index(row[i:], "\x1b[m")
	if end < 0 {
		return ""
	}
	return row[start : i+end+len("\x1b[m")]
}

// TestToolNameIsIdenticalFoldedAndUnfolded: a tool window's name is the one
// token on the row that is not the line's style, and it must be painted the
// same whichever way the window is folded.
//
// Folding a tool window is how a reader gets scaffolding out of the way; it
// must not repaint the token that says which tool ran. The name is not the
// line's style because it is the row's payload: the highlight covers the
// chrome that names the window (the label, the timestamp) and
// leaves the name and the arguments in the content color — see
// toolNameStyle.
//
// The four runs (plain/cursor × folded/unfolded) are compared against each
// other rather than against an expected style, so what is pinned is the
// property itself: folded == unfolded, in both registers. The two extra
// assertions keep that from passing vacuously — a row that highlights
// nothing, and a row that highlights everything, both satisfy "all four
// equal" — by requiring that the name does not carry the cursor's color and
// that the label beside it does.
func TestToolNameIsIdenticalFoldedAndUnfolded(t *testing.T) {
	const width, name = 80, "execute-command"
	styles := DefaultStyles()
	wb := NewWindowBuffer(width, styles)
	wb.AppendOrUpdate(tagAssistantText, "at-1", "x") // the tool row is not row 0
	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "t1",
		Name:   name,
		Input:  []byte(name + ": lscpu"),
	}, 0)
	pinCreatedAt(wb)
	ti, _ := wb.LookupID("t1")

	// A tool window arrives folded; unfold it halfway down.
	wb.HandleToolOutput("t1", "ok", false, 0)
	pinCreatedAt(wb)

	type rowCase struct {
		what   string
		row    string
		cursor bool
		folded bool
	}
	cases := []rowCase{
		{"folded, plain", toolRow(wb.GetAll(-1, false)), false, true},
		{"folded, cursor", toolRow(wb.GetAll(ti, false)), true, true},
	}
	wb.ToggleFold(ti)
	cases = append(cases,
		rowCase{"unfolded, plain", toolRow(wb.GetAll(-1, false)), false, false},
		rowCase{"unfolded, cursor", toolRow(wb.GetAll(ti, false)), true, false},
	)

	want := styleRun(cases[0].row, name)
	if want == "" {
		t.Fatalf("fixture: the folded row does not carry the tool name: %q", cases[0].row)
	}
	cursorName := cursorLineStyle(styles).Render(name)
	for _, tc := range cases {
		if got := styleRun(tc.row, name); got != want {
			t.Errorf("%s: the tool name is painted %q, want %q (the run the folded row uses)",
				tc.what, got, want)
		}
		if strings.Contains(tc.row, cursorName) {
			t.Errorf("%s: the name must not take the cursor's color — it is the row's payload, "+
				"not chrome: %q", tc.what, tc.row)
		}
		if tc.cursor && !strings.Contains(tc.row, cursorLineStyle(styles).Render("TOOL CALL")) {
			t.Errorf("%s: the label must still highlight when the cursor is here: %q", tc.what, tc.row)
		}
		if tc.folded && !strings.Contains(tc.row, styles.ToolContent.Render(" lscpu")) {
			t.Errorf("%s: arguments are content and keep the content color: %q", tc.what, tc.row)
		}
	}

	// The rest of the unfolded row is still one style: the timestamp beside
	// the name moves to the cursor register with the label.
	stamp := pinnedTime.Format(timeStampLayout)
	unfoldedCursor := cases[len(cases)-1]
	if got := styleRun(unfoldedCursor.row, stamp); got != cursorLineStyle(styles).Render(stamp) {
		t.Errorf("unfolded, cursor: the timestamp should take the line's cursor style:\n  got:  %q\n"+
			"  want: %q", got, cursorLineStyle(styles).Render(stamp))
	}
}

// TestWindowCursorHighlightBlockedIsDim: under an overlay every color the line
// draws with is the dim color — label and timestamp alike, and the marker,
// which is dim in every register anyway — so the highlight disappears while a
// modal owns the screen.
func TestWindowCursorHighlightBlockedIsDim(t *testing.T) {
	const width = 60
	styles := DefaultStyles()
	wb := NewWindowBuffer(width, styles)
	idx := wb.AppendOrUpdate(tagAssistantText, "at-1", "hello there")
	pinCreatedAt(wb)

	dimLine := styles.Dimmed().Label.Bold(true)
	label, stamp := "ASSISTANT", pinnedTime.Format(timeStampLayout)
	gap := strings.Repeat(" ", width-foldedPrefixWidth-len(label)-timeStampWidth)
	want := chromeLine(styles).Render(unfoldArrow) + " " + dimLine.Render(label) + gap + dimLine.Render(stamp)
	if got := firstRow(wb.GetAll(idx, true)); got != want {
		t.Errorf("blocked window line:\n  got:  %q\n  want: %q", got, want)
	}

	wb.ToggleFold(idx)
	wantFolded := chromeLine(styles).Render(foldArrow) + " " + columnLabel(dimLine, "ASSISTANT") +
		styles.System.Foreground(styles.ColorDim).Render("hello there")
	if got := firstRow(wb.GetAll(idx, true)); got != wantFolded {
		t.Errorf("blocked folded line:\n  got:  %q\n  want: %q", got, wantFolded)
	}
}

// TestWindowCursorHighlightInViewportFragments: the same two states through the
// viewport path (renderVirtual), which replaces row 0 per fragment rather
// than re-rendering the window. The highlight covers the row's text; the
// marker stays dim in both fold states.
func TestWindowCursorHighlightInViewportFragments(t *testing.T) {
	styles := DefaultStyles()
	wb := NewWindowBuffer(40, styles)
	idx := wb.AppendOrUpdate(tagAssistantText, "at-1", "hello there")
	pinCreatedAt(wb)
	wb.SetViewportPosition(0, 3)

	got := wb.GetAll(idx, false)
	if !strings.Contains(got, cursorLineStyle(styles).Render("ASSISTANT")) {
		t.Errorf("unfolded fragment should highlight the label: %q", got)
	}
	if !strings.Contains(got, chromeLine(styles).Render(unfoldArrow)) {
		t.Errorf("unfolded fragment should leave the marker in the chrome register: %q", got)
	}
	if strings.Contains(got, cursorLineStyle(styles).Render(unfoldArrow)) {
		t.Errorf("unfolded fragment must not paint the marker in the cursor's style: %q", got)
	}
	if plain := wb.GetAll(-1, false); strings.Contains(plain, cursorLineStyle(styles).Render("ASSISTANT")) {
		t.Errorf("a non-cursor fragment must not highlight anything: %q", plain)
	}

	wb.ToggleFold(idx)
	wb.SetViewportPosition(0, 2)
	got = wb.GetAll(idx, false)
	if !strings.Contains(got, columnLabel(cursorLineStyle(styles), "ASSISTANT")) {
		t.Errorf("folded fragment should highlight the label: %q", got)
	}
	if !strings.Contains(got, chromeLine(styles).Render(foldArrow)) {
		t.Errorf("folded fragment should leave the marker in the chrome register: %q", got)
	}
	if strings.Contains(got, cursorLineStyle(styles).Render(foldArrow)) {
		t.Errorf("folded fragment must not paint the marker in the cursor's style: %q", got)
	}
	// Scrolled into the window: nothing of row 0 is on screen, so there is
	// nothing to highlight.
	wb.SetViewportPosition(1, 1)
	got = wb.GetAll(idx, false)
	if strings.Contains(got, cursorLineStyle(styles).Render("ASSISTANT")) ||
		strings.Contains(got, cursorLineStyle(styles).Render(foldArrow)) {
		t.Errorf("off-screen row 0 must not be highlighted: %q", got)
	}
}

// TestWindowCursorHighlightFollowsContent: the highlighted row is memoized per
// render-cache generation, so it must be rebuilt when the content that
// feeds it changes (a longer summary, a tool status flip).
func TestWindowCursorHighlightFollowsContent(t *testing.T) {
	styles := DefaultStyles()
	wb := NewWindowBuffer(40, styles)
	// Reasoning windows start folded — no toggle needed.
	idx := wb.AppendOrUpdate(tagAssistantReasoning, "ar-1", "first")
	pinCreatedAt(wb)

	if got := wb.GetAll(idx, false); !strings.Contains(got, columnLabel(cursorLineStyle(styles), "REASONING")) {
		t.Fatalf("initial cursor render should highlight the label: %q", got)
	}

	// New content → the window is invalidated → the highlight is rebuilt
	// against it. AppendOrUpdate appends to the existing window, so the
	// summary now reads "firstsecond thought" (muted) under the still
	// highlighted label.
	wb.AppendOrUpdate(tagAssistantReasoning, "ar-1", "second thought")
	pinCreatedAt(wb)
	got := wb.GetAll(idx, false)
	if !strings.Contains(got, columnLabel(cursorLineStyle(styles), "REASONING")) {
		t.Errorf("highlight must survive a content change: %q", got)
	}
	if !strings.Contains(got, styles.System.Render("firstsecond thought")) {
		t.Errorf("summary should show the new content, muted: %q", got)
	}
}
