package providers

import (
	"io"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/sse"
)

// pushFn is what the parse tree writes its events into. It reports false when
// the reply is over — an error was recorded — which is what makes a handler stop.
//
// It never reports false for any other reason. There is no consumer to check
// with: the consumer is the one calling Next, and a consumer that stops calling
// has stopped the stream without telling anyone.
type pushFn func(llm.StreamEvent, error) bool

// sseStream is the pull side of a provider's SSE parse.
//
// It reads the response body a step at a time and hands the consumer one event
// per call. The parse tree it drives is unchanged: handlers still write what they
// produce into a sink, because one SSE message genuinely produces several events
// and a queue is the honest shape for that. What changed is who decides when the
// reading stops — the consumer, by not asking — instead of a boolean the sink
// passed back down the tree to say somebody had stopped listening.
//
// It stays lazy: fill reads until the queue has something, so a slow body is not
// buffered ahead of the consumer. The queue holds only what one SSE message
// produced.
type sseStream struct {
	reader io.Reader
	sse    *sse.Reader

	// parse hands one SSE event to the provider's parse tree, which writes what
	// it produces into push. It reports false when the reply is over: a terminal
	// event arrived, or the body carried an error.
	parse func(typ, data string, push pushFn) bool

	// tail runs once the body is exhausted and reports how the reply ended —
	// nil when it ended properly. It may push final events (the closures a
	// protocol declares at the end rather than per block), so it is given the
	// same sink the parse tree uses.
	tail func(push pushFn) error

	queue []llm.StreamEvent
	err   error
	done  bool
}

func newSSEStream(reader io.Reader, parse func(typ, data string, push pushFn) bool, tail func(push pushFn) error) *sseStream {
	return &sseStream{
		reader: reader,
		sse:    sse.NewReader(reader, maxEventBytes),
		parse:  parse,
		tail:   tail,
	}
}

// push is the sink the parse tree writes into. An error ends the reply: it is
// recorded and reported false, which is what makes a handler stop.
//
// It never reports false for any other reason. There is no consumer to check
// with — the consumer is the one calling Next, and if it stops calling, this is
// simply not running.
func (s *sseStream) push(ev llm.StreamEvent, err error) bool {
	if err != nil {
		s.err = err
		return false
	}
	s.queue = append(s.queue, ev)
	return true
}

// Next returns the next event, or io.EOF when the reply is over.
func (s *sseStream) Next() (llm.StreamEvent, error) {
	for len(s.queue) == 0 {
		if s.done {
			if s.err != nil {
				return nil, s.err
			}
			return nil, io.EOF
		}
		s.fill()
	}
	e := s.queue[0]
	s.queue = s.queue[1:]
	return e, nil
}

func (s *sseStream) fill() {
	for s.sse.Next() {
		ev := s.sse.Event()
		if !s.parse(ev.Type, ev.Data, s.push) {
			break
		}
		if len(s.queue) > 0 {
			return
		}
	}
	s.done = true

	// Whether the tail runs is decided by whether the reply failed, not by why
	// the reading stopped. A parse tree that stopped because it recorded an error
	// has no step to close — running the tail there would present a failed reply
	// as a finished one — and one that stopped at the body's own end (OpenAI's
	// [DONE], a server that simply closes) has exactly the step the tail exists
	// to close.
	if s.err != nil {
		return
	}
	if err := sseErr(s.sse.Err()); err != nil {
		s.err = err
		return
	}
	if s.tail != nil {
		if e := s.tail(s.push); e != nil {
			s.err = e
		}
	}
}

// Close releases the body. Called on every way out of a step, including one that
// never read the stream.
func (s *sseStream) Close() error {
	if c, ok := s.reader.(io.Closer); ok {
		return c.Close()
	}
	return nil
}
