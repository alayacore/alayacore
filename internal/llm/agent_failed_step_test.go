package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// A canceled or failed step must still contribute what it produced. The
// reasoning is the expensive, often longest part of a task, and it was already
// shown on screen; dropping it leaves history holding a bare tool_use for a
// task in which the model plainly thought first.
func TestFailedStepKeepsReasoningAndText(t *testing.T) {
	noop := Tool{
		Definition: ToolDefinition{Name: "noop"},
		Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
			return []ContentPart{&TextPart{Text: "done"}}, nil
		},
	}
	streamErr := errors.New("canceled")

	provider := &salvageProvider{seq: func() Stream {
		return eventsThenErr(streamErr,
			ReasoningDeltaEvent{Delta: "thinking", Key: "b0"},
			ReasoningCompleteEvent{Key: "b0"},
			TextDeltaEvent{Delta: "Answer.", Key: "b1"},
			TextCompleteEvent{Key: "b1"},
			ToolInputStartEvent{ID: "c1", Name: "noop", Key: "b2"},
			ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "b2"},
			ToolInputCompleteEvent{ID: "c1", Key: "b2"},
		)
	}}

	// IDs as a session's counter would hand them out: one per block, in
	// arrival order, never reused.
	next := uint64(1)
	var published []ContentPart
	agent := NewAgent(AgentConfig{Provider: provider, Tools: []Tool{noop}, MaxSteps: 3,
		IDs: func() uint64 { n := next; next++; return n },
	})
	if _, err := agent.Run(context.Background(), nil, func(ev Event) error {
		d, ok := ev.(StepDone)
		if !ok {
			return nil
		}
		published = append([]ContentPart{}, d.Parts...)
		return nil
	}, nil); !errors.Is(err, streamErr) {
		t.Fatalf("Stream err = %v, want %v", err, streamErr)
	}

	var kinds []string
	byKind := map[string]string{}
	idSeen := map[uint64]bool{}
	for _, p := range published {
		switch v := p.(type) {
		case *ReasoningPart:
			kinds = append(kinds, "reasoning")
			byKind["reasoning"] = v.Text
		case *TextPart:
			kinds = append(kinds, "text")
			byKind["text"] = v.Text
		case *ToolInputPart:
			kinds = append(kinds, "call")
		case *ToolOutputPart:
			kinds = append(kinds, "result")
		}
		id := p.GetHistoryID()
		if id == 0 {
			t.Errorf("%T has no history ID", p)
		}
		if idSeen[id] {
			t.Errorf("duplicate history ID %d on %T", id, p)
		}
		idSeen[id] = true
	}

	want := []string{"reasoning", "text", "call", "result"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("history = %v, want %v", kinds, want)
	}
	if byKind["reasoning"] != "thinking" {
		t.Errorf("reasoning = %q, want %q (complete text, not fragments)", byKind["reasoning"], "thinking")
	}
	if byKind["text"] != "Answer." {
		t.Errorf("text = %q, want %q", byKind["text"], "Answer.")
	}
	// The IDs must be the ones issued while streaming: the display windows are
	// keyed by them, so different numbers here would split screen from history.
	for _, id := range []uint64{1, 2, 3} {
		if !idSeen[id] {
			t.Errorf("history ID %d not reused — content saved under numbers the display never saw", id)
		}
	}
}

// Nothing completed and no tool ran: the partial blocks the user watched
// streaming still belong to history, the same way a max_tokens-truncated answer
// does today.
func TestCanceledStepKeepsPartialBlocks(t *testing.T) {
	streamErr := errors.New("canceled")
	provider := &salvageProvider{seq: func() Stream {
		// no complete events at all
		return eventsThenErr(streamErr,
			ReasoningDeltaEvent{Delta: "a long thinki", Key: "b0"},
			TextDeltaEvent{Delta: "a half writ", Key: "b1"},
		)
	}}

	next := uint64(1)
	var published []ContentPart
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 2,
		IDs: func() uint64 { n := next; next++; return n },
	})
	if _, err := agent.Run(context.Background(), nil, func(ev Event) error {
		if d, ok := ev.(StepDone); ok {
			published = append([]ContentPart{}, d.Parts...)
		}
		return nil
	}, nil); !errors.Is(err, streamErr) {
		t.Fatalf("Stream err = %v, want %v", err, streamErr)
	}
	if len(published) != 2 {
		t.Fatalf("published %d parts, want 2 (partial reasoning + partial answer): %#v", len(published), published)
	}
	r, ok := published[0].(*ReasoningPart)
	if !ok || r.Text != "a long thinki" {
		t.Errorf("part 0 = %#v, want ReasoningPart with the streamed fragment", published[0])
	}
	tx, ok := published[1].(*TextPart)
	if !ok || tx.Text != "a half writ" {
		t.Errorf("part 1 = %#v, want TextPart with the streamed fragment", published[1])
	}
}

// A provider error before anything streams must not invent empty parts.
func TestFailedStepWithNoContentAddsNothing(t *testing.T) {
	streamErr := errors.New("died early")
	provider := &salvageProvider{seq: func() Stream {
		return eventsThenErr(streamErr)
	}}
	next := uint64(1)
	published := -1
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 2,
		IDs: func() uint64 { n := next; next++; return n },
	})
	if _, err := agent.Run(context.Background(), nil, func(ev Event) error {
		d, ok := ev.(StepDone)
		if !ok {
			return nil
		}
		published = len(d.Parts)
		return nil
	}, nil); !errors.Is(err, streamErr) {
		t.Fatalf("Stream err = %v, want %v", err, streamErr)
	}
	if published != -1 {
		t.Errorf("StepDone fired with %d parts for a step that produced nothing", published)
	}
}

// A panic in the stream loop used to be the one exit that lost content: the
// named err stayed nil, the salvage deferred above skipped itself, and the
// unwinding reached a task goroutine with no recover, killing the process with
// the reasoning and text unreachable in a dead frame.
//
// Now the panic becomes the step's error, so it takes the same path as every
// other failure: content saved, error surfaced, session alive. The stack rides
// along in the error because recovering is what hides it.
func TestStreamSalvagesContentOnPanic(t *testing.T) {
	i := 0
	provider := &salvageProvider{seq: func() Stream {
		return StreamFunc(func() (StreamEvent, error) {
			i++
			switch i {
			case 1:
				return ReasoningDeltaEvent{Delta: "a thought", Key: "reasoning"}, nil
			case 2:
				return TextDeltaEvent{Delta: "half an answ", Key: "text"}, nil
			}
			panic("provider iterator exploded")
		})
	}}

	next := uint64(1)
	var published []ContentPart
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 2,
		IDs: func() uint64 { n := next; next++; return n },
	})
	_, err := agent.Run(context.Background(), nil, func(ev Event) error {
		d, ok := ev.(StepDone)
		if !ok {
			return nil
		}
		published = append([]ContentPart{}, d.Parts...)
		return nil
	}, nil)
	if err == nil {
		t.Fatal("a panicking stream loop must report an error, not return success")
	}
	if !strings.Contains(err.Error(), "provider iterator exploded") {
		t.Errorf("error must carry the panic value, got: %v", err)
	}
	if !strings.Contains(err.Error(), "goroutine") {
		t.Errorf("error must carry the stack (recovering hides it), got: %v", err)
	}

	var kinds []string
	for _, p := range published {
		switch v := p.(type) {
		case *ReasoningPart:
			kinds = append(kinds, "reasoning:"+v.Text)
		case *TextPart:
			kinds = append(kinds, "text:"+v.Text)
		}
	}
	got := strings.Join(kinds, ",")
	want := "reasoning:a thought,text:half an answ"
	if got != want {
		t.Errorf("history after the panic = [%s], want [%s]", got, want)
	}
}
