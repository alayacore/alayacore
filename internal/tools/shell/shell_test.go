package shell

import (
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDetectReturnsNonNil(t *testing.T) {
	s := Detect()
	if s == nil {
		t.Fatal("Detect() returned nil")
	}
	t.Run("fields_set", func(t *testing.T) {
		if s.Name == "" {
			t.Error("shell Name is empty")
		}
		if s.Binary == "" {
			t.Error("shell Binary is empty")
		}
		if s.PromptFragment == "" {
			t.Error("shell PromptFragment is empty")
		}
		if s.BuildCmd == nil {
			t.Error("shell BuildCmd is nil")
		}
	})
}

func TestDetectIsIdempotent(t *testing.T) {
	a := Detect()
	b := Detect()
	if a != b {
		t.Error("Detect() returned different shells on subsequent calls")
	}
}

func TestDetectEnvOverride(t *testing.T) {
	orig := os.Getenv("ALAYACORE_SHELL")
	defer os.Setenv("ALAYACORE_SHELL", orig)

	detection.once = sync.Once{}
	detection.shell = nil

	// Find a shell that definitely exists on this system.
	candidates := []string{"sh", "bash", "zsh"}
	var found string
	for _, c := range candidates {
		if p, _ := exec.LookPath(c); p != "" {
			found = c
			break
		}
	}
	if found == "" {
		t.Skip("no known shell found on PATH")
	}

	os.Setenv("ALAYACORE_SHELL", found)
	s := detectForTest(t)
	if s.Binary != found {
		t.Errorf("expected binary %q, got %q", found, s.Binary)
	}
}

// detectForTest is a test helper that calls Detect() and guarantees a non-nil
// result, satisfying staticcheck's SA5011 analysis.
func detectForTest(t *testing.T) *Shell {
	t.Helper()
	s := Detect()
	if s == nil {
		t.Fatal("Detect() returned nil")
	}
	return s
}

// An ALAYACORE_SHELL value that cannot be honored must say so. Silence was the
// defect: the user asked for one syntax, the model was handed another, and every
// command after that was written for the wrong shell with nothing in the output
// to show why.
func TestDetectEnvOverrideWarnsOnUnknownName(t *testing.T) {
	origEnv := os.Getenv("ALAYACORE_SHELL")
	defer os.Setenv("ALAYACORE_SHELL", origEnv)

	// Detection runs once per process; the override has to be looked at again.
	detection.once = sync.Once{}
	detection.shell = nil
	t.Cleanup(func() {
		detection.once = sync.Once{}
		detection.shell = nil
	})

	os.Setenv("ALAYACORE_SHELL", "definitely-not-a-shell")

	stderr, err := captureStderr(t, func() { detectForTest(t) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, `warning: ALAYACORE_SHELL="definitely-not-a-shell"`) {
		t.Errorf("stderr = %q, want a warning naming the value", stderr)
	}
	// The hint has to be usable: the names that would have worked, in the order
	// detection would try them.
	if !strings.Contains(stderr, "is not a known shell (known: ") {
		t.Errorf("stderr = %q, want the warning to list the accepted names", stderr)
	}
	for _, s := range knownShells {
		if !strings.Contains(stderr, s.Binary) {
			t.Errorf("stderr = %q, want it to mention %q", stderr, s.Binary)
		}
	}
	if !strings.Contains(stderr, "using shell detection") {
		t.Errorf("stderr = %q, want it to say what happened instead", stderr)
	}

	// A miss costs the choice, not the tool.
	if got := detectForTest(t); got == nil || got.Binary == "" {
		t.Errorf("detection did not fall back to an installed shell: %+v", got)
	}
}

// The other way a value can miss: the name is known, its binary is not on PATH.
// An empty PATH hides every shell, which makes the case deterministic on any
// machine rather than one that happens to lack an optional shell.
func TestDetectEnvOverrideWarnsWhenTheBinaryIsAbsent(t *testing.T) {
	origEnv := os.Getenv("ALAYACORE_SHELL")
	defer os.Setenv("ALAYACORE_SHELL", origEnv)

	detection.once = sync.Once{}
	detection.shell = nil
	t.Cleanup(func() {
		detection.once = sync.Once{}
		detection.shell = nil
	})

	os.Setenv("ALAYACORE_SHELL", knownShells[0].Name)
	t.Setenv("PATH", t.TempDir()) // nothing is on it

	stderr, err := captureStderr(t, func() { Detect() })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "is not on PATH") {
		t.Errorf("stderr = %q, want it to say %q is not on PATH", stderr, knownShells[0].Binary)
	}
	if !strings.Contains(stderr, "using shell detection") {
		t.Errorf("stderr = %q, want it to say what happened instead", stderr)
	}
}

// captureStderr runs fn with os.Stderr redirected to a pipe and returns what was
// written to it.
func captureStderr(t *testing.T, fn func()) (string, error) {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}

	origStderr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	fn()

	if err := w.Close(); err != nil {
		r.Close()
		return "", err
	}
	written, readErr := io.ReadAll(r)
	r.Close()
	return string(written), readErr
}

func TestResolvedBinary(t *testing.T) {
	s := Detect()
	resolved := s.ResolvedBinary()
	if resolved == "" {
		t.Error("ResolvedBinary() returned empty string")
	}
	// On Unix, LookPath should resolve to an absolute path.
	if resolved[0] != '/' {
		t.Errorf("ResolvedBinary() = %q, expected absolute path", resolved)
	}
}

func TestKnownShellsHaveBuildCmd(t *testing.T) {
	for _, s := range knownShells {
		if s.BuildCmd == nil {
			t.Errorf("shell %q (%s) has nil BuildCmd", s.Name, s.Binary)
		}
	}
}

func TestBuildCmdProducesValidCmd(t *testing.T) {
	s := Detect()
	cmd := s.BuildCmd(s.ResolvedBinary(), "echo hello")
	if cmd == nil {
		t.Fatal("BuildCmd returned nil")
	}
}

// TestFormatDuration pins the spelling used where a limit is reported. It is
// deliberately not Go's "5m0s": this line is paid for on every timeout, and the
// number is the one that fired, so nothing about it is rounded.
func TestFormatDuration(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{300 * time.Millisecond, "300ms"},
		{1 * time.Second, "1s"},
		{30 * time.Second, "30s"},
		{90 * time.Second, "1m30s"},
		{5 * time.Minute, "5m"},
		{1 * time.Hour, "1h"},
		{90 * time.Minute, "1h30m"},
	}
	for _, tt := range tests {
		if got := FormatDuration(tt.d); got != tt.want {
			t.Errorf("FormatDuration(%v) = %q, want %q", tt.d, got, tt.want)
		}
	}
}

// The timeout must not reach the tool description: the description is prompt
// prefix, so a value a startup flag sets would invalidate the provider's cache
// on every change. This is the shape the bug had, pinned so it cannot come back
// — the fragment is the whole description, whatever the limit is.
func TestPromptFragmentIgnoresTheTimeout(t *testing.T) {
	orig := DefaultCommandTimeout
	defer func() { DefaultCommandTimeout = orig }()

	s := detectForTest(t)

	DefaultCommandTimeout = 0
	unlimited := s.PromptFragment
	DefaultCommandTimeout = 5 * time.Second
	if s.PromptFragment != unlimited {
		t.Errorf("the shell's description changed with the timeout: %q", s.PromptFragment)
	}
	for _, leak := range []string{"5s", "killed after", "without a timeout"} {
		if strings.Contains(s.PromptFragment, leak) {
			t.Errorf("the shell's description still carries the timeout (%q): %q", leak, s.PromptFragment)
		}
	}
}

// Every shell's description states the default the model is otherwise left to
// infer: a command already starts in the current working directory. A directory
// stated only in the system prompt recedes as a conversation grows, and a model
// that forgets it hedges with `cd <dir> && ...`; the tool description is read
// at the moment the call is written, so the fact is stated here too — for every
// shell, since the description belongs to the shell detection picked.
//
// The workdir clause names its word as the argument ("the workdir argument")
// rather than dropping a bare `workdir` into prose that otherwise talks about
// shell syntax: an unmarked word there can be read as a shell command or an
// environment variable rather than the field of this tool's own schema.
//
// The clauses are ordered as the derivation they are: the default (the fact),
// the argument that names another directory (the mechanism), and the
// prohibition on a cd prefix that follows from both (the conclusion).
func TestPromptFragmentsStateTheCwdDefault(t *testing.T) {
	for _, s := range knownShells {
		for _, want := range []string{
			"already start in the current working directory",
			"do not prepend cd",
			"the workdir argument",
		} {
			if !strings.Contains(s.PromptFragment, want) {
				t.Errorf("shell %q: PromptFragment is missing %q: %q", s.Name, want, s.PromptFragment)
			}
		}
		iFact := strings.Index(s.PromptFragment, "already start in the current working directory")
		iMech := strings.Index(s.PromptFragment, "the workdir argument")
		iRule := strings.Index(s.PromptFragment, "do not prepend cd")
		if !(iFact < iMech && iMech < iRule) {
			t.Errorf("shell %q: the working-directory clauses are out of derivation order (fact=%d, mechanism=%d, rule=%d): %q",
				s.Name, iFact, iMech, iRule, s.PromptFragment)
		}
	}
}

// The sentence about input states what the child actually does, because the
// description used to get it backwards: it said programs expecting user input
// "will hang". Nothing hangs — a command's stdin is /dev/null (NUL on Windows)
// and its session has no terminal, so a prompt for input gets EOF or an error
// at once; there is nobody to wait for. A model told they hang steers around
// commands it could run, and reads the instant failure as a timeout.
//
// Pinned in every shell's fragment, since the description belongs to the shell
// detection picked; the behavior itself is pinned on Unix by
// TestShellInputProgramsReturnAtOnce in internal/tools.
func TestPromptFragmentsSayInputReadsEndAtOnce(t *testing.T) {
	for _, s := range knownShells {
		if strings.Contains(s.PromptFragment, "hang") {
			t.Errorf("shell %q: PromptFragment claims input programs hang: %q", s.Name, s.PromptFragment)
		}
		for _, want := range []string{"non-interactively", "EOF", "at once"} {
			if !strings.Contains(s.PromptFragment, want) {
				t.Errorf("shell %q: PromptFragment is missing %q: %q", s.Name, want, s.PromptFragment)
			}
		}
	}
}
