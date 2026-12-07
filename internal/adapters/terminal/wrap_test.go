package terminal

import (
	"strings"
	"testing"
)

func TestWrapVisualLines(t *testing.T) {
	tests := []struct {
		name    string
		content string
		width   int
		wantMin int // minimum expected rows
	}{
		{"empty", "", 80, 1},
		{"short", "Hello", 80, 1},
		{"exact width", strings.Repeat("a", 80), 80, 1},
		{"over width", strings.Repeat("a", 81), 80, 2},
		{"with newlines", "Hello\nWorld", 80, 2},
		{"long with newlines", strings.Repeat("a", 81) + "\n" + strings.Repeat("b", 81), 80, 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := wrapVisualLines(tt.content, tt.width)
			if len(lines) < tt.wantMin {
				t.Errorf("wrapVisualLines() returned %d rows, want at least %d", len(lines), tt.wantMin)
			}
		})
	}
}

// TestWrapLabelsTrailingEmpty verifies a trailing empty label does not
// drop the last non-empty line (the flush must run after the loop, not on
// the last-iteration check).
func TestWrapLabelsTrailingEmpty(t *testing.T) {
	labels := []string{"a.pdf", "b.png", ""}
	got := wrapLabels(labels, 20, NewStyle())
	lines := strings.Split(got, "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 line, got %d: %q", len(lines), got)
	}
	if !strings.Contains(got, "a.pdf") || !strings.Contains(got, "b.png") {
		t.Errorf("expected both labels on the line, got %q", got)
	}

	// All-empty input still yields nothing.
	if got := wrapLabels([]string{"", ""}, 20, NewStyle()); got != "" {
		t.Errorf("all-empty labels = %q, want empty", got)
	}
}

func TestTruncateWithSuffix(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		maxWidth int
		want     string
	}{
		// Zero and negative width
		{"zero width", "hello", 0, ""},
		{"negative width", "hello", -1, ""},

		// Content fits without truncation
		{"fits exactly", "abc", 3, "abc"},
		{"fits with room", "a", 5, "a"},
		{"empty content", "", 5, ""},

		// maxWidth = 1
		{"single char fits", "a", 1, "a"},
		{"single char truncated", "ab", 1, "\u2026"},
		{"single char truncated long", "abcdef", 1, "\u2026"},

		// Normal truncation with …
		{"truncate short", "abcd", 3, "ab\u2026"},
		{"truncate longer", "hello world", 5, "hell\u2026"},
		{"truncate exactly at boundary", "abcdef", 5, "abcd\u2026"},

		// Exact boundary behavior
		{"exact fit no truncation", "hello", 5, "hello"},
		{"one over", "hello!", 5, "hell\u2026"},

		// A tab is spent before the cut: this is a chrome row, where a raw tab
		// would leave the cells it crosses unpainted (see the function's doc).
		{"tab spent, fits", "a\tb", 20, "a       b"},
		{"tab spent, then cut", "a\tb", 4, "a  \u2026"},
		{"tab is not counted as nothing", "\tx", 9, "        x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncateWithSuffix(tt.content, tt.maxWidth)
			if got != tt.want {
				t.Errorf("truncateWithSuffix(%q, %d) = %q, want %q", tt.content, tt.maxWidth, got, tt.want)
			}
		})
	}
}

// TestStatusBarTruncatedEllipsisStyled locks the status bar's styling
// contract at the rendering level: a "…" inserted by truncation is
// always inside a styled run — never a bare ellipsis in the terminal
// default color. The status bar stores PLAIN text and styles each
// segment at render time, so the ellipsis color falls out of the render
// pipeline. This covers the cases that used to fail with raw ANSI
// handling: a segment cut mid-text, and truncation landing on either
// side of the " | " separator.
func TestStatusBarTruncatedEllipsisStyled(t *testing.T) {
	styles := DefaultStyles()
	segStyle := styles.Status.Foreground(styles.ColorMuted)
	// SGR open prefix of the segment style, e.g. "\x1b[38;2;108;112;134m".
	segSig := segStyle.Render("X")
	if i := strings.Index(segSig, "X"); i > 0 {
		segSig = segSig[:i]
	}

	// The two inputs below are the shape updateStatus produces: a context
	// segment on the left, and the model group — the model name with the
	// reasoning level fused to it (statusRightSegment) — on the right.
	const leftSeg, modelGroup = "12.3K/128K", "gpt-4o | R0"

	newTerm := func(width int, status, right string) Terminal {
		m := newTerminalForUpdateStatusTest(NewTerminalOutput(styles))
		m.screenWidth = width
		m.statusLeft = status
		m.statusRight = right
		m.inProgress = true
		return m
	}

	// ellipsisStyled reports whether a "…" in the rendered bar sits
	// inside a segStyle run: a segSig open before it with no reset in
	// between (a bare ellipsis has no open, or is preceded by a reset).
	ellipsisStyled := func(rendered string) bool {
		i := strings.Index(rendered, "\u2026")
		if i < 0 {
			return true // no ellipsis — nothing to check
		}
		head := rendered[:i]
		open := strings.LastIndex(head, segSig)
		if open < 0 {
			return false
		}
		return !strings.Contains(head[open+len(segSig):], "\x1b[m")
	}

	// Group merged into the left (gap ≤ 3) and the truncation landing
	// inside it: "…" must be muted, not bare. W=21 → "… | gpt-4…".
	m := newTerm(21, leftSeg, modelGroup)
	if rendered := m.renderStatusBar(); !ellipsisStyled(rendered) {
		t.Errorf("segment truncated mid-text: ellipsis not in segment style, got %q", rendered)
	}

	// Truncation landing just left of the " | " separator (the space
	// before it survives, the separator does not). W=14 → "…/128K …".
	m = newTerm(14, leftSeg, modelGroup)
	if rendered := m.renderStatusBar(); !ellipsisStyled(rendered) {
		t.Errorf("truncation left of separator: ellipsis not in segment style, got %q", rendered)
	}

	// Truncation landing just right of the " | " separator (the space
	// after it is the cell cut). W=15 → "…/128K |…".
	m = newTerm(15, leftSeg, modelGroup)
	if rendered := m.renderStatusBar(); !ellipsisStyled(rendered) {
		t.Errorf("truncation right of separator: ellipsis not in segment style, got %q", rendered)
	}

	// Sweep: no width may produce a bare (unstyled) ellipsis.
	for _, width := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10} {
		m = newTerm(width, leftSeg, modelGroup)
		if rendered := m.renderStatusBar(); !ellipsisStyled(rendered) {
			t.Errorf("width %d: bare ellipsis without segment style: %q", width, rendered)
		}
	}
}

// TestStatusBarModelSeparatorGap locks the single-threshold placement
// rule between the left segments and the model group (the active model
// name with the reasoning level fused to it — the shape updateStatus
// produces):
//
//   - ample space (gap > 3) → the group floats right-aligned after blank
//     padding, flush right
//   - tight space (gap ≤ 3) → no right-aligned element: the group
//     merges into the left segments (joined by " | "), truncated
//     together — a squeezed right-aligned group or a 1-3 cell gap never
//     renders
//
// In the merged branch the level, riding at the group's tail, is what
// truncation reaches first; the model name is what it costs next.
func TestStatusBarModelSeparatorGap(t *testing.T) {
	m := newTerminalForUpdateStatusTest(NewTerminalOutput(DefaultStyles()))
	m.statusLeft = "12.3K/128K"   // indicator + space + left = 12 cols
	m.statusRight = "gpt-4o | R0" // the group = 11 cols
	m.inProgress = false

	render := func(width int) string {
		m.screenWidth = width
		return stripANSI(m.renderStatusBar())
	}

	// Ample space (W=27, gap 4): the group floats, blank padding.
	if got := render(27); got != "⠿ 12.3K/128K    gpt-4o | R0" {
		t.Errorf("gap>3: got %q, want %q", got, "⠿ 12.3K/128K    gpt-4o | R0")
	}

	// Gap exactly 3 (W=26): merges into the left — reads like another
	// segment, group stays flush right.
	if got := render(26); got != "⠿ 12.3K/128K | gpt-4o | R0" {
		t.Errorf("gap==3: got %q, want %q", got, "⠿ 12.3K/128K | gpt-4o | R0")
	}

	// Tight space (W=24, gap 1): merged; the level's cells go first, the
	// model name is still whole.
	if got := render(24); got != "⠿ 12.3K/128K | gpt-4o |…" {
		t.Errorf("gap<3 with full level: got %q, want %q", got, "⠿ 12.3K/128K | gpt-4o |…")
	}

	// Tighter (W=21): the truncation reaches the model name.
	if got := render(21); got != "⠿ 12.3K/128K | gpt-4…" {
		t.Errorf("gap<3 with truncated model: got %q, want %q", got, "⠿ 12.3K/128K | gpt-4…")
	}

	// No room even merged (W=14): the left segment is truncated, the
	// group is cut away and "…" marks the truncation.
	if got := render(14); got != "⠿ 12.3K/128K …" {
		t.Errorf("no room for the group: got %q, want %q", got, "⠿ 12.3K/128K …")
	}
}

// TestStatusBarCountEchoInBothPlacements pins the count echo in the one place it
// used to vanish: the row's other placement. The bar draws the right group two
// ways (see TestStatusBarModelSeparatorGap), and the merged one used to build the
// row from the bare indicator — so on a bar busy enough to merge, the digits the
// user just typed were drawn nowhere, while the layout had already paid their
// cells. The sweep is the assertion that matters: whatever the bar is asked to
// show, if the echo fits behind the indicator it is drawn, and the row never
// grows past its width.
func TestStatusBarCountEchoInBothPlacements(t *testing.T) {
	m := newTerminalForUpdateStatusTest(NewTerminalOutput(DefaultStyles()))
	m.statusLeft = "12.3K/128K"
	m.statusRight = "gpt-4o | R0"
	m.inProgress = false
	m.display = m.display.pushCount(1).pushCount(2) // "12x"

	render := func(width int) string {
		m.screenWidth = width
		return stripANSI(m.renderStatusBar())
	}

	// Ample space: the echo rides the prefix, the group still floats right.
	if got, want := render(31), "⠿ 12x 12.3K/128K    gpt-4o | R0"; got != want {
		t.Errorf("gap>3: got %q, want %q", got, want)
	}

	// Merged (gap ≤ 3): the echo is still there, and what it costs the row comes
	// off the merged tail — the level first, then the model name.
	if got, want := render(26), "⠿ 12x 12.3K/128K | gpt-4o…"; got != want {
		t.Errorf("gap≤3: got %q, want %q", got, want)
	}

	// Sweep: both placements, every width, every count width. The echo is drawn
	// whenever the row is wide enough for the indicator, a space and the echo —
	// which is the only case it may disappear (and the row is never over budget).
	for _, count := range []int{0, 7, 12, 999999} {
		echo := countText(count)
		m.display = m.display.ClearCount()
		for _, d := range strings.TrimSuffix(echo, "x") {
			m.display = m.display.pushCount(int(d - '0'))
		}
		if got := m.display.PendingCount(); got != count {
			t.Fatalf("fixture armed %d, want %d", got, count)
		}
		for width := 1; width <= 60; width++ {
			got := render(width)
			if n := hostMaxCells(got); n > width {
				t.Fatalf("count=%d width=%d: row is %d cells: %q", count, width, n, got)
			}
			fits := echo != "" && width-hostMaxCells(statusIdleGlyph)-1 >= hostMaxCells(echo)
			if fits && !strings.HasPrefix(got, statusIdleGlyph+" "+echo) {
				t.Errorf("count=%d width=%d: echo dropped from a row with room for it: %q",
					count, width, got)
			}
		}
	}
}

// TestStatusBarTruncatedSeparatorStyled covers the "|…" case: when
// truncation replaces the space after a "|" with "…", the "|" must still be
// rendered in the bar's one style (muted) — a " | "-based split would miss
// the separator and leave it bare. Segments and separators share that style,
// so the bar is a single color.
func TestStatusBarTruncatedSeparatorStyled(t *testing.T) {
	styles := DefaultStyles()
	sepSig := styles.Status.Foreground(styles.ColorMuted).Render("X")
	if i := strings.Index(sepSig, "X"); i > 0 {
		sepSig = sepSig[:i] // muted SGR open prefix
	}

	m := newTerminalForUpdateStatusTest(NewTerminalOutput(styles))
	m.statusLeft = "12.3K/128K"
	m.statusRight = "gpt-4o | R0"
	m.inProgress = false
	m.screenWidth = 15 // budget 13 → head "12.3K/128K |" + "…": the space after "|" is the cell cut

	rendered := m.renderStatusBar()
	if !strings.Contains(rendered, sepSig+"|") {
		t.Errorf("'|' before '…' not rendered in the bar style: %q", rendered)
	}
	if got := stripANSI(rendered); got != "⠿ 12.3K/128K |…" {
		t.Errorf("text = %q, want %q", got, "⠿ 12.3K/128K |…")
	}
}

func TestIncrementalWrapVisual(t *testing.T) {
	width := 80

	lines := wrapVisualLines("Hello", width)
	if len(lines) != 1 {
		t.Errorf("Expected 1 row, got %d", len(lines))
	}

	lines = appendDeltaToVisualLines(lines, " world", width)
	if len(lines) != 1 {
		t.Errorf("Expected 1 row, got %d", len(lines))
	}

	lines = appendDeltaToVisualLines(lines, "\nNew line", width)
	if len(lines) != 2 {
		t.Errorf("Expected 2 rows, got %d", len(lines))
	}
}

// The incremental-vs-full equivalence property is covered exhaustively (tabs,
// CRLF, CJK, long tokens, ...) by TestIncrementalMatchesFullRewrap in
// softwrap_incremental_test.go; the line-array variant that used to live here
// was removed with the wrapLines/appendDeltaToLines API it exercised.

func TestWindowRenderCaching(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())

	wb.AppendOrUpdate("assistant", "test", "Hello world")
	w := wb.WindowAt(0)

	// First render - should populate cache
	styles := DefaultStyles()

	_ = w.Render(80, false, styles, false)

	// Cache should be valid
	if !w.cache.valid {
		t.Error("expected cache to be valid after render")
	}

	// Render again - should use cache
	rendered1 := w.Render(80, false, styles, false)
	rendered2 := w.Render(80, false, styles, false)

	if rendered1 != rendered2 {
		t.Error("expected same result from cached render")
	}
}

func TestWindowRenderCacheInvalidation(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())

	wb.AppendOrUpdate("assistant", "test", "Hello")
	w := wb.WindowAt(0)

	styles := DefaultStyles()

	_ = w.Render(80, false, styles, false)

	// Cache should be valid
	if !w.cache.valid {
		t.Error("expected cache to be valid after render")
	}

	w.AppendContent(" world")

	// Content should include both parts — AppendFromFrame accumulates deltas
	if !strings.Contains(w.RawContent(), "Hello world") {
		t.Errorf("expected 'Hello world' in content, got %q", w.RawContent())
	}

	// Render again — should use cached output, not re-wrap from scratch
	rendered := w.Render(80, false, styles, false)

	// Render should contain the styled content
	if !strings.Contains(rendered, "Hello") {
		t.Error("expected 'Hello' in rendered output")
	}
	if !strings.Contains(rendered, "world") {
		t.Error("expected 'world' in rendered output")
	}
}

func BenchmarkFullWrap(b *testing.B) {
	content := strings.Repeat("This is a test sentence for wrapping. ", 100)
	width := 80

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = wrapVisualLines(content, width)
	}
}

// BenchmarkExpandTabs measures what unfolding a tab costs, because the two paths
// through it are different code: a line with no tab returns where it is, and a line
// with one is walked cluster by cluster so the column can advance by cells rather
// than by runes (tool_render.go → expandTabsFrom). Transcript prose is the first
// case and a code block is the second; the number is a measurement, not a gate —
// docs/internal/virtual-rendering-performance.md records what the frame costs.
func BenchmarkExpandTabs(b *testing.B) {
	prose := strings.Repeat("This is a test sentence for wrapping. ", 100)
	code := strings.Repeat("func f() {\n\tif x {\n\t\treturn\n\t}\n}\n", 40)

	b.Run("no tab", func(b *testing.B) {
		b.SetBytes(int64(len(prose)))
		for i := 0; i < b.N; i++ {
			_ = expandTabs(prose)
		}
	})
	b.Run("code block", func(b *testing.B) {
		b.SetBytes(int64(len(code)))
		for i := 0; i < b.N; i++ {
			_ = expandTabs(code)
		}
	})
}

func BenchmarkIncrementalWrap(b *testing.B) {
	baseContent := strings.Repeat("This is a test sentence for wrapping. ", 99)
	delta := "This is a test sentence for wrapping. "
	width := 80

	lines := wrapVisualLines(baseContent, width)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lines = appendDeltaToVisualLines(lines, delta, width)
	}
}
