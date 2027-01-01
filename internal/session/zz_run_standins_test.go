package session

// Tests that drive one piece of the session without its whole loop have to stand
// in for run(), and run() now owns two pieces of state that a goroutine other
// than run() used to reach directly.
//
// Both helpers below are that stand-in: they answer the ask the same way run()
// does, and stop when the test ends.
//
// They exist because the state has one owner. A session with no owner to ask is
// a session whose goroutine would wait forever, and the alternative — letting it
// reach into the state when nobody is listening — is exactly the shared state
// these two designs removed.

import (
	"context"
	"errors"
	"testing"
	"time"
)

// taskResultOf takes the session's events until the task's result arrives and
// returns it.
//
// The result is the task's last event, so a test that wants it has to take the
// events in front of it first — there is no second channel to read from instead,
// and the order it comes out in is the order the sends went out in.
//
// What is in front is discarded rather than handled, which is what these tests
// always did: they read the result and nothing else, and handling the events
// would write to Contents behind the test's back.
func taskResultOf(t *testing.T, s *Session) taskResultEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-s.taskEventCh:
			if res, ok := ev.(taskResultEvent); ok {
				return res
			}
		case <-deadline:
			t.Fatal("timed out waiting for the task's result")
		}
	}
}

// serveAsk answers the requests run() would answer, for a test that drives a
// task or a confirmation without one.
//
// run() owns the queue and the registry, so a session with no owner to ask is a
// session whose goroutine would wait forever — and the alternative, letting it
// reach into state it does not own, is what these two designs removed.
//
// It supplies the context too, because every asker selects on sessionCtx.Done()
// alongside its send: a session with no context panics on the select rather than
// waiting on it, so the two halves of standing in for run() are one job.
func serveAsk(t *testing.T, s *Session) {
	t.Helper()
	if s.askCh == nil {
		s.askCh = make(chan ask)
	}
	if s.sessionCtx == nil {
		s.sessionCtx, s.sessionCancel = context.WithCancel(context.Background())
		t.Cleanup(s.sessionCancel)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case a := <-s.askCh:
				s.answerAsk(a)
			case <-done:
				return
			}
		}
	}()
}

// confirmServer answers the registry's asks and runs the operations that touch
// the registry, so a test never touches it from its own goroutine.
//
// run() owns the table and a test has no run(), so the stand-in has to be the
// only thing touching it — reading len(confirmChs) from the test goroutine while
// the stand-in mutates it is the race this replaces, not a fix for it.
type confirmServer struct {
	s       *Session
	queries chan func()
	done    chan struct{}
}

func serveConfirm(t *testing.T, s *Session) *confirmServer {
	t.Helper()
	if s.askCh == nil {
		s.askCh = make(chan ask)
	}
	csv := &confirmServer{s: s, queries: make(chan func()), done: make(chan struct{})}
	t.Cleanup(func() { close(csv.done) })
	go func() {
		for {
			select {
			case a := <-s.askCh:
				s.answerAsk(a)
			case q := <-csv.queries:
				q()
			case <-csv.done:
				return
			}
		}
	}()
	return csv
}

// pending reports how many confirmations are registered.
func (c *confirmServer) pending() int {
	out := make(chan int, 1)
	c.ask(func() { out <- len(c.s.confirmChs) })
	select {
	case n := <-out:
		return n
	case <-c.done:
		return -1
	}
}

// resolve answers a pending confirmation, the way :tool-confirm would.
func (c *confirmServer) resolve(callID string, allowed bool) error {
	out := make(chan error, 1)
	c.ask(func() {
		_, err := c.s.resolveToolConfirm(callID, allowed)
		out <- err
	})
	select {
	case err := <-out:
		return err
	case <-c.done:
		return errServerStopped
	}
}

func (c *confirmServer) ask(fn func()) {
	select {
	case c.queries <- fn:
	case <-c.done:
	}
}

var errServerStopped = errors.New("confirm server stopped")
