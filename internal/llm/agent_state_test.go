package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// Protocol state is not content and not display: it is the one thing a provider
// hands the record that no adapter will ever draw. These tests pin the three
// properties the rest of the tree relies on — a block whose only content is its
// state survives, a state naming a block the stream never opened invents
// nothing, and a tool call keeps its state whichever order the two arrive in.

// stepRecord over a scripted stream: the parts a step contributed to history.
// Tools are what a stream that calls one needs in order to reach its record.
func stepRecord(t *testing.T, seq func(yield func(StreamEvent, error) bool), tools ...Tool) []ContentPart {
	t.Helper()
	provider := &salvageProvider{seq: seq}
	next := uint64(100)
	var got []ContentPart
	agent := NewAgent(AgentConfig{Provider: provider, Tools: tools, MaxSteps: 1})
	if _, err := agent.Stream(context.Background(), nil, StreamCallbacks{
		IDGen:               func() uint64 { n := next; next++; return n },
		OnReasoningDelta:    func(string, uint64) error { return nil },
		OnReasoningComplete: func(string, uint64, time.Time) error { return nil },
		OnTextDelta:         func(string, uint64) error { return nil },
		OnTextComplete:      func(string, uint64, time.Time) error { return nil },
		OnStepFinish: func(c []ContentPart, _ Usage) error {
			got = append([]ContentPart{}, c...)
			return nil
		},
	}); err != nil && !errors.Is(err, ErrMaxStepsExceeded) {
		t.Fatal(err)
	}
	return got
}

func TestSignatureOnlyReasoningBlockSurvives(t *testing.T) {
	state := &ProtocolState{Protocol: "anthropic-messages", Data: json.RawMessage(`{"kind":"signature","value":"sig"}`)}
	parts := stepRecord(t, func(yield func(StreamEvent, error) bool) {
		// A block with no text at all: the empty delta opens it, the state is
		// the whole of what the model said.
		yield(ReasoningDeltaEvent{Key: "r"}, nil)
		yield(BlockStateEvent{Key: "r", State: state}, nil)
		yield(ReasoningCompleteEvent{Key: "r"}, nil)
		yield(TextDeltaEvent{Key: "t", Delta: "answer"}, nil)
		yield(TextCompleteEvent{Key: "t"}, nil)
		yield(StepCompleteEvent{StopReason: "stop"}, nil)
	})

	var reasoning *ReasoningPart
	for _, p := range parts {
		if r, ok := p.(*ReasoningPart); ok {
			reasoning = r
		}
	}
	if reasoning == nil {
		t.Fatalf("the state-only block was dropped: %v", parts)
	}
	if reasoning.Text != "" {
		t.Errorf("text = %q, want empty", reasoning.Text)
	}
	if st := reasoning.GetState(); st == nil || st.Protocol != state.Protocol || string(st.Data) != string(state.Data) {
		t.Errorf("state = %+v, want %+v", st, state)
	}
}

// The same block with no state is still dropped: the rule that an empty block
// adds nothing to the conversation is unchanged, and state is what makes an
// exception of it.
func TestEmptyReasoningBlockWithoutStateIsDropped(t *testing.T) {
	parts := stepRecord(t, func(yield func(StreamEvent, error) bool) {
		yield(ReasoningDeltaEvent{Key: "r"}, nil)
		yield(ReasoningCompleteEvent{Key: "r"}, nil)
		yield(TextDeltaEvent{Key: "t", Delta: "answer"}, nil)
		yield(TextCompleteEvent{Key: "t"}, nil)
		yield(StepCompleteEvent{StopReason: "stop"}, nil)
	})
	for _, p := range parts {
		if _, ok := p.(*ReasoningPart); ok {
			t.Fatalf("an empty reasoning block reached the record: %v", parts)
		}
	}
}

// State for a block the stream never opened describes nothing, exactly as a
// boundary for one does: no part, no invented window.
func TestStateForBlockNeverOpenedIsRefused(t *testing.T) {
	parts := stepRecord(t, func(yield func(StreamEvent, error) bool) {
		yield(TextDeltaEvent{Key: "t", Delta: "answer"}, nil)
		yield(BlockStateEvent{Key: "ghost", State: &ProtocolState{Protocol: "anthropic-messages", Data: json.RawMessage(`"x"`)}}, nil)
		yield(TextCompleteEvent{Key: "t"}, nil)
		yield(StepCompleteEvent{StopReason: "stop"}, nil)
	})
	for _, p := range parts {
		if p.GetState() != nil {
			t.Fatalf("state was recorded on a block the stream never opened: %v", parts)
		}
	}
}

// A tool call's part is frozen when its arguments complete, which can happen
// before or after the state arrives — Gemini issues the signature with the call,
// Anthropic at the end of the thinking block. Both orders record it.
func TestToolCallKeepsStateInEitherOrder(t *testing.T) {
	state := &ProtocolState{Protocol: "google-generate-content", Data: json.RawMessage(`"sig"`)}
	readFile := Tool{
		Definition: ToolDefinition{Name: "read"},
		Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
			return []ContentPart{&TextPart{Text: "package main"}}, nil
		},
	}
	for _, stateFirst := range []bool{true, false} {
		parts := stepRecord(t, func(yield func(StreamEvent, error) bool) {
			yield(ToolInputStartEvent{ID: "c1", Name: "read", Key: "tool:c1"}, nil)
			if stateFirst {
				yield(BlockStateEvent{Key: "tool:c1", State: state}, nil)
			}
			yield(ToolInputDeltaEvent{ID: "c1", Delta: `{"path":"main.go"}`, Key: "tool:c1"}, nil)
			yield(ToolInputCompleteEvent{ID: "c1", Key: "tool:c1"}, nil)
			if !stateFirst {
				yield(BlockStateEvent{Key: "tool:c1", State: state}, nil)
			}
			yield(StepCompleteEvent{StopReason: "tool_use"}, nil)
		}, readFile)
		var call *ToolInputPart
		for _, p := range parts {
			if c, ok := p.(*ToolInputPart); ok {
				call = c
			}
		}
		if call == nil {
			t.Fatalf("stateFirst=%v: no tool part in the record", stateFirst)
		}
		if st := call.GetState(); st == nil || st.Protocol != state.Protocol {
			t.Errorf("stateFirst=%v: state = %+v, want %+v", stateFirst, st, state)
		}
	}
}

// State is carried, not consulted: a block that reports one is numbered and laid
// out exactly as it would be without it. A state that moved a block would
// renumber a window the adapter already holds and reorder what the next request
// replays.
func TestStateDoesNotChangeLayoutOrNumbering(t *testing.T) {
	stream := func(withState bool) func(yield func(StreamEvent, error) bool) {
		return func(yield func(StreamEvent, error) bool) {
			yield(TextDeltaEvent{Key: "t", Delta: "first"}, nil)
			yield(ReasoningDeltaEvent{Key: "r", Delta: "thinking"}, nil)
			if withState {
				yield(BlockStateEvent{Key: "r", State: &ProtocolState{
					Protocol: "anthropic-messages", Data: json.RawMessage(`{"kind":"signature","value":"sig"}`),
				}}, nil)
			}
			yield(ReasoningCompleteEvent{Key: "r"}, nil)
			yield(TextCompleteEvent{Key: "t"}, nil)
			yield(StepCompleteEvent{StopReason: "stop"}, nil)
		}
	}

	shape := func(parts []ContentPart) []string {
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			out = append(out, fmt.Sprintf("%T#%d", p, p.GetHistoryID()))
		}
		return out
	}
	without := shape(stepRecord(t, stream(false)))
	with := shape(stepRecord(t, stream(true)))
	if !reflect.DeepEqual(without, with) {
		t.Errorf("layout or numbering moved with the state:\n without %v\n with    %v", without, with)
	}
}
