package llm

import (
	"context"
	"testing"
)

// History IDs are minted when a block first appears in the stream, and the
// assembler holds the block, so nothing about the caller's display wiring can
// decide whether a block has an ID — or, now, whether it has content at all.
//
// --no-delta is the case that used to tempt the opposite answer: it registers no
// delta callbacks (session_task.go), which once meant the block's first
// callback-visible event was its complete event. It still means that, but it no
// longer matters, because the provider streams regardless and the assembler sees
// the deltas either way. Below, the text block arrives first and the reasoning
// block second, while the boundaries come in the opposite order: if the
// boundaries numbered anything, reasoning would take the lower ID.
func TestStreamNumbersBlocksAtDeltasEvenWithNoDeltaCallbacks(t *testing.T) {
	provider := &salvageProvider{seq: func() Stream {
		return Events(
			TextDeltaEvent{Delta: "Answer", Key: "text"},
			ReasoningDeltaEvent{Delta: "thi", Key: "reasoning"},
			ReasoningCompleteEvent{Key: "reasoning"},
			TextCompleteEvent{Key: "text"},
			StepCompleteEvent{StopReason: "stop"},
		)
	}}

	ids := map[string]uint64{}
	next := uint64(100)
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 1,
		IDs: func() uint64 { n := next; next++; return n },
	})
	// Closes only: exactly what --no-delta shows. Deltas arrive on the same
	// stream and are ignored here, which is the consumer's call.
	if _, err := agent.Run(context.Background(), nil, func(ev Event) error {
		if c, ok := ev.(BlockClose); ok {
			switch c.Kind {
			case BlockReasoning:
				ids["reasoning"] = c.ID
			case BlockText:
				ids["text"] = c.ID
			}
		}
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}

	if ids["text"] >= ids["reasoning"] {
		t.Errorf("text id=%d reasoning id=%d: numbering followed the boundaries, not arrival; "+
			"--no-delta would number blocks differently from delta mode", ids["text"], ids["reasoning"])
	}
}

// A boundary for a block the stream never opened describes nothing: no content,
// no history ID, and nothing an adapter should draw. This is where the old code
// needed an explicit rejection — a provider could persist a part claiming a block
// it had never streamed, and the record kept it with a zero ID that no frame
// could address and that :fork could never resolve. There is no such part to
// reject now: the record is built from the blocks that were streamed, so a
// provider cannot describe content it did not send.
func TestStreamIgnoresBoundaryForBlockNeverStreamed(t *testing.T) {
	provider := &salvageProvider{seq: func() Stream {
		return Events(
			TextDeltaEvent{Delta: "real", Key: "text"},
			TextCompleteEvent{Key: "text"},
			ReasoningCompleteEvent{Key: "ghost"},
			ToolInputCompleteEvent{ID: "ghost-call", Key: "ghost-tool"},
			StepCompleteEvent{StopReason: "stop"},
		)
	}}

	next := uint64(1)
	var published []ContentPart
	frames := 0
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 1,
		IDs: func() uint64 { n := next; next++; return n },
	})
	if _, err := agent.Run(context.Background(), nil, func(ev Event) error {
		switch e := ev.(type) {
		case BlockClose:
			frames++
		case StepDone:
			published = append([]ContentPart{}, e.Parts...)
		}
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}

	if frames != 1 {
		t.Errorf("adapters saw %d complete frames, want 1 (the ghost boundary must not reach the display)", frames)
	}
	if len(published) != 1 {
		t.Fatalf("history holds %d parts, want 1: %#v", len(published), published)
	}
	if _, isText := published[0].(*TextPart); !isText {
		t.Errorf("part 0 = %T, want the one streamed TextPart", published[0])
	}
	if published[0].GetHistoryID() == 0 {
		t.Error("the streamed part lost its history ID")
	}
}

// A caller that keeps no conversation registers no numbering, and the agent
// numbers for it: every block gets its own number rather than all of them
// sharing one.
//
// This test used to assert the opposite — that an unnumbered block carries ID 0 —
// and that assertion is why the bug survived. Zero is not the absence of a number
// here: it is a number, and giving every block the same one is worse than giving
// them distinct ones, because a consumer correlating a window with a part by ID
// sees a single bucket and has no way to notice. The parts still have to be
// told apart, whether or not anything persists them.
func TestStreamWithoutIDGenStillAssemblesContent(t *testing.T) {
	provider := &salvageProvider{seq: func() Stream {
		return Events(
			ReasoningDeltaEvent{Delta: "thought", Key: "reasoning"},
			ReasoningCompleteEvent{Key: "reasoning"},
			TextDeltaEvent{Delta: "answer", Key: "text"},
			TextCompleteEvent{Key: "text"},
			StepCompleteEvent{StopReason: "stop"},
		)
	}}

	var published []ContentPart
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 1})
	if _, err := agent.Run(context.Background(), nil, func(ev Event) error {
		d, ok := ev.(StepDone)
		if !ok {
			return nil
		}
		contents := d.Parts
		published = append([]ContentPart{}, contents...)
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}

	if len(published) != 2 {
		t.Fatalf("assembled %d parts, want 2: %#v", len(published), published)
	}
	seen := map[uint64]bool{}
	for _, p := range published {
		id := p.GetHistoryID()
		if id == 0 {
			t.Errorf("%T got ID 0, which reads as an unnumbered block: the agent numbers for a caller that set none", p)
		}
		if seen[id] {
			t.Errorf("%T got ID %d, already used by another block: the two cannot be told apart", p, id)
		}
		seen[id] = true
	}
}
