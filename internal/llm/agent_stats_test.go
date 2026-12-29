package llm

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

// timedProvider simulates a provider stream with realistic timing:
// 50ms of request/network latency before the first delta (TTFT), then
// 250ms of generation, then the step completes with authoritative usage.
type timedProvider struct{}

func (m *timedProvider) StreamMessages(
	_ context.Context,
	_ []ContentPart,
	_ []ToolDefinition,
	_, _ string,
) (Stream, error) {
	i := 0
	return StreamFunc(func() (StreamEvent, error) {
		switch i {
		case 0:
			i++
			time.Sleep(50 * time.Millisecond)
			return TextDeltaEvent{Delta: "Hello ", Key: "block:0"}, nil
		case 1:
			i++
			time.Sleep(250 * time.Millisecond)
			return TextDeltaEvent{Delta: "world", Key: "block:0"}, nil
		case 2:
			i++
			return TextCompleteEvent{Key: "block:0"}, nil
		case 3:
			i++
			return StepCompleteEvent{
				Usage: Usage{
					InputTokens:  10,
					OutputTokens: 100,
				},
				StopReason: "end_turn",
			}, nil
		}
		return nil, io.EOF
	}), nil
}

func (m *timedProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestAgentStepStats verifies that the walk computes per-step speed
// metrics from the provider's authoritative usage and fires OnStepStats
// exactly once, before StepDone.
//
// TokensPerSec is the END-TO-END throughput: 100 tokens over the whole
// round trip (Duration ≈ 300ms) → ≈ 333 tok/s. No reliability gates.
func TestAgentStepStats(t *testing.T) {
	a := NewAgent(AgentConfig{Provider: &timedProvider{}, MaxSteps: 5})

	var gotStats []StepStats
	steps := 0
	// Speed and the step's end are one event now, so there is no ordering
	// between them to record: what used to be two callbacks in a fixed order
	// is one value carried together.
	events := func(ev Event) error {
		if d, ok := ev.(StepDone); ok {
			gotStats = append(gotStats, d.Stats)
			steps++
		}
		return nil
	}

	if _, err := a.Run(context.Background(), nil, events, nil); err != nil {
		t.Fatalf("Stream failed: %v", err)
	}

	if len(gotStats) != 1 {
		t.Fatalf("stats reported %d times, want 1", len(gotStats))
	}
	if steps != 1 {
		t.Errorf("step-end events = %d, want 1", steps)
	}
}

// TestAgentStepStatsToolOnlyStep verifies that a tool-call-only step still
// records TTFT (from the tool input delta) and a Duration, while TPS is 0
// when the provider reports no output tokens.
func TestAgentStepStatsToolOnlyStep(t *testing.T) {
	a := NewAgent(AgentConfig{
		Provider: &toolOnlyTimedProvider{},
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
			Execute:    func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) { return nil, nil },
		}},
		MaxSteps: 5,
	})

	var got []StepStats
	callbacks := func(ev Event) error {
		d, ok := ev.(StepDone)
		if !ok {
			return nil
		}

		got = append(got, d.Stats)
		return nil
	}
	if _, err := a.Run(context.Background(), nil, callbacks, nil); err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("OnStepStats called %d times, want 2 (tool step + text step)", len(got))
	}
	st := got[0] // step 1: tool-only
	if st.OutputTokens != 0 {
		t.Errorf("OutputTokens = %d, want 0 for tool-only step", st.OutputTokens)
	}
	if st.TokensPerSec != 0 {
		t.Errorf("TokensPerSec = %.1f, want 0 (no output tokens)", st.TokensPerSec)
	}
	if st.TimeToFirstToken == 0 {
		t.Error("TimeToFirstToken = 0, want tool input delta counted as first token")
	}
	if st.Duration == 0 {
		t.Error("Duration = 0, want stream duration recorded")
	}

	// Step 2: 5 output tokens — the simple end-to-end formula still
	// reports a speed (no gates, display never blanks).
	if st2 := got[1]; st2.OutputTokens != 5 || st2.TokensPerSec <= 0 {
		t.Errorf("step 2: OutputTokens=%d TokensPerSec=%.1f, want 5/>0 (no gates)",
			st2.OutputTokens, st2.TokensPerSec)
	}
}

// TestAgentStepStatsAlwaysShows verifies the "simple and stable" contract:
// every completed step with output tokens reports a TokensPerSec — short
// outputs, burst deliveries, and normal streaming alike. No reliability
// gates, no blank display.
func TestAgentStepStatsAlwaysShows(t *testing.T) {
	a := NewAgent(AgentConfig{
		Provider: &variedProvider{},
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
			Execute:    func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) { return nil, nil },
		}},
		MaxSteps: 5,
	})

	var got []StepStats
	callbacks := func(ev Event) error {
		if d, ok := ev.(StepDone); ok {
			got = append(got, d.Stats)
		}
		return nil
	}
	if _, err := a.Run(context.Background(), nil, callbacks, nil); err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("OnStepStats called %d times, want 3", len(got))
	}
	for i, st := range got {
		if st.OutputTokens == 0 {
			continue // no tokens → nothing to measure
		}
		if st.TokensPerSec <= 0 {
			t.Errorf("step %d: OutputTokens=%d TokensPerSec=%.1f, want >0 (always shows)",
				i+1, st.OutputTokens, st.TokensPerSec)
		}
	}
}

// variedProvider emits, per call:
//
//  1. step 1 — tool call, 20 output tokens, long window (short output);
//  2. step 2 — tool call, 100 output tokens, BURST (all deltas arrive
//     immediately — the previously-inflated case);
//  3. step 3 — text, 100 output tokens, normal streaming.
//
// All three must report TokensPerSec under the simple end-to-end formula.
type variedProvider struct {
	calls int
}

func (m *variedProvider) StreamMessages(
	_ context.Context,
	_ []ContentPart,
	_ []ToolDefinition,
	_, _ string,
) (Stream, error) {
	m.calls++
	call := m.calls
	i := 0
	return StreamFunc(func() (StreamEvent, error) {
		switch call {
		case 1:
			switch i {
			case 0:
				i++
				time.Sleep(100 * time.Millisecond)
				return ToolInputStartEvent{ID: "c1", Name: "t", Key: "block:0"}, nil
			case 1:
				i++
				return ToolInputDeltaEvent{ID: "c1", Delta: `{}`, Key: "block:0"}, nil
			case 2:
				i++
				return ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil
			case 3:
				i++
				time.Sleep(200 * time.Millisecond)
				return StepCompleteEvent{Usage: Usage{OutputTokens: 20}, StopReason: "tool_use"}, nil
			}
		case 2:
			switch i {
			case 0:
				i++
				return ToolInputStartEvent{ID: "c2", Name: "t", Key: "block:0"}, nil
			case 1:
				i++
				return ToolInputDeltaEvent{ID: "c2", Delta: `{}`, Key: "block:0"}, nil
			case 2:
				i++
				return ToolInputCompleteEvent{ID: "c2", Key: "block:0"}, nil
			case 3:
				i++
				return StepCompleteEvent{Usage: Usage{OutputTokens: 100}, StopReason: "tool_use"}, nil
			}
		default:
			switch i {
			case 0:
				i++
				time.Sleep(50 * time.Millisecond)
				return TextDeltaEvent{Delta: "x", Key: "block:0"}, nil
			case 1:
				i++
				time.Sleep(250 * time.Millisecond)
				return TextDeltaEvent{Delta: "y", Key: "block:0"}, nil
			case 2:
				i++
				return TextCompleteEvent{Key: "block:0"}, nil
			case 3:
				i++
				return StepCompleteEvent{Usage: Usage{OutputTokens: 100}, StopReason: "end_turn"}, nil
			}
		}
		// The script for this call is spent.
		return nil, io.EOF
	}), nil
}

func (m *variedProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// toolOnlyTimedProvider emits a tool call on its first call (step 1, zero
// output tokens) and a text-only response on the second (step 2, 5 tokens).
type toolOnlyTimedProvider struct {
	calls int
}

func (m *toolOnlyTimedProvider) StreamMessages(
	_ context.Context,
	_ []ContentPart,
	_ []ToolDefinition,
	_, _ string,
) (Stream, error) {
	m.calls++
	call := m.calls
	i := 0
	return StreamFunc(func() (StreamEvent, error) {
		if call == 1 {
			// Step 1: tool call with zero output tokens.
			switch i {
			case 0:
				i++
				return ToolInputStartEvent{ID: "c1", Name: "t", Key: "block:0"}, nil
			case 1:
				i++
				return ToolInputDeltaEvent{ID: "c1", Delta: `{"path":"/tmp"}`, Key: "block:0"}, nil
			case 2:
				i++
				return ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil
			case 3:
				i++
				return StepCompleteEvent{Usage: Usage{}, StopReason: "tool_use"}, nil
			}
			return nil, io.EOF
		}
		// Step 2: text-only response ends the task.
		switch i {
		case 0:
			i++
			return TextDeltaEvent{Delta: "done", Key: "block:0"}, nil
		case 1:
			i++
			return TextCompleteEvent{Key: "block:0"}, nil
		case 2:
			i++
			return StepCompleteEvent{Usage: Usage{OutputTokens: 5}, StopReason: "end_turn"}, nil
		}
		return nil, io.EOF
	}), nil
}

func (m *toolOnlyTimedProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}
