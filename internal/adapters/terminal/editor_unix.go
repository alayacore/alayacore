//go:build !windows

package terminal

// defaultEditors is the list of editor binaries to try when $EDITOR is not set,
// most vi-like first: the platform's `editor` alternative, then vi itself, then
// its BSD descendant, then vim. Ordered by preference per OS.
var defaultEditors = []string{"editor", "vi", "nvi", "vim"}

// editorStartError has nothing to refuse off Windows: a shebang script with an
// exec bit is a program the kernel starts like any other. The platform case is
// editor_windows.go's.
func editorStartError(string) error { return nil }
