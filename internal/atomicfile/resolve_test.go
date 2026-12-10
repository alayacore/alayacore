package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

// A link that can be followed keeps naming the file it was made for: the write
// lands in the target and the link survives. This is the layout the resolution
// exists to protect — a config file symlinked out of a dotfiles repository.
func TestResolveFollowsALink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.conf")
	link := filepath.Join(dir, "link.conf")
	if err := os.WriteFile(real, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlink(t, real, link)

	resolved, err := Resolve(link)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", link, err)
	}
	if resolved != real {
		t.Errorf("Resolve = %q, want %q", resolved, real)
	}
}

// A path that is simply not there is not an error: that is what a write creates.
func TestResolveAllowsAMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "not-yet.txt")

	resolved, err := Resolve(path)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", path, err)
	}
	if resolved != path {
		t.Errorf("Resolve = %q, want the path as given (%q)", resolved, path)
	}
}

// A link whose target is not there is refused *before* the rename. Both
// alternatives are worse: renaming over the link destroys the layout the user
// built and says nothing, and writing where it points puts the bytes somewhere
// the caller never named while the result reports the path it was given.
func TestWriteRefusesADanglingLink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "config.conf")
	missing := filepath.Join(dir, "gone", "config.conf")
	symlink(t, missing, link)

	err := Write(link, []byte("x"), 0o644)
	if err == nil {
		t.Fatal("Write followed a link whose target does not exist")
	}
	msg := err.Error()
	if !strings.Contains(msg, "symlink") {
		t.Errorf("error = %q, want it to name the condition", msg)
	}
	if !strings.Contains(msg, missing) {
		t.Errorf("error = %q, want it to name the target %q", msg, missing)
	}

	info, lerr := os.Lstat(link)
	if lerr != nil {
		t.Fatalf("the link is gone: %v", lerr)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced by a regular file")
	}
	if _, serr := os.Stat(missing); !os.IsNotExist(serr) {
		t.Errorf("the target of a dangling link was created (stat err = %v)", serr)
	}
}

// A cycle is not "a file that does not exist": the target is there, and following
// it never ends. Reporting it as missing would send the reader looking for a file
// that is really a loop.
func TestWriteRefusesASymlinkLoop(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "a.conf")
	second := filepath.Join(dir, "b.conf")
	symlink(t, second, first)
	symlink(t, first, second)

	err := Write(first, []byte("x"), 0o644)
	if err == nil {
		t.Fatal("Write followed a symlink loop")
	}
	msg := err.Error()
	if !strings.Contains(msg, "cannot be resolved") {
		t.Errorf("error = %q, want it to say the link cannot be resolved", msg)
	}
	// The reason must not arrive with Go's function name glued to its front:
	// filepath.EvalSymlinks reports a cycle as its own literal, "EvalSymlinks: too
	// many links", and echoing the error left a reader to skip past the name of a
	// function to reach the thing they can act on.
	if strings.Contains(msg, "EvalSymlinks") {
		t.Errorf("error = %q names an internal function instead of the reason", msg)
	}

	info, lerr := os.Lstat(first)
	if lerr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was not preserved (lstat err = %v)", lerr)
	}
}

// The path itself is not a link, but nothing below the link above it can be
// reached. That is not a missing file either, and the walk has to name the link:
// the alternative is what MkdirAll says — "mkdir …: file exists" — which reports a
// collision that is not happening.
func TestResolveNamesADanglingAncestor(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "middir")
	missing := filepath.Join(dir, "no-such-dir")
	symlink(t, missing, link)

	path := filepath.Join(link, "sub", "file.txt")
	_, err := Resolve(path)
	if err == nil {
		t.Fatal("Resolve accepted a path below a link that points nowhere")
	}
	msg := err.Error()
	if !strings.Contains(msg, "symlink") || !strings.Contains(msg, missing) {
		t.Errorf("error = %q, want the link and its target %q", msg, missing)
	}

	if err := Write(path, []byte("x"), 0o644); err == nil {
		t.Error("Write accepted a path below a link that points nowhere")
	}
	if _, serr := os.Stat(missing); !os.IsNotExist(serr) {
		t.Errorf("a directory tree was built at the link's target (stat err = %v)", serr)
	}
}
