package terminal

// External editor support: opening $EDITOR for multi-line input,
// display viewing, queue item editing, and file editing.

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
)

// ============================================================================
// Editor Action Types
// ============================================================================

// ============================================================================
// Editor Message Helpers
// ============================================================================

// errEditorNotFound is returned when no text editor binary is found.
func errEditorNotFound() error {
	return fmt.Errorf("no editor found (tried: %s; set $EDITOR to override)", strings.Join(defaultEditors, ", "))
}

// ============================================================================
// Editor
// ============================================================================

// Editor handles external editor operations
type Editor struct {
	tempFilePrefix string
}

// NewEditor creates a new editor handler
func NewEditor() *Editor {
	return &Editor{
		tempFilePrefix: "alayacore-input-*.txt",
	}
}

// Open opens an external editor for multi-line input.
func (e *Editor) Open(currentContent string) elm.Cmd {
	return e.openWithAction(currentContent, elm.EditorActionUpdateInput)
}

// OpenForDisplay opens an external editor to view display window content.
// Content is NOT read back — this is a view-only operation.
func (e *Editor) OpenForDisplay(content string) elm.Cmd {
	return e.openWithAction(content, elm.EditorActionNone)
}

// openWithAction is the shared implementation for all editor operations
// that require temp file creation (input, display viewing).
func (e *Editor) openWithAction(content string, action elm.EditorAction) elm.Cmd {
	editorCmd := getEditorCommand(os.Getenv("EDITOR"))

	if editorCmd == "" {
		return func() elm.Msg {
			return elm.EditorFinishedMsg{Err: errEditorNotFound(), Action: action}
		}
	}

	cmd, args := splitEditorCmd(editorCmd)

	// The content travels in the message (not on the shared Editor): the
	// temp file is created later in handleEditorStart, and a value message
	// cannot be clobbered by a second editor request.
	return func() elm.Msg {
		return elm.EditorStartMsg{
			EditorCmd:  cmd,
			EditorArgs: args,
			Action:     action,
			Content:    content,
		}
	}
}

// createTempFile creates a temp file with the given content.
// This is called lazily when the editor is actually executed.
func (e *Editor) createTempFile(content string) (string, error) {
	tmpFile, err := os.CreateTemp("", e.tempFilePrefix)
	if err != nil {
		return "", err
	}
	tmpFileName := tmpFile.Name()

	if content != "" {
		if _, err := tmpFile.WriteString(content); err != nil {
			tmpFile.Close()
			os.Remove(tmpFileName)
			return "", err
		}
	}
	tmpFile.Close()

	return tmpFileName, nil
}

// ============================================================================
// Editor Helpers
// ============================================================================

// handleEditorStart handles the lazy start of the external editor.
// Temp file is created here, ensuring cleanup happens properly.
func (m Terminal) handleEditorStart(msg elm.EditorStartMsg) (Terminal, elm.Cmd) {
	tmpFileName, err := m.editor.createTempFile(msg.Content)
	if err != nil {
		return m, func() elm.Msg {
			return elm.DisplayErrorMsg{
				Message: fmt.Sprintf("Failed to create temp file: %v", err),
			}
		}
	}

	cmdArgs := append([]string{tmpFileName}, msg.EditorArgs...)
	//nolint:gosec // G204: Editor command from user config is intentional
	cmd := exec.Command(msg.EditorCmd, cmdArgs...)

	// ExecProcess (module 5) suspends the TUI — exit alt screen, restore
	// cooked mode — while the editor runs in the foreground, then re-enters
	// raw mode + alt screen and repaints. The result message is delivered
	// after re-acquisition.
	return m, elm.ExecProcess(cmd, func(err error) elm.Msg {
		defer os.Remove(tmpFileName)

		result := elm.EditorFinishedMsg{
			Err:    err,
			Action: msg.Action,
		}

		if err != nil {
			return result
		}

		// For view-only (display), don't read content back
		if msg.Action == elm.EditorActionNone {
			return result
		}

		content, readErr := os.ReadFile(tmpFileName)
		if readErr != nil {
			result.Err = readErr
			return result
		}

		result.Content = string(content)
		return result
	})
}

func getEditorCommand(editorCmd string) string {
	if editorCmd != "" {
		return editorCmd
	}

	for _, editor := range defaultEditors {
		path, err := exec.LookPath(editor)
		if err == nil {
			return path
		}
	}

	return ""
}

// splitEditorCmd splits an editor command string into the executable and its arguments.
// For example, "code --wait" becomes ("code", ["--wait"]).
func splitEditorCmd(editorCmd string) (string, []string) {
	parts := strings.Fields(editorCmd)
	if len(parts) == 0 {
		return "", nil
	}
	return parts[0], parts[1:]
}
