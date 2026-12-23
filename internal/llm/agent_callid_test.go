package llm

import (
	"context"
	"encoding/json"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// callIDRecorder collects the call ids a step's callbacks were given.
type callIDRecorder struct {
	mu     sync.Mutex
	byHook map[string][]string
}

func (r *callIDRecorder) add(hook, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byHook == nil {
		r.byHook = map[string][]string{}
	}
	r.byHook[hook] = append(r.byHook[hook], id)
}

func (r *callIDRecorder) ids(hook string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.byHook[hook]...)
}

// callbacks wires every tool hook to the recorder.
func (r *callIDRecorder) callbacks(onStepFinish func(contents []ContentPart)) StreamCallbacks {
	return StreamCallbacks{
		OnToolInputStart: func(id, _ string, _ uint64, _ time.Time) error {
			r.add("start", id)
			return nil
		},
		OnToolInputDelta: func(id, _ string, _ uint64) error {
			r.add("delta", id)
			return nil
		},
		OnToolInputComplete: func(id string, _ json.RawMessage, _ uint64, _ time.Time) error {
			r.add("complete", id)
			return nil
		},
		OnToolOutput: func(id string, _ []ContentPart, _ error, _ uint64, _ time.Time) error {
			r.add("output", id)
			return nil
		},
		OnStepFinish: func(contents []ContentPart, _ Usage) error {
			if onStepFinish != nil {
				onStepFinish(contents)
			}
			return nil
		},
	}
}

// echoTool is a tool named "t" that reports whether it ran.
func echoTool(ran *int32) Tool {
	return Tool{
		Definition: ToolDefinition{Name: "t", Schema: json.RawMessage(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
			atomic.AddInt32(ran, 1)
			return []ContentPart{&TextPart{Text: "ok"}}, nil
		},
	}
}

// A provider that names no tool call still gets one identity end to end: the id
// the assembler mints at the start event is the one every frame about the call
// carries and the one history records. What used to happen instead was that the
// empty id reached execution — the tool ran, its result could not be paired
// with the call, and a finished step failed with `tool result missing for tool
// call ""`.
func TestStreamMintsACallIDTheProviderOmitted(t *testing.T) {
	for _, serial := range []bool{false, true} {
		name := "parallel"
		if serial {
			name = "serial"
		}
		t.Run(name, func(t *testing.T) {
			var step int32
			provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
				if atomic.AddInt32(&step, 1) > 1 {
					yield(TextDeltaEvent{Delta: "done", Key: "block:0"}, nil)
					yield(TextCompleteEvent{Key: "block:0"}, nil)
					yield(StepCompleteEvent{Usage: Usage{OutputTokens: 1}, StopReason: "stop"}, nil)
					return
				}
				if !yield(ToolInputStartEvent{ID: "", Name: "t", Key: "block:0"}, nil) {
					return
				}
				if !yield(ToolInputDeltaEvent{ID: "", Delta: "{}", Key: "block:0"}, nil) {
					return
				}
				if !yield(ToolInputCompleteEvent{ID: "", Key: "block:0"}, nil) {
					return
				}
				yield(StepCompleteEvent{Usage: Usage{OutputTokens: 1}, StopReason: "tool_use"}, nil)
			}}

			var ran int32
			rec := &callIDRecorder{}
			var finished []ContentPart
			agent := NewAgent(AgentConfig{
				Provider:        provider,
				Tools:           []Tool{echoTool(&ran)},
				MaxSteps:        3,
				SerialToolCalls: serial,
			})

			if _, err := agent.Stream(context.Background(), nil, rec.callbacks(func(contents []ContentPart) {
				finished = append([]ContentPart(nil), contents...)
			})); err != nil {
				t.Fatalf("Stream() error = %v, want none", err)
			}
			if got := atomic.LoadInt32(&ran); got != 1 {
				t.Fatalf("the tool ran %d times, want 1", got)
			}

			started := rec.ids("start")
			if len(started) != 1 || started[0] == "" {
				t.Fatalf("OnToolInputStart ids = %q, want one non-empty id", started)
			}
			id := started[0]
			for _, hook := range []string{"delta", "complete", "output"} {
				got := rec.ids(hook)
				if len(got) != 1 || got[0] != id {
					t.Errorf("OnToolInput%s ids = %q, want the minted %q", hook, got, id)
				}
			}

			// The record holds the pair under the same id.
			var calls, results []string
			for _, p := range finished {
				switch v := p.(type) {
				case *ToolInputPart:
					calls = append(calls, v.ID)
				case *ToolOutputPart:
					results = append(results, v.ID)
				}
			}
			if len(calls) != 1 || calls[0] != id {
				t.Errorf("recorded calls = %v, want one with id %q", calls, id)
			}
			if len(results) != 1 || results[0] != id {
				t.Errorf("recorded results = %v, want one with id %q", results, id)
			}
		})
	}
}

// An invented id is written into history, so it must not meet one already in
// the conversation: two calls of one task that the provider left unnamed get
// different ids, and the id stays within the characters every wire accepts.
func TestMintedCallIDsDifferAcrossSteps(t *testing.T) {
	var step int32
	provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
		n := atomic.AddInt32(&step, 1)
		if n > 2 {
			yield(TextDeltaEvent{Delta: "done", Key: "block:0"}, nil)
			yield(TextCompleteEvent{Key: "block:0"}, nil)
			yield(StepCompleteEvent{Usage: Usage{OutputTokens: 1}, StopReason: "stop"}, nil)
			return
		}
		if !yield(ToolInputStartEvent{ID: "", Name: "t", Key: "block:0"}, nil) {
			return
		}
		if !yield(ToolInputDeltaEvent{ID: "", Delta: "{}", Key: "block:0"}, nil) {
			return
		}
		if !yield(ToolInputCompleteEvent{ID: "", Key: "block:0"}, nil) {
			return
		}
		yield(StepCompleteEvent{Usage: Usage{OutputTokens: 1}, StopReason: "tool_use"}, nil)
	}}

	var ran int32
	rec := &callIDRecorder{}
	agent := NewAgent(AgentConfig{
		Provider: provider,
		Tools:    []Tool{echoTool(&ran)},
		MaxSteps: 4,
	})
	if _, err := agent.Stream(context.Background(), nil, rec.callbacks(nil)); err != nil {
		t.Fatalf("Stream() error = %v, want none", err)
	}

	ids := rec.ids("start")
	if len(ids) != 2 {
		t.Fatalf("invented %d call ids over two steps, want 2: %q", len(ids), ids)
	}
	if ids[0] == "" || ids[1] == "" {
		t.Fatalf("invented call ids = %q, want two non-empty ids", ids)
	}
	if ids[0] == ids[1] {
		t.Fatalf("two steps invented the same call id %q", ids[0])
	}
	safe := regexp.MustCompile(`^call_[0-9a-f]+_[0-9]+$`)
	for _, id := range ids {
		if !safe.MatchString(id) {
			t.Errorf("invented call id %q is not [A-Za-z0-9_]-safe with the call_ prefix", id)
		}
	}
}
