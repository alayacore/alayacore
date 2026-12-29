package providers

import (
	"context"
	"errors"
	"io"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/sse"
)

// pushFn is what the parse tree writes its events into. It reports false when
// the reply is over — an error was recorded — which is what makes a handler stop.
//
// It never reports false for any other reason. There is no consumer to check
// with: the consumer is the one calling Next, and a consumer that stops calling
// has stopped the stream without telling anyone.
type pushFn func(chat.StreamEvent, error) bool

// sseStream is a provider's SSE parse, driven from a goroutine.
//
// The parse tree is unchanged: handlers still write what they produce into a
// sink, because one SSE message genuinely produces several events and a queue is
// the honest shape for that. What changed is what happens to the queue — it used
// to wait for the consumer to ask, and now it is sent.
//
// The sending stops on the context. That is the whole of the cancellation
// story: the consumer ends the step, the context ends, the goroutine finds a
// done context at its next send and returns, and the deferred close releases the
// body. There is no Close for the consumer to call, and no boolean passed back
// down the parse tree to say somebody had stopped listening.
//
// It stays lazy: fill reads until the queue has something, so a slow body is not
// buffered ahead of the consumer. The queue holds only what one SSE message
// produced, and the channel holds one more.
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

	queue []chat.StreamEvent
	err   error
	done  bool
}

// newSSEStream sends the provider's parse into a Stream.
//
// The goroutine it starts lives exactly as long as the reply or the context,
// whichever ends first, and it owns the body: it opens nothing and closes what it
// was given when it returns.
func newSSEStream(ctx context.Context, reader io.Reader, parse func(typ, data string, push pushFn) bool, tail func(push pushFn) error) chat.Stream {
	s := &sseStream{
		reader: reader,
		sse:    sse.NewReader(reader, maxEventBytes),
		parse:  parse,
		tail:   tail,
	}

	ch := make(chan chat.StreamResult, 1)
	go func() {
		defer close(ch)
		if c, ok := reader.(io.Closer); ok {
			defer func() { _ = c.Close() }()
		}
		// A panic in the parse tree travels as the reply's failure rather than
		// ending the process: the step is cut, its content is salvaged, and the
		// stack goes with it. See chat.StreamFunc for why the goroutine needs this.
		defer func() {
			if r := recover(); r != nil {
				select {
				case ch <- chat.StreamResult{Err: chat.NewProviderPanic(r)}:
				case <-ctx.Done():
				}
			}
		}()
		for {
			if ctx.Err() != nil {
				return
			}
			ev, err := s.next()
			if err != nil {
				if errors.Is(err, io.EOF) {
					return // the reply ended; a closed channel is how that reads
				}
				select {
				case ch <- chat.StreamResult{Err: err}:
				case <-ctx.Done():
				}
				return
			}
			select {
			case ch <- chat.StreamResult{Event: ev}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

// push is the sink the parse tree writes into. An error ends the reply: it is
// recorded and reported false, which is what makes a handler stop.
//
// It never reports false for any other reason. There is no consumer to check
// with — the consumer is the one calling Next, and if it stops calling, this is
// simply not running.
func (s *sseStream) push(ev chat.StreamEvent, err error) bool {
	if err != nil {
		s.err = err
		return false
	}
	s.queue = append(s.queue, ev)
	return true
}

// next returns the next event, or io.EOF when the reply is over. It is the parse
// side's own stepping stone and nothing outside this goroutine calls it.
func (s *sseStream) next() (chat.StreamEvent, error) {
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
