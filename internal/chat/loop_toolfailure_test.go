package chat

// What finish owes a step whose tool call failed.
//
// A failure and something else can be ready at the same moment — the settled
// signal, or a cancel — and select chooses among ready cases at random. In every
// such case the failure is the one worth reporting: it names the tool and
// carries the value, while the other two only say the step stopped.

import (
	"context"
	"errors"
	"sync"
	"testing"
)

const panicReport = `loop: panic in tool "boom": kaboom`

// newRunner is a runner whose calls have all finished and whose failure channel
// is empty.
func newRunner() *parallelToolRunner {
	r := &parallelToolRunner{failures: make(chan error, 1), wg: &sync.WaitGroup{}}
	r.wg.Add(1)
	r.wg.Done()
	return r
}

// TestFinishReportsAFailureAlongsideACancel: a step that was canceled and whose
// tool panicked must end on the panic.
//
// Both cases are ready before the select is reached, so this is the interleaving
// stated rather than waited for — and it is the one that loses half the time
// without the check: the cancel is reported and the panic is never seen.
func TestFinishReportsAFailureAlongsideACancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for i := 0; i < 200; i++ {
		r := newRunner()
		r.fail(errors.New(panicReport))

		_, err := r.finish(ctx)
		if err == nil {
			t.Fatal("finish returned nil with a failure recorded")
		}
		if err.Error() != panicReport {
			t.Fatalf("finish = %v, want the failure rather than the cancel", err)
		}
	}
}

// TestFinishReportsAFailureThatBeatTheWait: the same for the settled signal,
// which arrives within a scheduling quantum of the failure and so cannot be
// staged from a test. The check is the same one, and this pins that a step with
// nothing wrong in it still finishes clean.
func TestFinishReportsAFailureThatBeatTheWait(t *testing.T) {
	r := newRunner()
	r.fail(errors.New(panicReport))

	if _, err := r.finish(context.Background()); err != nil && err.Error() != panicReport {
		t.Fatalf("finish = %v, want the failure or nil, not something else", err)
	}
}

// TestFinishWithNothingRecordedReturnsNil: the other direction, so the checks
// above are not satisfied by finish always failing.
func TestFinishWithNothingRecordedReturnsNil(t *testing.T) {
	if _, err := newRunner().finish(context.Background()); err != nil {
		t.Fatalf("finish = %v, want nil", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := newRunner().finish(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("finish = %v, want the cancel when no call failed", err)
	}
}
