//go:build !windows

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An edit cannot be staged beside a file whose directory is read-only, and the
// refusal has to say what state the file is in — a clean refusal and write's
// in-place failure carry the same IO error, and only the message distinguishes
// them.
//
// An unwritable directory is the fixture because it is how this is reached in
// practice (a root-owned tree, a vendored one), so no root and no mocking.
func TestEditRefusalInReadOnlyDirSaysTheFileIsUnchanged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: an unwritable directory is still writable")
	}

	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "app.conf")
	const original = "original"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	_, err := executeEdit(context.Background(), EditInput{Path: path, OldString: "original", NewString: "updated"})
	if err == nil {
		t.Fatal("edit succeeded in a read-only directory")
	}
	if !strings.Contains(err.Error(), "the file is unchanged") {
		t.Errorf("error = %q, want it to state the file is unchanged", err.Error())
	}

	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != original {
		t.Errorf("content = %q, want the untouched %q", data, original)
	}
}
