//go:build windows

package terminal

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
)

// defaultEditors is the list of editor binaries to try when $EDITOR is not set.
// Ordered by preference per OS.
var defaultEditors = []string{"vim", "notepad"}

// editorStartError reports the one editor Windows cannot start as given: a
// batch shim, which LookPath reaches from a bare name (`code` → `code.cmd`).
//
// A batch file is not a program Windows can start — CreateProcess runs
// executables, and cmd.exe is what runs a .cmd/.bat — and exec's failure for
// one ("%1 is not a valid Win32 application") names neither the cause nor the
// fix. Running the shim would mean going through cmd.exe, and with it a second
// quoting dialect (cmd.exe does not read the CommandLineToArgvW line
// exec.Command builds), %VAR% expansion inside quotes, and cmd's "Terminate
// batch job (Y/N)?" prompt on Ctrl+C. Pointing at the executable is the cheaper
// answer, so the message says so.
func editorStartError(editor string) error {
	resolved := editor
	if path, err := exec.LookPath(editor); err == nil {
		resolved = path
	}
	switch strings.ToLower(filepath.Ext(resolved)) {
	case ".cmd", ".bat":
		// The path is printed as it is, not %q: a Windows path quoted by %q
		// comes back with every backslash doubled.
		return fmt.Errorf("$EDITOR resolves to a batch script (%s), which Windows cannot start directly — point it at the .exe the script runs instead", resolved)
	}
	return nil
}
