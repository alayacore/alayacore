package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// Protocol state is not content and not display: it is the one thing a provider
// hands the record that no adapter will ever draw. These tests pin the three
// properties the rest of the tree relies on — a block whose only content is its
// state survives, a state naming a block the stream never opened invents
// nothing, and a tool call keeps its state whichever order the two arrive in.

// stepRecord over a scripted stream: the parts a step contributed to history.
// Tools are what a stream that calls one needs in order to reach its record.
func stepRecord(t *testing.T, seq Stream, tools ...Tool) []ContentPart {
	t.Helper()
	// One step, so one stream: the walk asks for it exactly once.
	provider := &salvageProvider{seq: func() Stream { return seq }}
	next := uint64(100)
	var got []ContentPart
	loop := NewLoop(LoopConfig{Tools: tools, MaxSteps: 1,
		IDs: func() uint64 { n := next; next++; return n },
	})
	if _, err := loop.Run(context.Background(), Model{Provider: provider}, nil, func(ev Event) error {
		d, ok := ev.(StepDone)
		if !ok {
			return nil
		}
		got = append([]ContentPart{}, d.Parts...)
		return nil
	}, nil); err != nil && !errors.Is(err, ErrMaxStepsExceeded) {
		t.Fatal(err)
	}
	return got
}

func TestSignatureOnlyReasoningBlockSurvives(t *testing.T) {
	state := &ProtocolState{Protocol: "anthropic-messages", Data: json.RawMessage(`{"kind":"signature","value":"sig"}`)}
	parts := stepRecord(t, Events(ReasoningDeltaEvent{Key: "r"}, BlockStateEvent{Key: "r", State: state}, ReasoningCompleteEvent{Key: "r"}, TextDeltaEvent{Key: "t", Delta: "answer"}, TextCompleteEvent{Key: "t"}, StepCompleteEvent{StopReason: "stop"}))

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
	parts := stepRecord(t, Events(ReasoningDeltaEvent{Key: "r"}, ReasoningCompleteEvent{Key: "r"}, TextDeltaEvent{Key: "t", Delta: "answer"}, TextCompleteEvent{Key: "t"}, StepCompleteEvent{StopReason: "stop"}))
	for _, p := range parts {
		if _, ok := p.(*ReasoningPart); ok {
			t.Fatalf("an empty reasoning block reached the record: %v", parts)
		}
	}
}

// State for a block the stream never opened describes nothing, exactly as a
// boundary for one does: no part, no invented window.
func TestStateForBlockNeverOpenedIsRefused(t *testing.T) {
	parts := stepRecord(t, Events(TextDeltaEvent{Key: "t", Delta: "answer"}, BlockStateEvent{Key: "ghost", State: &ProtocolState{Protocol: "anthropic-messages", Data: json.RawMessage(`"x"`)}}, TextCompleteEvent{Key: "t"}, StepCompleteEvent{StopReason: "stop"}))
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
		events := []StreamEvent{
			ToolInputStartEvent{ID: "c1", Name: "read", Key: "tool:c1"},
		}
		if stateFirst {
			events = append(events, BlockStateEvent{Key: "tool:c1", State: state})
		}
		events = append(events,
			ToolInputDeltaEvent{ID: "c1", Delta: `{"path":"main.go"}`, Key: "tool:c1"},
			ToolInputCompleteEvent{ID: "c1", Key: "tool:c1"},
		)
		if !stateFirst {
			events = append(events, BlockStateEvent{Key: "tool:c1", State: state})
		}
		events = append(events, StepCompleteEvent{StopReason: "tool_use"})

		parts := stepRecord(t, Events(events...), readFile)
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
	stream := func(withState bool) Stream {
		events := []StreamEvent{
			TextDeltaEvent{Key: "t", Delta: "first"},
			ReasoningDeltaEvent{Key: "r", Delta: "thinking"},
		}
		if withState {
			events = append(events, BlockStateEvent{Key: "r", State: &ProtocolState{
				Protocol: "anthropic-messages", Data: json.RawMessage(`{"kind":"signature","value":"sig"}`),
			}})
		}
		events = append(events,
			ReasoningCompleteEvent{Key: "r"},
			TextCompleteEvent{Key: "t"},
			StepCompleteEvent{StopReason: "stop"},
		)
		return Events(events...)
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
