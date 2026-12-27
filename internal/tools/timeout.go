package tools

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ToolTimeout is the maximum duration one tool call may run before it is
// stopped. 0 (the default) means no limit: a tool runs until it finishes or the
// surrounding context is canceled.
//
// Every tool reads it — the built-ins and the MCP servers alike — because the
// flag that sets it is named for the unit it bounds, a tool call, and not for
// one tool. A limit that reached only some of them would be a limit the model
// could not rely on: it cannot tell which calls are bounded.
//
// This is a package-level var so that app.Setup can override it from the
// --tool-timeout CLI flag. The tools read it when a call starts, not when they
// are built, so the assignment may come after tool construction; app.Setup
// still applies it first, so that nothing observes the default by accident.
//
// One writer, and not while a call is in flight. Nothing synchronizes a call's
// read with a later write, so writing while a call runs is a data race rather
// than a change of policy: the running call keeps the value it read. app.Setup
// is the program's only writer, and a test that changes the limit has to end
// and join any call it left running before restoring the old value — the race
// detector caught exactly that shape in the MCP timeout tests, where a hanging
// call was still reading while the test put the default back.
//
// The value is deliberately absent from every tool description. A description
// is part of the prompt prefix the provider caches, and a startup flag spelled
// into it means that any change to the flag — a script passing --tool-timeout,
// a wrapper that sets it for one project — costs a full re-write of that
// prefix. The limit is stated where it is actionable instead: in the result of
// the call it stopped, which is the one moment a model needs the number (see
// FormatDuration).
var ToolTimeout time.Duration // 0 = no limit

// BoundCall returns a context carrying ToolTimeout as a deadline, the function
// that releases it, and the limit that is in force.
//
// The limit is read back from the child rather than computed, because
// context.WithTimeout keeps the earlier of its deadline and one the caller
// already carries, and only the child reports which of the two won. It is
// ToolTimeout when that one is sooner — the limit that will stop the call is
// this tool's to name — and 0 when the caller's is, in which case naming
// ToolTimeout would state a number that never fired.
//
// Cancel is never nil: with no limit configured it releases nothing, so a call
// site can defer it unconditionally.
func BoundCall(ctx context.Context) (context.Context, context.CancelFunc, time.Duration) {
	d := ToolTimeout
	if d <= 0 {
		return ctx, func() {}, 0
	}
	bounded, cancel := context.WithTimeout(ctx, d)
	if inForce, ok := bounded.Deadline(); ok {
		if parent, hasParent := ctx.Deadline(); !hasParent || inForce.Before(parent) {
			return bounded, cancel, d
		}
	}
	return bounded, cancel, 0
}

// stoppedBy reports why a call's context ended, as the error its result should
// carry, or nil while the context is still live so a call site can use it as a
// guard.
//
// The two are not interchangeable. A model told a call was canceled when a
// limit ended it would conclude the user interrupted it, and act on that; the
// limit is the fact it needs in order to decide whether to try something
// smaller. Whose deadline it was changes only whether there is a number to
// name, never whether this was a timeout.
func stoppedBy(ctx context.Context, limit time.Duration) error {
	err := ctx.Err()
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &timeoutError{limit: limit}
	}
	return fmt.Errorf("%w: %w", ErrCanceled, err)
}

// timeoutError is a stop at a deadline, carrying the limit that was in force.
// The limit belongs to the stop rather than to the configuration: a caller may
// bind the call to something tighter than --tool-timeout, and the number the
// result states has to be the one that actually ended it. Zero means no limit
// of this tool's fired, so there is no number to state.
//
// It is the one classification of a deadline, so that every tool reports a stop
// the same way: shell renders the limit into its own header, and the tools
// whose result is the error string get it from Error.
type timeoutError struct{ limit time.Duration }

func (e *timeoutError) Error() string {
	msg := ErrTimeout.Error() + ": " + context.DeadlineExceeded.Error()
	if e.limit > 0 {
		msg += " (limit " + FormatDuration(e.limit) + ")"
	}
	return msg
}

// Unwrap keeps errors.Is(err, ErrTimeout) and the deadline's own identity
// working for every caller that classifies the stop.
func (e *timeoutError) Unwrap() []error {
	return []error{ErrTimeout, context.DeadlineExceeded}
}

// FormatDuration renders a tool timeout for the result text that a limit
// reports: "300ms", "30s", "5m". It is the only rendering of ToolTimeout's
// value, and it is written where the limit was felt — in the result of the call
// it stopped — never into a tool description, which is prompt prefix (see the
// var's comment).
//
// The spelling is Go's own duration syntax, shortened: it is compact because
// this line is paid for on every timeout, and exact because the model weighs it
// against how long its call had been running.
func FormatDuration(d time.Duration) string {
	s := d.String() // "300ms", "30s", "5m0s", "1h30m0s", "1h0m0s"
	// "5m0s" is how Go spells a whole number of minutes; the zero seconds are
	// noise, and trimming them is all the shortening this needs.
	switch {
	case strings.HasSuffix(s, "h0m0s"):
		return strings.TrimSuffix(s, "0m0s")
	case strings.HasSuffix(s, "m0s"):
		return strings.TrimSuffix(s, "0s")
	}
	return s
}
