package terminal

// Regression test: the incremental streaming path (appendDeltaToVisualLines)
// must produce exactly the same visual rows as a full re-wrap of the entire
// accumulated content. Previously, tabs were unfolded per-delta (column
// starting at 0) in the incremental path but per-line in the full path — a
// delta starting with '\t' mid-line unfolded to 8 spaces instead of the
// correct 2–4, shifting wrap points and sometimes splitting a single line
// into two (a visible hard wrap).

import (
	"fmt"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
	"github.com/alayacore/alayacore/internal/theme"
)

func sameVisualLines(a, b []text.VisualLine) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Text != b[i].Text || a[i].Cont != b[i].Cont {
			return false
		}
	}
	return true
}

func dumpVisual(label string, lines []text.VisualLine) string {
	var sb strings.Builder
	sb.WriteString(label + ": " + fmt.Sprint(len(lines)) + " rows\n")
	for i, l := range lines {
		mark := "H" // hard break before this row (new original line)
		if l.Cont {
			mark = "S" // soft continuation
		}
		sb.WriteString(fmt.Sprintf("  [%02d %s] %q\n", i, mark, l.Text))
	}
	return sb.String()
}

// runIncrementalConsistencyCase feeds deltas through the incremental path
// and compares against a full re-wrap of all accumulated content after
// every delta.
func runIncrementalConsistencyCase(t *testing.T, name string, deltas []string) {
	t.Helper()
	styles := NewStyles(theme.DefaultTheme())
	all := make([]string, 0, len(deltas))
	r := &textRenderer{tag: "AT"}
	for i, d := range deltas {
		all = append(all, d)
		r.AppendFromFrame(frameText(d))

		incLines, _ := r.BuildInner(80, false, styles)
		fullLines := text.WrapVisualLines(stripANSI(strings.Join(all, "")), 80)

		if !sameVisualLines(incLines, fullLines) {
			t.Errorf("=== %s: MISMATCH after delta %d (%q) ===\n%s\n%s",
				name, i, d, dumpVisual("incremental", incLines), dumpVisual("full rewrap", fullLines))
			return
		}
	}
}

func TestIncrementalMatchesFullRewrap(t *testing.T) {
	longLine := strings.Repeat("word ", 40) // 200 chars, wraps to 3 rows @80

	// 1. token-by-token streaming of one long line (realistic LLM)
	runIncrementalConsistencyCase(t, "token streaming", []string{
		"The", " quick", " brown", " fox", " jumps", " over", " the", " lazy", " dog ", "and", " keeps", " running",
	})

	// 2. long line split across many small deltas with \n at the end
	runIncrementalConsistencyCase(t, "long line + newline", []string{
		longLine,
		"\nsecond paragraph " + longLine,
		"\nthird",
	})

	// 3. \r\n (CRLF) mid-stream
	runIncrementalConsistencyCase(t, "CRLF", []string{
		"line one\r\nline two\r\n" + longLine,
	})

	// 4. delta starts with newline (paragraph breaks)
	runIncrementalConsistencyCase(t, "delta starting with \\n", []string{
		"first paragraph",
		"\n\nsecond paragraph " + strings.Repeat("b", 90),
	})

	// 5. tab mid-line across delta boundary (the original bug)
	runIncrementalConsistencyCase(t, "tab at delta start", []string{
		"prefix text " + strings.Repeat("a", 10),
		"\tindented",
	})

	// 6. tab mid-line, NOT at delta boundary (tab inside a single delta)
	runIncrementalConsistencyCase(t, "tab inside delta", []string{
		"long code line with\ttab and " + strings.Repeat("z", 70) + "\n",
	})

	// 7. CJK wide chars across delta boundary
	runIncrementalConsistencyCase(t, "CJK across deltas", []string{
		strings.Repeat("汉", 39), // 78 cols
		"字",                     // 2 cols → 80, exactly full
		"更多内容" + strings.Repeat("汉", 40),
	})

	// 8. code-like: indentation tabs at line starts (each delta a full line)
	runIncrementalConsistencyCase(t, "code lines with tabs", []string{
		"func main() {\n",
		"\tprintln(\"hello\")\n",
		"\tfor i := 0; i < 10; i++ {\n",
		"\t\tfmt.Println(i)\n",
		"\t}\n",
		"}\n",
	})

	// 9. trailing space then continuation: a break keeps the spaces it lands
	//    between ("aa   bb" at 4 -> "aa  \n bb"), it does not eat them
	runIncrementalConsistencyCase(t, "trailing spaces", []string{
		"line with trailing spaces    ",
		"continued",
	})

	// 10. very long single token (no spaces) > width
	runIncrementalConsistencyCase(t, "long token", []string{
		"https://example.com/" + strings.Repeat("a", 120),
		"/path",
	})

	// 11–14. tab at delta boundary pushing the line over the wrap point —
	// incremental used to unfold the tab from col 0 (8 spaces) instead of
	// the line's actual column (2–4 spaces), shifting wrap points and
	// occasionally splitting one visual row into two.
	for _, n := range []int{78, 77, 76, 79} {
		runIncrementalConsistencyCase(t, fmt.Sprintf("tab shifts wrap point (%d cols)", n), []string{
			strings.Repeat("a", n),
			"\tb",
		})
	}
}

// TestIncrementalTabOnContinuationRow is the regression for a tab priced from the
// wrong column. The streaming path re-wraps the ROW it appends to, and a row that
// continues an original line begins mid-line — so a tab in what arrives has to be
// priced from the column that line had reached (wrap.go → lineColumn). Priced from
// the row's own start instead, it drew 8 spaces where the line's columns ask for
// 6, which moved every break after it: at 9 columns the same content streamed as
// 8 rows and re-wrapped as 7.
//
// The widths are the point. Rows of a line are padded to the width for the
// terminal's soft wrap, so a width that is a multiple of TabWidth makes the row's
// column and the line's coincide — a case at one of those widths passes either way
// and proves nothing.
func TestIncrementalTabOnContinuationRow(t *testing.T) {
	contents := []string{
		"aaaaaaaaaa\tbbbb\tcccc\tdddd\teeee\tffff\tgggg",
		"你字ccc\t你你\tcccbb\t\tccc字bb\ta你ccc",
	}
	for _, content := range contents {
		runes := []rune(content)
		for width := 8; width <= 40; width++ {
			full := text.WrapVisualLines(content, width)
			var inc []text.VisualLine
			for i := 0; i < len(runes); i += 3 {
				chunk := string(runes[i:min(i+3, len(runes))])
				inc = text.AppendDeltaToVisualLines(inc, chunk, width)
			}
			if !sameVisualLines(inc, full) {
				t.Fatalf("=== width %d: %q streamed differs from the full re-wrap ===\n%s\n%s",
					width, content, dumpVisual("incremental", inc), dumpVisual("full rewrap", full))
			}
		}
	}
}

// TestIncrementalPathIsUsed verifies that the incremental append path
// actually fires during streaming. If TryLineCount returns false after
// a delta append, the fast path is broken and every streaming frame
// triggers a full O(n) re-wrap.
func TestIncrementalPathIsUsed(t *testing.T) {
	styles := NewStyles(theme.DefaultTheme())
	wb := NewWindowBuffer(80, styles)

	wb.AppendOrUpdate("AT", "stream", "This is some initial content that will be wrapped.")
	wb.SetViewportPosition(0, 30)

	// First render populates wrappedLines in the textRenderer
	_ = wb.GetTotalLines()
	_ = wb.GetAll(-1, false)

	idx, ok := wb.idIndex["stream"]
	if !ok {
		t.Fatal("stream window not found")
	}
	tr, ok := wb.windows[idx].renderer.(*textRenderer)
	if !ok {
		t.Fatal("stream window should have textRenderer")
	}
	if len(tr.wrappedLines) == 0 {
		t.Fatal("wrappedLines should be populated after first render")
	}

	wb.AppendOrUpdate("AT", "stream", " more content")

	// TryLineCount should return a valid count without full render
	lc, ok := tr.TryLineCount(80)
	if !ok {
		t.Fatal("TryLineCount returned false after incremental append — incremental path is broken")
	}
	if lc < 1 {
		t.Fatal("TryLineCount returned invalid line count")
	}

	// Verify the window is still at a reasonable height
	totalLines := wb.GetTotalLines()
	if totalLines < 1 {
		t.Fatal("totalLines should be > 0 after append")
	}
}
