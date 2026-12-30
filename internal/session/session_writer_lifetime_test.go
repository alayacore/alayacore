package session

// The writer's lifetime. Nothing in Go reports a goroutine that outlived what it
// worked for, so the guarantee has to be structural and then pinned: run()'s
// deferred teardown closes the queue and waits for the writer, which is what
// makes Done() mean the output is drained — and what makes the writer unable to
// outlive the session.
//
// The leak this guards against is the quiet kind. A writer parked on a queue that
// nobody will close holds its Output, and with it whatever the adapter is reading
// from, for the life of the process.

import (
	"context"
	"errors"
	"io"
	"runtime"
	"sync"
	"testing"
	"time"

	"encoding/json"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// nilProvider stands in for a provider this session never asks for: the task
// never runs, so all the test is exercising is the writer's lifetime.
type nilProvider struct{}

func (nilProvider) StreamMessages(context.Context, []chat.ContentPart, []chat.ToolDefinition, string, string) (chat.Stream, error) {
	return nil, nil
}
func (nilProvider) SetReasoningConfigs(map[int]json.RawMessage) {}

func TestTheWriterDoesNotOutliveTheSession(t *testing.T) {
	// Settle first: a session that has just been built may still have goroutines
	// from the previous sub-test winding down, and the count below is only
	// meaningful against a baseline that has stopped moving.
	runtime.GC()
	time.Sleep(100 * time.Millisecond)
	before := runtime.NumGoroutine()

	for range 20 {
		ctx, cancel := context.WithCancel(context.Background())
		r, w := io.Pipe()

		s := &Session{
			sessionConfig: sessionConfig{
				modelService: testModelService(nil, nilProvider{}, 0),
				Config:       Config{Input: r, Output: &syncOutput{}},
			},
			runState: runState{
				taskEventCh: make(chan taskEvent, 64),
			},
			sharedState: sharedState{
				sessionCtx:    ctx,
				sessionCancel: cancel,
				confirmChs:    make(map[string]chan bool),
				askCh:         make(chan ask),
			},
			runDoneCh: make(chan struct{}),
		}
		s.mcpService = newMCPService(nil)
		s.Start()

		if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("1", "hi")); err != nil {
			t.Fatalf("write UT: %v", err)
		}
		_ = w.Close()

		select {
		case <-s.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the session never finished")
		}
		cancel()
	}

	// Every session above started a writer and tore it down on the way out. Give
	// them a moment to be reclaimed, then require the count back where it was.
	runtime.GC()
	time.Sleep(300 * time.Millisecond)
	after := runtime.NumGoroutine()

	if after > before {
		buf := make([]byte, 1<<16)
		stacks := string(buf[:runtime.Stack(buf, true)])
		t.Fatalf("%d goroutine(s) outlived %d sessions (before=%d after=%d)\n%s",
			after-before, 20, before, after, stacks)
	}
}

// failingOutput fails every write and counts the attempts, standing in for an
// adapter that has gone away.
type failingOutput struct {
	mu      sync.Mutex
	attempt int
}

func (f *failingOutput) Write(p []byte) (int, error) {
	f.mu.Lock()
	f.attempt++
	f.mu.Unlock()
	return 0, errors.New("adapter gone")
}

func (f *failingOutput) attempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempt
}

// TestAWriterThatFailedStopsWriting pins what the writer knows privately.
//
// Once a frame could not be delivered the reader is not there, so every frame
// after it is going to nobody. Draining the queue is still correct — a sender
// blocked on a full queue would otherwise wait for a writer that stopped reading
// — but writing to it is waste, and how much waste depends on the queue depth:
// the old shape let all of them through.
//
// The count is the whole assertion. One attempt means the writer stopped at the
// first failure; N means it kept trying every frame it was handed.
func TestAWriterThatFailedStopsWriting(t *testing.T) {
	const queued = 8

	out := &failingOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s := &Session{
		sessionConfig: sessionConfig{Config: Config{Output: out}},
		sharedState:   sharedState{sessionCtx: ctx, sessionCancel: cancel},
	}
	s.outFrameCh = make(chan outFrame, queued)
	s.shutdownCh = make(chan struct{})

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.writeLoop()
	}()

	frame := outFrame{tag: "UX", value: wiretest.UserText("", "x")}
	for i := 0; i < queued; i++ {
		s.outFrameCh <- frame
	}
	close(s.shutdownCh)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the writer never drained")
	}

	if got := out.attempts(); got != 1 {
		t.Errorf("write attempts = %d, want 1: the writer kept going after the first "+
			"failure and spent %d more on a reader that is not there", got, got-1)
	}
	if ctx.Err() == nil {
		t.Error("a failed write did not end the session")
	}
}
