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

// ToolDisplayHandler handles display formatting for a specific tool.
type ToolDisplayHandler interface {
	// FormatCall formats the tool call for display.
	// Returns the formatted string (may contain diff markers for edit-file).
	FormatCall(input json.RawMessage) string
}

// ============================================================================
// Handler Implementations
// ============================================================================

// GenericHandler handles tools with simple one-line display.
type GenericHandler struct {
	name string
}

func (h *GenericHandler) FormatCall(input json.RawMessage) string {
	// The model's arguments are JSON; compact them to a single line so a
	// pretty-printed payload (hard newlines inside the JSON) does not show
	// line breaks mid-parameter and soft-wrap copy stays clean. Non-JSON
	// input (defensive fallback) passes through unchanged.
	var buf bytes.Buffer
	if err := json.Compact(&buf, input); err == nil {
		input = buf.Bytes()
	}
	return fmt.Sprintf("%s: %s\n", h.name, string(input))
}

// ExecuteCommandHandler handles execute-command calls.
type ExecuteCommandHandler struct{}

// dirMarker renders the workdir annotation: "[dir=<workdir>]". workdir is the
// already-escaped directory (escapeNewlines).
func dirMarker(workdir string) string {
	return "[dir=" + workdir + "]"
}

// FormatCall writes the call's workdir as a "[dir=<dir>]" line of its own, after
// the command, because where a command ran is part of what the call *is*: "ls"
// in the skill's folder and "ls" in the project are different calls, and a
// transcript showing only "ls" cannot be read back.
//
// A line of its own rather than trailing the command, and the second reason for
// that is the load-bearing one: it makes the annotation exact to find. A command
// cannot contain a line break (escapeNewlines), so this block has at most two
// lines — the first IS the command and the second IS an annotation — which is
// all the renderer needs to act on, matching nothing (see renderToolArgLine).
// Trailing the command, "[dir=" would have to be looked for, and a command that
// merely contains it would be taken for the annotation: a glob
// ("ls /tmp/[dir=*]"), or one that happens to end in "]" as well
// ("echo [dir=/x]"). How the two lines are drawn is docs/tui.md → "Tool Result
// Separator".
func (h *ExecuteCommandHandler) FormatCall(input json.RawMessage) string {
	var args tools.ExecuteCommandInput
	if err := json.Unmarshal(input, &args); err != nil {
		return "execute-command: <parse error>"
	}
	text := escapeNewlines(args.Command)
	if args.WorkDir != "" {
		text += "\n" + dirMarker(escapeNewlines(args.WorkDir))
	}
	return fmt.Sprintf("execute-command: %s\n", text)
}

// ReadFileHandler handles read-file calls.
type ReadFileHandler struct{}

func (h *ReadFileHandler) FormatCall(input json.RawMessage) string {
	var args tools.ReadFileInput
	if err := json.Unmarshal(input, &args); err != nil {
		return "read-file: <parse error>"
	}

	parts := []string{args.Path}
	if args.StartLine > 0 {
		parts = append(parts, fmt.Sprintf("start=%d", args.StartLine))
	}
	if args.NumLines > 0 {
		parts = append(parts, fmt.Sprintf("count=%d", args.NumLines))
	}
	return fmt.Sprintf("read-file: %s\n", strings.Join(parts, ", "))
}

// WriteFileHandler handles write-file calls.
type WriteFileHandler struct{}

func (h *WriteFileHandler) FormatCall(input json.RawMessage) string {
	var args tools.WriteFileInput
	if err := json.Unmarshal(input, &args); err != nil {
		return "write-file: <parse error>"
	}

	if args.Content == "" {
		// Empty content — just show the path
		return fmt.Sprintf("write-file: %s\n", args.Path)
	}
	return fmt.Sprintf("write-file: %s\n%s", args.Path, args.Content)
}

// EditFileHandler handles edit-file calls with diff display.
type EditFileHandler struct{}

func (h *EditFileHandler) FormatCall(input json.RawMessage) string {
	var args tools.EditFileInput
	if err := json.Unmarshal(input, &args); err != nil {
		return "edit-file: <parse error>"
	}

	if args.OldString == "" && args.NewString == "" {
		// Empty content — just show the path
		return fmt.Sprintf("edit-file: %s\n", args.Path)
	}

	rows := text.ComputeDiff(strings.Split(args.OldString, "\n"), strings.Split(args.NewString, "\n"))

	lines := make([]string, 0, len(rows)+1)
	lines = append(lines, fmt.Sprintf("edit-file: %s", args.Path))
	for _, row := range rows {
		lines = append(lines, row.Spell())
	}

	return strings.Join(lines, "\n")
}

// SearchContentHandler handles search-content calls.
type SearchContentHandler struct{}

func (h *SearchContentHandler) FormatCall(input json.RawMessage) string {
	var args tools.SearchContentInput
	if err := json.Unmarshal(input, &args); err != nil {
		return "search-content: <parse error>"
	}

	var parts []string

	// Pattern and path
	part := args.Pattern
	if args.Path != "" {
		part += " in " + args.Path
	}
	parts = append(parts, part)

	// FileType and/or Glob
	switch {
	case args.FileType != "" && args.Glob != "":
		parts = append(parts, fmt.Sprintf("for %s files (%s)", args.FileType, args.Glob))
	case args.FileType != "":
		parts = append(parts, fmt.Sprintf("for %s files", args.FileType))
	case args.Glob != "":
		parts = append(parts, fmt.Sprintf("matching %s", args.Glob))
	}

	// Modifiers
	if args.IgnoreCase {
		parts = append(parts, "ignoring case")
	}
	if args.MaxLines > 0 {
		parts = append(parts, fmt.Sprintf("limit %d", args.MaxLines))
	}

	return fmt.Sprintf("search-content: %s\n", strings.Join(parts, ", "))
}

// ============================================================================
// Handler Registry
// ============================================================================

// ToolHandlers maps tool names to their display handlers.
var ToolHandlers = map[string]ToolDisplayHandler{
	"execute-command": &ExecuteCommandHandler{},
	"read-file":       &ReadFileHandler{},
	"write-file":      &WriteFileHandler{},
	"edit-file":       &EditFileHandler{},
	"search-content":  &SearchContentHandler{},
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

func escapeNewlines(s string) string {
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\t", "\\t")
	return s
}

// ============================================================================
// Tool Renderer — per-tool rendering of tool call input
// ============================================================================
