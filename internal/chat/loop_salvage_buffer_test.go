package chat

import (
	"context"
	"errors"
	"testing"
)

// Why the step's content is held by chat.Loop rather than by the provider that
// already accumulated it: once the step stops reading, the provider is never
// asked again, so whatever it still holds never reaches history.
//
// The provider below has a tail — the authoritative block closes, then the step —
// exactly the shape both OpenAI providers have, and the assertion is that none of
// it is ever reached.
//
// A panic from a provider is a different failure and has its own test
// (TestStreamSalvagesContentOnPanic); what is decided here is only that content
// produced after the step ended cannot enter a step nobody is reading.
func TestProviderIsNotAskedAgainOnceTheStepStopsReading(t *testing.T) {
	asked := 0
	reachedTail := false
	sawComplete := ""

	provider := &salvageProvider{seq: func() Stream {
		return StreamFunc(func() (StreamEvent, error) {
			switch asked {
			case 0:
				asked++
				return ReasoningDeltaEvent{Delta: "thinking", Key: "reasoning"}, nil
			case 1:
				asked++
				return TextDeltaEvent{Delta: "Answer", Key: "text"}, nil
			case 2:
				asked++
				return nil, errors.New("boom")
			}
			// The tail: what a provider runs after the answer is complete. Reaching
			// it means something asked for another event after the step was over.
			reachedTail = true
			return ReasoningCompleteEvent{Key: "reasoning"}, nil
		})
	}}

	loop := NewLoop(LoopConfig{MaxSteps: 2})
	if _, err := loop.Run(context.Background(), Model{Provider: provider}, nil, func(ev Event) error {
		if c, ok := ev.(BlockClose); ok && c.Kind == BlockReasoning {
			sawComplete = c.Text
		}
		return nil
	}, nil); err == nil {
		t.Fatal("want the stream error to reach the caller")
	}

	if reachedTail {
		t.Error("the provider was asked for another event after the step ended")
	}
	if sawComplete != "" {
		t.Errorf("authoritative text reached the caller after the step ended: %q", sawComplete)
	}
}
