package terminal

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
)

// TestFoldedTextRowFillsThePane pins the folded row's three layout facts where a
// reader sees them, at every pane width a folded summary exists at, and for the
// shapes a summary has to cover: a row whose content was cut carries the marker,
// that row is exactly the pane's width, and the marker of every such row at one
// width is in the SAME column — content of any length, of one-cell or two-cell
// characters, in a text window or a prompt (docs/tui.md → Folded Summary
// Truncation).
//
// Seventeen columns is the floor: the fold marker, its space and the label column
// take sixteen, so a narrower pane has no cell left for a summary and its rows are
// the label alone.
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

	for width := 17; width <= 120; width++ {
		markerColumns := map[int]bool{}
		for _, c := range cases {
			wb := NewWindowBuffer(width, styles)
			wb.AppendOrUpdate(c.tag, c.id, c.text)
			wb.ToggleFold(0) // a text window arrives unfolded
			plain := stripANSI(strings.Split(wb.GetAll(-1, false), "\n")[0])
			cells := cellwidth.Width(plain)
			if cells > width {
				t.Fatalf("pane %d, %s: the row measures %d cells, wider than the pane: %q",
					width, c.id, cells, plain)
			}
			marker := strings.Index(plain, "…")
			cut := priceSummary(c.text).escaped > width-foldedPrefixWidth-FoldedLabelWidth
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
			if cells != width {
				t.Errorf("pane %d, %s: a truncated row measures %d cells, want the pane's: %q",
					width, c.id, cells, plain)
			}
			markerColumns[cellwidth.Width(plain[:marker])+1] = true
		}
		if len(markerColumns) != 1 {
			t.Errorf("pane %d: the marker sits in %d different columns %v, want exactly one",
				width, len(markerColumns), markerColumns)
		}
	}
}
