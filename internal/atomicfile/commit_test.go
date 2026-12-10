package atomicfile

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func tempBeside(t *testing.T, target string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(filepath.Dir(target), filepath.Base(target)+".tmp-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("new content")); err != nil {
		t.Fatal(err)
	}
	return f
}

// The commit is the step both tools go through: the content lands, the mode the
// caller asked for is applied, and the temp file is gone — a leftover beside the
// target is a file nobody asked for, named after one that does.
func TestCommitReplacesTheTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := tempBeside(t, target)
	tmpPath := f.Name()
	if err := Commit(f, target, 0o755); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new content" {
		t.Errorf("content = %q, want %q", data, "new content")
	}
	// Windows has no permission bits to assert: os.Stat reports a file as 0666
	// there, whatever chmod was given, so the mode is a Unix claim only. The tests
	// that assert it for a whole write live in perm_unix_test.go for the same
	// reason.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o755 {
			t.Errorf("mode = %o, want 0755", perm)
		}
	}
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Errorf("temp file survived the commit (stat err = %v)", err)
	}
}

// A commit that cannot land leaves the target alone and takes its temp file with
// it: a failed write must not become litter either, and the caller's report is
// about a write that did not happen.
func TestCommitRemovesItsTempFileWhenItCannotReplace(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "occupied")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}

	f := tempBeside(t, filepath.Join(dir, "occupied.txt"))
	tmpPath := f.Name()

	err := Commit(f, target, 0o644)
	if err == nil {
		t.Fatal("Commit replaced a directory")
	}
	if msg := err.Error(); !strings.Contains(msg, target) {
		t.Errorf("error = %q, want it to name the target", msg)
	}
	if _, serr := os.Stat(tmpPath); !os.IsNotExist(serr) {
		t.Errorf("temp file left behind by a failed commit (stat err = %v)", serr)
	}
	info, serr := os.Stat(target)
	if serr != nil || !info.IsDir() {
		t.Errorf("the target was disturbed by a failed commit (stat err = %v)", serr)
	}
}
