package text

import (
	"strings"

	"github.com/alayacore/alayacore/internal/cellwidth"
)

// Tab width expansion (standard terminal convention).
const (
	TabWidth = 8
)

// expandTabs converts tabs to spaces, spending each one as the cells it draws:
// the distance from the column reached to the next TabWidth stop.
//
// The column advances by CELLS, not by runes. A wide character draws two columns
// and moves the column two, so a line of CJK text before a tab needs two fewer
// spaces than its rune count would suggest — counting runes left the tab's stop
// one column late per wide glyph, and the error carried into every stop after it
// on that line.
//
// A string with no tab in it is returned as it is: the walk below rebuilds
// through a Builder cluster by cluster, and the summary paths call this on whole
// messages that almost never contain a tab.
//
// This is for rows that are not drawn from screen column 0 — chrome after a
// prefix, a boxed dialog, a table cell — and for any row a terminal would have to
// PAINT without writing: HT is a control function (ECMA-48), so the cells a tab
// skips keep whatever the screen already held there, and this renderer overwrites
// rows instead of clearing them.
func ExpandTabs(s string) string {
	return ExpandTabsFrom(s, 0)
}

// expandTabsFrom is expandTabs for a string that begins at column `col` of its
// line: the column the first tab in it is priced from. The wrap calls it with the
// column a row starts at, because a row that is a continuation of a line begins
// where the rows above it left off (wrap.go → visualLine.Col), not at 0.
func ExpandTabsFrom(s string, col int) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var result strings.Builder
	// A tab becomes at least one space and every other cluster is copied, so the
	// input's length is a lower bound on the result — the same bound stripANSI
	// below sizes its builder from.
	result.Grow(len(s))
	cellwidth.Walk(s, func(text string, cells int) bool {
		switch text {
		case "\t":
			n := TabStop(col)
			result.WriteString(strings.Repeat(" ", n))
			col += n
		case "\n":
			result.WriteByte('\n')
			col = 0
		default:
			result.WriteString(text)
			col += cells
		}
		return true
	})
	return result.String()
}

// tabStop is the cells a tab draws from the column reached: the distance to the
// next TabWidth stop. It is the whole of the rule, and the two places that need
// it call it — the input field's walk (a line's own column) and ExpandTabs (a
// rendered row's).
func TabStop(col int) int { return TabWidth - col%TabWidth }
