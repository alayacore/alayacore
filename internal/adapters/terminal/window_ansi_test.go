package terminal

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// TestWindow_WithANSIContent verifies that text and tool-call input render
// with ANSI escape sequences stripped. Tool output is covered by
// TestToolOutputANSIStripped.
func TestWindow_WithANSIContent(t *testing.T) {
	styles := DefaultStyles()

	tests := []struct {
		name     string
		tag      string
		content  string
		expected string // Expected text after ANSI stripping (lipgloss ANSI is OK)
	}{
		{
			name:     "tool call with ANSI in command",
			tag:      wire.TagAssistantF,
			content:  "execute-command: echo \x1b[31mtest\x1b[0m",
			expected: "echo test", // tool indicator and tool name live in the header line
		},
		{
			name:     "text with embedded ANSI",
			tag:      tagAssistantText,
			content:  "Here is \x1b[1mbold\x1b[0m text",
			expected: "Here is bold text",
		},
		{
			name:     "reasoning with OSC sequence",
			tag:      tagAssistantReasoning,
			content:  "Thinking\x1b]0;Title\x07...",
			expected: "Thinking...",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := NewWindow("test-window", tt.tag, styles)
			if tt.tag == wire.TagAssistantF {
				// Real tool windows carry a name — the renderer needs it to
				// strip the "name: " prefix from the input.
				w.SetRendererForTool("execute-command", "")
			}
			w.AppendContent(tt.content)

			// Render the window inner content (without border)
			lines, _ := w.renderer.BuildInner(80, false, styles)
			result := text.JoinVisualLines(lines)

			// Strip lipgloss ANSI to check the actual text content
			resultStripped := stripANSI(result)

			if resultStripped != tt.expected {
				t.Errorf("Window render for tag %s:\n  got:  %q\n  want: %q",
					tt.tag, resultStripped, tt.expected)
			}
		})
	}
}

// TestToolOutputANSIStripped: command output may carry ANSI sequences; the
// tool window renders its result as plain text, header and status aside.
func TestToolOutputANSIStripped(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"read-file result", "File content with \x1b[31mred text\x1b[0m", "File content with red text"},
		{"execute-command result", "Command output:\n\x1b[32mSuccess\x1b[0m\nDone", "Command output:\nSuccess\nDone"},
		{"write-file result", "Writing\x1b[2K\rComplete", "Writing\nComplete"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wb := NewWindowBuffer(80, DefaultStyles())
			wb.HandleToolInputEvent(protocol.ToolInputData{
				CallID: "t1",
				Name:   "execute-command",
				Input:  json.RawMessage("execute-command: ls"),
			}, 0)
			wb.HandleToolOutput("t1", tc.content, false, 0)
			wb.ToggleFold(0)

			rendered := wb.GetAll(-1, false)
			plain := stripANSI(rendered)
			if !strings.Contains(plain, tc.want) {
				t.Errorf("tool output = %q, want it to contain %q", plain, tc.want)
			}
			// The result body is plain: no SGR sits between the separator's
			// newline and the first character of what the tool printed.
			if !strings.Contains(rendered, "\n"+tc.want) {
				t.Errorf("tool output body should be unstyled, got %q", rendered)
			}
		})
	}
}

// TestWindow_PreservesLipglossColors verifies that lipgloss styling is preserved
func TestWindow_PreservesLipglossColors(t *testing.T) {
	styles := DefaultStyles()

	tests := []struct {
		name            string
		tag             string
		content         string
		shouldHaveColor bool // Should the rendered output contain ANSI codes?
	}{
		{
			name:            "tool call is plain text",
			tag:             wire.TagAssistantF,
			content:         "execute-command: echo test",
			shouldHaveColor: false, // tool args render as plain text
		},
		{
			name:            "text assistant is plain text",
			tag:             tagAssistantText,
			content:         "Hello world",
			shouldHaveColor: false, // streaming content carries no styling (markdown tables are plain text too)
		},
		{
			name:            "reasoning is plain text",
			tag:             tagAssistantReasoning,
			content:         "Thinking...",
			shouldHaveColor: false, // streaming content carries no styling
		},
		{
			name:            "system error is plain text",
			tag:             TagWindowSE,
			content:         "Error occurred",
			shouldHaveColor: false, // unfolded system windows render as plain text
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := NewWindow("test-window", tt.tag, styles)
			if tt.tag == wire.TagAssistantF {
				w.SetRendererForTool("execute-command", "")
			}
			w.AppendContent(tt.content)

			// Render the window inner content (without border)
			lines, _ := w.renderer.BuildInner(80, false, styles)
			result := text.JoinVisualLines(lines)

			// Check if result contains ANSI codes
			hasColor := containsANSI(result)

			if tt.shouldHaveColor && !hasColor {
				t.Errorf("Expected styled output with ANSI codes, but got none: %q", result)
			}
			if !tt.shouldHaveColor && hasColor {
				t.Errorf("Expected no ANSI codes, but got: %q", result)
			}
		})
	}
}

// containsANSI checks if a string contains any ANSI escape sequences
func containsANSI(s string) bool {
	return strings.Contains(s, "\x1b[")
}

// TestWindow_DiffContentWithANSI verifies that edit-file windows handle ANSI
func TestWindow_DiffContentWithANSI(t *testing.T) {
	// Use actual escape characters (not literal \x1b)
	oldLine := "\x1b[31mold line\x1b[0m"
	newLine := "\x1b[32mnew line\x1b[0m"
	content := "edit-file: /tmp/test.txt\n- " + oldLine + "\n+ " + newLine + "\n  unchanged"

	styles := DefaultStyles()
	result := RenderDiffContent(content, "edit-file", styles)

	// Strip the output's ANSI (input ANSI is stripped by prepareContent;
	// the rendered rows carry their own diff colors) to check the text.
	resultStripped := stripANSI(result)

	// Should contain the text without the embedded ANSI from input; the
	// first line shows the bare argument (no tool indicator, no tool-name
	// prefix). Context rows stay plain.
	expected := "/tmp/test.txt\n- old line\n+ new line\n  unchanged"

	if resultStripped != expected {
		t.Errorf("DiffContent:\n  got:  %q\n  want: %q", resultStripped, expected)
	}
	// Removed rows are red, added rows are green — the diff keeps colors.
	if !strings.Contains(result, "\x1b[") {
		t.Errorf("diff rows should carry colors, got %q", result)
	}
	if !strings.Contains(result, styles.DiffRemove.Render("- old line")) {
		t.Errorf("removed row should carry the DiffRemove color, got %q", result)
	}
	if !strings.Contains(result, styles.DiffAdd.Render("+ new line")) {
		t.Errorf("added row should carry the DiffAdd color, got %q", result)
	}
	// Context rows stay plain (no SGR wrapping around them).
	if !strings.Contains(result, "\n  unchanged") {
		t.Errorf("context row should be plain text, got %q", result)
	}
}

// TestWindow_WriteFileContentStaysPlain: write-file's input is the RAW
// file content being written — not a diff. Lines starting with "- " or
// "+ " (markdown lists, script args, …) are literal content and must NOT
// be colored as diff rows. Only edit-file's model-generated diff carries
// the -/+ colors.
func TestWindow_WriteFileContentStaysPlain(t *testing.T) {
	styles := DefaultStyles()
	wb := NewWindowBuffer(80, styles)
	content := "write-file: /tmp/notes.md\n- item one\n+ item two\n  plain line"
	wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "t1", Name: "write-file", Input: json.RawMessage(content)}, 0)
	wb.ToggleFold(0)

	rendered := wb.GetAll(-1, false)
	if strings.Contains(rendered, styles.DiffRemove.Render("- item one")) {
		t.Errorf("write-file '- ' row must not carry the diff color: %q", rendered)
	}
	if strings.Contains(rendered, styles.DiffAdd.Render("+ item two")) {
		t.Errorf("write-file '+ ' row must not carry the diff color: %q", rendered)
	}
	plain := stripANSI(rendered)
	if !strings.Contains(plain, "- item one") || !strings.Contains(plain, "+ item two") {
		t.Errorf("write-file content should be visible: %q", plain)
	}
}
