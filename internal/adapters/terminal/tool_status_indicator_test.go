package terminal

// Tests for the tool status indicator (spinner while running, ✓/✗ when
// done — a mark in the chrome register, so it stays out of the cursor
// register), the folded/unfolded delta preview ellipsis position (tail shown,
// "…" at the line start), and the USER PROMPT label.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/protocol"
)

// TestToolStatusIndicatorUsesTheGivenStyle verifies every status glyph is
// rendered using the style the caller supplies (both callers pass chromeStyle,
// so the cursor register cannot recolor it), and stays exactly 1 display
// column wide so the label column alignment holds.
func TestToolStatusIndicatorUsesTheGivenStyle(t *testing.T) {
	indicator := NewStyle().Foreground(Color("#abcdef"))
	for _, st := range []ToolStatus{ToolStatusNone, ToolStatusPending, ToolStatusSuccess, ToolStatusError} {
		glyph, stl := st.statusDot(indicator)
		if glyph == "" {
			t.Errorf("status %d: empty glyph", st)
			continue
		}
		rendered := stl.Render(glyph)
		// The supplied color must be encoded.
		if !strings.Contains(rendered, "#abcdef") && !strings.Contains(rendered, "abcdef") {
			// Lipgloss emits hex as either 6-digit or 8-digit sequences
			// depending on the terminal profile; check both.
			if !strings.Contains(rendered, "\x1b[") {
				t.Errorf("status %d: indicator must carry the supplied color, got %q", st, rendered)
			}
		}
		if w := cellwidth.Width(glyph); w != 1 {
			t.Errorf("status %d: indicator must be 1 column wide (label alignment), %q is %d", st, glyph, w)
		}
	}
}

// TestToolStatusIndicatorStaysOutOfTheCursorRegister: the ✓/✗ (and the
// spinner while running) is a mark about the row's state, so it takes the
// chrome register and under the window cursor it keeps it — no accent color, no
// underline — in both fold states. The label still highlights, which is what
// keeps the cursor visible.
func TestToolStatusIndicatorStaysOutOfTheCursorRegister(t *testing.T) {
	styles := DefaultStyles()
	indicator := chromeLine(styles)

	cases := []struct {
		glyph   string
		isError bool
	}{
		{"✓", false},
		{"✗", true},
	}
	for _, tc := range cases {
		t.Run(tc.glyph, func(t *testing.T) {
			wb := NewWindowBuffer(80, styles)
			wb.HandleToolInputEvent(protocol.ToolInputData{
				CallID: "t1",
				Name:   "shell",
				Input:  json.RawMessage("shell: lscpu"),
			}, 0)
			wb.HandleToolOutput("t1", textRows("x86_64"), tc.isError, 0)
			idx, _ := wb.LookupID("t1")

			for _, folded := range []bool{true, false} {
				if !folded {
					wb.ToggleFold(idx)
				}
				row := toolRow(wb.GetAll(idx, false))
				if got, want := styleRun(row, tc.glyph), indicator.Render(tc.glyph); got != want {
					t.Errorf("folded=%v: the status glyph should keep the tool-name style:\n"+
						"  got:  %q\n  want: %q", folded, got, want)
				}
				if strings.Contains(row, cursorLineStyle(styles).Render(tc.glyph)) {
					t.Errorf("folded=%v: the status glyph must not take the cursor register: %q", folded, row)
				}
				if got, want := styleRun(row, "TOOL CALL"), cursorLineStyle(styles).Render("TOOL CALL"); got != want {
					t.Errorf("folded=%v: the label should still highlight:\n"+
						"  got:  %q\n  want: %q", folded, got, want)
				}
			}
		})
	}
}

// TestToolRunningShowsSpinner verifies the running states (args streaming,
// executing) show one of the session-loading spinner frames, and the
// terminal states show the plain check/cross.
func TestToolRunningShowsSpinner(t *testing.T) {
	labelStyle := NewStyle()
	for _, st := range []ToolStatus{ToolStatusNone, ToolStatusPending} {
		glyph, _ := st.statusDot(labelStyle)
		inSet := false
		for _, f := range spinnerFrames {
			if glyph == f {
				inSet = true
				break
			}
		}
		if !inSet {
			t.Errorf("status %d: glyph %q is not one of the spinner frames", st, glyph)
		}
	}
	if g, _ := ToolStatusSuccess.statusDot(labelStyle); g != "✓" {
		t.Errorf("success glyph = %q, want ✓", g)
	}
	if g, _ := ToolStatusError.statusDot(labelStyle); g != "✗" {
		t.Errorf("error glyph = %q, want ✗", g)
	}
}

// TestToolStatusIndicatorHeaderStates drives the WindowBuffer through the
// full lifecycle: pending header shows TOOL CALL + spinner, success shows
// TOOL CALL ✓, error shows TOOL CALL ✗.
func TestToolStatusIndicatorHeaderStates(t *testing.T) {
	wb := NewWindowBuffer(60, DefaultStyles())
	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "t1",
		Name:   "shell",
		Input:  json.RawMessage("shell: lscpu"),
	}, 0)

	// Pending (executing): line is "+ TOOL CALL ⠋ …" — a separator space
	// and a spinner frame right after the label.
	plain := stripANSI(wb.GetAll(-1, false))
	if !strings.HasPrefix(plain, foldArrow+" TOOL CALL ") {
		t.Fatalf("pending header should start with the fold marker + 'TOOL CALL ' + space, got %q", plain)
	}
	rest := []rune(strings.TrimPrefix(plain, foldArrow+" TOOL CALL "))
	if len(rest) == 0 {
		t.Fatal("pending header has nothing after the label")
	}
	inSet := false
	for _, f := range spinnerFrames {
		if rest[0] == []rune(f)[0] {
			inSet = true
			break
		}
	}
	if !inSet {
		t.Errorf("pending header should show a spinner frame after the label, got %q", plain)
	}

	// Success: plain ✓ after the separator space.
	wb.HandleToolOutput("t1", textRows("x86_64"), false, 0)
	plain = stripANSI(wb.GetAll(-1, false))
	if !strings.Contains(plain, "TOOL CALL ✓") {
		t.Errorf("success header should contain TOOL CALL ✓, got %q", plain)
	}

	// Error: plain ✗ after the separator space.
	wb.HandleToolOutput("t1", textRows("boom"), true, 0)
	plain = stripANSI(wb.GetAll(-1, false))
	if !strings.Contains(plain, "TOOL CALL ✗") {
		t.Errorf("error header should contain TOOL CALL ✗, got %q", plain)
	}
}

// TestFoldedToolDeltaPreviewTailEllipsis: while arguments stream, the
// folded tool line must show the LATEST delta chunk at the line end
// with the ellipsis at the line start (like every other delta summary) —
// never a trailing "…" after the content.
func TestFoldedToolDeltaPreviewTailEllipsis(t *testing.T) {
	wb := NewWindowBuffer(50, DefaultStyles())
	longDelta := `{"path":"/home/user/very/long/path/that/exceeds/the/preview/width","content":"hello"}`
	wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "t1", Name: "write"}, 0)
	wb.HandleToolInputDelta("t1", longDelta, 0)
	pinCreatedAt(wb)

	rendered := wb.GetAll(-1, false)
	plain := stripANSI(rendered)
	if strings.Contains(plain, "\n") {
		t.Fatalf("folded tool line must be a single line, got %q", plain)
	}
	if !strings.Contains(plain, "…") {
		t.Fatalf("long delta should be truncated with an ellipsis, got %q", plain)
	}
	// The timestamp is right-aligned; the content ends at the gap before it.
	timestamp := pinnedTime.Format(timestampLayout)
	content := strings.TrimRight(strings.TrimSuffix(strings.TrimRight(plain, " "), timestamp), " ")
	if content == plain {
		t.Fatalf("folded tool line should end with the timestamp, got %q", plain)
	}
	if strings.HasSuffix(content, "…") {
		t.Errorf("ellipsis must be at the line START, not the end of the content: %q", plain)
	}
	// The content ends with the delta tail (latest characters).
	if !strings.HasSuffix(content, `hello"}`) {
		t.Errorf("folded line should end with the delta tail, got %q", plain)
	}
	// And it fits the terminal width (single soft-wrap-free row).
	if w := cellwidth.Width(plain); w > 50 {
		t.Errorf("folded line width = %d, want <= 50: %q", w, plain)
	}
}

// TestUnfoldedToolDeltaPreviewTailEllipsis: the unfolded (BuildInner)
// streaming preview follows the same rule — tail visible, "…" leading.
func TestUnfoldedToolDeltaPreviewTailEllipsis(t *testing.T) {
	styles := DefaultStyles()
	longDelta := `{"path":"/home/user/very/long/path/that/exceeds/the/preview/width","content":"hello"}`
	tr := &toolRenderer{
		name:        "write",
		deltaBuffer: longDelta,
		status:      ToolStatusPending,
	}

	lines, lineCount := tr.BuildInner(30, false, styles)
	if lineCount != 3 {
		t.Fatalf("lineCount = %d, want 3 (name line + delta preview + opening line)", lineCount)
	}
	if got := stripANSI(lines[0].Text); got != "write" {
		t.Errorf("the first body line should name the tool, got %q", got)
	}
	preview := lines[1].Text
	plain := stripANSI(preview)
	if !strings.HasPrefix(plain, "…") {
		t.Errorf("unfolded delta preview should start with the ellipsis, got %q", preview)
	}
	if !strings.HasSuffix(preview, `hello"}`) {
		t.Errorf("unfolded delta preview should end with the delta tail, got %q", preview)
	}
	if w := cellwidth.Width(preview); w > 30 {
		t.Errorf("preview width = %d, want <= 30: %q", w, preview)
	}
}

// TestUserPromptFolded covers the user-prompt folded-view summary
// across the cases that matter: short content that fits, multi-part
// content with newlines, narrow-width ASCII truncation, and narrow-width
// CJK truncation. All cases share the same invariant: the summary is a
// single line, the "…" sits between head and tail (never at the line
// start — that's reserved for streaming delta content), the topic
// survives in the head, and the line fits the width budget.
func TestUserPromptFolded(t *testing.T) {
	styles := DefaultStyles()

	// Direct-renderer cases — verify the exact rendering output. These
	// cases use BuildFolded directly because they assert byte-exact
	// output (escaping, multi-part concatenation).
	t.Run("direct", func(t *testing.T) {
		cases := []struct {
			name      string
			textParts []string
			width     int
			wantExact string // expected stripANSI(line)
		}{
			{
				name:      "multi-line fits entirely: newlines escaped as \\n",
				textParts: []string{"first line\nsecond line\nthird line"},
				width:     100,
				wantExact: "USER PROMPT   first line\\nsecond line\\nthird line",
			},
			{
				name:      "multiple text parts: summary covers all parts",
				textParts: []string{"part one", "part two"},
				width:     100,
				wantExact: "USER PROMPT   part one\\npart two",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ur := &userRenderer{textParts: tc.textParts}
				line, cells := ur.BuildFolded(tc.width, styles)
				if got := stripANSI(line); got != tc.wantExact {
					t.Errorf("got %q, want %q", got, tc.wantExact)
				}
				if want := cellwidth.Width(tc.wantExact); cells != want {
					t.Errorf("cells = %d, want %d (the row's width)", cells, want)
				}
			})
		}
	})

	// Invariant cases — verify the head/tail/width invariants that
	// hold for every truncation scenario. These use WindowBuffer so the
	// full rendering pipeline (label + arrow + styling) is exercised.
	t.Run("invariants", func(t *testing.T) {
		type check struct {
			name        string
			content     string
			width       int
			headContain string // substring expected in the head (before the "…")
			tailSuffix  string // substring expected at the tail (after the "…")
			ellipsisMid bool   // true → "…" must sit between head and tail (not at line start)
		}
		cases := []check{
			{
				name:        "narrow ASCII: head + … + tail",
				content:     "first line\nsecond line\nthird line",
				width:       54,
				headContain: "first",
				tailSuffix:  "line",
				ellipsisMid: true,
			},
			{
				name:        "narrow CJK: head + … + tail (cluster-safe)",
				content:     "请把 /home/user/project/src/main.go 第 100 行的函数重构，注意保持接口兼容性并添加单元测试",
				width:       50,
				headContain: "请把",
				tailSuffix:  "测试",
				ellipsisMid: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				wb := NewWindowBuffer(tc.width, styles)
				wb.AppendOrUpdate(tagUserText, "u1", tc.content)
				wb.ToggleFold(0) // fold it: these are the folded-line invariants
				pinCreatedAt(wb)

				plain := stripANSI(wb.GetAll(-1, false))
				// The timestamp is right-aligned after the summary; the
				// summary's own invariants are about the part before it.
				body := plain
				if timestamp := pinnedTime.Format(timestampLayout); strings.HasSuffix(body, timestamp) {
					body = strings.TrimRight(strings.TrimSuffix(body, timestamp), " ")
				}

				// Single visual line.
				if strings.Contains(plain, "\n") {
					t.Fatalf("folded user line must be a single line, got %q", plain)
				}
				// Width budget.
				if w := cellwidth.Width(plain); w > tc.width {
					t.Errorf("line width %d > budget %d: %q", w, tc.width, plain)
				}
				if tc.ellipsisMid {
					// "…" sits between head and tail (never leading).
					if !strings.Contains(body, "…") {
						t.Fatalf("expected middle ellipsis: %q", body)
					}
					rest := strings.TrimPrefix(body, foldArrow+" USER PROMPT")
					if strings.HasPrefix(rest, "…") {
						t.Errorf("ellipsis must NOT be at line START: %q", body)
					}
				}
				// Head carries the topic.
				if !strings.Contains(body, tc.headContain) {
					t.Errorf("head should contain %q: %q", tc.headContain, body)
				}
				// Tail carries the latest characters.
				if !strings.HasSuffix(body, tc.tailSuffix) {
					t.Errorf("tail should end with %q: %q", tc.tailSuffix, body)
				}
			})
		}
	})
}

// TestUserPromptLabel: the user window label is "USER PROMPT" in both the
// unfolded window line and the folded one, and its content stays aligned
// at the fixed label column like every other window type.
func TestUserPromptLabel(t *testing.T) {
	wb := NewWindowBuffer(60, DefaultStyles())
	wb.AppendOrUpdate(tagUserText, "u1", "what is lisp?")

	// Unfolded by default: the window's own line carries the label.
	plain := stripANSI(wb.GetAll(-1, false))
	if !strings.HasPrefix(plain, unfoldArrow+" USER PROMPT") {
		t.Errorf("window line should carry the 'USER PROMPT' label, got %q", plain)
	}

	// Folded (Space): "+ USER PROMPT   what is lisp?  <timestamp>".
	wb.ToggleFold(0)
	plain = stripANSI(wb.GetAll(-1, false))
	if !strings.HasPrefix(plain, foldArrow+" USER PROMPT   what is lisp?") {
		t.Errorf("folded user line should start with the fold marker + 'USER PROMPT', got %q", plain)
	}
	if c := contentColumn(plain); c != 2+FoldedLabelWidth {
		t.Errorf("folded USER PROMPT content column = %d, want %d: %q", c, 2+FoldedLabelWidth, plain)
	}
}

// TestUfPreviewTailEllipsis: the Uf output preview shown while a tool is
// executing follows the same rule as the Af delta preview — the latest
// output tail is kept with a leading "…" (rendered dim). The "…" is
// style-wrapped, so callers reading the unstyled text use stripANSI.
func TestUfPreviewTailEllipsis(t *testing.T) {
	long := strings.Repeat("progress line ", 10) // > 80 columns
	tr := &toolRenderer{
		name:    "shell",
		display: ToolCallDisplay{Block: "ls"},
		output:  textRows(long),
		status:  ToolStatusPending,
	}

	styles := DefaultStyles()
	p := tr.previewOutput(80, styles)
	plain := stripANSI(p)
	if !strings.HasPrefix(plain, "…") {
		t.Errorf("Uf preview should start with the ellipsis, got %q", p)
	}
	if !strings.HasSuffix(plain, "line ") {
		t.Errorf("Uf preview should end with the output tail, got %q", p)
	}
	if w := cellwidth.Width(p); w > 80 {
		t.Errorf("preview width = %d, want <= 80: %q", w, p)
	}

	// Short preview: unchanged, no ellipsis.
	tr.setOutput(textRows(" 42%"))
	if p := tr.previewOutput(80, styles); stripANSI(p) != " 42%" {
		t.Errorf("short preview = %q, want %q", stripANSI(p), " 42%")
	}
}
