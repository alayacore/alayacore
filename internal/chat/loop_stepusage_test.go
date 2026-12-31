package chat

// What a step that did not land still cost.
//
// A step can end without completing and still have spent tokens: the model
// answered, the reply held nothing the model would answer (ErrNoAnswer), and the
// walk resumed it. Those tokens are gone either way, so a total that drops them
// reports less than the bill — which is what RunResult.Usage promises against
// ("the tokens every step of it cost") and what a caller totalling a walk reads.
//
// Two things carry that, and each is pinned here because each was missing:
// streamEvents keeps the usage on an error path, and stepOnce counts a step's
// usage before it looks at the error. Reverting either one fails a test below.

import (
	"context"
	"testing"
)

// A resumed step's tokens are in the walk's total.
//
// The first step thinks and then answers nothing, so it is resumed; the second
// answers. Both reported usage, and the total is both — a total holding only the
// second step's would be the shape this test was written against.
func TestWalkTotalsTheTokensAResumedStepSpent(t *testing.T) {
	fastRetries(t)
	p := &streamScriptProvider{script: []streamScript{
		{events: []StreamEvent{
			ReasoningDeltaEvent{Delta: "thinking", Key: "r"},
			ReasoningCompleteEvent{Key: "r"},
			StepCompleteEvent{Usage: Usage{InputTokens: 100, OutputTokens: 50}},
		}},
		{events: []StreamEvent{
			TextDeltaEvent{Delta: "hello", Key: "text"},
			TextCompleteEvent{Key: "text"},
			StepCompleteEvent{Usage: Usage{InputTokens: 10, OutputTokens: 20}},
		}},
	}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	result, err := runResuming(context.Background(), loop, Model{Provider: p}, userText(), nil)
	if err != nil {
		t.Fatalf("Run error = %v, want the continuation to finish the task", err)
	}
	if p.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (the textless step, then its continuation)", p.calls)
	}
	if result.Usage.InputTokens != 110 || result.Usage.OutputTokens != 70 {
		t.Errorf("walk total = %+v, want in:110 out:70 — the resumed step spent 100/50 and the walk is telling the caller it cost nothing",
			result.Usage)
	}
}

// The step that did not land reports what it cost, on the event a caller reads.
//
// Reasoning is content, so this is the shape where the error path has something
// to publish: Step reports a failed step's StepDone only when the step produced
// parts, and an empty step produces none — so the usage number would never be
// read at all. Here it is read, and it is the real one.
func TestAFailedStepReportsTheUsageItSpent(t *testing.T) {
	fastRetries(t)
	p := &streamScriptProvider{script: []streamScript{
		{events: []StreamEvent{
			ReasoningDeltaEvent{Delta: "thinking", Key: "r"},
			ReasoningCompleteEvent{Key: "r"},
			StepCompleteEvent{Usage: Usage{InputTokens: 100, OutputTokens: 50}},
		}},
		{events: []StreamEvent{
			TextDeltaEvent{Delta: "hello", Key: "text"},
			TextCompleteEvent{Key: "text"},
			StepCompleteEvent{Usage: Usage{InputTokens: 10, OutputTokens: 20}},
		}},
	}}
	loop := NewLoop(LoopConfig{MaxSteps: 3})

	var reported []Usage
	if _, err := runResuming(context.Background(), loop, Model{Provider: p}, userText(), func(ev Event) error {
		if s, ok := ev.(StepDone); ok {
			reported = append(reported, s.Usage)
		}
		return nil
	}); err != nil {
		t.Fatalf("Run error = %v", err)
	}
	if len(reported) != 2 {
		t.Fatalf("StepDone events = %d, want 2 (the failed step and the continuation)", len(reported))
	}
	if reported[0] != (Usage{InputTokens: 100, OutputTokens: 50}) {
		t.Errorf("the step that did not land reported %+v, want the usage it spent", reported[0])
	}
}
