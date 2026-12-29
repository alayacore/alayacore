package terminal

// Tool display handlers for formatting tool calls and results.
// Each tool has a handler that knows how to format its display.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
	"github.com/alayacore/alayacore/internal/tools"
)

// ToolCallDisplay is a formatted tool call: the argument block the window
// body draws (its first line is the one-line parameters that ride the muted
// tool-name line for read/edit/write and generic tools; line breaks inside it
// are content, shown as lines when the window is unfolded) and, for a shell
// call that named a workdir, the annotation — carried as a field of its own
// rather than a line the renderer has to find in the command text, drawn
// beside the tool name on the unfolded name line, and last in full()'s copy
// text.
type ToolCallDisplay struct {
	Block      string
	Annotation string
}

// full returns the display as one string with the annotation as its last line:
// the form ToolInfo.Input carries for the confirm preview, the editor and the
// window's copied content.
func (d ToolCallDisplay) full() string {
	if d.Annotation == "" {
		return d.Block
	}
	if strings.HasSuffix(d.Block, "\n") {
		return d.Block + d.Annotation + "\n"
	}
	return d.Block + "\n" + d.Annotation + "\n"
}

// toolOutputRow is one content item of a tool result, as its window draws it:
// a text item carries its text, a media item carries the badge a user message's
// attachment is drawn with (mediaBadge, the attachment register). Exactly one of
// the two is set — badge nil means the row is text.
//
// Which rows are badges comes from the frame's content items, never from a
// row's text: a shell output that prints the words "📷 Image" is text and stays
// text. That is the same reason shell's workdir is an annotation of its own
// rather than a line recognized inside the command (ShellHandler.FormatCall).
type toolOutputRow struct {
	text  string
	badge *mediaBadge
}

// ToolDisplayHandler handles display formatting for a specific tool.
type ToolDisplayHandler interface {
	// FormatCall formats the tool call for display: the argument block and
	// the annotation (shell's workdir, else ""), which the unfolded body draws
	// beside the tool name and full() carries last. A diff for edit lives in
	// the block.
	FormatCall(input json.RawMessage) ToolCallDisplay
}

// ============================================================================
// Handler Implementations
// ============================================================================

// GenericHandler handles tools with simple one-line display.
type GenericHandler struct {
	name string
}

func (h *GenericHandler) FormatCall(input json.RawMessage) ToolCallDisplay {
	// The model's arguments are JSON; compact them to a single line so a
	// pretty-printed payload (hard newlines inside the JSON) does not show
	// line breaks mid-parameter and soft-wrap copy stays clean. Non-JSON
	// input (defensive fallback) passes through unchanged.
	var buf bytes.Buffer
	if err := json.Compact(&buf, input); err == nil {
		input = buf.Bytes()
	}
	return ToolCallDisplay{Block: fmt.Sprintf("%s: %s\n", h.name, string(input))}
}

// ShellHandler handles shell calls.
type ShellHandler struct{}

// dirMarker renders the workdir annotation: "workdir = <workdir>". workdir is
// the already-escaped directory (escapeNewlines).
func dirMarker(workdir string) string {
	return "workdir = " + workdir
}

// FormatCall writes the call's workdir as the call's annotation — a
// "workdir = <dir>" value of its own, drawn beside the tool name on the
// unfolded body's first line ("shell workdir = <dir>") — because where a
// command ran is part of what the call *is*: "ls" in the skill's folder and
// "ls" in the project are different calls, and a transcript showing only "ls"
// cannot be read back.
//
// The annotation is its own field of the display, not a line the renderer has
// to tell from the command: nothing is matched in the text, so a command that
// merely contains the same "workdir = …" text (an echo of those words, say) is
// never taken for it, and a multi-line command cannot push the annotation off
// its row. The command keeps the line breaks the call wrote — the unfolded
// window draws them as rows of their own, while the folded row flattens them to
// the one-line summary it has always shown. How the annotation is drawn is
// docs/tui.md → "Tool Result Separator".
func (h *ShellHandler) FormatCall(input json.RawMessage) ToolCallDisplay {
	var args tools.ShellInput
	if err := json.Unmarshal(input, &args); err != nil {
		return ToolCallDisplay{Block: "shell: <parse error>"}
	}
	d := ToolCallDisplay{Block: fmt.Sprintf("shell: %s\n", args.Command)}
	if args.WorkDir != "" {
		d.Annotation = dirMarker(escapeNewlines(args.WorkDir))
	}
	return d
}

// ReadHandler handles read calls.
type ReadHandler struct{}

func (h *ReadHandler) FormatCall(input json.RawMessage) ToolCallDisplay {
	var args tools.ReadInput
	if err := json.Unmarshal(input, &args); err != nil {
		return ToolCallDisplay{Block: "read: <parse error>"}
	}

	parts := []string{args.Path}
	if args.StartLine > 0 {
		parts = append(parts, fmt.Sprintf("start = %d", args.StartLine))
	}
	if args.NumLines > 0 {
		parts = append(parts, fmt.Sprintf("count = %d", args.NumLines))
	}
	return ToolCallDisplay{Block: fmt.Sprintf("read: %s\n", strings.Join(parts, ", "))}
}

// WriteHandler handles write calls.
type WriteHandler struct{}

func (h *WriteHandler) FormatCall(input json.RawMessage) ToolCallDisplay {
	var args tools.WriteInput
	if err := json.Unmarshal(input, &args); err != nil {
		return ToolCallDisplay{Block: "write: <parse error>"}
	}

	if args.Content == "" {
		// Empty content — just show the path
		return ToolCallDisplay{Block: fmt.Sprintf("write: %s\n", args.Path)}
	}
	return ToolCallDisplay{Block: fmt.Sprintf("write: %s\n%s", args.Path, args.Content)}
}

// EditHandler handles edit calls with diff display.
type EditHandler struct{}

func (h *EditHandler) FormatCall(input json.RawMessage) ToolCallDisplay {
	var args tools.EditInput
	if err := json.Unmarshal(input, &args); err != nil {
		return ToolCallDisplay{Block: "edit: <parse error>"}
	}

	if args.OldString == "" && args.NewString == "" {
		// Empty content — just show the path
		return ToolCallDisplay{Block: fmt.Sprintf("edit: %s\n", args.Path)}
	}

	rows := text.ComputeDiff(strings.Split(args.OldString, "\n"), strings.Split(args.NewString, "\n"))

	lines := make([]string, 0, len(rows)+1)
	lines = append(lines, fmt.Sprintf("edit: %s", args.Path))
	for _, row := range rows {
		lines = append(lines, row.Spell())
	}

	return ToolCallDisplay{Block: strings.Join(lines, "\n")}
}

// ============================================================================
// Handler Registry
// ============================================================================

// ToolHandlers maps tool names to their display handlers.
var ToolHandlers = map[string]ToolDisplayHandler{
	"read":  &ReadHandler{},
	"edit":  &EditHandler{},
	"write": &WriteHandler{},
	"shell": &ShellHandler{},
}

// GetHandler returns the handler for a tool, or a generic fallback.
func GetHandler(toolName string) ToolDisplayHandler {
	if h, ok := ToolHandlers[toolName]; ok {
		return h
	}
	// Fallback generic handler
	return &GenericHandler{name: toolName}
}

// ============================================================================
// Helpers
// ============================================================================

// escapeNewlines renders a value that is drawn on a single line — shell's
// workdir annotation, and the folded row's summary of a command — with its
// newlines and tabs spelled as \n and \t. A command's own text is not escaped:
// the unfolded block keeps the breaks the call wrote, and the folded summary
// calls this itself.
func escapeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\t", "\\t")
	return s
}

// ============================================================================
// Tool Renderer — per-tool rendering of tool call input
// ============================================================================
