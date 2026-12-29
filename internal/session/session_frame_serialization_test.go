package session

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
)

// An adapter is handed bytes and reads them as a sequence of frames. Two frames
// interleaved are not two frames: they are one that cannot be parsed, and an
// adapter has no way to tell where the damage starts.
//
// More than one goroutine writes to the session's output, and that is the design
// rather than an accident of it — the walk reports blocks and step boundaries,
// while each tool call reports its own result and its own previews from the
// goroutine it ran on, without waiting for the walk (see docs/tool-execution.md
// → "Two Producers, One Window, and the Lock That Chooses"). So the session
// serializes, and an adapter needs no lock of its own.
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

	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 0),
			Config:       Config{Output: out},
		},
		sharedState: sharedState{
			histCounter:  200,
			outputBroken: atomic.Bool{},
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 64),
		},
	}
	session.taskResultCh = make(chan []chat.ContentPart, 1)

	session.runTaskNormal(context.Background(), []chat.ContentPart{
		&chat.TextPart{Text: "do it", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	})
	<-session.taskResultCh

	if out.worst > 1 {
		t.Errorf("%d writes were inside Output.Write at the same time: an adapter reading a sequence of frames was handed two at once", out.worst)
	}
	if out.frames < 2 {
		t.Fatalf("only %d frames reached the output, so the test never exercised two writers", out.frames)
	}
}
