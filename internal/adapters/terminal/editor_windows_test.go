//go:build windows

package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
)

// TestEditorStartErrorRefusesBatchScripts: the refusal names the shim as it is
// (no doubled backslashes from %q) and says where to point $EDITOR; an
// executable, or anything with another extension, passes. A path that does not
// exist still refuses on its extension — LookPath fails, the input is the
// resolved path, and the message is the same one.
func TestEditorStartErrorRefusesBatchScripts(t *testing.T) {
	for _, editor := range []string{
		`C:\Users\me\AppData\Local\Programs\Microsoft VS Code\bin\code.cmd`,
		`C:\tools\vim\vim.BAT`,
	} {
		err := editorStartError(editor)
		if err == nil {
			t.Fatalf("editorStartError(%q) = nil, want a refusal", editor)
		}
		if !strings.Contains(err.Error(), editor) || !strings.Contains(err.Error(), "$EDITOR") {
			t.Errorf("editorStartError(%q) = %q, want the path as given and the fix", editor, err)
		}
	}

	for _, editor := range []string{
		`C:\Program Files\Vim\vim91\vim.exe`,
		`C:\Program Files\Notepad++\notepad++.exe`,
		`/usr/bin/vim`,
		"",
	} {
		if err := editorStartError(editor); err != nil {
			t.Errorf("editorStartError(%q) = %v, want nil", editor, err)
		}
	}
}

// TestEditorStartErrorResolvesBatchShim: `code` on PATH on Windows is the
// code.cmd shim, so the refusal is decided after LookPath, not on the name the
// user typed — which is the input editorStartError is handed. The case only
// exists where the OS is, so the test runs in CI's Windows job and not on a
// developer's Linux machine.
func TestEditorStartErrorResolvesBatchShim(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "code.cmd"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "code2.exe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := editorStartError("code")
	if err == nil {
		t.Fatal(`editorStartError("code") = nil, want a refusal for the .cmd shim LookPath finds`)
	}
	if !strings.Contains(err.Error(), "code.cmd") {
		t.Errorf(`editorStartError("code") = %q, want it to name the resolved shim`, err)
	}

	if err := editorStartError("code2"); err != nil {
		t.Errorf(`editorStartError("code2") = %v, want nil for an .exe`, err)
	}
}

// TestEditorStartRefusesBatchShimThroughUpdate: the refusal reaches the screen
// as the DisplayErrorMsg every other editor failure uses, and it is decided in
// handleEditorStart — before the temp file exists and before the terminal handoff
// (ExecProcess), so the alt screen never blinks for a launch that cannot happen.
func TestEditorStartRefusesBatchShimThroughUpdate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "code.cmd"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	terminal := testTUI()
	_, cmd := terminal.Update(elm.EditorStartMsg{EditorCmd: "code", Action: elm.EditorActionUpdateInput})
	if cmd == nil {
		t.Fatal("Update returned no command")
	}
	msg := cmd()
	errMsg, ok := msg.(elm.DisplayErrorMsg)
	if !ok {
		t.Fatalf("cmd() produced %T, want elm.DisplayErrorMsg", msg)
	}
	if !strings.Contains(errMsg.Message, "code.cmd") {
		t.Errorf("message = %q, want it to name the resolved shim", errMsg.Message)
	}
}
