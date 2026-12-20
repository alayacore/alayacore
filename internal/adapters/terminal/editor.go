package terminal

// External editor support: opening $EDITOR for multi-line input,
// display viewing, queue item editing, and file editing.

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unicode"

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
	// Refuse an editor this OS cannot start before the temp file exists and
	// before the terminal is handed over: the handoff would exit the alt
	// screen and come back for a launch that cannot happen, and exec's own
	// failure for it would not say what to change (editorStartError does).
	if err := editorStartError(msg.EditorCmd); err != nil {
		return m, func() elm.Msg {
			return elm.DisplayErrorMsg{Message: fmt.Sprintf("Editor error: %v", err)}
		}
	}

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

// splitEditorCmd splits an editor command string into the executable and its
// arguments. For example, "code --wait" becomes ("code", ["--wait"]).
//
// $EDITOR is usually a path, and a path can contain spaces on any OS
// (`C:\Program Files\Vim\vim91\vim.exe`, a mac app bundle, a home directory
// named `My Programs`), so whitespace cannot decide where the program ends
// until the value is known not to be a program: the whole value is tried
// first. One quoted run is the value it quotes (`set EDITOR="code --wait"`
// keeps the quotes, and so does an .env line), and a value exec.LookPath
// resolves is that program, spaces and all. Everything else is a command line,
// split at whitespace outside quotes; a quoted run is one token with the quotes
// off, and backslashes are literal, because a Windows path is mostly
// backslashes and has nothing there to escape.
func splitEditorCmd(editorCmd string) (string, []string) {
	editorCmd = strings.TrimSpace(editorCmd)
	if editorCmd == "" {
		return "", nil
	}

	// One quoted run is the value inside it, read the same way: `"code --wait"`
	// is the command line `code --wait`, and `"C:\dir with space\vim.exe"` the
	// path.
	if inner, ok := unquoteWhole(editorCmd); ok {
		return splitEditorCmd(inner)
	}

	// A program the value names as it stands — a path with spaces, or a bare
	// name to resolve on PATH — is the whole value. The path LookPath answers
	// with is returned, not the input: it is the resolved executable, as
	// $EDITOR="vim" expects.
	if path, err := exec.LookPath(editorCmd); err == nil {
		return path, nil
	}

	// Non-empty and not one quoted run, so there is at least one token.
	parts := splitQuoted(editorCmd)
	return parts[0], parts[1:]
}

// unquoteWhole reports whether s is one quoted run — an opening quote whose
// match ends s — and returns what it quotes. `"a" "b"` is not one: the first
// quote closes before the end.
func unquoteWhole(s string) (string, bool) {
	if len(s) < 2 || (s[0] != '"' && s[0] != '\'') {
		return "", false
	}
	if strings.IndexByte(s[1:], s[0]) != len(s)-2 {
		return "", false
	}
	return s[1 : len(s)-1], true
}

// splitQuoted splits a command line at whitespace outside quotes, keeping a
// quoted run in one token and dropping the quotes. Backslashes are literal (see
// splitEditorCmd).
func splitQuoted(cmd string) []string {
	var (
		parts   []string
		token   strings.Builder
		quote   rune // the open quote, 0 when outside one
		started bool // a token has begun (a quote begins one, even empty)
	)
	for _, r := range cmd {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			token.WriteRune(r)
		case r == '"' || r == '\'':
			quote = r
			started = true
		case unicode.IsSpace(r):
			if started {
				parts = append(parts, token.String())
				token.Reset()
				started = false
			}
		default:
			token.WriteRune(r)
			started = true
		}
	}
	if started {
		parts = append(parts, token.String())
	}
	return parts
}
