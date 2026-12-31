package tools

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
)

// TestBoundCallReportsTheLimitThatIsInForce: the limit is ToolTimeout's only
// when it is the earlier of the two deadlines. A caller carrying a tighter one
// is what will stop the call, and naming ToolTimeout then would state a number
// that never fired.
func TestBoundCallReportsTheLimitThatIsInForce(t *testing.T) {
	orig := ToolTimeout
	defer func() { ToolTimeout = orig }()

	t.Run("no limit configured", func(t *testing.T) {
		ToolTimeout = 0
		ctx, cancel, limit := BoundCall(context.Background())
		defer cancel()
		if limit != 0 {
			t.Errorf("limit = %v, want 0 when no limit is configured", limit)
		}
		if _, ok := ctx.Deadline(); ok {
			t.Error("a deadline was installed although no limit is configured")
		}
	})

	t.Run("caller carries nothing", func(t *testing.T) {
		ToolTimeout = 30 * time.Second
		ctx, cancel, limit := BoundCall(context.Background())
		defer cancel()
		if limit != 30*time.Second {
			t.Errorf("limit = %v, want 30s", limit)
		}
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > 30*time.Second {
			t.Errorf("deadline = %v, ok=%v; want one about 30s out", dl, ok)
		}
	})

	t.Run("caller is tighter", func(t *testing.T) {
		ToolTimeout = 30 * time.Second
		parent, cancelParent := context.WithTimeout(context.Background(), time.Second)
		defer cancelParent()

		ctx, cancel, limit := BoundCall(parent)
		defer cancel()
		if limit != 0 {
			t.Errorf("limit = %v, want 0 — the caller's deadline is the one in force", limit)
		}
		// The call still ends at the caller's deadline, not later.
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > time.Second {
			t.Errorf("deadline = %v, ok=%v; want the caller's, no later than 1s out", dl, ok)
		}
	})

	t.Run("caller is looser", func(t *testing.T) {
		ToolTimeout = time.Second
		parent, cancelParent := context.WithTimeout(context.Background(), time.Hour)
		defer cancelParent()

		_, cancel, limit := BoundCall(parent)
		defer cancel()
		if limit != time.Second {
			t.Errorf("limit = %v, want 1s — this tool's is the one in force", limit)
		}
	})
}

// TestStoppedByNamesATimeoutAndACancellationApart: a model told a call was
// canceled when a limit ended it would conclude the user interrupted it. The
// two must not be confused, and the limit is named only when it is ours.
func TestStoppedByNamesATimeoutAndACancellationApart(t *testing.T) {
	t.Run("live context", func(t *testing.T) {
		if err := stoppedBy(context.Background(), 30*time.Second); err != nil {
			t.Errorf("stoppedBy on a live context = %v, want nil", err)
		}
	})

	t.Run("our limit names the number", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		time.Sleep(40 * time.Millisecond)

		err := stoppedBy(ctx, 30*time.Second)
		if !errors.Is(err, ErrTimeout) {
			t.Errorf("error = %v, want errors.Is(err, ErrTimeout)", err)
		}
		if got := FormatDuration(30 * time.Second); !contains(err.Error(), "("+got+")") {
			t.Errorf("error %q does not name the limit (%s)", err, got)
		}
	})

	t.Run("someone else's deadline is still a timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		time.Sleep(40 * time.Millisecond)

		err := stoppedBy(ctx, 0)
		if !errors.Is(err, ErrTimeout) {
			t.Errorf("error = %v, want errors.Is(err, ErrTimeout) even without a limit of our own", err)
		}
		if errors.Is(err, ErrCanceled) {
			t.Errorf("error %q reports a cancellation for a deadline", err)
		}
	})

	t.Run("a cancellation stays a cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := stoppedBy(ctx, 30*time.Second)
		if !errors.Is(err, ErrCanceled) {
			t.Errorf("error = %v, want errors.Is(err, ErrCanceled)", err)
		}
		if errors.Is(err, ErrTimeout) {
			t.Errorf("error %q reports a timeout for a cancellation", err)
		}
	})

	// The attestation is what separates these two, and it rides the context:
	// the session cancels a task with chat.ErrCanceledByUser as its cause, and a
	// cause reaches every context derived from the one it was attached to — the
	// tool's own deadline context included. A teardown cancels the same way with
	// no cause, and this must not name a person for it.
	t.Run("a cancellation a person asked for names them", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(chat.ErrCanceledByUser)

		err := stoppedBy(ctx, 30*time.Second)
		if !errors.Is(err, ErrCanceled) {
			t.Errorf("error = %v, want errors.Is(err, ErrCanceled)", err)
		}
		if !errors.Is(err, chat.ErrCanceledByUser) {
			t.Errorf("error = %v, want errors.Is(err, chat.ErrCanceledByUser)", err)
		}
		if got, want := err.Error(), chat.ErrCanceledByUser.Error(); got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	})

	t.Run("a cancellation with no attestation says nothing about who", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(errors.New("the adapter's output broke"))

		err := stoppedBy(ctx, 30*time.Second)
		if !errors.Is(err, ErrCanceled) {
			t.Errorf("error = %v, want errors.Is(err, ErrCanceled)", err)
		}
		if errors.Is(err, chat.ErrCanceledByUser) {
			t.Errorf("error %q names a person who never asked", err)
		}
		if got, want := err.Error(), ErrCanceled.Error(); got != want {
			t.Errorf("error = %q, want %q", got, want)
		}
	})
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
