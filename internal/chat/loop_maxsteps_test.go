package chat

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
)

// mockProviderAlwaysToolCalls always returns tool calls, never a final text response.
// This simulates a loop that never converges to a final answer.
type mockProviderAlwaysToolCalls struct {
	callCount int
}

func (m *mockProviderAlwaysToolCalls) StreamMessages(_ context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (Stream, error) {
	m.callCount++
	return Events(ToolInputStartEvent{ID: "call_1", Name: "repeat", Key: "block:0"}, ToolInputDeltaEvent{ID: "call_1", Delta: "{}", Key: "block:0"}, ToolInputCompleteEvent{ID: "call_1", Key: "block:0"}, StepCompleteEvent{Usage: Usage{InputTokens: 10, OutputTokens: 5}}), nil
}

func (m *mockProviderAlwaysToolCalls) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func TestLoopMaxStepsExceeded(t *testing.T) {
	provider := &mockProviderAlwaysToolCalls{}

	loop := NewLoop(LoopConfig{
		Provider: provider,
		Tools: []Tool{
			{
				Definition: ToolDefinition{Name: "repeat", Description: "Repeat", Schema: []byte(`{"type":"object"}`)},
				Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
					return []ContentPart{&TextPart{Text: "repeated"}}, nil
				},
			},
		},
		MaxSteps: 3,
	})

	result, err := loop.Run(context.Background(), []ContentPart{
		&TextPart{Text: "go", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
	}, nil, nil)

	if !errors.Is(err, ErrMaxStepsExceeded) {
		t.Fatalf("expected ErrMaxStepsExceeded, got: %v", err)
	}

	if result == nil {
		t.Fatal("expected non-nil RunResult even when max steps exceeded")
	}

	if provider.callCount != 3 {
		t.Fatalf("expected 3 provider calls (max steps), got %d", provider.callCount)
	}
}

func TestLoopCompletesWithinMaxSteps(t *testing.T) {
	// Provider returns tool call on first call, then text-only on second call
	provider := &mockProviderWithTextAndTools{
		responses: []mockResponse{
			{
				toolCalls: []ToolInputPart{{ID: "call_1", Name: "ping", Input: []byte(`{}`)}},
			},
			{
				text: "Done!",
			},
		},
	}

	loop := NewLoop(LoopConfig{
		Provider: provider,
		Tools: []Tool{
			{
				Definition: ToolDefinition{Name: "ping", Description: "Ping", Schema: []byte(`{"type":"object"}`)},
				Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
					return []ContentPart{&TextPart{Text: "pong"}}, nil
				},
			},
		},
		MaxSteps: 3,
	})

	result, err := loop.Run(context.Background(), []ContentPart{
		&TextPart{Text: "go", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
	}, nil, nil)

	if err != nil {
		t.Fatalf("expected no error when loop completes within max steps, got: %v", err)
	}

	if result == nil {
		t.Fatal("expected non-nil RunResult")
	}
}

// mockProviderTruncated returns a text response with a truncation stop reason.
type mockProviderTruncated struct {
	stopReason string
}

func (m *mockProviderTruncated) StreamMessages(_ context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (Stream, error) {
	return Events(TextDeltaEvent{Delta: "Partial response...", Key: "block:0"}, TextCompleteEvent{Key: "block:0"}, StepCompleteEvent{
		Usage:      Usage{InputTokens: 10, OutputTokens: 5},
		StopReason: m.stopReason,
	}), nil
}

func (m *mockProviderTruncated) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func TestLoopTruncatedMaxTokens(t *testing.T) {
	provider := &mockProviderTruncated{stopReason: "max_tokens"}

	loop := NewLoop(LoopConfig{
		Provider: provider,
		MaxSteps: 5,
	})

	result, err := loop.Run(context.Background(), []ContentPart{
		&TextPart{Text: "Write a novel", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
	}, nil, nil)

	if !errors.Is(err, ErrResponseTruncated) {
		t.Fatalf("expected ErrResponseTruncated, got: %v", err)
	}

	if result == nil || len(result.Contents) == 0 {
		t.Fatalf("expected non-nil RunResult with partial content, got: %+v", result)
	}
}

func TestLoopTruncatedLength(t *testing.T) {
	provider := &mockProviderTruncated{stopReason: "length"}

	loop := NewLoop(LoopConfig{
		Provider: provider,
		MaxSteps: 5,
	})

	result, err := loop.Run(context.Background(), []ContentPart{
		&TextPart{Text: "Write a novel", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
	}, nil, nil)

	if !errors.Is(err, ErrResponseTruncated) {
		t.Fatalf("expected ErrResponseTruncated, got: %v", err)
	}

	if result == nil {
		t.Fatal("expected non-nil RunResult even when truncated")
	}
}

func TestLoopNoTruncationOnEndTurn(t *testing.T) {
	provider := &mockProviderTruncated{stopReason: "end_turn"}

	loop := NewLoop(LoopConfig{
		Provider: provider,
		MaxSteps: 5,
	})

	result, err := loop.Run(context.Background(), []ContentPart{
		&TextPart{Text: "Hello", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
	}, nil, nil)

	if err != nil {
		t.Fatalf("expected no error for end_turn, got: %v", err)
	}

	if result == nil {
		t.Fatal("expected non-nil RunResult")
	}
}

// TestLoopNonPositiveMaxStepsMeansNoLimit pins the loop's own half of the
// rule the CLI enforces at startup: a non-positive bound means no limit. A
// negative value reachable through a hand-edited session file's max-steps must
// not make the loop body unreachable — the loop would then do no work at all
// and still return ErrMaxStepsExceeded, reporting a bad setting as a runaway
// model.
func TestLoopNonPositiveMaxStepsMeansNoLimit(t *testing.T) {
	for _, maxSteps := range []int{0, -1, -100, math.MinInt} {
		loop := NewLoop(LoopConfig{
			Provider: &mockProviderAlwaysToolCalls{},
			MaxSteps: maxSteps,
		})

		if loop.config.MaxSteps != math.MaxInt {
			t.Errorf("MaxSteps=%d: effective limit = %d, want math.MaxInt (no limit)",
				maxSteps, loop.config.MaxSteps)
		}
	}
}

// A positive bound is still honored exactly — the guard above must not turn
// every invalid value into "unlimited" in a way that breaks the real feature.
func TestLoopPositiveMaxStepsIsHonored(t *testing.T) {
	provider := &mockProviderAlwaysToolCalls{}
	loop := NewLoop(LoopConfig{
		Provider: provider,
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "repeat", Schema: json.RawMessage(`{"type":"object"}`)},
			Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
				return []ContentPart{&TextPart{Text: "repeated"}}, nil
			},
		}},
		MaxSteps: 2,
	})

	_, err := loop.Run(context.Background(), []ContentPart{
		&TextPart{Text: "Hello", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
	}, nil, nil)

	if !errors.Is(err, ErrMaxStepsExceeded) {
		t.Fatalf("Run() error = %v, want ErrMaxStepsExceeded", err)
	}
	if provider.callCount != 2 {
		t.Errorf("provider called %d times, want exactly the 2-step limit", provider.callCount)
	}
}
