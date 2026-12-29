package llm

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"
)

// salvageProvider emits a scripted event sequence via the seq callback.
type salvageProvider struct {
	seq func(yield func(StreamEvent, error) bool)
}

func (p *salvageProvider) StreamMessages(_ context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (iter.Seq2[StreamEvent, error], error) {
	return func(yield func(StreamEvent, error) bool) { p.seq(yield) }, nil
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
	provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
		yield(ToolInputStartEvent{ID: "c1", Name: "fast_tool", Key: "block:0"}, nil)
		yield(ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"}, nil)
		yield(ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil)
		// c2 requires confirmation; the user never responds.
		yield(ToolInputStartEvent{ID: "c2", Name: "confirm_tool", Key: "block:1"}, nil)
		yield(ToolInputDeltaEvent{ID: "c2", Delta: "{}", Key: "block:1"}, nil)
		yield(ToolInputCompleteEvent{ID: "c2", Key: "block:1"}, nil)
		<-fastExecuted // end the stream only after the fast tool ran
	}}

	confirmRequested := make(chan struct{})
	var gotContents []ContentPart
	finishCalled := 0
	// outputEvents records the display frames fired via OnToolOutput: the
	// canceled confirmation tool (c2) must still settle its UI window with a
	// UF error frame, even though it never ran and stays out of the salvaged
	// history. It is the step's settlement that answers it, on the way out —
	// runToolCall runs nothing and writes no frame of its own.
	var outputEvents []struct {
		id  string
		err error
	}
	var outputMu sync.Mutex
	callbacks := StreamCallbacks{
		ToolNeedsConfirm: func(name string) bool { return name == "confirm_tool" },
		// A cancel from a person is what this test stands for, and the session
		// attests it the same way: canceling the ctx alone does not say who
		// ended it, so the step will not attribute the stop without this.
		StepCanceled: func() bool { return true },
		OnToolConfirm: func(_ ToolConfirmRequest) <-chan bool {
			close(confirmRequested)
			return make(chan bool) // never answered
		},
		OnToolOutput: func(id string, _ []ContentPart, err error, _ uint64, _ time.Time) error {
			outputMu.Lock()
			defer outputMu.Unlock()
			outputEvents = append(outputEvents, struct {
				id  string
				err error
			}{id: id, err: err})
			return nil
		},
		OnStepFinish: func(contents []ContentPart, _ Usage) error {
			finishCalled++
			gotContents = contents
			return nil
		},
	}

	agent := NewAgent(AgentConfig{
		Provider: provider,
		Tools:    []Tool{fastTool(fastExecuted)},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := agent.Stream(ctx, nil, callbacks)
		done <- err
	}()

	select {
	case <-fastExecuted:
	case <-time.After(5 * time.Second):
		t.Fatal("fast tool never executed")
	}
	select {
	case <-confirmRequested:
	case <-time.After(5 * time.Second):
		t.Fatal("confirmation was never requested")
	}

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Stream() error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stream did not return after cancel")
	}

	if finishCalled != 1 {
		t.Fatalf("OnStepFinish called %d times, want 1 (the salvage fold)", finishCalled)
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
	// same sentence the record now carries. c1's normal result frame is also
	// recorded.
	if len(outputEvents) != 2 {
		t.Fatalf("OnToolOutput fired %d times, want 2 (c1 result + c2 settlement)", len(outputEvents))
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
		t.Fatal("no OnToolOutput frame for the canceled confirmation tool c2")
	}
	if c2Event.err == nil || !strings.Contains(c2Event.err.Error(), "canceled by the user") {
		t.Errorf("c2 OnToolOutput error = %v, want it to name the cancel", c2Event.err)
	}
}

// TestStreamRenamesARepeatedCallIDSoBothPairsSalvage verifies that a provider
// reusing a tool-call ID does not make two calls ambiguous. Identity is the
// assembler's (claimCallID): the second call is named apart at its start event,
// so the two tools run under distinct ids and both pairs — side effects that
// really happened — reach the salvaged history.
//
// Before identity was the assembler's, the two calls shared the provider's id
// verbatim, no result could be assigned to either of them, and the forgiving
// path dropped both: the record lost work that had been done.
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
	provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
		// Both tool calls claim ID "c1" (protocol violation).
		yield(ToolInputStartEvent{ID: "c1", Name: "tool_a", Key: "block:0"}, nil)
		yield(ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"}, nil)
		yield(ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil)
		yield(ToolInputStartEvent{ID: "c1", Name: "tool_b", Key: "block:1"}, nil)
		yield(ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:1"}, nil)
		yield(ToolInputCompleteEvent{ID: "c1", Key: "block:1"}, nil)
		// Wait for both tools to execute, then fail the stream.
		<-executed
		<-executed
		yield(nil, providerErr)
	}}

	var started []string
	var finished []ContentPart
	callbacks := StreamCallbacks{
		OnToolInputStart: func(id, _ string, _ uint64, _ time.Time) error {
			started = append(started, id)
			return nil
		},
		OnStepFinish: func(contents []ContentPart, _ Usage) error {
			finished = append([]ContentPart(nil), contents...)
			return nil
		},
	}

	agent := NewAgent(AgentConfig{
		Provider: provider,
		Tools:    []Tool{mkTool("tool_a"), mkTool("tool_b")},
	})

	done := make(chan error, 1)
	go func() {
		_, err := agent.Stream(context.Background(), nil, callbacks)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, providerErr) {
			t.Fatalf("Stream() error = %v, want provider stream failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stream did not return after provider error")
	}

	if len(started) != 2 {
		t.Fatalf("OnToolInputStart called %d times, want 2: %v", len(started), started)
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
// It used to fail the task. That put a complete answer behind an error whose only
// recovery is :continue, which asks the model to continue an answer it already
// finished — the duplication the retry design exists to prevent, arriving through
// the error path instead. Dropping the epilogue hides nothing: if the connection
// really is gone, the next step's request reports it, with a notice and a retry.
func TestStreamKeepsAStepThatCompletedBeforeTheStreamFailed(t *testing.T) {
	fastExecuted := make(chan struct{})
	providerErr := errors.New("provider stream failed after step complete")
	calls := 0
	provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
		calls++
		if calls > 1 {
			// The step the task continues with, once the first one landed.
			yield(TextDeltaEvent{Delta: "final", Key: "block:0"}, nil)
			yield(TextCompleteEvent{Key: "block:0"}, nil)
			yield(StepCompleteEvent{Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil)
			return
		}
		yield(TextDeltaEvent{Delta: "partial text", Key: "block:0"}, nil)
		yield(TextCompleteEvent{Key: "block:0"}, nil)
		yield(ToolInputStartEvent{ID: "c1", Name: "fast_tool", Key: "block:1"}, nil)
		yield(ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:1"}, nil)
		yield(ToolInputCompleteEvent{ID: "c1", Key: "block:1"}, nil)
		<-fastExecuted // tool ran and its result is in flight
		yield(StepCompleteEvent{Usage: Usage{InputTokens: 10, OutputTokens: 5}}, nil)
		yield(nil, providerErr)
	}}

	var gotContents []ContentPart
	finishCalled := 0
	// The caller can make continuations well-formed, so the hook that would let a
	// resumed — i.e. duplicated — answer happen is present here: this test pins
	// that a completed step is never resumed in the first place.
	caller := &resumeCaller{}
	callbacks := StreamCallbacks{
		OnBeforeSend: caller.onBeforeSend,
		OnStepFinish: func(contents []ContentPart, _ Usage) error {
			finishCalled++
			gotContents = contents
			return nil
		},
	}

	agent := NewAgent(AgentConfig{
		Provider: provider,
		Tools:    []Tool{fastTool(fastExecuted)},
		MaxSteps: 3,
	})

	if _, err := agent.Stream(context.Background(), nil, callbacks); err != nil {
		t.Fatalf("Stream() error = %v, want none: the step had already completed", err)
	}
	if finishCalled != 2 {
		t.Fatalf("OnStepFinish called %d times, want 2 (the completed step, then its continuation)", finishCalled)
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
	provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
		yield(ToolInputStartEvent{ID: "c1", Name: "fast_tool", Key: "block:0"}, nil)
		yield(ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"}, nil)
		yield(ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil)
		<-fastExecuted // let the tool finish before failing the stream
		yield(nil, providerErr)
	}}

	var gotContents []ContentPart
	finishCalled := 0
	callbacks := StreamCallbacks{
		OnStepFinish: func(contents []ContentPart, _ Usage) error {
			finishCalled++
			gotContents = contents
			return nil
		},
	}

	agent := NewAgent(AgentConfig{
		Provider: provider,
		Tools:    []Tool{fastTool(fastExecuted)},
	})

	_, err := agent.Stream(context.Background(), nil, callbacks)
	if !errors.Is(err, providerErr) {
		t.Fatalf("Stream() error = %v, want provider stream failure", err)
	}

	if finishCalled != 1 {
		t.Fatalf("OnStepFinish called %d times, want 1 (the salvage fold)", finishCalled)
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

	provider := &salvageProvider{seq: func(yield func(StreamEvent, error) bool) {
		yield(ToolInputStartEvent{ID: "c1", Name: "slow_tool", Key: "block:0"}, nil)
		yield(ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "block:0"}, nil)
		yield(ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil)
		// The stream ends with the call still in flight, so finish is what waits.
	}}

	agent := NewAgent(AgentConfig{
		Provider: provider,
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
	callbacks := StreamCallbacks{
		OnToolOutput: func(id string, _ []ContentPart, err error, _ uint64, _ time.Time) error {
			mu.Lock()
			defer mu.Unlock()
			frames = append(frames, struct {
				id  string
				err error
			}{id: id, err: err})
			return nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := agent.Stream(ctx, nil, callbacks)
		done <- err
	}()

	select {
	case <-toolStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool never started")
	}

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stream did not return after cancel")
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
	tests := []struct {
		name    string
		note    func() bool
		want    error
		present bool
	}{
		{"a person asked", func() bool { return true }, errCanceledByUser, true},
		{"the signal says no", func() bool { return false }, errToolCallIncomplete, true},
		{"no signal at all", nil, errToolCallIncomplete, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cbs := StreamCallbacks{}
			if tt.present {
				cbs.StepCanceled = tt.note
			}
			//nolint:errorlint // identity is the assertion: the note must be the sentinel itself, not some error errors.Is would also match
			if got := incompleteNote(cbs); got != tt.want {
				t.Errorf("incompleteNote = %q, want %q", got, tt.want)
			}
		})
	}
}

// racyProvider emits one tool call and ends, so the call is in flight when the
// step decides how to finish.
type racyProvider struct{}

func (racyProvider) StreamMessages(_ context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (iter.Seq2[StreamEvent, error], error) {
	return func(yield func(StreamEvent, error) bool) {
		yield(ToolInputStartEvent{ID: "c1", Name: "racy", Key: "b:0"}, nil)
		yield(ToolInputDeltaEvent{ID: "c1", Delta: "{}", Key: "b:0"}, nil)
		yield(ToolInputCompleteEvent{ID: "c1", Key: "b:0"}, nil)
	}, nil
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
		agent := NewAgent(AgentConfig{
			Provider: racyProvider{},
			Tools: []Tool{{
				Definition: ToolDefinition{Name: "racy"},
				Execute: func(ctx context.Context, _ json.RawMessage) ([]ContentPart, error) {
					<-ctx.Done() // returns exactly when the cancel lands
					return []ContentPart{&TextPart{Text: "late"}}, nil
				},
			}},
		})
		cbs := StreamCallbacks{
			OnToolOutput: func(_ string, _ []ContentPart, _ error, _ uint64, _ time.Time) error {
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = agent.Stream(ctx, nil, cbs)
		}()
		cancel()
		<-done
	}
}
