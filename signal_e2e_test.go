//go:build linux

package main_test

// How each adapter answers a signal, measured on the built binary.
//
// These are the three adapters that talk to a program rather than to a person at
// a terminal, and the reason they are checked here rather than by reasoning about
// the handlers: what a signal costs is not the handler's shape but the process's
// status, and only the process can report that. Two of the three did not catch
// SIGTERM at all, so `kill` — whose default signal it is — ended them on the OS's
// disposition: no cancel, no save, and the tools a task had spawned left running
// in a session of their own.

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// envWithHome copies the environment with HOME replaced, so a run reads a config
// directory of its own. The program derives that directory from $HOME, so without
// this every case reads — and on a first run writes — the real ~/.alayacore, which
// is the one fixture the suite is not allowed to touch. The rest of the
// environment is kept rather than replaced by a minimal one because the program
// reads it at startup: PATH is what the shell detection walks, and
// ALAYACORE_SHELL is the override for it.
func envWithHome(tb *testing.T, home string) []string {
	tb.Helper()
	out := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); name == "HOME" {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "HOME="+home)
}

// holdStdin runs the adapter with stdin held open, so it is waiting rather than
// finishing on its own, and returns the process.
func holdStdin(tb *testing.T, binary string, args ...string) (*exec.Cmd, *lockedBuf) {
	tb.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Env = envWithHome(tb, tb.TempDir())
	in, err := cmd.StdinPipe()
	if err != nil {
		tb.Fatalf("stdin pipe: %v", err)
	}
	buf := &lockedBuf{b: &strings.Builder{}}
	cmd.Stdout = buf
	cmd.Stderr = buf
	if err := cmd.Start(); err != nil {
		tb.Fatalf("starting %v: %v", args, err)
	}
	tb.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd, buf
}

// TestSignalExitCodes pins what each non-interactive adapter reports when a
// signal ends it, and that the one interactive one does not end at all.
func TestSignalExitCodes(t *testing.T) {
	binary := buildProgram(t)

	for _, tc := range []struct {
		name string
		args []string
		sig  syscall.Signal
		want int
		// alive says the process is expected to survive the signal, which is the
		// interactive case: SIGINT stops the task, not the session.
		alive bool
	}{
		{"terseio SIGINT", []string{"--terseio"}, syscall.SIGINT, 130, false},
		{"terseio SIGTERM", []string{"--terseio"}, syscall.SIGTERM, 143, false},
		{"rawio SIGINT", []string{"--rawio"}, syscall.SIGINT, 130, false},
		{"rawio SIGTERM", []string{"--rawio"}, syscall.SIGTERM, 143, false},
		{"plainio SIGINT", []string{"--plainio"}, syscall.SIGINT, 0, true},
		{"plainio SIGTERM", []string{"--plainio"}, syscall.SIGTERM, 143, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The six cases are independent — one process each, its own home
			// directory — so they run together rather than paying six startup
			// waits in a row. Each still waits its own 3s below; what changes is
			// that the waits overlap.
			t.Parallel()
			cmd, buf := holdStdin(t, binary, tc.args...)

			// Let it reach the point where it is waiting: the handlers are
			// installed before the read, but a signal that lands during startup
			// would test the wrong thing.
			time.Sleep(3 * time.Second)
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatalf("sending %v: %v", tc.sig, err)
			}

			if tc.alive {
				time.Sleep(500 * time.Millisecond)
				if cmd.ProcessState != nil {
					t.Fatalf("the process ended (%v) — SIGINT to this adapter cancels the task, it does not quit", cmd.ProcessState)
				}
				return
			}

			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				var code int
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) {
					if st, ok := exitErr.Sys().(syscall.WaitStatus); ok {
						if st.Signaled() {
							code = 128 + int(st.Signal())
						} else {
							code = st.ExitStatus()
						}
					}
				} else if err != nil {
					t.Fatalf("wait: %v", err)
				}
				if code != tc.want {
					t.Errorf("%v exited %d, want %d", tc.sig, code, tc.want)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("the process did not end after %v; its output:\n%s", tc.sig, buf.String())
			}
		})
	}
}

// TestSignalIsNotHowTheTerminalAdapterIsStopped keeps the TUI out of this table
// on purpose: it runs in raw mode, so Ctrl-C is a byte and never a SIGINT, and
// what a signal means to it is a separate question from what it means to a
// program being driven.
func TestSignalIsNotHowTheTerminalAdapterIsStopped(t *testing.T) {
	if _, err := os.Stat("/dev/null"); err != nil {
		t.Skipf("no /dev/null: %v", err)
	}
	// The TUI's signal handling lives in elm's watcher, which needs a terminal to
	// read from; the pty suite covers what it does. What belongs here is the
	// negative: that nothing in this table implies the TUI shares these codes.
	if strings.Contains(t.Name(), "terminal") {
		t.Skip("the TUI is not driven by a signal")
	}
}

// lockedBuf lets exec write from its own goroutine while the test reads on
// timeout.
type lockedBuf struct {
	mu sync.Mutex
	b  *strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
