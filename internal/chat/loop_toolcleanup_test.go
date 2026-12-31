package chat

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// blockingTool is a tool whose Execute blocks until ctx is canceled, then
// records that cancellation happened by closing canceled.
type blockingTool struct {
	canceled chan struct{}
}

func (t *blockingTool) Execute(ctx context.Context, _ json.RawMessage) ([]ContentPart, error) {
	<-ctx.Done()
	close(t.canceled)
	return nil, ctx.Err()
}

// errorMidStreamProvider emits one complete tool call and then an error,
// simulating a provider that fails mid-stream while a tool is executing.
type errorMidStreamProvider struct{}

func (m *errorMidStreamProvider) StreamMessages(_ context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (Stream, error) {
	return eventsThenErr(errors.New("provider stream failed mid-tool"),
		ToolInputStartEvent{ID: "call_1", Name: "block", Key: "block:0"},
		ToolInputDeltaEvent{ID: "call_1", Delta: `{}`, Key: "block:0"},
		ToolInputCompleteEvent{ID: "call_1", Key: "block:0"},
	), nil
}

func (m *errorMidStreamProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestStreamErrorCancelsInFlightTool verifies that when the provider
// errors while a tool is executing, the step cancels the in-flight tool and
// waits for it to terminate BEFORE returning. A tool that outlived the step
// would keep running with its side effects, and the caller would be reading a
// machine that was still changing underneath it.
func TestStreamErrorCancelsInFlightTool(t *testing.T) {
	tool := &blockingTool{canceled: make(chan struct{})}

	loop := NewLoop(LoopConfig{

		Tools: []Tool{
			{
				Definition: ToolDefinition{Name: "block", Description: "Blocks until canceled"},
				Execute:    tool.Execute,
			},
		},
		MaxSteps: 3,
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := loop.Run(context.Background(), Model{Provider: &errorMidStreamProvider{}}, []ContentPart{
			&TextPart{Text: "go", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
		}, nil, nil)
		if err == nil {
			t.Error("expected error from provider, got nil")
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after provider error — tool goroutine leaked or cleanup blocked")
	}

	// The in-flight tool must have been canceled before Run returned
	// (the step waits for the tool goroutine, which closes canceled first).
	select {
	case <-tool.canceled:
	default:
		t.Fatal("in-flight tool was not canceled before Run returned")
	}
}

// TestStreamErrorUnblocksPendingConfirm verifies that a tool awaiting user
// confirmation does not leak when the stream errors: the confirmation
// goroutine exits via the canceled stream context even though the user
// never responds to the confirmation prompt.
func TestStreamErrorUnblocksPendingConfirm(t *testing.T) {
	confirmRequests := make(chan struct{}, 1)
	loop := NewLoop(LoopConfig{

		Tools: []Tool{
			{
				Definition: ToolDefinition{Name: "block", Description: "Block"},
				Execute: func(ctx context.Context, _ json.RawMessage) ([]ContentPart, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			},
		},
		MaxSteps: 3,
		// Never answered: the test ends the task, which is what a wait no one
		// answers ends on.
		Confirmer: testConfirmer{
			needs: func(name string) bool { return name == "block" },
			ask: func(ctx context.Context, _ ToolConfirmRequest) (bool, error) {
				confirmRequests <- struct{}{}
				<-ctx.Done()
				return false, ctx.Err()
			},
		},
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := loop.Run(context.Background(), Model{Provider: &errorMidStreamProvider{}}, []ContentPart{
			&TextPart{Text: "go", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
		}, func(Event) error { return nil }, nil)
		if err == nil {
			t.Error("expected error from provider, got nil")
		}
	}()

	select {
	case <-confirmRequests:
	case <-time.After(5 * time.Second):
		t.Fatal("tool confirmation was never requested")
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after provider error with a pending confirmation — goroutine leaked")
	}
}
