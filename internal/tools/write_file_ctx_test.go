package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A canceled call writes nothing. write-file takes its context and used to
// ignore it: every other built-in tool stops when its context is done, and this
// one went on to create the directory and write the file the caller had
// already given up on.
func TestWriteFileWritesNothingWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "out.txt")
	_, err := executeWriteFile(ctx, WriteFileInput{Path: path, Content: "x"})
	if !errors.Is(err, ErrCanceled) {
		t.Fatalf("err = %v, want ErrCanceled", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("a canceled write created %s (stat: %v)", path, statErr)
	}
	if _, statErr := os.Stat(filepath.Dir(path)); !os.IsNotExist(statErr) {
		t.Errorf("a canceled write created %s (stat: %v)", filepath.Dir(path), statErr)
	}
}

// A live context still writes, so the check is the context's and not a refusal
// of the tool.
func TestWriteFileStillWritesWithALiveContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.txt")
	if _, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: "hello"}); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Errorf("file = %q, want %q", got, "hello")
	}
}
