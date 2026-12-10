//go:build !windows

package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Both tools replace a file by renaming a temp file over it, so both re-apply the
// mode themselves — and they must re-apply the same thing. setuid is the case that
// shows the difference: a bit the user set deliberately, on a file whose content a
// rewrite changes. Losing it silently leaves a program that runs as the wrong user
// (or not at all), and nothing in the result says so.
//
// os.Chmod needs os.ModeSetuid for this. The 0o4755 spelling is not how Go
// represents the bit — chmod receives the low nine bits only — so a test written
// that way would set nothing and then assert that nothing had been lost.
func TestFileToolsPreserveSetuid(t *testing.T) {
	const want = os.FileMode(0o755) | os.ModeSetuid

	cases := []struct {
		name  string
		write func(path string) error
	}{
		{"write_file", func(path string) error {
			_, err := executeWriteFile(context.Background(), WriteFileInput{Path: path, Content: "echo new\n"})
			return err
		}},
		{"edit_file", func(path string) error {
			_, err := executeEditFile(context.Background(), EditFileInput{Path: path, OldString: "old", NewString: "new"})
			return err
		}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "suid-tool.sh")
			if err := os.WriteFile(path, []byte("echo old\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(path, want); err != nil {
				t.Fatal(err)
			}

			if err := c.write(path); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}

			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode() & (os.ModePerm | os.ModeSetuid); got != want {
				t.Errorf("mode = %v, want %v", got, want)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != "echo new\n" {
				t.Errorf("content = %q, want the rewrite", data)
			}
		})
	}
}
