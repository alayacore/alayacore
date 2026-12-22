package terminal

// Tool output parsing and rendering.
// Consolidates all tool-related logic: types, parsing, and rendering.

import (
	"strings"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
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
// after one separating space: "TOOL CALL ⠋ shell". Two words stay two
// words, joined by a space in this label and by the hyphen (the one ASCII
// joiner) in a name, never run together as "TOOLCALL". It is TOOL CALL
// rather than TOOL because the label names the event, like every other
// label, and it is the vocabulary's own term.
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
// context rows and the block's first line stay plain (the unfolded window body
// instead paints every diff row below its `edit /path` name line through
// styleDiffRow). styles may be nil — the diff then renders plain. No wrapping
// is performed here — the caller
// wraps the combined window content once (text.WrapVisualLines) so original-line
// boundaries stay hard newlines and only over-long single lines soft-wrap
// (text.WrapContent re-applies the per-line color on wrapped continuations).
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
		lines[i] = styleDiffRow(lines[i], styles)
	}

	return strings.Join(lines, "\n")
}

// styleDiffRow colors one diff row by its prefix: removed rows red, added rows
// green, elided rows the muted chrome color; context rows stay plain. Both the
// legacy RenderDiffContent path (from line 1) and the unfolded tool body (whose
// first line is the tool-name line, so every row in the body is a diff row) use
// it.
func styleDiffRow(line string, styles *Styles) string {
	switch {
	case styles != nil && strings.HasPrefix(line, text.DiffMarkerRemoved):
		return styles.DiffRemove.Render(line)
	case styles != nil && strings.HasPrefix(line, text.DiffMarkerAdded):
		return styles.DiffAdd.Render(line)
	case styles != nil && strings.HasPrefix(line, text.DiffMarkerElided):
		return styles.System.Render(line)
	}
	return line
}

// prepareContent normalizes content for rendering by stripping ANSI escape
// sequences and unfolding tabs: a tab draws to the next TabWidth stop, and this
// tree has to write those cells itself (constants.go → text.TabStop, and
// docs/tui.md → Copy fidelity on why a terminal will not).
func prepareContent(s string) string {
	s = stripANSI(s)
	s = text.ExpandTabs(s)
	return s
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
