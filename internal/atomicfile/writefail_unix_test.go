//go:build !windows

package atomicfile

import (
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A write that fails midway is only safe if nothing has been committed yet, and
// the two routes differ on exactly that point.
//
// The fixture is RLIMIT_FSIZE rather than a full disk or an I/O error: it makes
// write(2) return EFBIG partway, needs no root, and so needs no mocking. The
// signal has to be ignored first — the kernel's default action for EFBIG is to
// kill the process, which would end the test before it could read the file back.
func TestFailedAtomicWriteLeavesTheOriginalIntact(t *testing.T) {
	path := writeFileForFailedWrite(t)
	limitWritesTo(t, 8)

	const content = "a much longer replacement content"
	if err := Write(path, []byte(content), 0o600); err == nil {
		t.Fatal("write past the size limit succeeded")
	}

	assertContent(t, path, originalContent)

	// Nothing was staged either: the temp file is the atomic route's only
	// intermediate, and a failure that leaves one behind is litter in the
	// directory the caller owns.
	assertNoTempFiles(t, path)
}

// The fallback's failure has to say what it cost: a caller told only the IO error
// would have to read the file to learn what happened, and the permissions are
// fine, so nothing there suggests it.
func TestFailedInPlaceWriteSaysThePreviousContentIsLost(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a read-only directory is still writable")
	}

	path := writeFileForFailedWrite(t)
	// Read-only *after* the file exists: the fixture needs the fallback to be
	// taken, and that takes a directory that cannot hold a temp file.
	ro := filepath.Dir(path)
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })

	limitWritesTo(t, 8)

	const content = "a much longer replacement content"
	inPlace, err := WriteBestEffort(path, []byte(content), 0o600)
	if err == nil {
		t.Fatal("write past the size limit succeeded")
	}
	if !inPlace {
		t.Error("inPlace = false, want true: the directory cannot hold a temp file")
	}
	if !strings.Contains(err.Error(), "previous content is lost") {
		t.Errorf("error = %q, want it to say the previous content is lost", err.Error())
	}

	// The loss is real, which is why the error has to carry it: the fallback
	// truncated the target and wrote partway into it.
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) == originalContent {
		t.Error("the original content survived, so this test no longer exercises the fallback's damage")
	}
}

const originalContent = "the content that was there before"

// writeFileForFailedWrite creates the target both tests fail a write against, and
// returns its path. The caller narrows the size limit afterwards: the file has to
// exist while writes are still unrestricted.
func writeFileForFailedWrite(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "runtime.conf")
	if err := os.WriteFile(path, []byte(originalContent), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// limitWritesTo caps write(2) at n bytes for the rest of the test, ignoring the
// signal the kernel would otherwise deliver for exceeding the limit.
func limitWritesTo(t *testing.T, n uint64) {
	t.Helper()
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Skipf("getrlimit: %v", err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: n, Max: old.Max}); err != nil {
		t.Skipf("setrlimit: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old) })

	signal.Ignore(syscall.SIGXFSZ)
	t.Cleanup(func() { signal.Reset(syscall.SIGXFSZ) })
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != want {
		t.Errorf("content = %q, want the original %q", data, want)
	}
}

func assertNoTempFiles(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("files left beside the target: %v, want only the target", names)
	}
}
