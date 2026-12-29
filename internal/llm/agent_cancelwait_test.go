package llm

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"
)

// uninterruptibleTool ignores its context and never returns — the shape a call
// blocked in a file system call has. Go cannot cancel one: the os package has no
// cancellable form for a regular file, and a signal does not interrupt the
// syscall either, because the runtime retries it. So the only thing that can end
// a step containing one is not waiting for it.
type uninterruptibleTool struct {
	entered chan struct{}
}

func (t *uninterruptibleTool) Execute(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
	close(t.entered)
	select {} // never returns, cancellation included
}

// callThenHangProvider emits one complete tool call and then keeps the stream
// open, so the step is still running when the caller cancels.
type callThenHangProvider struct{}

func (callThenHangProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func (callThenHangProvider) StreamMessages(ctx context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (Stream, error) {
	events := []StreamEvent{
		ToolInputStartEvent{ID: "call_1", Name: "stuck", Key: "block:0"},
		ToolInputDeltaEvent{ID: "call_1", Delta: `{}`, Key: "block:0"},
		ToolInputCompleteEvent{ID: "call_1", Key: "block:0"},
	}
	i := 0
	return StreamFunc(func() (StreamEvent, error) {
		if i < len(events) {
			e := events[i]
			i++
			return e, nil
		}
		// A real provider's stream ends when its request context does. Waiting
		// here is what a cancel does to the stream; the tool below is the part
		// that cannot be interrupted, and this one can. The stream then ends the
		// way a body that closes ends it — exhausted, not failed — so what ends
		// the step is the caller's cancellation and not this error.
		<-ctx.Done()
		return nil, io.EOF
	}), nil
}

// TestCancelDoesNotWaitForACallThatCannotBeInterrupted: canceling ends the step
// even when a tool call is inside something Go cannot cancel. Waiting would mean
// a cancel that does not cancel — the step never ends, so neither does the task,
// and :quit goes with it.
func TestCancelDoesNotWaitForACallThatCannotBeInterrupted(t *testing.T) {
	tool := &uninterruptibleTool{entered: make(chan struct{})}
	agent := NewAgent(AgentConfig{
		Provider: &callThenHangProvider{},
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "stuck", Schema: json.RawMessage(`{"type":"object"}`)},
			Execute:    tool.Execute,
		}},
		MaxSteps: 3,
	})

	ctx, cancel := context.WithCancel(context.Background())
	var reported int
	done := make(chan error, 1)
	go func() {
		_, err := agent.Run(ctx, []ContentPart{
			&TextPart{Text: "go", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
		}, func(ev Event) error {
			if u, ok := ev.(Unfinished); ok {
				reported = u.Count
			}
			return nil
		}, nil)
		done <- err
	}()

	<-tool.entered // the call is inside, and cannot be stopped
	cancel()

	select {
	case <-done:
		// Returned: the cancel ended the step.
	case <-time.After(5 * time.Second):
		t.Fatal("Stream did not return after the cancel — it waited for a call that cannot be interrupted")
	}

	if reported != 1 {
		t.Errorf("reported %d unfinished calls, want 1 — the user is told what the cancel left running", reported)
	}
}

// TestProviderErrorStillWaitsForItsCalls: the gate is the caller's cancellation,
// not every way out of a step. A provider error leaves the caller's context
// live, and there the wait is what makes the record complete — it is what
// TestStreamErrorCancelsInFlightTool pins from the other side.
func TestProviderErrorStillWaitsForItsCalls(t *testing.T) {
	tool := &blockingTool{canceled: make(chan struct{})}
	agent := NewAgent(AgentConfig{
		Provider: &errorMidStreamProvider{},
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "block", Schema: json.RawMessage(`{"type":"object"}`)},
			Execute:    tool.Execute,
		}},
		MaxSteps: 3,
	})

	done := make(chan struct{})
	var reported int
	go func() {
		defer close(done)
		_, _ = agent.Run(context.Background(), []ContentPart{
			&TextPart{Text: "go", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
		}, func(ev Event) error {
			if u, ok := ev.(Unfinished); ok {
				reported = u.Count
			}
			return nil
		}, nil)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stream did not return after the provider error")
	}
	if reported != 0 {
		t.Errorf("reported %d unfinished calls; a provider error waits, so nothing is left running", reported)
	}
}
