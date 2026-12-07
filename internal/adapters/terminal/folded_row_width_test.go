package terminal

import (
	"fmt"
	"strings"
	"testing"
)

// TestFoldedTextRowFillsThePane pins the folded row's two layout facts where a
// reader sees them, and for both shapes of text: the row a folded text or prompt
// window draws is exactly the pane's width, and the "…" sits in the same column on
// every row of that width — a row of two-cell characters included, which is the
// case a whole-cluster cut leaves a cell short (docs/tui.md → Folded Summary
// Truncation).
func TestFoldedTextRowFillsThePane(t *testing.T) {
	content := map[string]string{
		tagAssistantText: "好的，MTP 搁置，保持现状。地基现在是干净、可放心的。我建议下一步：画调用时序图/数据流图。",
		tagUserText:      "把刚才那条中文说明再整理一下，顺便把 mixed 的英文段落也带上，一起放进仓库里的导读文档。",
	}
	const ascii = "The state is clean: working tree clean, tests pass, no pending migrations to run."
	styles := DefaultStyles()

	for _, width := range []int{24, 40, 63, 80, 101} {
		wb := NewWindowBuffer(width, styles)
		for i := 0; i < 3; i++ {
			wb.AppendOrUpdate(tagAssistantText, fmt.Sprintf("at-%d", i), content[tagAssistantText])
			wb.AppendOrUpdate(tagUserText, fmt.Sprintf("ut-%d", i), content[tagUserText])
			wb.AppendOrUpdate(tagAssistantText, fmt.Sprintf("ascii-%d", i), ascii)
		}
		for i := range wb.windows {
			wb.ToggleFold(i) // a text window arrives unfolded
		}

		markerColumns := map[int]bool{}
		for _, row := range strings.Split(wb.GetAll(-1, false), "\n") {
			plain := stripANSI(row)
			if cells := cellWidth(plain); cells > width {
				t.Fatalf("width %d: a folded row measures %d cells, wider than the pane: %q",
					width, cells, plain)
			}
			marker := strings.Index(plain, "…")
			if marker < 0 {
				continue // the content fitted, so this row was never cut
			}
			if cells := cellWidth(plain); cells != width {
				t.Fatalf("width %d: a truncated row measures %d cells, want the pane's %d: %q",
					width, cells, width, plain)
			}
			markerColumns[cellWidth(plain[:marker])+1] = true
		}
		if len(markerColumns) == 0 {
			t.Fatalf("width %d: no folded row was truncated, so nothing was measured", width)
		}
		if len(markerColumns) != 1 {
			t.Errorf("width %d: the marker sits in %d different columns %v, want one",
				width, len(markerColumns), markerColumns)
		}
	}
}
