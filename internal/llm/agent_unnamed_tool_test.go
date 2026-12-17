package llm

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
)

// A tool call with no name cannot be replayed: every provider's request builder
// sends it back under that name, and the session file refuses a call frame
// without one. A provider that completes a call without ever naming it fails
// the step with an error that says so, records no ToolInputPart and executes
// nothing. The old path recorded the unnamed call, ran "unknown tool: ", and
// wrote a session file that could not be loaded again.
func TestToolCallWithoutNameFailsTheStep(t *testing.T) {
	for _, serial := range []bool{false, true} {
		name := "parallel"
		if serial {
			name = "serial"
		}
		t.Run(name, func(t *testing.T) {
			provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
				if !yield(ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"}, nil) {
					return
				}
				if !yield(ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil) {
					return
				}
				yield(StepCompleteEvent{Usage: Usage{OutputTokens: 1}, StopReason: "tool_use"}, nil)
			}}
			var ran int32
			var finished []ContentPart
			agent := NewAgent(AgentConfig{
				Provider: provider,
				Tools: []Tool{{
					Definition: ToolDefinition{Name: "t", Schema: json.RawMessage(`{"type":"object"}`)},
					Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
						atomic.AddInt32(&ran, 1)
						return []ContentPart{&TextPart{Text: "ok"}}, nil
					},
				}},
				MaxSteps:        1,
				SerialToolCalls: serial,
			})

			_, err := agent.Stream(context.Background(), nil, StreamCallbacks{
				OnStepFinish: func(contents []ContentPart, _ Usage) error {
					finished = append([]ContentPart(nil), contents...)
					return nil
				},
			})
			if err == nil {
				t.Fatal("Stream succeeded for a tool call with no name")
			}
			if !strings.Contains(err.Error(), "without a name") || !strings.Contains(err.Error(), "c1") {
				t.Errorf("err = %v, want one naming the unnamed call", err)
			}
			if got := atomic.LoadInt32(&ran); got != 0 {
				t.Errorf("the tool executed %d times, want 0", got)
			}
			for _, p := range finished {
				if tc, ok := p.(*ToolInputPart); ok {
					t.Errorf("an unnamed call was recorded: %+v", tc)
				}
			}
		})
	}
}
