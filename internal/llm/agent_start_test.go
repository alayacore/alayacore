package llm

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestStreamOpensContentBlocksBeforeTheirFirstFragment: a text or reasoning
// block is announced once, when the stream opens it — before its first delta —
// with the history id the deltas and the completion carry. The hook is the
// content-plane counterpart of OnToolInputStart, and it is what lets a session
// write the block's opening AX (id, kind, time, no text): the frame an adapter
// builds the window from, so a fragment never creates a window and an adapter
// never reads a clock of its own.
func TestStreamOpensContentBlocksBeforeTheirFirstFragment(t *testing.T) {
	provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
		yield(TextDeltaEvent{Delta: "he", Key: "text"}, nil)
		yield(TextDeltaEvent{Delta: "llo", Key: "text"}, nil)
		yield(TextCompleteEvent{Key: "text"}, nil)
		yield(ReasoningDeltaEvent{Delta: "think", Key: "reasoning"}, nil)
		yield(ReasoningCompleteEvent{Key: "reasoning"}, nil)
		yield(StepCompleteEvent{StopReason: "stop"}, nil)
	}}

	var events []string
	next := uint64(10)
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 1})
	if _, err := agent.Stream(context.Background(), nil, StreamCallbacks{
		IDGen: func() uint64 { n := next; next++; return n },
		OnTextStart: func(id uint64, _ time.Time) error {
			events = append(events, fmt.Sprintf("text-start:%d", id))
			return nil
		},
		OnTextDelta: func(d string, id uint64) error {
			events = append(events, fmt.Sprintf("text-delta:%d:%s", id, d))
			return nil
		},
		OnTextComplete: func(string, uint64, time.Time) error { events = append(events, "text-complete"); return nil },
		OnReasoningStart: func(id uint64, _ time.Time) error {
			events = append(events, fmt.Sprintf("reasoning-start:%d", id))
			return nil
		},
		OnReasoningDelta: func(d string, id uint64) error {
			events = append(events, fmt.Sprintf("reasoning-delta:%d:%s", id, d))
			return nil
		},
		OnReasoningComplete: func(string, uint64, time.Time) error {
			events = append(events, "reasoning-complete")
			return nil
		},
	}); err != nil {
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
		t.Errorf("callbacks = %v\nwant       %v", events, want)
	}
}

// TestStreamOpensBlocksWithoutDeltaCallbacks: the start hook fires even when no
// delta callback is registered (--no-delta wires up none) — the block is
// announced in every mode, and what differs is only whether fragments follow
// (they still stream from the provider; the session just does not write them
// as frames) or the content rides the completion.
func TestStreamOpensBlocksWithoutDeltaCallbacks(t *testing.T) {
	provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
		yield(TextDeltaEvent{Delta: "Answer", Key: "text"}, nil)
		yield(TextCompleteEvent{Key: "text"}, nil)
		yield(StepCompleteEvent{StopReason: "stop"}, nil)
	}}

	var opened []uint64
	next := uint64(100)
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 1})
	if _, err := agent.Stream(context.Background(), nil, StreamCallbacks{
		IDGen:          func() uint64 { n := next; next++; return n },
		OnTextStart:    func(id uint64, _ time.Time) error { opened = append(opened, id); return nil },
		OnTextComplete: func(string, uint64, time.Time) error { return nil },
	}); err != nil {
		t.Fatal(err)
	}
	if len(opened) != 1 || opened[0] != 100 {
		t.Errorf("OnTextStart ids = %v, want [100] (announced once, with the block's id)", opened)
	}
}
