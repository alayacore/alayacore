package llm

import (
	"errors"
	"fmt"
	"io"
	"runtime/debug"
)

// Stream is a provider's reply, delivered as messages.
//
// A stream is a channel, not something a consumer polls. The provider sends and
// the consumer receives, and neither waits on the other's goroutine to make
// progress. That is the whole reason the shape changed: a reply a consumer has
// to *ask* for ties the act of reading it to the act of acting on it, so whoever
// reads the model is also the only one who can speak — and a tool that finished
// has nowhere to go but past that reader, straight to the caller. With a channel
// the reader is free to be a reader, and a step can watch its model and its
// tools at the same time.
//
// The end is the channel closing. There is no sentinel to recognize: "the reply
// is over" and "the reply broke" are no longer the same signal wearing two
// spellings, which is what io.EOF was.
//
// Nothing here has to be closed by the consumer. The context the provider was
// given ends it when the step ends, the way a process that is told to stop stops:
// a provider still sending finds a done context and stops. The provider owns its
// own resources — the response body, in every provider that has one — because it
// is the one that opened them.
type Stream <-chan StreamResult

// StreamResult is one thing a provider's reply delivered, or the reason it
// stopped delivering.
type StreamResult struct {
	// Event is what arrived. It is nil exactly when Err is not.
	Event StreamEvent

	// Err is why the reply stopped before its end. The channel closes after it,
	// so a consumer that reads one result carrying an error and then sees the
	// channel closed has read the whole failure.
	Err error
}

// Events is a Stream over a fixed sequence, for a caller that already has the
// events: a test double standing in for a provider, or a replay of a recorded
// reply.
//
// It exists so that standing in for a provider is one line rather than a type.
// A sequence with any control flow in it — waiting on a context, spacing events
// out, choosing by call number — is not a fixed sequence, and those build a
// Stream out of StreamFunc.
func Events(events ...StreamEvent) Stream {
	ch := make(chan StreamResult, len(events))
	for _, e := range events {
		ch <- StreamResult{Event: e}
	}
	close(ch)
	return ch
}

// StreamFunc builds a Stream whose events come from next, called once per event.
//
// next returns io.EOF when the stream is exhausted and any other error when the
// reply broke. It runs on its own goroutine from the moment this is called, so
// it may wait, sleep or consult state between events.
//
// A next that never returns leaves this goroutine parked on its send. That is
// not a new failure mode: the consumer waiting for the next event was parked
// there too, so the step waits either way — only the place it waits has moved.
func StreamFunc(next func() (StreamEvent, error)) Stream {
	ch := make(chan StreamResult, 1)
	go func() {
		defer close(ch)
		defer reportPanic(ch)
		for {
			ev, err := next()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return
				}
				ch <- StreamResult{Err: err}
				return
			}
			ch <- StreamResult{Event: ev}
		}
	}()
	return ch
}

// reportPanic turns a panic on a provider's goroutine into the reason the reply
// stopped, and keeps the stack.
//
// It is deferred directly rather than inside another closure, and that matters:
// recover only reports a panic to the function the defer named. Wrapped in
// func(){ reportPanic(ch) } it always returned nil and the panic went on to end
// the process.
//
// It exists because the goroutine is new. A provider whose parse tree panics used
// to panic on the consumer's goroutine, where the step's recover caught it and
// turned it into a failed step with its salvaged content — which is the behavior
// TestStreamSalvagesContentOnPanic pins. Moving the parse onto a goroutine of its
// own would have moved the panic somewhere nobody is listening, and an
// unrecovered panic there ends the process holding nothing.
//
// So the panic travels as the reply's failure instead: the step is cut, what it
// streamed is salvaged, and the session lives. The stack goes into the error
// because recovering is what hides a panic, and a swallowed one nobody can
// diagnose is worse than a crash.
func reportPanic(ch chan StreamResult) {
	if r := recover(); r != nil {
		ch <- StreamResult{Err: NewProviderPanic(r)}
	}
}

// providerPanicError is a panic that happened inside the provider, on the
// goroutine delivering its reply.
//
// It exists so the panic keeps being what it was. The step's own recover used to
// catch it, and what it made of it was a failed step: this program has a bug, and
// asking the model again repairs nothing. Delivered as an ordinary stream failure
// it would instead read as a cut reply — worth resuming — and the task would send
// the same request again, once per resume, each time salvaging the same content
// into history a second time.
//
// So the two are told apart by type rather than by message.
type providerPanicError struct{ err error }

func (e *providerPanicError) Error() string { return e.err.Error() }
func (e *providerPanicError) Unwrap() error { return e.err }

// newProviderPanic reports a recovered panic with its stack, as the reason a
// reply stopped. The stack is in the error because recovering is what hides a
// panic, and a swallowed one nobody can diagnose is worse than a crash.
func NewProviderPanic(r any) error {
	return &providerPanicError{err: fmt.Errorf("provider panic: %v\n%s", r, debug.Stack())}
}
