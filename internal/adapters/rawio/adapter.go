package rawio

// Package rawio provides a raw frame stdin/stdout adapter for AlayaCore.
// It forwards raw bytes between stdin/stdout and the agent session —
// no parsing, no formatting, no interpretation.

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"

	"github.com/alayacore/alayacore/internal/app"
)

// Compile-time check: Adapter satisfies app.Adapter.
var _ app.Adapter = (*Adapter)(nil)

// Adapter forwards raw bytes between stdin/stdout and the agent session.
type Adapter struct {
	Config *app.Config
}

// NewAdapter creates a new rawio adapter.
func NewAdapter(cfg *app.Config) *Adapter {
	return &Adapter{Config: cfg}
}

// Start runs the rawio adapter. It blocks until the session finishes.
// Returns 1 only if the session fails to start; a task error is reported on
// stdout as a frame, not here.
// The controlling process reads stdout and handles frame itself.
func (a *Adapter) Start() int {
	// A signal is caught, not ignored. This adapter is a process like any other,
	// so an external kill arrives here — and ending it on the default disposition
	// would drop what the run had produced: the task would not be canceled, the
	// session would not write itself, and the tools it had spawned run in a
	// session of their own and would outlive it.
	//
	// The two halves are both needed and neither is enough on its own. CancelTask
	// stops the task and reaps what it spawned, through the session's own cancel
	// machinery rather than a frame the driver may never send. SendInputEnd is
	// what lets the session end at all: shouldExit waits on the input having
	// ended and nothing being in flight, and that fact can only arrive on the
	// stream the session reads.
	//
	// The codes follow `kill`: 130 for SIGINT, 143 for SIGTERM.
	var interrupted, terminated atomic.Bool
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer func() {
		signal.Stop(sigCh)
		close(sigCh)
	}()

	// Serialize concurrent session writes (run + task goroutines) so frame
	// frames larger than PIPE_BUF cannot interleave on stdout.
	out := &lockedWriter{w: os.Stdout}

	// The session reads a pipe this adapter writes rather than the driver's stdin
	// directly. Forwarding is still pure — the bytes go through unchanged, and
	// nothing here parses them — but the adapter now has a voice on the stream,
	// which is the only way a signal can announce that the input has ended. Given
	// the driver's stdin outright there is no write end to speak from, and a
	// signal could cancel the task without ever ending the process.
	//
	// The copy is serialized with that voice: both write the same pipe, and a
	// frame interleaved with a half-written one is a frame neither side can read.
	in, pw := io.Pipe()
	input := app.NewLockedWriter(pw)
	session, _, err := app.StartSession(a.Config, out, in)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}

	// The driver closing stdin is the ordinary end of the input, and it arrives
	// the same way a signal's does: the copy stops and the session is told.
	go func() {
		_, _ = io.Copy(input, os.Stdin)
		_ = pw.Close()
	}()

	go app.WatchSignals(sigCh, session.Done(), func(sig os.Signal) {
		if sig == syscall.SIGTERM {
			terminated.Store(true)
		} else {
			interrupted.Store(true)
		}
		session.CancelTask()
		app.SendInputEnd(input)
	})

	<-session.Done()

	if terminated.Load() {
		return 143
	}
	// SIGINT reports what a process that dies to it reports: the shell reads 130
	// as 128+SIGINT whether or not anything caught it.
	if interrupted.Load() {
		return 130
	}
	return 0
}
