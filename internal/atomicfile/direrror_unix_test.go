//go:build !windows

package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A write into a directory that cannot hold a temp file fails, and the failure
// has to name the directory. The target's own permissions are irrelevant here —
// the file may not exist yet — so a message about "the file" would send the
// reader off to check the wrong thing, find it fine, and be left guessing.
func TestWriteIntoUnwritableDirectoryNamesTheDirectory(t *testing.T) {
	root := t.TempDir()
	ro := filepath.Join(root, "ro")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) }) // TempDir removal needs it

	target := filepath.Join(ro, "new.conf")
	err := Write(target, []byte("x"), 0o600)
	if err == nil {
		t.Fatal("write into a read-only directory succeeded")
	}

	msg := err.Error()
	for _, want := range []string{"cannot write", "temporary file", "directory"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not say %q", msg, want)
		}
	}
	// The claim the message makes by omitting it: nothing was written.
	if _, statErr := os.Stat(target); statErr == nil {
		t.Errorf("the file exists although the write failed: %q", msg)
	}
}

// WriteBestEffort takes the in-place route only for a file that already exists.
// For a new file in the same directory there is nothing to fall back to, so it
// fails the same way — and says the same thing.
func TestWriteBestEffortNewFileInUnwritableDirectoryNamesTheDirectory(t *testing.T) {
	root := t.TempDir()
	ro := filepath.Join(root, "ro")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })

	target := filepath.Join(ro, "new.conf")
	inPlace, err := WriteBestEffort(target, []byte("x"), 0o600)
	if err == nil {
		t.Fatalf("write of a new file into a read-only directory succeeded (inPlace=%v)", inPlace)
	}
	if inPlace {
		t.Error("inPlace reported true although nothing was written in place")
	}
	if msg := err.Error(); !strings.Contains(msg, "directory") {
		t.Errorf("error %q does not name the directory", msg)
	}
}
