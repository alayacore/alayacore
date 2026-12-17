package terminal

// Tool output parsing and rendering.
// Consolidates all tool-related logic: types, parsing, and rendering.

import (
	"strings"

	"github.com/alayacore/alayacore/internal/cellwidth"
)

// ============================================================================
// Tool Status
// ============================================================================

// ToolStatus represents the execution status of a tool window.
type ToolStatus int

const (
	ToolStatusNone    ToolStatus = iota // Arguments still streaming in (spinner)
	ToolStatusSuccess                   // Tool completed successfully (plain ✓)
	ToolStatusError                     // Tool failed (plain ✗)
	ToolStatusPending                   // Executing, awaiting result (spinner)
)

// toolHeaderLabel is the fixed tool-window label shown in the header line.
// The status indicator (spinner while running, ✓/✗ when done) follows
// after one separating space: "TOOL CALL ⠋ execute-command". Hyphenated
// and not "TOOLCALL": two words stay two words, and the hyphen is the one
// ASCII joiner. It is TOOL CALL rather than TOOL because the label names the
// event, like every other label, and it is the vocabulary's own term.
const toolHeaderLabel = "TOOL CALL"

// toolLabelSep is the single space between the tool label and its status
// indicator ("TOOL CALL ⠋", "TOOL CALL ✓").
const toolLabelSep = " "

// toolLabelWithIndicator returns the fixed label-column text for a tool
// window: the label + separator space + the indicator glyph.
func toolLabelWithIndicator(dot string) string {
	return toolHeaderLabel + toolLabelSep + dot
}

// statusDot returns the tool status indicator character and the style the
// caller wants it drawn in, shown right after the "TOOL CALL" label in the
// header line ("TOOL CALL ⠋", "TOOL CALL ✓"). Both callers pass chromeStyle:
// the glyph is a mark about the row's state — one cell, the same register the
// fold marker and the pinned row's bar and count take — so it recedes from the
// text beside it and the cursor register never reaches it.
func (s ToolStatus) statusDot(indicatorStyle Style) (string, Style) {
	switch s {
	case ToolStatusSuccess:
		return "✓", indicatorStyle
	case ToolStatusError:
		return "✗", indicatorStyle
	case ToolStatusPending:
		return spinnerFrame(), indicatorStyle
	default: // ToolStatusNone — arguments still streaming in
		return spinnerFrame(), indicatorStyle
	}
}

// ============================================================================
// Rendering
// ============================================================================

// RenderDiffContent prepares a diff window's raw Content: the Content
// already has `- `, `+ `, `  ` prefixes, and the "… " prefixed rows that stand
// in for lines the block did not draw. Removed rows (`- `) are colored with
// styles.DiffRemove, added rows (`+ `) with styles.DiffAdd; the elided rows are
// chrome and take the muted color the separator above them is drawn in;
// context rows and the first line stay plain. The first line
// ("tool_name: args") is rendered as the bare argument line (no status
// indicator, no tool-name prefix — both live in the header line). styles may be
// nil — the diff then renders plain. No wrapping is performed here — the caller
// wraps the combined window content once (wrapVisualLines) so original-line
// boundaries stay hard newlines and only over-long single lines soft-wrap
// (wrapContent re-applies the per-line color on wrapped continuations).
//
// The block is unframed by defaultToolRender, which strips `name:`, one space,
// and the trailing newline — and nothing else, which is the point here: the
// block's rows are the tool's own, and its last one is a row like any other.
// Trimming the block's whitespace instead would delete that row when it is
// blank, and a blank row is the entire evidence of a blank line being added or
// removed.
func RenderDiffContent(content, name string, styles *Styles) string {
	content = defaultToolRender(content, name)

	lines := strings.Split(content, "\n")
	for i := 1; i < len(lines); i++ {
		// Rows keep their markers; changed rows carry their diff colors
		// (removed red, added green), the elided rows the chrome color, and
		// context rows stay plain.
		switch {
		case styles != nil && strings.HasPrefix(lines[i], diffMarkerRemoved):
			lines[i] = styles.DiffRemove.Render(lines[i])
		case styles != nil && strings.HasPrefix(lines[i], diffMarkerAdded):
			lines[i] = styles.DiffAdd.Render(lines[i])
		case styles != nil && strings.HasPrefix(lines[i], diffMarkerElided):
			lines[i] = styles.System.Render(lines[i])
		}
	}

	return strings.Join(lines, "\n")
}

// prepareContent normalizes content for rendering by stripping ANSI escape
// sequences and unfolding tabs: a tab draws to the next TabWidth stop, and this
// tree has to write those cells itself (constants.go → tabStop, and
// docs/tui.md → Copy fidelity on why a terminal will not).
func prepareContent(s string) string {
	s = stripANSI(s)
	s = expandTabs(s)
	return s
}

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
func expandTabs(s string) string {
	return expandTabsFrom(s, 0)
}

// expandTabsFrom is expandTabs for a string that begins at column `col` of its
// line: the column the first tab in it is priced from. The wrap calls it with the
// column a row starts at, because a row that is a continuation of a line begins
// where the rows above it left off (wrap.go → visualLine.Col), not at 0.
func expandTabsFrom(s string, col int) string {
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
			n := tabStop(col)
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

// stripANSI removes ANSI escape sequences and normalizes carriage returns.
// This prevents tool output from interfering with terminal rendering.
func stripANSI(s string) string {
	// Fast path: no escape sequences
	if !strings.Contains(s, "\x1b") && !strings.Contains(s, "\r") {
		return s
	}

	var result strings.Builder
	result.Grow(len(s))

	i := 0
	for i < len(s) {
		if s[i] == '\r' {
			// Replace carriage return with newline (handles progress bars)
			result.WriteByte('\n')
			i++
			continue
		}

		if s[i] == 0x1b && i+1 < len(s) {
			i = stripANSISequence(s, i, &result)
			continue
		}

		// Regular character
		result.WriteByte(s[i])
		i++
	}

	return result.String()
}

// stripANSISequence handles an ANSI escape sequence starting at position i.
// Returns the new position after the sequence.
func stripANSISequence(s string, i int, _ *strings.Builder) int {
	next := s[i+1]

	// CSI sequence: ESC [ <params> <command>
	if next == '[' {
		return skipUntilCommand(s, i+2)
	}

	// OSC sequence: ESC ] ... BEL or ESC ] ... ST
	if next == ']' {
		return skipUntilTerminator(s, i+2)
	}

	// Other escape sequences: skip ESC and next char
	return i + 2
}

// skipUntilCommand skips CSI parameters until the command character (0x40-0x7E).
func skipUntilCommand(s string, i int) int {
	for i < len(s) && (s[i] < 0x40 || s[i] > 0x7E) {
		i++
	}
	if i < len(s) {
		i++ // Skip the command character
	}
	return i
}

// skipUntilTerminator skips OSC sequence until BEL (0x07) or ST (ESC \).
func skipUntilTerminator(s string, i int) int {
	for i < len(s) {
		if s[i] == 0x07 {
			return i + 1
		}
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
			return i + 2
		}
		i++
	}
	return i
}
