package llm

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// TestStreamOpensContentBlocksBeforeTheirFirstFragment: a text or reasoning
// block is announced once, when the stream opens it — before its first delta —
// with the history id the deltas and the completion carry. The hook is the
// content-plane counterpart of OnToolInputStart, and it is what lets a session
// write the block's opening AX (id, kind, time, no text): the frame an adapter
// builds the window from, so a fragment never creates a window and an adapter
// never reads a clock of its own.
func TestStreamOpensContentBlocksBeforeTheirFirstFragment(t *testing.T) {
	provider := &salvageProvider{seq: func() Stream {
		return Events(
			TextDeltaEvent{Delta: "he", Key: "text"},
			TextDeltaEvent{Delta: "llo", Key: "text"},
			TextCompleteEvent{Key: "text"},
			ReasoningDeltaEvent{Delta: "think", Key: "reasoning"},
			ReasoningCompleteEvent{Key: "reasoning"},
			StepCompleteEvent{StopReason: "stop"},
		)
	}}

	var events []string
	next := uint64(10)
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 1,
		IDs: func() uint64 { n := next; next++; return n },
	})
	if _, err := agent.Run(context.Background(), nil, func(ev Event) error {
		switch e := ev.(type) {
		case BlockOpen:
			events = append(events, fmt.Sprintf("%s-start:%d", e.Kind, e.ID))
		case BlockDelta:
			events = append(events, fmt.Sprintf("%s-delta:%d:%s", e.Kind, e.ID, e.Text))
		case BlockClose:
			events = append(events, e.Kind.String()+"-complete")
		}
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"text-start:10",
		"text-delta:10:he",
		"text-delta:10:llo",
		"text-complete",
		"reasoning-start:11",
		"reasoning-delta:11:think",
		"reasoning-complete",
	}
	if strings.Join(events, "|") != strings.Join(want, "|") {
		t.Errorf("events = %v\nwant       %v", events, want)
	}
}

// TestStreamOpensBlocksWithoutDeltaCallbacks: a consumer that does not display
// fragments still sees the block announced. Under the old shape this needed a
// registered-but-empty delta callback to make the point; now there is one
// channel, so the test says what it always meant — the open arrives whether or
// not the consumer acts on the deltas that follow it.
func TestStreamOpensBlocksWithoutDeltaCallbacks(t *testing.T) {
	provider := &salvageProvider{seq: func() Stream {
		return Events(
			TextDeltaEvent{Delta: "Answer", Key: "text"},
			TextCompleteEvent{Key: "text"},
			StepCompleteEvent{StopReason: "stop"},
		)
	}}

	var opened []uint64
	next := uint64(100)
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 1,
		IDs: func() uint64 { n := next; next++; return n },
	})
	// Opens only: the deltas and the close are received and ignored.
	if _, err := agent.Run(context.Background(), nil, func(ev Event) error {
		if o, ok := ev.(BlockOpen); ok && o.Kind == BlockText {
			opened = append(opened, o.ID)
		}
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	if len(opened) != 1 || opened[0] != 100 {
		t.Errorf("open ids = %v, want [100] (announced once, with the block's id)", opened)
	}
}
