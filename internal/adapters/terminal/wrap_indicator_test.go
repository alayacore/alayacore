package terminal

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/protocol"
)

// familyEmoji is the ZWJ family sequence 👨‍👩‍👧‍👦 — a multi-codepoint
// grapheme cluster used to verify cellwidth.Take / cellwidth.Tail never split it
// mid-cluster. 7 codepoints (4 emoji + 3 ZWJ), 1 grapheme, 2 display cols.
const familyEmoji = "\U0001F468\u200D\U0001F469\u200D\U0001F467\u200D\U0001F466"

func TestFoldedToolLine(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())

	// Folded, this must be a single truncated line.
	longContent := strings.Repeat("This is a test sentence that will wrap. ", 12)
	wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "tool123", Name: "test_tool", Input: json.RawMessage(longContent)}, 0)

	// Folded by default — render the window
	rendered := wb.GetAll(-1, false)

	// Folded form: exactly one line, starting with the fold marker.
	renderedLines := strings.Split(rendered, "\n")
	if len(renderedLines) != 1 {
		t.Fatalf("Folded tool window should be a single line, got %d lines:\n%s", len(renderedLines), rendered)
	}
	plain := stripANSI(rendered)
	if !strings.HasPrefix(plain, foldArrow) {
		t.Errorf("Folded line should start with the fold marker, got %q", plain)
	}
	if !strings.Contains(plain, "TOOL CALL") || !strings.Contains(plain, "test_tool") {
		t.Errorf("Folded line should contain TOOL CALL + tool name, got %q", plain)
	}
	// Long content is truncated to a single line.
	if strings.Contains(plain, "\n") {
		t.Error("Folded line must not contain newlines")
	}
}

func TestFoldedToolTruncatesToWidth(t *testing.T) {
	wb := NewWindowBuffer(30, DefaultStyles())

	longContent := strings.Repeat("This is a very long tool argument that will definitely overflow. ", 8)
	wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "tool123", Name: "test_tool", Input: json.RawMessage(longContent)}, 0)

	rendered := wb.GetAll(-1, false)
	plain := stripANSI(rendered)

	// The folded line must fit the terminal width (30) — otherwise the
	// terminal soft-wraps it and the 1-line invariant breaks.
	if w := displayWidth(plain); w > 30 {
		t.Errorf("Folded line width = %d, want <= 30: %q", w, plain)
	}
	// Truncation should leave an ellipsis.
	if !strings.Contains(plain, "…") {
		t.Errorf("Folded line should be truncated with ellipsis, got %q", plain)
	}
}

func TestFoldedDiffLine(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())

	var content strings.Builder
	content.WriteString("edit: test.txt\n")
	for i := 0; i < 20; i++ {
		content.WriteString("- old line ")
		content.WriteString(string(rune('0' + i%10)))
		content.WriteString("\n+ new line ")
		content.WriteString(string(rune('0' + i%10)))
		content.WriteString("\n")
	}
	wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "diff123", Name: "edit", Input: json.RawMessage(content.String())}, 0)

	// Folded by default — render
	rendered := wb.GetAll(-1, false)

	// Single line, no borders, no fold indicator row.
	renderedLines := strings.Split(rendered, "\n")
	if len(renderedLines) != 1 {
		t.Errorf("Folded diff should fold to a single line, got %d lines:\n%s", len(renderedLines), rendered)
	}
	if !strings.HasPrefix(stripANSI(rendered), foldArrow) {
		t.Error("Folded line must not contain box borders")
	}
	if !strings.Contains(stripANSI(rendered), "TOOL CALL") || !strings.Contains(stripANSI(rendered), "edit") {
		t.Errorf("Folded diff should show TOOL CALL + tool name, got %q", stripANSI(rendered))
	}
}

func TestUnfoldedWindowHasHeaderAndBox(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())

	// Assistant window (unfolded by default)
	wb.AppendOrUpdate("AT", "assistant-1", "All edits are in place.")
	pinCreatedAt(wb)

	rendered := wb.GetAll(-1, false)
	lines := strings.Split(rendered, "\n")

	// Line 0: the window's own line (marker + label + timestamp); then the
	// content. No closing line — the next window's own line ends this one.
	if len(lines) != 2 {
		t.Fatalf("Unfolded window should be 2 lines (window line + content), got %d:\n%s", len(lines), rendered)
	}
	ownLine := stripANSI(lines[0])
	if !strings.HasPrefix(ownLine, "- ASSISTANT") {
		t.Errorf("Window line should carry the ASSISTANT label, got %q", ownLine)
	}
	if w := cellwidth.Width(ownLine); w != 80 {
		t.Errorf("Window line width = %d, want 80 (timestamp right-aligned): %q", w, ownLine)
	}
	if !strings.Contains(lines[1], "All edits are in place.") {
		t.Errorf("Content missing: %q", lines[1])
	}
}

func TestFoldedSystemWindowLabels(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())

	// System notify (SN) — folded by default, shows SYS NOTICE label.
	wb.AppendOrUpdate("SN", "sys-1", "nothing to cancel")
	rendered := wb.GetAll(-1, false)
	plain := stripANSI(rendered)
	if !strings.HasPrefix(plain, foldArrow+" SYS NOTICE") {
		t.Errorf("System notify window should start with the fold marker + 'SYS NOTICE', got %q", plain)
	}
	if !strings.Contains(plain, "nothing to cancel") {
		t.Errorf("System notify window should show content after label, got %q", plain)
	}

	// System error (SE) — folded by default, shows SYS ERROR label.
	wb.AppendOrUpdate("SE", "sys-2", "something failed")
	rendered = wb.GetAll(-1, false)
	lines := strings.Split(rendered, "\n")
	plain = stripANSI(lines[len(lines)-1])
	if !strings.HasPrefix(plain, foldArrow+" SYS ERROR") {
		t.Errorf("System error window should start with the fold marker + 'SYS ERROR', got %q", plain)
	}
	if !strings.Contains(plain, "something failed") {
		t.Errorf("System error window should show content after label, got %q", plain)
	}
}

func TestUnfoldedSystemWindowHeaderLabels(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())

	// Unfold both system windows: the labeled top rules must show SYS NOTICE
	// / SYS ERROR.
	wb.AppendOrUpdate("SN", "sys-1", "nothing to cancel")
	wb.AppendOrUpdate("SE", "sys-2", "something failed")
	wb.ToggleFold(0)
	wb.ToggleFold(1)

	rendered := wb.GetAll(-1, false)
	lines := strings.Split(rendered, "\n")

	if !strings.HasPrefix(stripANSI(lines[0]), "- SYS NOTICE") {
		t.Errorf("Unfolded notify window line should carry 'SYS NOTICE', got %q", stripANSI(lines[0]))
	}
	// SE window: window line + content = 2 lines, so its own line is at
	// index 2.
	if !strings.HasPrefix(stripANSI(lines[2]), "- SYS ERROR") {
		t.Errorf("Unfolded error window line should carry 'SYS ERROR', got %q", stripANSI(lines[2]))
	}
}

func TestFoldedLabelColors(t *testing.T) {
	styles := DefaultStyles()
	wb := NewWindowBuffer(80, styles)

	wb.AppendOrUpdate(tagAssistantReasoning, "reason-1", "thinking about the plan")
	wb.AppendOrUpdate(tagAssistantText, "assist-1", "all edits are in place")
	wb.AppendOrUpdate("SN", "sys-1", "nothing to cancel")
	wb.AppendOrUpdate("SE", "sys-2", "session failed")

	// Fold the assistant window so every window is a single folded line.
	wb.ToggleFold(1)

	rendered := wb.GetAll(-1, false)
	lines := strings.Split(rendered, "\n")

	// Labels other than SYS ERROR are bold + Styles.Label (muted by
	// default), and the content summary behind them is muted — a different
	// style on purpose, which is what lets the cursor highlight recolor
	// the label without touching the summary.
	labelBold := styles.Label.Bold(true)

	findLine := func(label string) string {
		for _, l := range lines {
			if strings.HasPrefix(stripANSI(l), foldArrow+" "+label) {
				return l
			}
		}
		t.Fatalf("no folded line for label %q in:\n%s", label, rendered)
		return ""
	}

	// REASONING: label plain bold (no italic, no color); content summary
	// muted (uniform with all folded window types).
	line := findLine("REASONING")
	if !strings.Contains(line, columnLabel(labelBold, "REASONING")) {
		t.Errorf("REASONING label should be plain bold (no color): %q", line)
	}
	if !strings.Contains(stripANSI(line), "thinking about the plan") {
		t.Errorf("REASONING content summary should be present: %q", line)
	}
	if !strings.Contains(line, styles.System.Render("thinking about the plan")) {
		t.Errorf("REASONING content summary should be muted: %q", line)
	}

	// ASSISTANT: label plain bold, content muted.
	line = findLine("ASSISTANT")
	if !strings.Contains(line, columnLabel(labelBold, "ASSISTANT")) {
		t.Errorf("ASSISTANT label should be plain bold (no color): %q", line)
	}
	if !strings.Contains(stripANSI(line), "all edits are in place") {
		t.Errorf("ASSISTANT content summary should be present: %q", line)
	}
	if !strings.Contains(line, styles.System.Render("all edits are in place")) {
		t.Errorf("ASSISTANT content summary should be muted: %q", line)
	}

	// SYS NOTICE: label keeps the label color (muted).
	line = findLine("SYS NOTICE")
	if !strings.Contains(line, columnLabel(labelBold, "SYS NOTICE")) {
		t.Errorf("SYS NOTICE label should keep the label (muted) color: %q", line)
	}
	if !strings.Contains(line, styles.System.Render("nothing to cancel")) {
		t.Errorf("SYS NOTICE content summary should be muted: %q", line)
	}

	// ERROR: label keeps its Error (red) color + bold (uniform with
	// every other label), content muted.
	line = findLine("SYS ERROR")
	if !strings.Contains(line, columnLabel(styles.Error.Bold(true), "SYS ERROR")) {
		t.Errorf("SYS ERROR label should keep the Error (red) color: %q", line)
	}
	if !strings.Contains(line, styles.System.Render("session failed")) {
		t.Errorf("SYS ERROR content summary should be muted: %q", line)
	}
}

func TestFoldedToolLabelColor(t *testing.T) {
	styles := DefaultStyles()
	wb := NewWindowBuffer(80, styles)

	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "tool123",
		Name:   "edit",
		Input:  json.RawMessage("edit: /tmp/style.css"),
	}, 0)

	rendered := wb.GetAll(-1, false)

	// "TOOL CALL" is plain bold (the label color), the status indicator
	// shares the label color so they read as a single colored unit, the
	// tool name is bold + muted (so it stands out from the arguments), and
	// the arguments after the name stay muted (no bold).
	//
	// The name's style is the SAME one the unfolded row uses, which in this
	// register is the same bytes as the label's — so the assertion below
	// cannot tell the two apart. What pins the name's style as its own is
	// TestToolNameIsIdenticalFoldedAndUnfolded, which compares the two fold
	// states under the cursor, where they differ.
	if !strings.Contains(rendered, styles.Label.Bold(true).Render("TOOL CALL")) {
		t.Errorf("TOOL CALL label should be plain bold (the label color): %q", rendered)
	}
	if !strings.Contains(rendered, styles.ToolContent.Bold(true).Render("edit")) {
		t.Errorf("tool name should be bold + muted: %q", rendered)
	}
	if !strings.Contains(rendered, styles.ToolContent.Render(" /tmp/style.css")) {
		t.Errorf("arguments (with leading space) should be muted (not bold): %q", rendered)
	}
}

func TestFoldedLabelsAligned(t *testing.T) {
	styles := DefaultStyles()
	wb := NewWindowBuffer(80, styles)

	wb.AppendOrUpdate(tagUserText, "u", "what is lisp?")
	wb.AppendOrUpdate(tagAssistantReasoning, "r", "The user is asking what is lisp")
	wb.AppendOrUpdate(tagAssistantText, "a", "Lisp is one of the oldest languages")
	wb.AppendOrUpdate("SN", "n", "nothing to cancel")
	wb.AppendOrUpdate("SE", "e", "session failed")
	wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "t", Name: "cat", Input: json.RawMessage("cat: /tmp/x")}, 5)

	// Fold the user and assistant windows (both start unfolded).
	wb.ToggleFold(0)
	wb.ToggleFold(2)

	rendered := wb.GetAll(-1, false)
	lines := strings.Split(rendered, "\n")

	// Every folded line: content must start at the same display column
	// (arrow + space + FoldedLabelWidth) — labels are left-justified to a
	// fixed column so USER/REASONING/ASSISTANT/… content aligns.
	wantCol := 2 + FoldedLabelWidth
	for _, l := range lines {
		plain := stripANSI(l)
		if !strings.HasPrefix(plain, foldArrow) {
			continue
		}
		if c := contentColumn(plain); c != wantCol {
			t.Errorf("folded line content column = %d, want %d: %q", c, wantCol, plain)
		}
	}
}

// contentColumn returns the display column where the visible content begins
// for a folded line: after the arrow (2 cols) and the fixed label column
// (FoldedLabelWidth). Labels longer than the column shift content right.
func contentColumn(plain string) int {
	col := 0
	limit := 2 + FoldedLabelWidth
	for _, r := range plain {
		w := cellwidth.Width(string(r))
		if col < limit {
			col += w
			continue
		}
		return col // first character beyond the label column
	}
	return col
}

func TestFoldedToolStatusIndicatorNoReplacementChar(t *testing.T) {
	// Regression: the status indicator (✓, spinner) is multi-byte UTF-8 —
	// byte-slicing it produced a broken first byte rendered as U+FFFD (�).
	styles := DefaultStyles()
	wb := NewWindowBuffer(80, styles)

	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "t1",
		Name:   "shell",
		Input:  json.RawMessage("shell: lscpu"),
	}, 1)
	wb.HandleToolOutput("t1", textRows("x86_64"), false, 1)

	// Folded (default for tools) — success shows the plain ✓.
	rendered := wb.GetAll(-1, false)
	plain := stripANSI(rendered)
	if strings.Contains(rendered, "\uFFFD") {
		t.Errorf("folded line contains replacement char: %q", rendered)
	}
	if !strings.Contains(plain, "TOOL CALL ✓") {
		t.Errorf("folded line should contain TOOL CALL + success check, got %q", plain)
	}
	// Content column must be exactly "arrow + space" + label column.
	if c := contentColumn(plain); c != 2+FoldedLabelWidth {
		t.Errorf("folded TOOL CALL content column = %d, want %d: %q", c, 2+FoldedLabelWidth, plain)
	}

	// Unfolded.
	wb.ToggleFold(0)
	rendered = wb.GetAll(-1, false)
	if strings.Contains(rendered, "\uFFFD") {
		t.Errorf("unfolded header contains replacement char: %q", rendered)
	}
	if !strings.Contains(stripANSI(rendered), "TOOL CALL ✓") {
		t.Errorf("unfolded header should contain TOOL CALL + success check, got %q", stripANSI(rendered))
	}
}

func TestTakeHeadAndTakeTailClusterAware(t *testing.T) {
	// cellwidth.Take and cellwidth.Tail must drop whole grapheme clusters rather
	// than splitting individual runes — multi-codepoint glyphs like ZWJ
	// emoji, combining marks, and variation selectors would render as
	// U+FFFD if cut mid-cluster.
	tests := []struct {
		name  string
		input string
		width int
		head  string
		tail  string
	}{
		{
			name:  "single-width ascii",
			input: "abcdefgh",
			width: 3,
			head:  "abc",
			tail:  "fgh",
		},
		{
			name:  "CJK: each char is 2 cols, never split mid-rune",
			input: "中文内容",
			width: 3,
			head:  "中", // "中"=2 cols fits, "中"+"文"=4 > 3 → drop "文"
			tail:  "容", // drop "文"+"中" → "容" (2 cols fits 3)
		},
		{
			name:  "CJK with too-narrow width: cluster dropped, not split",
			input: "中文",
			width: 1,
			head:  "", // neither CJK char fits in 1 col
			tail:  "",
		},
		{
			name:  "ZWJ family cluster: kept whole or dropped whole",
			input: "a" + familyEmoji + "b", // "a" + 👨‍👩‍👧‍👦 + "b" — 3 clusters: 1, 2, 1 cols
			width: 1,
			head:  "a", // family cluster is 2 cols, doesn't fit in 1 → dropped
			tail:  "b", // family cluster dropped
		},
		{
			name:  "ZWJ family cluster fits when width allows",
			input: "a" + familyEmoji + "b",
			width: 3,
			head:  "a" + familyEmoji, // 1+2=3 cols, "b" would be 4 → drop
			tail:  familyEmoji + "b", // 2+1=3 cols, "a" would be 4 → drop
		},
		{
			// The case the two width tables used to disagree on: a keycap
			// ("1" + U+FE0F + U+20E3) is 1 cell to uniseg and 2 to
			// displaywidth. Cutting on one table against a budget from the
			// other filled a 4-cell budget with 5 cells.
			name:  "keycap: cut and measured by the same table",
			input: "\u0031\uFE0F\u20E3 abcd",
			width: 4,
			head:  "1️⃣ a", // keycap(2) + " "(1) + "a"(1) = 4; "b" would be 5
			tail:  "abcd",  // 7 total; drop keycap(2) then " "(1) → exactly 4
		},
		{
			name:  "combining acute: e + combining mark kept together",
			input: "e\u0301o", // é (e + combining acute U+0301) then o
			width: 1,
			head:  "e\u0301", // é is 1 col (combining), fits; drop "o"
			tail:  "o",       // tail: "o" (1 col) fits, "é" would push to 2
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := cellwidth.Take(tt.input, tt.width)
			if h != tt.head {
				t.Errorf("cellwidth.Take(%q, %d) = %q, want %q", tt.input, tt.width, h, tt.head)
			}
			if w := cellwidth.Width(h); w > tt.width {
				t.Errorf("cellwidth.Take width = %d, want <= %d: %q", w, tt.width, h)
			}
			tl := cellwidth.Tail(tt.input, tt.width)
			if tl != tt.tail {
				t.Errorf("cellwidth.Tail(%q, %d) = %q, want %q", tt.input, tt.width, tl, tt.tail)
			}
			if w := cellwidth.Width(tl); w > tt.width {
				t.Errorf("cellwidth.Tail width = %d, want <= %d: %q", w, tt.width, tl)
			}
			// Critical: no replacement characters (U+FFFD) from cluster splits.
			if strings.Contains(h, "\uFFFD") {
				t.Errorf("cellwidth.Take produced replacement char (cluster split): %q", h)
			}
			if strings.Contains(tl, "\uFFFD") {
				t.Errorf("cellwidth.Tail produced replacement char (cluster split): %q", tl)
			}
		})
	}
}

func TestTailParts(t *testing.T) {
	// tailParts returns the tail portion (no leading "…") and a truncated
	// flag. Used by callers that want to style the marker themselves
	// (e.g. dim vs muted).
	tests := []struct {
		name      string
		content   string
		maxWidth  int
		wantTail  string
		wantTrunc bool
	}{
		{name: "fits entirely", content: "hello", maxWidth: 20, wantTail: "hello", wantTrunc: false},
		{name: "needs truncation", content: "aaaaaaaaaa bbbbbbbbbb cccccccccc", maxWidth: 15, wantTail: "bbbb cccccccccc", wantTrunc: true},
		{name: "zero width", content: "hello", maxWidth: 0, wantTail: "", wantTrunc: true},
		{name: "single column", content: "hello", maxWidth: 1, wantTail: "", wantTrunc: true},
		{name: "empty content is not a cut", content: "", maxWidth: 1, wantTail: "", wantTrunc: false},
		{name: "CJK multibyte safe", content: "中文内容测试尾部", maxWidth: 8, wantTail: "测试尾部", wantTrunc: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tail, trunc := tailParts(tt.content, tt.maxWidth)
			if tail != tt.wantTail {
				t.Errorf("tailParts(%q, %d) tail = %q, want %q", tt.content, tt.maxWidth, tail, tt.wantTail)
			}
			if trunc != tt.wantTrunc {
				t.Errorf("tailParts(%q, %d) truncated = %v, want %v", tt.content, tt.maxWidth, trunc, tt.wantTrunc)
			}
		})
	}
}

func TestHeadAndTailParts(t *testing.T) {
	// headAndTailParts returns head and tail separately plus a truncated
	// flag. When not truncated, head is the full content and tail is empty.
	tests := []struct {
		name      string
		content   string
		maxWidth  int
		wantHead  string
		wantTail  string
		wantTrunc bool
	}{
		{
			name:     "fits entirely",
			content:  "hello",
			maxWidth: 20,
			wantHead: "hello", wantTail: "", wantTrunc: false,
		},
		{
			name:     "needs head+tail",
			content:  "aaaaaaaaaa bbbbbbbbbb cccccccccc",
			maxWidth: 15,
			// headWidth = 6, tailWidth = 8
			wantHead: "aaaaaa", wantTail: "cccccccc", wantTrunc: true,
		},
		{
			// The marker's cell comes off the row first: one cell is the marker,
			// and the row still says the content was cut.
			name:     "one column: the marker is the row",
			content:  "hello",
			maxWidth: 1,
			wantHead: "", wantTail: "", wantTrunc: true,
		},
		{
			name:     "two columns: the marker and one head cell",
			content:  "hello",
			maxWidth: 2,
			wantHead: "h", wantTail: "", wantTrunc: true,
		},
		{
			name:     "zero width",
			content:  "hello",
			maxWidth: 0,
			wantHead: "", wantTail: "", wantTrunc: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			head, tail, trunc := headAndTailParts(priceSummary(tt.content), tt.maxWidth)
			if head != tt.wantHead {
				t.Errorf("headAndTailParts(%q, %d) head = %q, want %q", tt.content, tt.maxWidth, head, tt.wantHead)
			}
			if tail != tt.wantTail {
				t.Errorf("headAndTailParts(%q, %d) tail = %q, want %q", tt.content, tt.maxWidth, tail, tt.wantTail)
			}
			if trunc != tt.wantTrunc {
				t.Errorf("headAndTailParts(%q, %d) truncated = %v, want %v", tt.content, tt.maxWidth, trunc, tt.wantTrunc)
			}
		})
	}
}

func TestTruncationMarkerIsDim(t *testing.T) {
	// Every truncation marker this UI draws is dim (styles.Status, and no bold),
	// whatever row it lands in — a folded summary's middle marker, a delta preview's
	// leading one, the trailing one a row that ran out of width gets, and the ones
	// the chrome draws: a status-bar segment, a window's own label, a dialog title, a
	// help row, an overlay's help bar. The text around a marker keeps its own muted,
	// bold or accent color; the mark does not take it, because it is a mark about the
	// text rather than a part of it (docs/tui.md → Folded Summary Truncation).
	styles := DefaultStyles()
	longText := strings.Repeat("beginning of answer ", 3) + " and then some more content ending"
	command := `{"command":"` + strings.Repeat("ls -la /very/long/path ", 6) + `"}`

	tests := []struct {
		name string
		// markerAfter is the byte offset of the summary in the plain row: a marker
		// before it would be a leading one, and the notice's is not.
		markerAfter int
		// setup returns the frame the row is drawn in.
		setup func() string
	}{
		{"text middle", foldedPrefixWidth + FoldedLabelWidth, func() string {
			wb := NewWindowBuffer(80, styles)
			wb.AppendOrUpdate(tagAssistantText, "a1", longText)
			wb.ToggleFold(0)
			return wb.GetAll(-1, false)
		}},
		{"reasoning middle", foldedPrefixWidth + FoldedLabelWidth, func() string {
			// A reasoning window arrives folded, like a tool window and a notice.
			wb := NewWindowBuffer(80, styles)
			wb.AppendOrUpdate(tagAssistantReasoning, "r1", longText)
			return wb.GetAll(-1, false)
		}},
		{"prompt middle", foldedPrefixWidth + FoldedLabelWidth, func() string {
			wb := NewWindowBuffer(80, styles)
			wb.AppendOrUpdate(tagUserText, "u1", longText)
			wb.ToggleFold(0)
			return wb.GetAll(-1, false)
		}},
		{"notice middle", foldedPrefixWidth + FoldedLabelWidth, func() string {
			// A notice shares textRenderer, so its marker is the head+tail one and
			// never a leading one (window.go's BuildFolded says so too).
			wb := NewWindowBuffer(40, styles)
			wb.AppendOrUpdate("SN", "n1", longText)
			return wb.GetAll(-1, false)
		}},
		{"tool trailing", 0, func() string {
			wb := NewWindowBuffer(60, styles)
			wb.HandleToolInputEvent(protocol.ToolInputData{
				CallID: "c1", Name: "shell", Input: json.RawMessage(command),
			}, 0)
			return wb.GetAll(-1, false)
		}},
		{"tool leading", 0, func() string {
			wb := NewWindowBuffer(50, styles)
			wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "t1", Name: "write"}, 0)
			wb.HandleToolInputDelta("t1", strings.Repeat(command, 2), 0)
			return wb.GetAll(-1, false)
		}},
		// A cut that lands in the label column — a pane too narrow for the column
		// itself. The marker is the row's there too: not the label's bold, and not
		// the error color of a SYS ERROR row.
		{"text label cut", 0, func() string {
			wb := NewWindowBuffer(10, styles)
			wb.AppendOrUpdate(tagAssistantText, "a2", "hello there")
			wb.ToggleFold(0)
			return wb.GetAll(-1, false)
		}},
		{"prompt label cut", 0, func() string {
			wb := NewWindowBuffer(10, styles)
			wb.AppendOrUpdate(tagUserText, "u2", "hello there")
			wb.ToggleFold(0)
			return wb.GetAll(-1, false)
		}},
		{"system error folded label cut", 0, func() string {
			wb := NewWindowBuffer(10, styles)
			wb.AppendOrUpdate(TagWindowSE, "e2", "session failed")
			if !wb.WindowAt(0).Folded {
				wb.ToggleFold(0)
			}
			return wb.GetAll(-1, false)
		}},
		{"system error unfolded label cut", 0, func() string {
			wb := NewWindowBuffer(6, styles)
			wb.AppendOrUpdate(TagWindowSE, "e3", "session failed")
			if wb.WindowAt(0).Folded {
				wb.ToggleFold(0)
			}
			return wb.GetAll(-1, false)
		}},
		{"tool label cut", 0, func() string {
			wb := NewWindowBuffer(8, styles)
			wb.HandleToolInputEvent(protocol.ToolInputData{
				CallID: "c2", Name: "shell", Input: json.RawMessage(`{}`),
			}, 0)
			return wb.GetAll(-1, false)
		}},
		// The chrome draws the same mark, and it takes the same register there: a
		// status bar is one muted color, a label is bold, a dialog title bold and
		// warning-colored — the marker is none of those things.
		{"status bar", 0, func() string {
			out := NewTerminalOutput(styles)
			out.handleSystemFrame(`{"type":"model","data":{"active-id":1,"active-name":"a-very-long-model-name-that-does-not-fit","context-limit":0}}`)
			m := newTerminalForUpdateStatusTest(out)
			m.screenWidth = 24
			m = m.updateStatus()
			return m.renderStatusBar()
		}},
		{"window own line", 0, func() string {
			// Below minTimedRowWidth the header degrades to the label column
			// plus the widen marker, whose ellipsis is dim like every other
			// truncation marker.
			wb := NewWindowBuffer(minTimedRowWidth-1, styles)
			wb.HandleToolInputEvent(protocol.ToolInputData{
				CallID: "c1", Name: "a_very_long_tool_name_here", Input: json.RawMessage(`{}`),
			}, 0)
			pinCreatedAt(wb)
			wb.ToggleFold(0) // unfolded: its own line is the degraded header
			return wb.GetAll(-1, false)
		}},
		{"dialog title", 0, func() string {
			cd := NewConfirmDialog(styles).OpenTool("id", "a_very_long_tool_name_for_the_dialog", `{}`)
			cd = cd.WithSize(24, 20)
			return cd.renderTitleLine(cd.buildTitleText(), 20)
		}},
		{"help overlay row", 0, func() string {
			hw := NewHelpOverlay(styles)
			return hw.renderItem(HelpItem{
				Key:         "a very long key that will not fit the column",
				Description: "and a description that is long as well",
			}, false)
		}},

		{"selector columns", 0, func() string {
			// Three columns cut at once, each marker its own run — and the second row
			// of two-cell characters, where a byte offset and a cell offset part ways.
			ms := NewModelSelector(styles)
			rows := ""
			for _, name := range []string{"a-very-long-model-name-that-is-cut", "很长的中文模型名字会被切开"} {
				ms.filteredModels = []searchableModel{{ModelInfo: protocol.ModelInfo{
					Name:         name,
					ContextLimit: 12345678,
					ProtocolType: "anthropic-messages",
				}}}
				rows += ms.renderModelRow(0, 2, 8, 4, 5)
			}
			return rows
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rendered := tt.setup()
			plain := stripANSI(rendered)
			if !strings.Contains(plain, "…") {
				t.Fatalf("no truncation marker in the row: %q", plain)
			}
			if at := strings.Index(plain, "…"); tt.markerAfter > 0 && at < tt.markerAfter {
				t.Errorf("the marker at %d is a leading one; it belongs inside the summary: %q", at, plain)
			}
			dim, total := countEllipsisStyles(rendered, styles)
			if total == 0 {
				t.Fatalf("no truncation marker in the row: %q", plain)
			}
			if dim != total {
				t.Errorf("%d of the row's %d markers are dim, want all of them: %q", dim, total, rendered)
			}
		})
	}
}

// sgrParams returns the parameter list of the first SGR sequence in s, e.g.
// "38;2;49;50;68" for a run that opens with that color.
func sgrParams(s string) string {
	open := strings.Index(s, "\x1b[")
	if open < 0 {
		return ""
	}
	end := strings.IndexByte(s[open:], 'm')
	if end < 0 {
		return ""
	}
	return s[open+2 : open+end]
}

// countEllipsisStyles reports how many of the row's truncation markers carry the
// dim style and how many the row has. A marker's style is the last SGR that opens
// before it, which is how the renderers draw them: each run is written with its own
// style and reset.
func countEllipsisStyles(rendered string, styles *Styles) (dim, total int) {
	dimFg := sgrParams(styles.Status.Render("X"))
	for at := 0; ; {
		idx := strings.Index(rendered[at:], "…")
		if idx < 0 {
			return dim, total
		}
		idx += at
		total++
		// The SGR in effect at the marker: the dim foreground must be in it. A marker
		// may also carry the row's background (an overlay's help bar), so the whole
		// sequence is not compared — the foreground clause inside it is.
		if esc := strings.LastIndex(rendered[:idx], "\x1b["); esc >= 0 {
			if strings.Contains(sgrParams(rendered[esc:idx]), dimFg) {
				dim++
			}
		}
		at = idx + len("…")
	}
}

func TestFoldedTextWindowShowsTail(t *testing.T) {
	// Streaming content: the folded summary shows the LATEST text so
	// the user sees new deltas arriving.
	styles := DefaultStyles()
	wb := NewWindowBuffer(80, styles)

	wb.AppendOrUpdate(tagAssistantText, "a1", "first line\nsecond line\nthird line tail")
	wb.ToggleFold(0) // AT is unfolded by default; fold it for the summary test

	rendered := wb.GetAll(-1, false)
	plain := stripANSI(rendered)

	// Tail visible, truncation marker present, newline escaped.
	if !strings.Contains(plain, "third line tail") {
		t.Errorf("folded summary should show the tail, got %q", plain)
	}
	if !strings.Contains(plain, "\\n") {
		t.Errorf("newlines should be escaped as literal \\n, got %q", plain)
	}
	// Single visual line.
	if strings.Contains(plain, "\n") {
		t.Errorf("folded line must stay a single line, got %q", plain)
	}
}

func TestFoldedTextWindowHeadAndTailUpdatesOnDelta(t *testing.T) {
	// The whole point: as deltas arrive, the folded summary keeps the
	// head (topic) stable and updates the tail (latest content). The
	// truncation marker sits in the MIDDLE — never at the line start
	// (that's tailParts's behavior, used for streaming-tail content).
	styles := DefaultStyles()
	wb := NewWindowBuffer(100, styles)

	// Simulate a streaming assistant window: long content so the folded
	// summary truncates and shows head + "…" + tail.
	wb.AppendOrUpdate(tagAssistantText, "a1", strings.Repeat("beginning of answer ", 3))
	wb.AppendOrUpdate(tagAssistantText, "a1", " and then some more content ending")
	wb.ToggleFold(0) // AT is unfolded by default; fold it for the summary test

	rendered := wb.GetAll(-1, false)
	plain := stripANSI(rendered)
	if !strings.Contains(plain, "some more content ending") {
		t.Errorf("folded summary should reflect the latest delta, got %q", plain)
	}
	if !strings.Contains(plain, "beginning of answer") {
		t.Errorf("folded summary should keep the head (topic), got %q", plain)
	}
	// The middle ellipsis sits between head and tail — the line does NOT
	// begin with "…" (that's tailParts's behavior).
	if strings.HasPrefix(plain, foldArrow+" ASSISTANT     …") {
		t.Errorf("folded summary must not start with a leading ellipsis: %q", plain)
	}
	if !strings.Contains(plain, "…") {
		t.Errorf("folded summary should contain the middle ellipsis, got %q", plain)
	}
}

func TestWindowCursorArrowColor(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	wb.AppendOrUpdate("AT", "assistant-1", "Hello world")

	// Render without cursor: arrow is dim.
	plain := stripANSI(wb.GetAll(-1, false))

	// Render with cursor: arrow should use the accent color, border unchanged.
	rendered := wb.GetAll(0, false)
	if !strings.Contains(rendered, "\x1b[") {
		t.Fatal("Expected ANSI codes in cursor render")
	}
	_ = plain
}

// displayWidth returns the terminal display width of a plain string.
func displayWidth(s string) int {
	return cellwidth.Width(s)
}

// TestFoldedTextHeadAndTailEqualWeight: regression test for a bug where
// the head of a folded text window (REASONING / ASSISTANT / SN / SE)
// was rendered with bold+muted styling while the tail was rendered with
// muted-only styling — inconsistent visual weight between the two halves
// of "head + … + tail". The label is bold by design; the head and tail
// must match each other.
func TestFoldedTextHeadAndTailEqualWeight(t *testing.T) {
	styles := DefaultStyles()
	wb := NewWindowBuffer(80, styles)

	longText := "this is the start of a very long reasoning that exceeds the available width for sure"
	wb.AppendOrUpdate(tagAssistantReasoning, "r1", longText)

	rendered := wb.GetAll(-1, false)
	plain := stripANSI(rendered)
	idx := strings.Index(plain, "…")
	if idx < 0 {
		t.Fatalf("expected head + … + tail, got %q", plain)
	}
	// Find the byte positions of "this is" (start of head) and "for sure"
	// (end of tail) in the RAW rendered string — that's where the styled
	// segments begin/end. ANSI codes count as bytes; we work on the raw
	// string, not the stripped plain.
	headStart := strings.Index(rendered, "this is")
	tailEnd := strings.Index(rendered, "for sure") + len("for sure")
	if headStart < 0 || tailEnd <= headStart {
		t.Fatalf("could not locate head/tail in rendered output: %q", rendered)
	}

	// Extract the SGR (if any) right before the head and right before the
	// tail. They must be identical (both muted-only — no bold attribute).
	headPrefix := ansiSGRBefore(rendered, headStart)
	tailPrefix := ansiSGRBefore(rendered, tailEnd)
	if headPrefix != tailPrefix {
		t.Errorf("head and tail must have the same styling\n"+
			"head SGR before: %q\n"+
			"tail SGR before: %q\n"+
			"rendered: %q", headPrefix, tailPrefix, rendered)
	}
	// And neither should carry the bold attribute (1).
	if strings.Contains(headPrefix, ";1;") || strings.HasPrefix(headPrefix, "1;") ||
		strings.Contains(headPrefix, "[1") || headPrefix == "[1m" {
		t.Errorf("head must NOT be bold (label bold should not bleed into content); SGR=%q", headPrefix)
	}
}

// ansiSGRBefore returns the SGR parameter sequence that immediately
// precedes the given byte position in the rendered output (i.e., the
// most recent "\x1b[...m" before pos). Returns "" if none.
func ansiSGRBefore(rendered string, pos int) string {
	// Find the last SGR ending at or before pos.
	for i := pos - 1; i >= 0; i-- {
		if rendered[i] != 'm' {
			continue
		}
		// Walk back to the matching ESC.
		j := i - 1
		for j >= 1 && !(rendered[j-1] == 0x1b && rendered[j] == '[') {
			j--
		}
		if j >= 1 && rendered[j-1] == 0x1b && rendered[j] == '[' {
			return rendered[j+1 : i]
		}
	}
	return ""
}
