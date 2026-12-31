package chat

import (
	"context"
	"encoding/json"
	"testing"
)

// The confirmation gate had no test at all: NeedsConfirm and Confirm are the
// two methods a session implements for it, and the path that answers a denial
// is the one a typo in --tool-confirm would leave unexercised. A denial is worth
// pinning on its own because two things hang on it and neither is visible from
// the frame alone.
//
// The call must not run. A refusal is a decision, and executing it would undo
// it — the gate exists to stop exactly this call.
//
// The answer must not read as a failure. A model answers a failing tool by
// running it again, which is the one thing a refusal is meant to prevent, so
// the sentence has to say what happened rather than that something did.

func TestADeniedCallIsAnsweredWithTheRefusal(t *testing.T) {
	var ran bool
	tool := Tool{
		Definition: ToolDefinition{Name: "gated", Schema: json.RawMessage(`{"type":"object"}`)},
		Execute: func(context.Context, json.RawMessage) ([]ContentPart, error) {
			ran = true
			return []ContentPart{&TextPart{Text: "the call ran"}}, nil
		},
	}
	loop := NewLoop(LoopConfig{

		Tools: []Tool{tool},
		Confirmer: testConfirmer{
			needs: func(string) bool { return true },
			ask:   func(context.Context, ToolConfirmRequest) (bool, error) { return false, nil },
		},
	})

	res, err := runStream(t, loop, Model{Provider: callsThenText("gated")})
	if err != nil {
		t.Fatalf("Run() error = %v, want the step to complete on a refusal", err)
	}
	if ran {
		t.Error("a denied call executed anyway — the gate did not stop it")
	}

	var answered *ToolOutputPart
	for _, p := range res.Contents {
		if tr, ok := p.(*ToolOutputPart); ok {
			answered = tr
		}
	}
	if answered == nil {
		t.Fatalf("the denied call has no result in the record: %#v", res.Contents)
	}
	if !answered.IsError {
		t.Error("the refusal is not marked as an error; the window would show a check mark")
	}
	if len(answered.Output) == 0 {
		t.Fatalf("the refusal carries no text: %#v", answered.Output)
	}
	tp, ok := answered.Output[0].(*TextPart)
	if !ok {
		t.Fatalf("the refusal's first part = %T, want *TextPart", answered.Output[0])
	}
	if got, want := tp.Text, errDeniedByUser.Error(); got != want {
		t.Errorf("result text = %q, want %q", got, want)
	}
}
