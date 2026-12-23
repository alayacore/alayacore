package terminal

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
)

// TestFoldedTextRowFillsThePane pins the folded row's layout facts where a
// reader sees them, at every pane width, and for the shapes a summary has to
// cover. A folded row is the label column, then as much summary as fits, and
// the timestamp right-aligned at the pane edge:
//
//   - a pane at least minTimedRowWidth wide carries the timestamp, is exactly
//     the pane's width, and ends with the timestamp;
//   - a summary exists only beyond the fixed label column and the timestamp
//     (budget = width − minTimedRowWidth), so cutting its content always says
//     so with the marker, and the marker of every such row at one width is in
//     the SAME column;
//   - a narrower pane cannot hold the label column and the timestamp together:
//     the row degrades to the label column and the truncation marker at the
//     right edge — the instruction to widen the terminal — with no summary and
//     no timestamp.
func TestFoldedTextRowFillsThePane(t *testing.T) {
	// Long enough to be cut at every width the sweep covers, then short enough to fit
	// at the wide ones — where it is the control, and must carry no marker.
	long := strings.Repeat("好的，MTP 搁置，保持现状。地基现在是干净、可放心的。", 3)
	words := strings.Repeat("The state is clean: working tree clean, tests pass. ", 4)
	cases := []struct {
		tag  string
		id   string
		text string
	}{
		{tagAssistantText, "cjk", long},
		{tagUserText, "prompt", long},
		{tagAssistantText, "mixed", "中英 mixed 混排 content 内容 repeated 很多次 " + long},
		{tagAssistantText, "ascii", words},
		{tagAssistantText, "short", "短。"},
	}
	styles := DefaultStyles()
	timestamp := pinnedTime.Format(timestampLayout)

	for width := 17; width <= 120; width++ {
		markerColumns := map[int]bool{}
		for _, c := range cases {
			wb := NewWindowBuffer(width, styles)
			wb.AppendOrUpdate(c.tag, c.id, c.text)
			wb.ToggleFold(0) // a text window arrives unfolded
			pinCreatedAt(wb)

			plain := stripANSI(firstRow(wb.GetAll(-1, false)))
			cells := cellwidth.Width(plain)
			if cells > width {
				t.Fatalf("pane %d, %s: the row measures %d cells, wider than the pane: %q",
					width, c.id, cells, plain)
			}

			if width < minTimedRowWidth {
				// Too narrow for the label column and the timestamp: label
				// column plus the marker at the right edge, nothing else.
				if !strings.HasSuffix(plain, "…") {
					t.Errorf("pane %d, %s: too-narrow row should end in the marker: %q", width, c.id, plain)
				}
				if cells != width {
					t.Errorf("pane %d, %s: too-narrow row measures %d cells, want the pane's: %q",
						width, c.id, cells, plain)
				}
				if strings.Contains(plain, timestamp) {
					t.Errorf("pane %d, %s: no timestamp fits below %d: %q", width, c.id, minTimedRowWidth, plain)
				}
				continue
			}

			if cells != width {
				t.Errorf("pane %d, %s: a row with a timestamp fills the pane (%d cells): %q",
					width, c.id, cells, plain)
			}
			if !strings.HasSuffix(plain, timestamp) {
				t.Errorf("pane %d, %s: the timestamp must end the row (right-aligned): %q",
					width, c.id, plain)
			}

			// The summary budget is what remains after the label column and
			// the timestamp: narrowing never gives summary cells that the
			// fixed column took.
			summaryWidth := width - minTimedRowWidth
			cut := summaryWidth > 0 && priceSummary(c.text).escaped > summaryWidth
			marker := strings.Index(plain, "…")
			if !cut {
				if marker >= 0 {
					t.Errorf("pane %d, %s: content that fitted carries a marker: %q", width, c.id, plain)
				}
				continue
			}
			if marker < 0 {
				t.Errorf("pane %d, %s: the row cut its content but says nothing about it: %q", width, c.id, plain)
				continue
			}
			markerColumns[cellwidth.Width(plain[:marker])+1] = true
		}
		if len(markerColumns) > 1 {
			t.Errorf("pane %d: the marker sits in %d different columns %v, want exactly one",
				width, len(markerColumns), markerColumns)
		}
	}
}
