package agent

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/llm"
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

// overlappingStream hands out its events slowly, so the walk is still reading
// while a tool that started earlier is still running.
type overlappingStream struct {
	events []llm.StreamEvent
	i      int
	gap    time.Duration
}

func (s *overlappingStream) Next() (llm.StreamEvent, error) {
	if s.i >= len(s.events) {
		return nil, io.EOF
	}
	e := s.events[s.i]
	s.i++
	time.Sleep(s.gap)
	return e, nil
}

func (s *overlappingStream) Close() error { return nil }

// overlapProvider answers the first request with a tool call followed by more
// prose — what Anthropic does, and the shape that makes a tool and the stream
// overlap. Later requests end the task.
type overlapProvider struct{ step int }

func (p *overlapProvider) StreamMessages(_ context.Context, _ []llm.ContentPart, _ []llm.ToolDefinition, _, _ string) (llm.Stream, error) {
	p.step++
	if p.step > 1 {
		return llm.Events(
			llm.TextDeltaEvent{Delta: "done", Key: "b9"},
			llm.TextCompleteEvent{Key: "b9"},
			llm.StepCompleteEvent{Usage: llm.Usage{OutputTokens: 1}, StopReason: "stop"},
		), nil
	}
	return &overlappingStream{gap: 5 * time.Millisecond, events: []llm.StreamEvent{
		llm.ToolInputStartEvent{ID: "c1", Name: "chatty", Key: "b0"},
		llm.ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "b0"},
		llm.ToolInputCompleteEvent{ID: "c1", Key: "b0"},
		llm.TextDeltaEvent{Delta: "while ", Key: "b1"},
		llm.TextDeltaEvent{Delta: "the ", Key: "b1"},
		llm.TextDeltaEvent{Delta: "tool ", Key: "b1"},
		llm.TextDeltaEvent{Delta: "runs", Key: "b1"},
		llm.TextCompleteEvent{Key: "b1"},
		llm.StepCompleteEvent{Usage: llm.Usage{InputTokens: 1}, StopReason: "tool_use"},
	}}, nil
}

func (overlapProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func TestTheSessionNeverWritesTwoFramesAtOnce(t *testing.T) {
	out := &frameIntegrityOutput{}
	agent := llm.NewAgent(llm.AgentConfig{
		Provider: &overlapProvider{},
		MaxSteps: 4,
		Tools: []llm.Tool{{
			Definition: llm.ToolDefinition{Name: "chatty", Schema: json.RawMessage(`{"type":"object"}`)},
			ExecuteStreaming: func(_ context.Context, _ json.RawMessage, onDelta func(string)) ([]llm.ContentPart, error) {
				for i := 0; i < 8; i++ {
					onDelta("preview line")
					time.Sleep(3 * time.Millisecond)
				}
				return []llm.ContentPart{&llm.TextPart{Text: "tool ran"}}, nil
			},
		}},
	})

	session := &Session{
		sessionConfig: sessionConfig{
			modelService:  testModelService(agent, nil, 0),
			SessionConfig: SessionConfig{Output: out},
		},
		sharedState: sharedState{
			histCounter:  200,
			outputBroken: atomic.Bool{},
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 64),
		},
	}
	session.taskResultCh = make(chan []llm.ContentPart, 1)

	session.runTaskNormal(context.Background(), []llm.ContentPart{
		&llm.TextPart{Text: "do it", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})
	<-session.taskResultCh

	if out.worst > 1 {
		t.Errorf("%d writes were inside Output.Write at the same time: an adapter reading a sequence of frames was handed two at once", out.worst)
	}
	if out.frames < 2 {
		t.Fatalf("only %d frames reached the output, so the test never exercised two writers", out.frames)
	}
}
