package llm

import (
	"io"
)

// Stream is a provider's reply, pulled one event at a time.
//
// The consumer drives it. Next is called when the caller wants the next event, so
// a consumer that stops calling has stopped the stream, and nothing runs between
// two calls: leaving a step early leaves no tail for the provider to run and no
// buffer holding content nobody will read.
//
// What pulling costs is who closes. The consumer holds the stream and must Close
// it; streamEvents does so on its one path in, which covers every way out of the
// step.
type Stream interface {
	// Next returns the next event.
	//
	// It returns io.EOF when the stream is exhausted, which is the ordinary end
	// of a reply and not a failure. Any other non-nil error is a failure, and is
	// reported the way a step reports one: a stream that had delivered nothing
	// may be re-sent, one that had delivered content is cut (see sendWithRetry).
	Next() (StreamEvent, error)

	// Close releases whatever the stream holds — the response body, in every
	// provider that has one. It is safe to call more than once, and safe to call
	// on a stream that was never read.
	Close() error
}

// Events is a Stream over a fixed sequence, for a caller that already has the
// events: a test double standing in for a provider, or a replay of a recorded
// reply.
//
// It exists so that standing in for a provider is one line rather than a type.
// A sequence with any control flow in it — waiting on a context, spacing events
// out, choosing by call number — is not a fixed sequence, and those build a
// Stream out of StreamFunc or implement the interface directly.
func Events(events ...StreamEvent) Stream { return &sliceStream{events: events} }

type sliceStream struct {
	events []StreamEvent
	i      int
}

func (s *sliceStream) Next() (StreamEvent, error) {
	if s.i >= len(s.events) {
		return nil, io.EOF
	}
	e := s.events[s.i]
	s.i++
	return e, nil
}

func (s *sliceStream) Close() error { return nil }

// StreamFunc builds a Stream whose events come from next, called once per event.
//
// next returns io.EOF when the stream is exhausted. It may do anything between
// events — wait, sleep, consult state — because the caller is the one asking, and
// a caller that stops asking has stopped the stream.
func StreamFunc(next func() (StreamEvent, error)) Stream { return &funcStream{next: next} }

type funcStream struct{ next func() (StreamEvent, error) }

func (s *funcStream) Next() (StreamEvent, error) { return s.next() }

// Nothing holds a resource, so there is nothing to release.
func (s *funcStream) Close() error { return nil }
