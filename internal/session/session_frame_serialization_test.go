package session

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// An adapter is handed bytes and reads them as a sequence of frames. Two frames
// interleaved are not two frames: they are one that cannot be parsed, and an
// adapter has no way to tell where the damage starts.
//
// More than one goroutine has a frame to send, and that is the design rather
// than an accident of it — the walk reports blocks and step boundaries, while
// each tool call reports its own result and its own previews from the goroutine
// it ran on, without waiting for the walk (see docs/tool-execution.md → "Two
// Producers, One Window, and the Lock That Chooses"). They do not write: they
// queue, and one goroutine owns Output. This test drives the real run() loop,
// because the queue is what the guarantee rests on — a session whose loop was
// never started has no writer, and the frames it writes directly are that
// constructor's alone.
//
// Every production adapter happens to take a lock inside Write, but three of
// those locks are for the adapter's own decoder and window state. Frame
// integrity was a side effect of them, never a promise anyone made — which is
// why this test asserts it here rather than trusting the next adapter to
// discover it.
type frameIntegrityOutput struct {
	mu     sync.Mutex
	inside int
	worst  int
	frames int
}

func (o *frameIntegrityOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	o.inside++
	o.frames++
	if o.inside > o.worst {
		o.worst = o.inside
	}
	o.mu.Unlock()

	// Long enough for a second writer that arrived during this one to be
	// inside too. Nothing here touches shared state beyond the counters, so
	// this is not a race the detector would find by itself — the count is the
	// finding.
	time.Sleep(2 * time.Millisecond)

	o.mu.Lock()
	o.inside--
	o.mu.Unlock()
	return len(p), nil
}

// overlappingStream sends its events slowly, so the walk is still reading while
// a tool that started earlier is still running.
func overlappingStream(gap time.Duration, events ...chat.StreamEvent) chat.Stream {
	ch := make(chan chat.StreamResult, len(events))
	go func() {
		defer close(ch)
		for _, e := range events {
			time.Sleep(gap)
			ch <- chat.StreamResult{Event: e}
		}
	}()
	return ch
}

// overlapProvider answers the first request with a tool call followed by more
// prose — what Anthropic does, and the shape that makes a tool and the stream
// overlap. Later requests end the task.
type overlapProvider struct{ step int }

func (p *overlapProvider) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	p.step++
	if p.step > 1 {
		return chat.Events(
			chat.TextDeltaEvent{Delta: "done", Key: "b9"},
			chat.TextCompleteEvent{Key: "b9"},
			chat.StepCompleteEvent{Usage: chat.Usage{OutputTokens: 1}, StopReason: "stop"},
		), nil
	}
	return overlappingStream(5*time.Millisecond,
		chat.ToolInputStartEvent{ID: "c1", Name: "chatty", Key: "b0"},
		chat.ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "b0"},
		chat.ToolInputCompleteEvent{ID: "c1", Key: "b0"},
		chat.TextDeltaEvent{Delta: "while ", Key: "b1"},
		chat.TextDeltaEvent{Delta: "the ", Key: "b1"},
		chat.TextDeltaEvent{Delta: "tool ", Key: "b1"},
		chat.TextDeltaEvent{Delta: "runs", Key: "b1"},
		chat.TextCompleteEvent{Key: "b1"},
		chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 1}, StopReason: "tool_use"},
	), nil
}

func (overlapProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func TestTheSessionNeverWritesTwoFramesAtOnce(t *testing.T) {
	out := &frameIntegrityOutput{}
	loop := chat.NewLoop(chat.LoopConfig{
		Provider: &overlapProvider{},
		MaxSteps: 4,
		Tools: []chat.Tool{{
			Definition: chat.ToolDefinition{Name: "chatty", Schema: json.RawMessage(`{"type":"object"}`)},
			ExecuteStreaming: func(_ context.Context, _ json.RawMessage, onDelta func(string)) ([]chat.ContentPart, error) {
				for i := 0; i < 8; i++ {
					onDelta("preview line")
					time.Sleep(3 * time.Millisecond)
				}
				return []chat.ContentPart{&chat.TextPart{Text: "tool ran"}}, nil
			},
		}},
	})

	ctx, cancel := context.WithCancel(context.Background())
	r, w := io.Pipe()
	t.Cleanup(func() {
		_ = w.Close()
		cancel()
	})

	s := &Session{
		sessionConfig: sessionConfig{
			// A non-nil provider is what EnsureInitialized's fast path checks; the loop
			// carries the real one, and the fast path means this is never consulted.
			modelService: testModelService(loop, &overlapProvider{}, 0),
			Config:       Config{Input: r, Output: out},
		},
		runState: runState{
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []chat.ContentPart, 1),
			cancelReqCh:  make(chan chan bool, 1),
		},
		sharedState: sharedState{
			histCounter:   200,
			sessionCtx:    ctx,
			sessionCancel: cancel,
			confirmChs:    make(map[string]chan bool),
		},
		runDoneCh: make(chan struct{}),
	}
	s.mcpService = newMCPService(nil)
	s.Start()
	waitForReady(t, s)

	if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("1", "do it")); err != nil {
		t.Fatalf("write UT: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagUserEnd, ""); err != nil {
		t.Fatalf("write UE: %v", err)
	}

	// End the input and let the session run to the end. run() does not exit while
	// a task is in flight, and Done() fires after the writer has drained, so
	// everything this task wrote is in out by the time we look.
	_ = w.Close()
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatalf("the session never finished; %d frames reached the output", out.frames)
	}

	if out.worst > 1 {
		t.Errorf("%d writes were inside Output.Write at the same time: an adapter reading a sequence of frames was handed two at once", out.worst)
	}
	if out.frames < 2 {
		t.Fatalf("only %d frames reached the output, so the test never exercised two writers", out.frames)
	}
}
