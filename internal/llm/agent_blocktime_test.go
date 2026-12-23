package llm

import (
	"context"
	"encoding/json"
	"iter"
	"testing"
	"time"
)

// blockTimeProvider streams one step of two blocks — a text block, then a tool
// call — and answers the second step with a final text, so the tool's result is
// collected before the task ends. The tests drive it with a stepping clock, so
// every block's time is known exactly.
type blockTimeProvider struct {
	calls int
}

func (p *blockTimeProvider) StreamMessages(_ context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (iter.Seq2[StreamEvent, error], error) {
	p.calls++
	if p.calls == 1 {
		return func(yield func(StreamEvent, error) bool) {
			yield(TextDeltaEvent{Delta: "hello", Key: "text"}, nil)
			yield(TextCompleteEvent{Key: "text"}, nil)
			yield(ToolInputStartEvent{ID: "call_1", Name: "slow", Key: "tool", Position: 2}, nil)
			yield(ToolInputDeltaEvent{ID: "call_1", Delta: `{}`, Key: "tool", Position: 2}, nil)
			yield(ToolInputCompleteEvent{ID: "call_1", Key: "tool", Position: 2}, nil)
			yield(StepCompleteEvent{StopReason: "tool_use"}, nil)
		}, nil
	}
	return func(yield func(StreamEvent, error) bool) {
		yield(TextDeltaEvent{Delta: "bye", Key: "text"}, nil)
		yield(TextCompleteEvent{Key: "text"}, nil)
		yield(StepCompleteEvent{StopReason: "stop"}, nil)
	}, nil
}

func (p *blockTimeProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestBlockTimesAreTheBlocksOwn pins where a block's time comes from and that
// one value follows it end to end: the start/complete callbacks carry the
// moment the stream opened the block (read from StreamCallbacks.Now), and the
// part the block becomes carries the same time. Two blocks of one step carry
// their own times — the tool call opened after the text block — and a tool
// result is its own part, timestamped when the tool ended (newToolOutput's clock
// reading), later than the call's time.
func TestBlockTimesAreTheBlocksOwn(t *testing.T) {
	base := time.Date(2026, 10, 14, 10, 0, 0, 0, time.UTC)
	ticks := 0
	clock := func() time.Time {
		ticks++
		return base.Add(time.Duration(ticks) * time.Second)
	}

	textStart := map[uint64]time.Time{}
	textComplete := map[uint64]time.Time{}
	var callStartAt, callCompleteAt, resultAt time.Time
	next := uint64(0)
	p := &blockTimeProvider{}
	agent := NewAgent(AgentConfig{
		Provider: p,
		MaxSteps: 2,
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "slow"},
			Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
				return []ContentPart{&TextPart{Text: "done"}}, nil
			},
		}},
	})
	result, err := agent.Stream(context.Background(), nil, StreamCallbacks{
		IDGen:            func() uint64 { next++; return next },
		Now:              clock,
		OnTextStart:      func(id uint64, at time.Time) error { textStart[id] = at; return nil },
		OnTextComplete:   func(_ string, id uint64, at time.Time) error { textComplete[id] = at; return nil },
		OnToolInputStart: func(_, _ string, _ uint64, at time.Time) error { callStartAt = at; return nil },
		OnToolInputComplete: func(_ string, _ json.RawMessage, _ uint64, at time.Time) error {
			callCompleteAt = at
			return nil
		},
		OnToolOutput: func(_ string, _ []ContentPart, _ error, _ uint64, at time.Time) error {
			resultAt = at
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}

	// Clock readings, in call order: the text block (1), the tool call's block
	// (2), the tool result (3), the next step's text block (4).
	wantTextAt := base.Add(1 * time.Second)
	wantCallAt := base.Add(2 * time.Second)
	wantResultAt := base.Add(3 * time.Second)

	var textPartTime, callPartTime, resultPartTime time.Time
	var textPartID uint64
	for _, c := range result.Contents {
		switch v := c.(type) {
		case *TextPart:
			if v.Text == "hello" {
				textPartTime = v.GetTime()
				textPartID = v.GetHistoryID()
			}
		case *ToolInputPart:
			callPartTime = v.GetTime()
		case *ToolOutputPart:
			resultPartTime = v.GetTime()
		}
	}
	if !textStart[textPartID].Equal(wantTextAt) || !textComplete[textPartID].Equal(wantTextAt) {
		t.Errorf("text block times = %v, %v; want %v on start and complete",
			textStart[textPartID], textComplete[textPartID], wantTextAt)
	}
	if !textPartTime.Equal(wantTextAt) {
		t.Errorf("text part time = %v, want the block's time %v (its frames')", textPartTime, wantTextAt)
	}
	if !callStartAt.Equal(wantCallAt) || !callCompleteAt.Equal(wantCallAt) {
		t.Errorf("tool call times = %v, %v; want %v on start and complete", callStartAt, callCompleteAt, wantCallAt)
	}
	if !callPartTime.Equal(wantCallAt) {
		t.Errorf("tool call part time = %v, want the block's time %v (its frames')", callPartTime, wantCallAt)
	}
	if !resultAt.Equal(wantResultAt) {
		t.Errorf("tool result time = %v, want %v (the clock reading when the tool ended)", resultAt, wantResultAt)
	}
	if !resultPartTime.Equal(wantResultAt) {
		t.Errorf("tool result part time = %v, want the result's time %v (its UF frame's)", resultPartTime, wantResultAt)
	}
	if ticks != 4 {
		t.Errorf("clock readings = %d, want 4 (one per block open — text, tool call — plus the tool result and the next step's text)", ticks)
	}
}
