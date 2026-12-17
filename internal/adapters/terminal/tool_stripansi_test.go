package terminal

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

func TestStripANSI_ColorCodes(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "red text",
			input:    "\x1b[31mRed Text\x1b[0m",
			expected: "Red Text",
		},
		{
			name:     "green text",
			input:    "\x1b[32mGreen\x1b[0m",
			expected: "Green",
		},
		{
			name:     "bold and colored",
			input:    "\x1b[1;34mBold Blue\x1b[0m",
			expected: "Bold Blue",
		},
		{
			name:     "no escape codes",
			input:    "Plain text",
			expected: "Plain text",
		},
		{
			name:     "mixed content",
			input:    "Start \x1b[31mred\x1b[0m middle \x1b[32mgreen\x1b[0m end",
			expected: "Start red middle green end",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := stripANSI(tt.input)
			if result != tt.expected {
				t.Errorf("stripANSI(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestStripANSI_CursorMovement(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "cursor up",
			input:    "Text\x1b[1A",
			expected: "Text",
		},
		{
			name:     "clear line",
			input:    "Text\x1b[2K",
			expected: "Text",
		},
		{
			name:     "cursor position",
			input:    "\x1b[10;20HPosition",
			expected: "Position",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := stripANSI(tt.input)
			if result != tt.expected {
				t.Errorf("stripANSI(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestStripANSI_OSCSequences(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "OSC with BEL",
			input:    "Text\x1b]0;Title\x07More",
			expected: "TextMore",
		},
		{
			name:     "OSC with ST",
			input:    "Text\x1b]0;Title\x1b\\More",
			expected: "TextMore",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := stripANSI(tt.input)
			if result != tt.expected {
				t.Errorf("stripANSI(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestStripANSI_CarriageReturns(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "single CR",
			input:    "Progress: 50%\rProgress: 100%",
			expected: "Progress: 50%\nProgress: 100%",
		},
		{
			name:     "multiple CRs",
			input:    "A\rB\rC",
			expected: "A\nB\nC",
		},
		{
			name:     "CR with ANSI",
			input:    "\x1b[31mRed\x1b[0m\r\x1b[32mGreen\x1b[0m",
			expected: "Red\nGreen",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := stripANSI(tt.input)
			if result != tt.expected {
				t.Errorf("stripANSI(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

// TestExpandTabsCountsCells pins the column arithmetic: a tab draws to the next
// stop from the column reached, and the column advances by the cells a character
// draws — not by one per rune. A wide character before a tab is the case that
// separates the two: counting runes put the stop one column late per wide glyph,
// and the error carried into every stop after it on that line.
func TestExpandTabsCountsCells(t *testing.T) {
	const w = text.TabWidth
	spaces := func(n int) string { return strings.Repeat(" ", n) }
	tests := []struct {
		name, input, want string
	}{
		{"a tab opens with a full stop", "\tx", spaces(w) + "x"},
		{"the stop is the column, not a count", "a\tx", "a" + spaces(w-1) + "x"},
		{"a wide rune spends two columns", "你\tx", "你" + spaces(w-2) + "x"},
		{"two wide runes spend four", "你好\tx", "你好" + spaces(w-4) + "x"},
		{"mixed ASCII and wide", "ab你\tx", "ab你" + spaces(w-4) + "x"},
		// 你 fills two columns, so its tab ends at the first stop with a space to
		// spare: "你" + 6 + "a" is column w+1, and the next stop is 2w.
		{"stops keep coming after a wide rune", "你\ta\tb", "你" + spaces(w-2) + "a" + spaces(w-1) + "b"},
		{"a newline resets the column", "你\n\tx", "你\n" + spaces(w) + "x"},
		{"no tab is returned unchanged", "abc", "abc"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := text.ExpandTabs(tt.input); got != tt.want {
				t.Errorf("text.ExpandTabs(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// TestToolArgBlockUnfoldsFromItsOwnColumn pins the order `defaultToolRender` does
// its two jobs in. The block is drawn from the window's left edge, so a tab in it is
// priced from column 0; unfolding before the "name: " framing came off priced the
// first line's tab from behind that framing — one stop short — while every line
// below it, which starts after a newline, was priced correctly (tool_renderer.go).
func TestToolArgBlockUnfoldsFromItsOwnColumn(t *testing.T) {
	spaces := func(n int) string { return strings.Repeat(" ", n) }
	for _, tt := range []struct{ name, input, want string }{
		{"one line", "execute-command: \tif x {", spaces(text.TabWidth) + "if x {"},
		{"the lines below it agree", "execute-command: \tif x {\n\t\treturn", spaces(text.TabWidth) + "if x {\n" + spaces(2*text.TabWidth) + "return"},
		{"no framing to strip", "\tif x {", spaces(text.TabWidth) + "if x {"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := defaultToolRender(tt.input, "execute-command"); got != tt.want {
				t.Errorf("defaultToolRender(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestPrepareContent_WithANSI(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "tabs and ANSI",
			input:    "\x1b[31m\tRed\x1b[0m",
			expected: "        Red",
		},
		{
			name:     "ANSI stripped first",
			input:    "\x1b[1;32m\tText\x1b[0m",
			expected: "        Text",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := prepareContent(tt.input)
			if result != tt.expected {
				t.Errorf("prepareContent(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestColorizeTool_WithANSI(t *testing.T) {
	tests := []struct {
		name  string
		input string
		// Just verify no crash and contains expected text
		contains string
	}{
		{
			name:     "tool output with ANSI colors",
			input:    "execute-command: \x1b[31merror\x1b[0m",
			contains: "error",
		},
		{
			name:     "multiline with ANSI",
			input:    "read-file: test.txt\n\x1b[32mcontent\x1b[0m",
			contains: "content",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Prepare content first, then render through the tool input path.
			prepared := prepareContent(tt.input)
			result := defaultToolRender(prepared, "execute-command")
			// Check that the result contains the expected text. Tool
			// content renders as plain text (no ANSI styling).
			stripped := stripANSI(result)
			if !strings.Contains(stripped, tt.contains) {
				t.Errorf("defaultToolRender(%q) = %q, should contain %q", tt.input, result, tt.contains)
			}
		})
	}
}
