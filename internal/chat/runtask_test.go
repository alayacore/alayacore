package chat

import (
	"context"
)

// continueAfterAssistant is the boundary rule a resuming walk needs, and the
// reason a walk with no boundary cannot resume.
//
// A request must not end on the assistant's own message: Anthropic answers one
// with a 400 (that shape is prefill), and on a model that still accepts it the
// reading is "keep writing this message" — so the model may carry on with
// whatever it was saying instead of doing the work. A step that was cut after
// its text left the history ending exactly there, so the continuation has to
// say something the model will answer.
//
// When the history does not end on the assistant's, there is nothing to answer
// and the continuation is the same request: adding a marker would be a word the
// user did not type.
func continueAfterAssistant(_ context.Context, hist []ContentPart, model Model) (StepBoundary, error) {
	if len(hist) > 0 && hist[len(hist)-1].GetRole() == RoleAssistant {
		return StepBoundary{History: append(hist, &TextPart{Text: "Continue"}), Model: model}, nil
	}
	return StepBoundary{History: hist, Model: model}, nil
}

// runResuming walks with a boundary, so a cut step is resumed the way a real
// caller's is.
//
// It is a boundary and a call, not a loop of its own. The rules for ending a task
// live in exactly one place — Loop.Run — and a test that drives them goes
// through it rather than through a second implementation that can drift from the
// first while every test still passes.
func runResuming(ctx context.Context, a *Loop, model Model, contents []ContentPart, events func(Event) error) (*RunResult, error) {
	return a.Run(ctx, model, contents, events, continueAfterAssistant)
}

// eventsThenErr is a stream over a fixed sequence that ends in err rather than
// exhaustion: a reply that was cut after delivering what it delivered.
//
// It is the shape most of these fakes want — the events are known up front and
// what ends the stream is a failure — so writing it once keeps each test about
// the step it is pinning rather than about an index counter.
func eventsThenErr(err error, events ...StreamEvent) Stream {
	i := 0
	return StreamFunc(func() (StreamEvent, error) {
		if i < len(events) {
			e := events[i]
			i++
			return e, nil
		}
		return nil, err
	})
}
