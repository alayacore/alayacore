package llm

import (
	"context"
	"encoding/json"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
)

// callIDRecorder collects the call ids a step reported, under the event that
// carried each one.
type callIDRecorder struct {
	mu      sync.Mutex
	byEvent map[string][]string
}

func (r *callIDRecorder) add(event, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byEvent == nil {
		r.byEvent = map[string][]string{}
	}
	r.byEvent[event] = append(r.byEvent[event], id)
}

func (r *callIDRecorder) ids(event string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.byEvent[event]...)
}

// sink records every event about a tool call, under the name of the event.
func (rec *callIDRecorder) sink(onStepFinish func(contents []ContentPart)) func(Event) error {
	return func(ev Event) error {
		if d, ok := ev.(StepDone); ok {
			if onStepFinish != nil {
				onStepFinish(d.Parts)
			}
			return nil
		}
		switch e := ev.(type) {
		case BlockOpen:
			if e.Kind == BlockToolInput {
				rec.add("BlockOpen", e.CallID)
			}
		case BlockDelta:
			if e.Kind == BlockToolInput {
				rec.add("BlockDelta", e.CallID)
			}
		case BlockClose:
			if e.Kind == BlockToolInput {
				rec.add("BlockClose", e.CallID)
			}
		case ToolResult:
			rec.add("ToolResult", e.CallID)
		}
		return nil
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
	var step int32
	provider := &salvageProvider{seq: func() Stream {
		if atomic.AddInt32(&step, 1) > 1 {
			return Events(
				TextDeltaEvent{Delta: "done", Key: "block:0"},
				TextCompleteEvent{Key: "block:0"},
				StepCompleteEvent{Usage: Usage{OutputTokens: 1}, StopReason: "stop"},
			)
		}
		return Events(
			ToolInputStartEvent{ID: "", Name: "t", Key: "block:0"},
			ToolInputDeltaEvent{ID: "", Delta: "{}", Key: "block:0"},
			ToolInputCompleteEvent{ID: "", Key: "block:0"},
			StepCompleteEvent{Usage: Usage{OutputTokens: 1}, StopReason: "tool_use"},
		)
	}}

	var ran int32
	rec := &callIDRecorder{}
	var finished []ContentPart
	agent := NewAgent(AgentConfig{
		Provider: provider,
		Tools:    []Tool{echoTool(&ran)},
		MaxSteps: 3,
	})

	if _, err := agent.Run(context.Background(), nil, rec.sink(func(contents []ContentPart) {
		finished = append([]ContentPart(nil), contents...)
	}), nil); err != nil {
		t.Fatalf("Run() error = %v, want none", err)
	}
	if got := atomic.LoadInt32(&ran); got != 1 {
		t.Fatalf("the tool ran %d times, want 1", got)
	}

	started := rec.ids("BlockOpen")
	if len(started) != 1 || started[0] == "" {
		t.Fatalf("BlockOpen ids = %q, want one non-empty id", started)
	}
	id := started[0]
	for _, event := range []string{"BlockDelta", "BlockClose", "ToolResult"} {
		got := rec.ids(event)
		if len(got) != 1 || got[0] != id {
			t.Errorf("%s ids = %q, want the minted %q", event, got, id)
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
}

// An invented id is written into history, so it must not meet one already in
// the conversation: two calls of one task that the provider left unnamed get
// different ids, and the id stays within the characters every wire accepts.
func TestMintedCallIDsDifferAcrossSteps(t *testing.T) {
	var step int32
	provider := &salvageProvider{seq: func() Stream {
		if atomic.AddInt32(&step, 1) > 2 {
			return Events(
				TextDeltaEvent{Delta: "done", Key: "block:0"},
				TextCompleteEvent{Key: "block:0"},
				StepCompleteEvent{Usage: Usage{OutputTokens: 1}, StopReason: "stop"},
			)
		}
		return Events(
			ToolInputStartEvent{ID: "", Name: "t", Key: "block:0"},
			ToolInputDeltaEvent{ID: "", Delta: "{}", Key: "block:0"},
			ToolInputCompleteEvent{ID: "", Key: "block:0"},
			StepCompleteEvent{Usage: Usage{OutputTokens: 1}, StopReason: "tool_use"},
		)
	}}

	var ran int32
	rec := &callIDRecorder{}
	agent := NewAgent(AgentConfig{
		Provider: provider,
		Tools:    []Tool{echoTool(&ran)},
		MaxSteps: 4,
	})
	if _, err := agent.Run(context.Background(), nil, rec.sink(nil), nil); err != nil {
		t.Fatalf("Run() error = %v, want none", err)
	}

	ids := rec.ids("BlockOpen")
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
