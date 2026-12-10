//go:build !windows

package tools

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A directory this tool creates is 0755 narrowed by the umask: mkdir(2) filters
// it, so unlike a file's mode there is nothing to chmod and nothing to widen.
// Two windows, because they catch two different mistakes — umask 0 leaves the
// requested mode alone, so a wrong literal shows; umask 077 shows a chmod applied
// after creation, which bypasses the umask and hands out what it asked to keep
// private.
//
// The umask is read once and cached by internal/atomicfile, so it is pinned before
// the windows open (see docs/development-principles.md → "Test order is not a
// contract"): the warm-up write latches the inherited value.
func TestWriteFileCreatesDirsNarrowedByUmask(t *testing.T) {
	root := t.TempDir()

	if _, err := executeWriteFile(context.Background(), WriteFileInput{
		Path:    filepath.Join(root, "warm-up.txt"),
		Content: "x",
	}); err != nil {
		t.Fatalf("warm-up write: %v", err)
	}

	original := syscall.Umask(0)
	defer syscall.Umask(original)

	cases := []struct {
		name  string
		umask int
		want  os.FileMode
	}{
		{"umask 000", 0o000, 0o755},
		{"umask 077", 0o077, 0o700},
	}
	for _, c := range cases {
		syscall.Umask(c.umask)

		leaf := filepath.Join(root, c.name, "a", "b")
		if _, err := executeWriteFile(context.Background(), WriteFileInput{
			Path:    filepath.Join(leaf, "file.txt"),
			Content: "x",
		}); err != nil {
			t.Fatalf("%s: executeWriteFile: %v", c.name, err)
		}

		// Only the two components this call made are asserted on; the root and the
		// per-case label already existed and keep their own mode.
		for _, dir := range []string{filepath.Dir(leaf), leaf} {
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatalf("%s: stat %s: %v", c.name, dir, err)
			}
			if perm := info.Mode().Perm(); perm != c.want {
				t.Errorf("%s: %s mode = %o, want %o", c.name, dir, perm, c.want)
			}
		}
	}
}
