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
	"io"
	"runtime"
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
				taskEventCh:  make(chan taskEvent, 64),
				taskResultCh: make(chan []chat.ContentPart, 1),
				cancelReqCh:  make(chan chan bool, 1),
			},
			sharedState: sharedState{
				sessionCtx:    ctx,
				sessionCancel: cancel,
				confirmChs:    make(map[string]chan bool),
			},
			runDoneCh: make(chan struct{}),
		}
		s.mcpService = newMCPService(nil)
		s.Start()
		waitForReady(t, s)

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
