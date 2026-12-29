package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/wire"
)

// newCancelTestSession builds a minimal started Session whose run() loop
// is live, with an optional pre-running task. The task's cancel function
// closes canceled when invoked.
func newCancelTestSession(t *testing.T, withTask bool) (*Session, chan struct{}, func()) {
	t.Helper()

	output := &MockOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	r, w := io.Pipe()

	s := &Session{
		sessionConfig: sessionConfig{
			SessionConfig: SessionConfig{
				Input:  r,
				Output: output,
			},
		},
		runState: runState{
			Contents:     make([]llm.ContentPart, 0),
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []llm.ContentPart, 1),
			cancelReqCh:  make(chan chan bool, 1),
		},
		sharedState: sharedState{
			sessionCtx:    ctx,
			sessionCancel: cancel,
			confirmChs:    make(map[string]chan bool),
		},
		runDoneCh: make(chan struct{}),
	}

	var canceled chan struct{}
	if withTask {
		// The task exists before Start; run() owns activeTask from then
		// on, but only reads it (and clears it on completion).
		canceled = make(chan struct{})
		s.activeTask = &taskHandle{cancel: func(_ error) { close(canceled) }}
	}

	s.mcpService = newMCPService(nil)
	s.Start()

	cleanup := func() {
		_ = w.Close() // unblocks inputPump
		cancel()      // stops run()
	}
	return s, canceled, cleanup
}

func TestCancelTask_RunningTask(t *testing.T) {
	s, canceled, cleanup := newCancelTestSession(t, true)
	defer cleanup()

	if !s.CancelTask() {
		t.Fatal("CancelTask should report that a running task was canceled")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("task cancel function was not invoked")
	}
}

func TestCancelTask_NoTask(t *testing.T) {
	s, _, cleanup := newCancelTestSession(t, false)
	defer cleanup()

	if s.CancelTask() {
		t.Fatal("CancelTask should report false when no task is running")
	}
}

func TestCancelTask_AfterInputEnded(t *testing.T) {
	// Input EOF (the terseio case: stdin is closed right after the
	// prompt) ends the session's input while a task is still running.
	// The task is in flight, so run() stays in its loop — serving cancel
	// requests — until the task finishes.
	s, canceled, cleanup := newCancelTestSession(t, true)
	defer cleanup()

	// Close the input pipe: inputPump reads EOF, run() records that its input
	// has ended and keeps processing what it already accepted.
	s.Input.(*io.PipeReader).Close()

	if !s.CancelTask() {
		t.Fatal("CancelTask should cancel a task after the input has ended")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("task cancel function was not invoked during drain")
	}
}

func TestCancelTask_SessionExited(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // session already gone
	s := &Session{sharedState: sharedState{sessionCtx: ctx}}

	if s.CancelTask() {
		t.Fatal("CancelTask should report false after the session exited")
	}
}

// blockingProvider blocks until ctx is canceled and then fails with
// ctx.Err — like a real provider whose HTTP stream is aborted when the
// request context is canceled. started is closed when StreamMessages is
// first called, signaling that the task is running.
type blockingProvider struct {
	started chan struct{}
	once    sync.Once
}

func (m *blockingProvider) StreamMessages(ctx context.Context, _ []llm.ContentPart, _ []llm.ToolDefinition, _, _ string) (llm.Stream, error) {
	m.once.Do(func() { close(m.started) })
	// A real provider's stream ends when its request context does, and it reports
	// that as its error rather than as an exhausted body.
	return llm.StreamFunc(func() (llm.StreamEvent, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}), nil
}

func (m *blockingProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// syncOutput is a concurrency-safe output capture for tests where the
// session writes from task goroutines while the test reads.
type syncOutput struct {
	mu       sync.Mutex
	messages []string
}

func (m *syncOutput) Write(p []byte) (int, error) {
	m.mu.Lock()
	m.messages = append(m.messages, string(p))
	m.mu.Unlock()
	return len(p), nil
}

func (m *syncOutput) String() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.messages, "")
}

// TestCancelTask_EndToEnd verifies the full terseio-style path: a prompt
// arrives over the frame input pipe, the task blocks in the provider,
// CancelTask aborts it, and the session emits an SM error — the signal
// the terseio output uses to discard the buffered answer.
func TestCancelTask_EndToEnd(t *testing.T) {
	output := &syncOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	defer w.Close()

	provider := &blockingProvider{started: make(chan struct{})}
	agent := llm.NewAgent(llm.AgentConfig{
		Provider: provider,
		MaxSteps: 10,
	})

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(agent, provider, 0),
			SessionConfig: SessionConfig{
				Input:   r,
				Output:  output,
				NoDelta: true,
			},
		},
		runState: runState{
			Contents:     make([]llm.ContentPart, 0),
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []llm.ContentPart, 1),
			cancelReqCh:  make(chan chan bool, 1),
		},
		sharedState: sharedState{
			sessionCtx:    ctx,
			sessionCancel: cancel,
			confirmChs:    make(map[string]chan bool),
		},
		runDoneCh: make(chan struct{}),
	}
	s.mcpService = newMCPService(nil)
	s.Start()

	// Deliver a prompt over the frame input pipe (what terseio does after
	// reading stdin to EOF).
	if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("1", "hello")); err != nil {
		t.Fatalf("write UT: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagUserEnd, ""); err != nil {
		t.Fatalf("write UE: %v", err)
	}

	// Wait until the task is running inside the provider.
	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("task never started")
	}

	if !s.CancelTask() {
		t.Fatal("CancelTask should report the running task was canceled")
	}

	// The canceled task fails with context.Canceled → SM error. This is
	// what makes terseio discard the buffered answer and what plainio
	// prints as the cancellation feedback.
	deadline := time.After(2 * time.Second)
	for {
		if strings.Contains(output.String(), "context canceled") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("no SM error emitted after cancel; output: %q", output.String())
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Close the input pipe so run() sees EOF and exits.
	_ = w.Close()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after cancel")
	}
}

// toolThenBlockProvider emits one tool call, then blocks until ctx is
// canceled and fails with ctx.Err — like a provider whose stream is
// aborted after the model emitted a tool call. started closes when
// StreamMessages is called; toolExecuted closes when the tool's Execute
// runs.
type toolThenBlockProvider struct {
	started      chan struct{}
	toolExecuted chan struct{}
	once         sync.Once
}

func (m *toolThenBlockProvider) StreamMessages(ctx context.Context, _ []llm.ContentPart, _ []llm.ToolDefinition, _, _ string) (llm.Stream, error) {
	m.once.Do(func() { close(m.started) })
	i := 0
	return llm.StreamFunc(func() (llm.StreamEvent, error) {
		switch i {
		case 0:
			i++
			return llm.ToolInputStartEvent{ID: "c1", Name: "exec", Key: "block:0"}, nil
		case 1:
			i++
			return llm.ToolInputDeltaEvent{ID: "c1", Delta: `{}`, Key: "block:0"}, nil
		case 2:
			i++
			return llm.ToolInputCompleteEvent{ID: "c1", Key: "block:0"}, nil
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}), nil
}

func (m *toolThenBlockProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestCancelTask_KeepsExecutedToolResult verifies the end-to-end salvage
// chain: a tool executes before the task is canceled, and the session
// history keeps the [tool_use, tool_result] pair — so a later :continue
// resubmits a history consistent with the side effects that already
// happened. No "Canceled" marker is appended: the tool-result tail is a
// complete request shape (:continue resends it as-is, exactly like the
// agent's own step loop sends tool-result tails to the provider).
func TestCancelTask_KeepsExecutedToolResult(t *testing.T) {
	output := &syncOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	defer w.Close()

	provider := &toolThenBlockProvider{
		started:      make(chan struct{}),
		toolExecuted: make(chan struct{}),
	}
	agent := llm.NewAgent(llm.AgentConfig{
		Provider: provider,
		MaxSteps: 10,
		Tools: []llm.Tool{
			{
				Definition: llm.ToolDefinition{Name: "exec"},
				Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
					close(provider.toolExecuted)
					return []llm.ContentPart{&llm.TextPart{Text: "done"}}, nil
				},
			},
		},
	})

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(agent, provider, 0),
			SessionConfig: SessionConfig{
				Input:   r,
				Output:  output,
				NoDelta: true,
			},
		},
		runState: runState{
			Contents:     make([]llm.ContentPart, 0),
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []llm.ContentPart, 1),
			cancelReqCh:  make(chan chan bool, 1),
		},
		sharedState: sharedState{
			sessionCtx:    ctx,
			sessionCancel: cancel,
			confirmChs:    make(map[string]chan bool),
		},
		runDoneCh: make(chan struct{}),
	}
	s.mcpService = newMCPService(nil)
	s.Start()

	// Deliver a prompt.
	if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("1", "hello")); err != nil {
		t.Fatalf("write UT: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagUserEnd, ""); err != nil {
		t.Fatalf("write UE: %v", err)
	}

	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("task never started")
	}
	select {
	case <-provider.toolExecuted:
	case <-time.After(time.Second):
		t.Fatal("tool never executed")
	}

	// The result frame is what says the call ANSWERED, and it is written after
	// Execute returns. Canceling on toolExecuted alone would race the call's
	// own return: the signal fires inside Execute, so the cancel can land while
	// the result is still being produced, and a result never produced is
	// correctly abandoned — the step ended. Waiting for the frame removes that
	// ambiguity.
	//
	// What it does not remove is the gap between the frame and the result
	// reaching the collector, which is a few statements wide rather than a
	// synchronization point. It is wide enough that this test has never failed
	// on it and narrow enough to be worth naming here, so that the next reader
	// does not take the assertion for a guarantee the design does not make.
	resultFrame := time.After(2 * time.Second)
	for !strings.Contains(output.String(), wire.TagUserF) {
		select {
		case <-resultFrame:
			t.Fatalf("no tool result frame after the tool ran; output: %q", output.String())
		case <-time.After(2 * time.Millisecond):
		}
	}

	if !s.CancelTask() {
		t.Fatal("CancelTask should report the running task was canceled")
	}

	// Wait for the SM error, then EOF so run() exits.
	deadline := time.After(2 * time.Second)
	for {
		if strings.Contains(output.String(), "context canceled") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("no SM error emitted after cancel; output: %q", output.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	_ = w.Close()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after cancel")
	}

	// After run() exits, s.Contents is stable: user prompt + salvaged
	// [tool_use, tool_result] pair — no "Canceled" marker.
	if len(s.Contents) != 3 {
		t.Fatalf("Contents has %d parts, want 3 (prompt, tool_use, tool_result): %#v", len(s.Contents), s.Contents)
	}
	tc, ok := s.Contents[1].(*llm.ToolInputPart)
	if !ok || tc.ID != "c1" || tc.GetRole() != llm.RoleAssistant {
		t.Errorf("Contents[1] = %#v, want ToolInputPart c1 with assistant role", s.Contents[1])
	}
	tr, ok := s.Contents[2].(*llm.ToolOutputPart)
	if !ok || tr.ID != "c1" || tr.GetRole() != llm.RoleTool {
		t.Errorf("Contents[2] = %#v, want ToolOutputPart c1 with tool role", s.Contents[2])
	}
}

// TestCancelRunningTaskRecordsWhoStoppedIt pins the flag the agent reads to name
// the cause of a cut. cancelRunningTask is the only thing that sets it, so a
// cancel — and only a cancel — is what earns a step the right to say a person
// asked for this to stop. Ending the context is not enough: the session tearing
// down and a failed write to the adapter end it too, and neither is a decision
// anyone made.
func TestCancelRunningTaskRecordsWhoStoppedIt(t *testing.T) {
	// The reason rides the cancellation, so the assertion reads it off the cancel
	// rather than off a flag beside it. Testing cancelRunningTask directly keeps
	// the reason free of the event loop that would otherwise own the handle.
	var cause error
	s := &Session{}
	s.activeTask = &taskHandle{cancel: func(err error) { cause = err }}

	if !s.cancelRunningTask() {
		t.Fatal("cancelRunningTask should report that a running task was canceled")
	}
	if !errors.Is(cause, errCanceledByUser) {
		t.Errorf("canceling a running task must attach the reason, got %v", cause)
	}
}

// TestCancelRunningTaskWithoutATaskRecordsNothing is the other half of the same
// fact: no task, no cancellation, and therefore no reason attached to anything.
func TestCancelRunningTaskWithoutATaskRecordsNothing(t *testing.T) {
	s := &Session{}
	if s.cancelRunningTask() {
		t.Error("cancelRunningTask must report there was nothing to cancel")
	}
}

// TestCancelWithNoTaskRecordsNothing is the other half: there was no task to
// stop, so no step may be told a person stopped it.
func TestCancelWithNoTaskRecordsNothing(t *testing.T) {
	s, _, cleanup := newCancelTestSession(t, false)
	defer cleanup()

	if s.CancelTask() {
		t.Fatal("CancelTask should report false when no task is running")
	}
	if s.userCanceled.Load() {
		t.Error("a cancel with nothing running must record nothing")
	}
}

// TestBeginTaskClearsTheCanceledFlag pins that the flag is per-task. A cancel
// ended the last task; a task starting after it was never asked for, and
// inheriting the flag would have every later step call its own cut a cancel.
// TestBeginTaskClearsTheCanceledFlag is gone, and not because it stopped mattering.
//
// It pinned a real hazard: a flag set by one task's cancel had to be cleared
// before the next task started, and forgetting to was a task inheriting somebody
// else's stop. The flag is now the cause on a task's own context, and every task
// is handed a fresh one — so the hazard is not a mistake a reader can make,
// because there is no state left to forget to reset. A test that re-created the
// old setup would be testing a mechanism that no longer exists.

// TestCancelTask_SaysWhoStoppedIt reads the frame off the wire for the case the
// whole chain exists for: a person canceled while a tool was still running.
//
// It goes through a real Session rather than the agent alone, because the
// attestation is the session's to give. The agent sees a context end and cannot
// tell a person's cancel from a teardown; the session knows, and this is the one
// place that knows can be shown reaching the frame a person reads.
func TestCancelTask_SaysWhoStoppedIt(t *testing.T) {
	output := &syncOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	defer w.Close()

	release := make(chan struct{})
	provider := &toolThenBlockProvider{started: make(chan struct{})}
	agent := llm.NewAgent(llm.AgentConfig{
		Provider: provider,
		MaxSteps: 10,
		Tools: []llm.Tool{{
			Definition: llm.ToolDefinition{Name: "exec"},
			Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
				<-release // still running when the cancel lands
				return []llm.ContentPart{&llm.TextPart{Text: "done"}}, nil
			},
		}},
	})

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(agent, provider, 0),
			SessionConfig: SessionConfig{
				Input: r, Output: output, NoDelta: true,
			},
		},
		runState: runState{
			Contents:     make([]llm.ContentPart, 0),
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []llm.ContentPart, 1),
			cancelReqCh:  make(chan chan bool, 1),
		},
		sharedState: sharedState{
			sessionCtx:    ctx,
			sessionCancel: cancel,
			confirmChs:    make(map[string]chan bool),
		},
		runDoneCh: make(chan struct{}),
	}
	s.mcpService = newMCPService(nil)
	s.Start()
	defer close(release)

	if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("1", "hello")); err != nil {
		t.Fatalf("write UT: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagUserEnd, ""); err != nil {
		t.Fatalf("write UE: %v", err)
	}
	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("task never started")
	}

	if !s.CancelTask() {
		t.Fatal("CancelTask should report that a running task was canceled")
	}

	// The frame a person reads, and the sentence it carries.
	deadline := time.After(3 * time.Second)
	for {
		if strings.Contains(output.String(), "canceled by the user") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("no frame naming the cancel; output: %q", output.String())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// TestCancelTask_SuppressesTheFrameForAnAnsweredCall pins the invariant that
// keeps the screen and the history saying one thing: a call takes one frame, and
// a tool that finishes after the step has gone does not get to write a second.
//
// Without it a cancel produces two frames for one call — the settlement's and
// the tool's late one — and the screen ends up showing something the record never
// held. The record cannot take the second: a call already answered must not be
// answered twice, which is a shape no next request can be built from
// (invalidToolPair). So the frame is dropped instead, and what a person reads is
// what the model is sent.
//
// What that costs is stated rather than hidden: a person is told the call was
// stopped and is not shown the output it had printed. The notice says a file may
// still change, and that is the whole of the warning available here.
func TestCancelTask_SuppressesTheFrameForAnAnsweredCall(t *testing.T) {
	output := &syncOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	defer w.Close()

	const late = "LATE-REAL-RESULT"
	release := make(chan struct{})
	provider := &toolThenBlockProvider{started: make(chan struct{})}
	agent := llm.NewAgent(llm.AgentConfig{
		Provider: provider,
		MaxSteps: 10,
		Tools: []llm.Tool{{
			Definition: llm.ToolDefinition{Name: "exec"},
			Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
				<-release // still running when the cancel lands
				return []llm.ContentPart{&llm.TextPart{Text: late}}, nil
			},
		}},
	})

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(agent, provider, 0),
			SessionConfig: SessionConfig{
				Input: r, Output: output, NoDelta: true,
			},
		},
		runState: runState{
			Contents:     make([]llm.ContentPart, 0),
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []llm.ContentPart, 1),
			cancelReqCh:  make(chan chan bool, 1),
		},
		sharedState: sharedState{
			sessionCtx:    ctx,
			sessionCancel: cancel,
			confirmChs:    make(map[string]chan bool),
		},
		runDoneCh: make(chan struct{}),
	}
	s.mcpService = newMCPService(nil)
	s.Start()

	if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("1", "hello")); err != nil {
		t.Fatalf("write UT: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagUserEnd, ""); err != nil {
		t.Fatalf("write UE: %v", err)
	}
	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("task never started")
	}

	if !s.CancelTask() {
		t.Fatal("CancelTask should report that a running task was canceled")
	}

	waitFor := func(needle string, what string) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for !strings.Contains(output.String(), needle) {
			select {
			case <-deadline:
				t.Fatalf("%s never appeared on the wire; output: %q", what, output.String())
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	waitFor("canceled by the user", "the settlement")

	// The step is over. Let the tool finish anyway: it runs, it returns, and
	// none of it may put a second frame on the wire.
	close(release)
	time.Sleep(300 * time.Millisecond)

	if strings.Contains(output.String(), late) {
		t.Errorf("the late result reached the wire — a call the settlement already answered must not be answered twice; output: %q", output.String())
	}
	if n := strings.Count(output.String(), wire.TagUserF); n != 1 {
		t.Errorf("%s frames on the wire = %d, want exactly 1 (the settlement); output: %q", wire.TagUserF, n, output.String())
	}

	for _, p := range s.Contents {
		tr, ok := p.(*llm.ToolOutputPart)
		if !ok {
			continue
		}
		for _, o := range tr.Output {
			if tp, ok := o.(*llm.TextPart); ok && strings.Contains(tp.Text, late) {
				t.Error("the late result entered history — a call already answered must not be answered twice")
			}
		}
	}
	if len(s.Contents) != 3 {
		t.Errorf("Contents has %d parts, want 3 (prompt, tool_use, the settlement)", len(s.Contents))
	}
}
