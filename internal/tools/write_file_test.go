package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/llm"
)

func TestWriteFileValidation(t *testing.T) {
	// Missing path.
	_, err := executeWriteFile(context.Background(), WriteFileInput{Path: "", Content: "x"})
	if err == nil || !strings.Contains(err.Error(), "path is required") {
		t.Fatalf("expected 'path is required' error, got: %v", err)
	}

	// A directory is rejected with a clear message instead of a rename error.
	if _, err := executeWriteFile(context.Background(), WriteFileInput{Path: t.TempDir(), Content: "x"}); err == nil ||
		!strings.Contains(err.Error(), "it is a directory") {
		t.Fatalf("expected 'it is a directory' error, got: %v", err)
	}
}

// Empty content used to be rejected with "content is required", which left the
// model no way to truncate a file to zero length — a legitimate request it
// could only satisfy by running a shell command.
func TestWriteFileEmptyContentTruncates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.txt")
	if _, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: "prior content"}); err != nil {
		t.Fatal(err)
	}

	if _, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: ""}); err != nil {
		t.Fatalf("empty content should truncate the file, got error: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 0 {
		t.Errorf("file still holds %q, want empty", data)
	}
}

// Creating a file with empty content must work too, not just truncating.
func TestWriteFileCreatesEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blank.txt")

	if _, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: ""}); err != nil {
		t.Fatalf("creating an empty file failed: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("file was not created: %v", err)
	}
	if info.Size() != 0 {
		t.Errorf("size = %d, want 0", info.Size())
	}
}

// The write is atomic: the target is replaced by a rename, so an interrupted
// write can never leave a truncated file where a complete one was.
func TestWriteFileLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.txt")
	if _, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: "a"}); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "out.txt" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("temp file left behind: %v", names)
	}
}

// A symlinked target (the dotfiles-in-a-repo layout) must keep working as a
// link: renaming a temp file over the link would silently destroy it.
func TestWriteFileFollowsSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.txt")
	link := filepath.Join(dir, "link.txt")

	if err := os.WriteFile(real, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, err := executeWriteFile(context.Background(), WriteFileInput{Path: link, Content: "updated"}); err != nil {
		t.Fatal(err)
	}

	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced by a regular file")
	}
	data, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "updated" {
		t.Errorf("real file holds %q, want %q", data, "updated")
	}
}

// TestWriteFileCreatesNewFile verifies that a brand-new file is created
// and its content is readable back. The exact permission bits are
// asserted against the cached umask in internal/atomicfile/perm_unix_test.go —
// they differ on Windows.
func TestWriteFileCreatesNewFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.txt")

	parts, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: "hello"})
	if err != nil {
		t.Fatalf("executeWriteFile: %v", err)
	}
	if len(parts) == 0 {
		t.Fatal("expected a result part")
	}
	// A normal write must not carry the "not atomic" note: a warning that is
	// always there says nothing, and the note is how the read-only-directory
	// fallback stays honest (see TestWriteFileWritableFileInReadOnlyDir).
	if text, ok := parts[0].(*llm.TextPart); ok && strings.Contains(text.Text, "not atomic") {
		t.Errorf("result = %q, want no atomicity warning for a rename commit", text.Text)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "hello" {
		t.Fatalf("content = %q, want %q", string(data), "hello")
	}
}

// The tree is created, and the result says nothing about it: a directory that
// came into being is not a weaker guarantee, and "created the directory" is a
// claim this process cannot make without racing the very creation it describes.
//
// The strict behavior stays with AlayaCore's own writers — internal/agent's tests
// pin that a save into a missing directory fails
// (TestSaveSessionErrorNamesTheOperationOnce).
func TestWriteFileCreatesMissingParentDirs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pkg", "sub", "file.go")

	parts, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: "package sub\n"})
	if err != nil {
		t.Fatalf("executeWriteFile into a missing directory: %v", err)
	}
	text, ok := parts[0].(*llm.TextPart)
	if !ok {
		t.Fatalf("result is %T, want *llm.TextPart", parts[0])
	}
	if text.Text != "File written successfully" {
		t.Errorf("result = %q, want the plain success message", text.Text)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "package sub\n" {
		t.Errorf("content = %q, want %q", data, "package sub\n")
	}
}

// A regular file standing where a directory has to be is reported with the file
// the model asked for. mkdir(2) names the path it tried and the reason, so the
// one thing this layer adds is what the write was for; a temp path would be noise
// the model never chose and cannot act on.
func TestWriteFileNamesTheFileItCouldNotCreateADirectoryFor(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(blocker, "file.txt")
	_, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: "y"})
	if err == nil {
		t.Fatal("writing through a regular file succeeded")
	}
	msg := err.Error()
	if !strings.Contains(msg, path) {
		t.Errorf("error = %q, want it to name the file being written", msg)
	}
	if !strings.Contains(msg, "not a directory") {
		t.Errorf("error = %q, want the OS's own reason", msg)
	}
	// The message must not name a temp path: that is the tool's own invention,
	// and an error the model cannot map back to the path it chose.
	if strings.Contains(msg, ".tmp-") {
		t.Errorf("error = %q names a temp file the model never chose", msg)
	}
}

// A link whose target is not there is refused rather than written over: renaming
// a temp file onto the link would destroy the layout the user built, and creating
// the target would put the bytes at a path the model never named while the result
// reported the path it asked for. The message names both, which is what makes the
// model's next move — naming the target, or removing the link — explicit.
func TestWriteFileRefusesADanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "config.conf")
	missing := filepath.Join(dir, "gone", "config.conf")
	if err := os.Symlink(missing, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, err := executeWriteFile(context.Background(), WriteFileInput{Path: link, Content: "x"})
	if err == nil {
		t.Fatal("write_file followed a link whose target does not exist")
	}
	msg := err.Error()
	if !strings.Contains(msg, "symlink") || !strings.Contains(msg, missing) {
		t.Errorf("error = %q, want the condition and where it points (%q)", msg, missing)
	}

	info, lerr := os.Lstat(link)
	if lerr != nil {
		t.Fatalf("the link is gone: %v", lerr)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced by a regular file")
	}
	if _, serr := os.Stat(missing); !os.IsNotExist(serr) {
		t.Errorf("the link's target was created (stat err = %v)", serr)
	}
}

// A link standing in for one of the path's own directory components gets the same
// diagnosis. Without it the error comes from MkdirAll as "file exists" — a
// collision that is not happening, because the link does exist and the directory
// it names does not.
func TestWriteFileNamesADanglingDirectoryLink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "pkg")
	missing := filepath.Join(dir, "no-such-dir")
	if err := os.Symlink(missing, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, err := executeWriteFile(context.Background(), WriteFileInput{
		Path:    filepath.Join(link, "sub", "file.go"),
		Content: "x",
	})
	if err == nil {
		t.Fatal("write_file accepted a path below a link that points nowhere")
	}
	msg := err.Error()
	if !strings.Contains(msg, "symlink") || !strings.Contains(msg, missing) {
		t.Errorf("error = %q, want the link's condition and target %q", msg, missing)
	}
	if strings.Contains(msg, "file exists") {
		t.Errorf("error = %q reports a collision that is not happening", msg)
	}
}

// TestWriteFileOverwritePreservesMode locks in the overwrite semantics:
// replacing an existing file must NOT reset its permissions (a 0755
// script stays executable). This matches edit_file's mode preservation.
func TestWriteFileOverwritePreservesMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nold\n"), 0755); err != nil {
		t.Fatal(err)
	}

	if _, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: "#!/bin/sh\nnew\n"}); err != nil {
		t.Fatalf("executeWriteFile: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "#!/bin/sh\nnew\n" {
		t.Fatalf("content = %q, want replacement content", string(data))
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0755 {
			t.Fatalf("existing file mode after overwrite = %o, want 755 (mode must be preserved)", perm)
		}
	}
}
