package chat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// resultText is the sentence a ToolResult carries, as an error so a test can
// match on it.
//
// Parts is the only carrier, so a test that wants to know what the call was
// answered with reads what the session serializes into the frame.
func resultText(tr ToolResult) error {
	if !tr.IsError {
		return nil
	}
	for _, p := range tr.Parts {
		if tp, ok := p.(*TextPart); ok {
			return errors.New(tp.Text)
		}
	}
	return errToolCallIncomplete
}

// salvageProvider emits a scripted event sequence, one fresh stream per request.
//
// The script is a factory rather than a stream because a task makes as many
// requests as it takes steps, and a stream is spent once it is read to the end.
// A test that walks more than one step needs the script again for each of them.
type salvageProvider struct {
	seq func() Stream
}

func (p *salvageProvider) StreamMessages(_ context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (Stream, error) {
	return p.seq(), nil
}

func (p *salvageProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// fastTool returns a tool that executes immediately, closes executed to
// signal completion, and returns a success result.
func fastTool(executed chan struct{}) Tool {
	return Tool{
		Definition: ToolDefinition{Name: "fast_tool"},
		Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
			defer close(executed)
			return []ContentPart{&TextPart{Text: "done"}}, nil
		},
	}
}

// TestStreamSalvagesExecutedToolsOnCancel verifies that when the task is
// canceled while results are being collected, the tools that already
// executed keep their [tool_use, tool_result] pairs in history — their
// side effects happened and must stay visible. A second tool still awaiting
// user confirmation never executed, and is recorded as one that did not
// complete: the sentence says it never ran, which is not the same claim as
// "it ran and failed", and leaving it out entirely would put a tool call on
// screen that the reopened session has never heard of.
func TestStreamSalvagesExecutedToolsOnCancel(t *testing.T) {
	fastExecuted := make(chan struct{})
	var i int
	provider := &salvageProvider{seq: func() Stream {
		return StreamFunc(func() (StreamEvent, error) {
			switch i {
			case 0:
				i++
				return ToolInputStartEvent{ID: "c1", Name: "fast_tool", Key: "block:0"}, nil
			case 1:
				i++
				return ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"}, nil
			case 2:
				i++
				return ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil
			case 3:
				i++
				return ToolInputStartEvent{ID: "c2", Name: "confirm_tool", Key: "block:1"}, nil
			case 4:
				i++
				return ToolInputDeltaEvent{ID: "c2", Delta: "{}", Key: "block:1"}, nil
			case 5:
				i++
				return ToolInputCompleteEvent{ID: "c2", Key: "block:1"}, nil
			}
			// c2 requires confirmation; the user never responds. A real provider's
			// stream stays open until its request does, and this one waits for the
			// fast tool to have run before it lets the step end.
			<-fastExecuted
			return nil, io.EOF
		})
	}}

	confirmRequested := make(chan struct{})
	// c1Answered says c1's result frame has gone out, which is a later moment
	// than the tool returning: the result still travels to the collector and is
	// recorded before the step can tell an answered call from one that never
	// will be. Canceling on the tool's return alone races that, and a cancel
	// does not wait for a call it leaves running — so the cancel can land
	// inside the gap and settle c1, the one call this test says must keep its
	// result. Waiting for the frame is what makes the assertion true by
	// construction rather than by timing.
	c1Answered := make(chan struct{}, 1)
	var gotContents []ContentPart
	finishCalled := 0
	// outputEvents records the display frames fired via ToolResult: the
	// canceled confirmation tool (c2) must still settle its UI window with a
	// UF error frame, even though it never ran and stays out of the salvaged
	// history. It is the step's settlement that answers it, on the way out —
	// runToolCall runs nothing and writes no frame of its own.
	var outputEvents []struct {
		id  string
		err error
	}
	var outputMu sync.Mutex
	sink := func(ev Event) error {
		switch e := ev.(type) {
		case ToolResult:
			err := resultText(e)
			outputMu.Lock()
			defer outputMu.Unlock()
			outputEvents = append(outputEvents, struct {
				id  string
				err error
			}{id: e.CallID, err: err})
			if e.CallID == "c1" {
				select {
				case c1Answered <- struct{}{}:
				default:
				}
			}
		case StepDone:
			contents := e.Parts
			finishCalled++
			gotContents = contents
		}
		return nil
	}

	loop := NewLoop(LoopConfig{

		Tools: []Tool{fastTool(fastExecuted)},
		// c2 is gated, so the ask has to exist for the step to be waiting on it
		// when the cancel lands.
		Confirmer: testConfirmer{
			needs: func(name string) bool { return name == "confirm_tool" },
			ask: func(ctx context.Context, _ ToolConfirmRequest) (bool, error) {
				close(confirmRequested)
				<-ctx.Done()
				return false, ctx.Err()
			},
		},
	})

	// WithCancelCause: the reason the task stopped rides the cancellation, so the
	// step can name it when it settles a call that never answered.
	ctx, cancel := context.WithCancelCause(context.Background())

	done := make(chan error, 1)
	go func() {
		_, err := loop.Run(ctx, Model{Provider: provider}, nil, sink, nil)
		done <- err
	}()

	select {
	case <-c1Answered:
	case <-time.After(5 * time.Second):
		t.Fatal("c1's result frame never went out")
	}
	select {
	case <-confirmRequested:
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation was never requested")
	}

	cancel(errCanceledByUser)

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run() error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}

	if finishCalled != 1 {
		t.Fatalf("StepDone called %d times, want 1 (the salvage fold)", finishCalled)
	}
	// Both calls, then both results: c1's real one and c2's settlement.
	if len(gotContents) != 4 {
		t.Fatalf("salvaged contents = %d parts, want 4 (c1 pair + c2 pair): %#v", len(gotContents), gotContents)
	}
	tc, ok := gotContents[0].(*ToolInputPart)
	if !ok || tc.ID != "c1" || tc.GetRole() != RoleAssistant {
		t.Errorf("gotContents[0] = %#v, want ToolInputPart c1 with assistant role", gotContents[0])
	}
	tr, ok := gotContents[2].(*ToolOutputPart)
	if !ok || tr.ID != "c1" || tr.GetRole() != RoleTool {
		t.Errorf("gotContents[2] = %#v, want ToolOutputPart c1 with tool role", gotContents[2])
	}
	c2Call, ok := gotContents[1].(*ToolInputPart)
	if !ok || c2Call.ID != "c2" {
		t.Errorf("gotContents[1] = %#v, want ToolInputPart c2 kept and paired", gotContents[1])
	}
	c2Settled, ok := gotContents[3].(*ToolOutputPart)
	if !ok || c2Settled.ID != "c2" || !c2Settled.IsError {
		t.Fatalf("gotContents[3] = %#v, want an error result settling c2", gotContents[3])
	}
	settledText := ""
	if len(c2Settled.Output) > 0 {
		if tp, ok := c2Settled.Output[0].(*TextPart); ok {
			settledText = tp.Text
		}
	}
	// A cancel is named, not generalized: c2 was cut off by the user, and a
	// record that only says "did not complete" leaves the next request to guess
	// why — and a model that guesses "the tool failed" runs it again, which is
	// the one thing a person who just asked for this to stop does not want.
	if !strings.Contains(settledText, "canceled by the user") {
		t.Errorf("c2's recorded result says %q, want it to name the cancel", settledText)
	}

	// c2's window does not spin: the step settles it on the way out with the
	// same sentence the record carries. c1's normal result frame is also
	// recorded.
	if len(outputEvents) != 2 {
		t.Fatalf("ToolResult fired %d times, want 2 (c1 result + c2 settlement)", len(outputEvents))
	}
	var c2Event *struct {
		id  string
		err error
	}
	for i := range outputEvents {
		e := &outputEvents[i]
		if e.id == "c1" && e.err != nil {
			t.Errorf("c1 result frame must carry no error, got %v", e.err)
		}
		if e.id == "c2" {
			c2Event = e
		}
	}
	if c2Event == nil {
		t.Fatal("no ToolResult frame for the canceled confirmation tool c2")
	}
	if c2Event.err == nil || !strings.Contains(c2Event.err.Error(), "canceled by the user") {
		t.Errorf("c2 ToolResult error = %v, want it to name the cancel", c2Event.err)
	}
}

// TestStreamRenamesARepeatedCallIDSoBothPairsSalvage verifies that a provider
// reusing a tool-call ID does not make two calls ambiguous. Identity is the
// assembler's (claimCallID): the second call is named apart at its start event,
// so the two tools run under distinct ids and both pairs — side effects that
// really happened — reach the salvaged history.
//
// Were identity the provider's, the two calls would share one id verbatim, no
// result could be assigned to either of them, and the forgiving path would drop
// both: the record would lose work that had been done.
func TestStreamRenamesARepeatedCallIDSoBothPairsSalvage(t *testing.T) {
	executed := make(chan struct{}, 2)
	mkTool := func(name string) Tool {
		return Tool{
			Definition: ToolDefinition{Name: name},
			Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
				executed <- struct{}{}
				return []ContentPart{&TextPart{Text: name}}, nil
			},
		}
	}

	providerErr := errors.New("provider stream failed")
	var j int
	provider := &salvageProvider{seq: func() Stream {
		return StreamFunc(func() (StreamEvent, error) {
			// Both tool calls claim ID "c1" (protocol violation).
			switch j {
			case 0:
				j++
				return ToolInputStartEvent{ID: "c1", Name: "tool_a", Key: "block:0"}, nil
			case 1:
				j++
				return ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"}, nil
			case 2:
				j++
				return ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil
			case 3:
				j++
				return ToolInputStartEvent{ID: "c1", Name: "tool_b", Key: "block:1"}, nil
			case 4:
				j++
				return ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:1"}, nil
			case 5:
				j++
				return ToolInputCompleteEvent{ID: "c1", Key: "block:1"}, nil
			}
			// Wait for both tools to execute, then fail the stream.
			<-executed
			<-executed
			return nil, providerErr
		})
	}}

	var started []string
	var finished []ContentPart
	// This handler records and never fails, so it has nothing to report back;
	// the signature is the stream's, not a choice.
	//nolint:unparam // the event sink returns an error so a consumer can end a step
	sink := func(ev Event) error {
		switch e := ev.(type) {
		case BlockOpen:
			if e.Kind == BlockToolInput {
				started = append(started, e.CallID)
			}
		case StepDone:
			finished = append([]ContentPart(nil), e.Parts...)
		}
		return nil
	}

	loop := NewLoop(LoopConfig{

		Tools: []Tool{mkTool("tool_a"), mkTool("tool_b")},
	})

	done := make(chan error, 1)
	go func() {
		_, err := loop.Run(context.Background(), Model{Provider: provider}, nil, sink, nil)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, providerErr) {
			t.Fatalf("Run() error = %v, want provider stream failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after provider error")
	}

	if len(started) != 2 {
		t.Fatalf("BlockOpen for tool blocks = %d, want 2: %v", len(started), started)
	}
	if started[0] == "" || started[1] == "" || started[0] == started[1] {
		t.Fatalf("call ids = %q, want two distinct non-empty ids", started)
	}

	// The salvaged record holds both pairs, each call paired with its own result.
	var calls, results []string
	for _, p := range finished {
		switch v := p.(type) {
		case *ToolInputPart:
			calls = append(calls, v.ID)
		case *ToolOutputPart:
			results = append(results, v.ID)
		}
	}
	if len(calls) != 2 || len(results) != 2 {
		t.Fatalf("salvaged calls = %v, results = %v, want two of each: %#v", calls, results, finished)
	}
	for i, id := range calls {
		if id != started[i] {
			t.Errorf("call %d has id %q, want the id its start event carried (%q)", i, id, started[i])
		}
		if results[i] != id {
			t.Errorf("result %d has id %q, want %q", i, results[i], id)
		}
	}
}

// TestStreamKeepsAStepThatCompletedBeforeTheStreamFailed pins the complete-then-
// error edge: the provider delivered the step's terminal event (StepCompleteEvent
// with text + tool call) and THEN its stream errored. The step is over — the
// provider said so — and an error about the bytes that follow it cannot un-finish
// the answer, so the step lands: its tool call runs, its pair is attached, and the
// task carries on.
//
// Failing the task here would put a complete answer behind an error whose only
// recovery is :continue, which asks the model to continue an answer it already
// finished — the duplication the retry design exists to prevent, arriving through
// the error path instead. Dropping the epilogue hides nothing: if the connection
// really is gone, the next step's request reports it, with a notice and a retry.
func TestStreamKeepsAStepThatCompletedBeforeTheStreamFailed(t *testing.T) {
	fastExecuted := make(chan struct{})
	providerErr := errors.New("provider stream failed after step complete")
	calls := 0
	provider := &salvageProvider{seq: func() Stream {
		calls++
		if calls > 1 {
			// The step the task continues with, once the first one landed.
			return Events(
				TextDeltaEvent{Delta: "final", Key: "block:0"},
				TextCompleteEvent{Key: "block:0"},
				StepCompleteEvent{Usage: Usage{InputTokens: 10, OutputTokens: 5}},
			)
		}
		var k int
		return StreamFunc(func() (StreamEvent, error) {
			switch k {
			case 0:
				k++
				return TextDeltaEvent{Delta: "partial text", Key: "block:0"}, nil
			case 1:
				k++
				return TextCompleteEvent{Key: "block:0"}, nil
			case 2:
				k++
				return ToolInputStartEvent{ID: "c1", Name: "fast_tool", Key: "block:1"}, nil
			case 3:
				k++
				return ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:1"}, nil
			case 4:
				k++
				return ToolInputCompleteEvent{ID: "c1", Key: "block:1"}, nil
			}
			<-fastExecuted // tool ran and its result is in flight
			// The step's terminal event, and then an error about the bytes that
			// follow it: the step is over and the error is its epilogue.
			if k == 5 {
				k++
				return StepCompleteEvent{Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil
			}
			return nil, providerErr
		})
	}}

	var gotContents []ContentPart
	finishCalled := 0
	// The caller can make continuations well-formed, so the hook that would let a
	// resumed — i.e. duplicated — answer happen is present here: this test pins
	// that a completed step is never resumed in the first place.
	sink := func(ev Event) error {
		if d, ok := ev.(StepDone); ok {
			finishCalled++
			gotContents = d.Parts
		}
		return nil
	}

	loop := NewLoop(LoopConfig{

		Tools:    []Tool{fastTool(fastExecuted)},
		MaxSteps: 3,
	})

	if _, err := loop.Run(context.Background(), Model{Provider: provider}, nil, sink, nil); err != nil {
		t.Fatalf("Run() error = %v, want none: the step had already completed", err)
	}
	if finishCalled != 2 {
		t.Fatalf("StepDone called %d times, want 2 (the completed step, then its continuation)", finishCalled)
	}
	// Safe history: the step's text, exactly one [tool_use, tool_result] pair —
	// no orphaned tool_use — and then the step the task went on with.
	if len(gotContents) != 4 {
		t.Fatalf("contents = %d parts, want 4 (text + c1 pair + final): %#v", len(gotContents), gotContents)
	}
	tp, ok := gotContents[0].(*TextPart)
	if !ok {
		t.Fatalf("gotContents[0] = %#v, want TextPart (the step's text must not be dropped)", gotContents[0])
	}
	if tp.Text != "partial text" {
		t.Errorf("step text = %q, want %q", tp.Text, "partial text")
	}
	if _, ok := gotContents[1].(*ToolInputPart); !ok {
		t.Errorf("gotContents[1] = %#v, want ToolInputPart", gotContents[1])
	}
	if _, ok := gotContents[2].(*ToolOutputPart); !ok {
		t.Errorf("gotContents[2] = %#v, want ToolOutputPart", gotContents[2])
	}
	if final, ok := gotContents[3].(*TextPart); !ok || final.Text != "final" {
		t.Errorf("gotContents[3] = %#v, want the continuation's text", gotContents[3])
	}
}

// TestStreamSalvagesExecutedToolsOnStreamError verifies the same salvage
// on a provider stream failure (not just cancel): the tool already
// executed before the stream died, so its pair must survive in history.
func TestStreamSalvagesExecutedToolsOnStreamError(t *testing.T) {
	fastExecuted := make(chan struct{})
	providerErr := errors.New("provider stream failed mid-tool")
	var m int
	provider := &salvageProvider{seq: func() Stream {
		return StreamFunc(func() (StreamEvent, error) {
			switch m {
			case 0:
				m++
				return ToolInputStartEvent{ID: "c1", Name: "fast_tool", Key: "block:0"}, nil
			case 1:
				m++
				return ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"}, nil
			case 2:
				m++
				return ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil
			}
			<-fastExecuted // let the tool finish before failing the stream
			return nil, providerErr
		})
	}}

	var gotContents []ContentPart
	finishCalled := 0
	sink := func(ev Event) error {
		d, ok := ev.(StepDone)
		if !ok {
			return nil
		}
		contents := d.Parts
		finishCalled++
		gotContents = contents
		return nil
	}

	loop := NewLoop(LoopConfig{

		Tools: []Tool{fastTool(fastExecuted)},
	})

	_, err := loop.Run(context.Background(), Model{Provider: provider}, nil, sink, nil)
	if !errors.Is(err, providerErr) {
		t.Fatalf("Run() error = %v, want provider stream failure", err)
	}

	if finishCalled != 1 {
		t.Fatalf("StepDone called %d times, want 1 (the salvage fold)", finishCalled)
	}
	if len(gotContents) != 2 {
		t.Fatalf("salvaged contents = %d parts, want 2 (c1 pair): %#v", len(gotContents), gotContents)
	}
	tc, ok := gotContents[0].(*ToolInputPart)
	if !ok || tc.ID != "c1" || tc.GetRole() != RoleAssistant {
		t.Errorf("gotContents[0] = %#v, want ToolInputPart c1 with assistant role", gotContents[0])
	}
	tr, ok := gotContents[1].(*ToolOutputPart)
	if !ok || tr.ID != "c1" || tr.GetRole() != RoleTool {
		t.Errorf("gotContents[1] = %#v, want ToolOutputPart c1 with tool role", gotContents[1])
	}
}

// TestStreamGivesACallOneFrame pins the invariant that keeps the screen and the
// record saying one thing across a cancel: a call takes one frame.
//
// A cancel stops the step waiting for its calls, so one still running is settled
// on the way out. The tool then finishes anyway and has a result — and that
// result must not become a second frame. The record cannot hold two answers to
// one call, so a screen showing the second would be showing something no request
// was ever sent.
//
// The settle and the salvage each have a test above. This is the frame that
// would arrive after both, and the reason it does not is the whole of the point.
func TestStreamGivesACallOneFrame(t *testing.T) {
	toolStarted := make(chan struct{})
	toolRelease := make(chan struct{})

	provider := &salvageProvider{seq: func() Stream {
		return Events(
			ToolInputStartEvent{ID: "c1", Name: "slow_tool", Key: "block:0"},
			ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"},
			ToolInputCompleteEvent{ID: "c1", Key: "block:0"},
		)
	}}

	loop := NewLoop(LoopConfig{

		Tools: []Tool{{
			Definition: ToolDefinition{Name: "slow_tool"},
			Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
				close(toolStarted)
				<-toolRelease
				return []ContentPart{&TextPart{Text: "done"}}, nil
			},
		}},
	})

	var mu sync.Mutex
	var frames []struct {
		id  string
		err error
	}
	sink := func(ev Event) error {
		tr, ok := ev.(ToolResult)
		if !ok {
			return nil
		}
		err := resultText(tr)
		mu.Lock()
		defer mu.Unlock()
		frames = append(frames, struct {
			id  string
			err error
		}{id: tr.CallID, err: err})
		return nil
	}

	// WithCancelCause: the reason the task stopped rides the cancellation, so the
	// step can name it when it settles a call that never answered.
	ctx, cancel := context.WithCancelCause(context.Background())

	done := make(chan error, 1)
	go func() {
		_, err := loop.Run(ctx, Model{Provider: provider}, nil, sink, nil)
		done <- err
	}()

	select {
	case <-toolStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool never started")
	}

	cancel(context.Canceled)

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}

	mu.Lock()
	settled := len(frames)
	mu.Unlock()
	if settled == 0 {
		t.Fatal("the call the cancel left running was never settled on screen")
	}

	// The tool is still running. Let it finish anyway and give it every chance
	// to put a second frame out: the settlement answered c1, so it may not.
	close(toolRelease)
	time.Sleep(300 * time.Millisecond)

	mu.Lock()
	n := len(frames)
	var lastErr error
	if n > 0 {
		lastErr = frames[n-1].err
	}
	mu.Unlock()
	if n != 1 {
		t.Fatalf("c1 produced %d frames, want exactly 1 — the settlement's", n)
	}
	if lastErr == nil {
		t.Error("the one frame carries no error; a settled call must be marked as one")
	}
}

// TestIncompleteNoteNamesTheCauseOnlyWhenItIsAttested pins the rule that decides
// what a call left without a result is told.
//
// Canceling a context is not evidence of who canceled it — a person, the
// session tearing down and a failed write to the adapter all end it — so the
// cause is named only when the caller attests it. Everything else gets the
// sentence that claims nothing beyond "no result is coming".
func TestIncompleteNoteNamesTheCauseOnlyWhenItIsAttested(t *testing.T) {
	// The cause rides the cancellation, so the test cancels with a reason rather
	// than registering a callback that would be asked after the fact.
	cancelWith := func(cause error) context.Context {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		return ctx
	}
	tests := []struct {
		name  string
		cause error // nil means "never canceled at all"
		want  error
	}{
		{"a person asked", errCanceledByUser, errCanceledByUser},
		{"the signal says no", context.Canceled, errToolCallIncomplete},
		{"no cause at all", nil, errToolCallIncomplete},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.cause != nil {
				ctx = cancelWith(tt.cause)
			}
			//nolint:errorlint // identity is the assertion: the note must be the sentinel itself, not some error errors.Is would also match
			if got := incompleteNote(ctx); got != tt.want {
				t.Errorf("incompleteNote = %q, want %q", got, tt.want)
			}
		})
	}
}

// racyProvider emits one tool call and ends, so the call is in flight when the
// step decides how to finish.
type racyProvider struct{}

func (racyProvider) StreamMessages(_ context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (Stream, error) {
	return Events(ToolInputStartEvent{ID: "c1", Name: "racy", Key: "b:0"}, ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "b:0"}, ToolInputCompleteEvent{ID: "c1", Key: "b:0"}), nil
}
func (racyProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestOneFramePerCallIsSafeUnderConcurrentReporters puts the two writers of the
// per-call claim on genuinely concurrent paths.
//
// A cancel skips toolWg.Wait, so a tool that returns the instant its context
// ends emits its frame at the same moment the step settles the same call, with
// nothing ordering the two. Every test above waits for one side before looking
// at the other, and that waiting is what hides the overlap — this one lets them
// land together, which is what makes the claim's mutex load-bearing rather than
// ceremonial. Run it under -race; without the mutex it reports a data race.
func TestOneFramePerCallIsSafeUnderConcurrentReporters(t *testing.T) {
	for i := 0; i < 100; i++ {
		loop := NewLoop(LoopConfig{

			Tools: []Tool{{
				Definition: ToolDefinition{Name: "racy"},
				Execute: func(ctx context.Context, _ json.RawMessage) ([]ContentPart, error) {
					<-ctx.Done() // returns exactly when the cancel lands
					return []ContentPart{&TextPart{Text: "late"}}, nil
				},
			}},
		})
		cbs := func(Event) error { return nil }
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = loop.Run(ctx, Model{Provider: racyProvider{}}, nil, cbs, nil)
		}()
		cancel()
		<-done
	}
}
