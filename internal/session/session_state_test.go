package session

// Session lifecycle state tests — State transitions and the
// beginTask gate.
//
// The lifecycle is: Starting (construction; load + replay complete by
// definition) → Initializing (run() started, MCP init pending) → Ready
// (MCP init settled: done / canceled / aborted, or never configured) →
// Closed (run() returning; the terminal state, broadcast as the last frame).
// Loop/provider creation is lazy and NOT part of this state.

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/mcp"
)

// waitForReady polls s.State() until the session is ready or the deadline
// passes. Ready is the only state a caller waits for: it is the one that says
// prompts and commands will be accepted, which is what every test below needs
// before it can send anything. The state is a parameter in the general case and
// was one here until every caller turned out to want this one.
func waitForReady(t *testing.T, s *Session) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s.State() == StateReady {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("state = %v, want %v", s.State(), StateReady)
}

// countSessionFrames returns how many SM "session" frames carry state in
// the captured output.
func countSessionFrames(output *MockOutput, state string) int {
	count := 0
	for _, m := range output.Messages {
		if strings.Contains(m, `"type":"session"`) && strings.Contains(m, `"state":"`+state+`"`) {
			count++
		}
	}
	return count
}

// countSessionReadyFrames returns how many SM "session" frames with
// state "ready" appear in the captured output.
func countSessionReadyFrames(output *MockOutput) int {
	return countSessionFrames(output, "ready")
}

func TestSessionState_String(t *testing.T) {
	cases := []struct {
		state State
		want  string
	}{
		{StateStarting, "starting"},
		{StateInitializing, "initializing"},
		{StateReady, "ready"},
		{StateClosed, "closed"},
		{State(99), "State(99)"},
	}
	for _, c := range cases {
		if got := c.state.String(); got != c.want {
			t.Errorf("State(%d).String() = %q, want %q", int(c.state), got, c.want)
		}
	}
}

// A fresh session starts in StateStarting — session load + replay are
// synchronous and complete by construction (LoadOrNew).
func TestSessionState_NewSessionStartsStarting(t *testing.T) {
	s, _, err := LoadOrNew(Config{
		Input:  &nopInput{},
		Output: &nopOutput{},
	})
	if err != nil {
		t.Fatalf("LoadOrNew: %v", err)
	}
	if got := s.State(); got != StateStarting {
		t.Errorf("State() = %v, want starting", got)
	}
	if s.State() == StateReady {
		t.Error("State() = ready before Start(), want not ready")
	}
}

// A restored session starts in StateStarting for the same reason.
func TestSessionState_RestoreStartsStarting(t *testing.T) {
	s := buildSession(Config{
		Input:  &nopInput{},
		Output: &nopOutput{},
	}, &sessionData{})
	if got := s.State(); got != StateStarting {
		t.Errorf("State() = %v, want starting", got)
	}
	if s.State() == StateReady {
		t.Error("State() = ready before Start(), want not ready")
	}
}

// Without MCP configured, run() transitions straight to Ready.
func TestSessionState_StartWithoutMCPReady(t *testing.T) {
	output := &MockOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The input stays open: this session is alive and idle, not one that
	// ends on the first read (which would go straight on to the terminal
	// phase before the ready state could be observed).
	r, w := io.Pipe()

	s := &Session{
		sessionConfig: sessionConfig{
			// run() writes the startup broadcast, which reads the model service.
			modelService: newModelService(newModelManager(""), newRuntimeManager(""), loopDeps{}),
			Config: Config{
				Input:  r,
				Output: output,
			},
		},
		runState: runState{
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []chat.ContentPart, 1),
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
	waitForReady(t, s)
	if s.State() != StateReady {
		t.Error("State() = not ready after MCP-less Start(), want ready")
	}

	// The input ends, run() returns, and only then is the terminal frame
	// written — waiting for Done() also makes the (not thread-safe)
	// MockOutput safe to inspect.
	_ = w.Close()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("run() did not exit")
	}
	if got := countSessionReadyFrames(output); got != 1 {
		t.Errorf("session-ready frames = %d, want exactly 1", got)
	}
	if got := countSessionFrames(output, "closed"); got != 1 {
		t.Errorf("closed frames = %d, want exactly 1", got)
	}
}

// With MCP configured, run() stays Initializing until the init settles;
// the InitDone event transitions the session to Ready.
func TestSessionState_MCPInitDoneTransitionsToReady(t *testing.T) {
	output := &MockOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			modelService: &modelService{},
			Config: Config{
				Output: output,
			},
		},
		sharedState: sharedState{},
	}
	s.mcpService = newMCPService(&mcp.Initializer{})
	s.state.Store(int32(StateInitializing)) // simulate run() initial phase

	s.handleMCPEvent(&mcp.InitEvent{Type: mcp.InitDone})

	if got := s.State(); got != StateReady {
		t.Errorf("State() = %v after InitDone, want ready", got)
	}
	if got := countSessionReadyFrames(output); got != 1 {
		t.Errorf("session-ready frames = %d, want exactly 1", got)
	}
}

// User-canceled MCP init also settles the session to Ready.
func TestSessionState_MCPCanceledTransitionsToReady(t *testing.T) {
	output := &MockOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			modelService: &modelService{},
			Config: Config{
				Output: output,
			},
		},
		sharedState: sharedState{},
	}
	s.mcpService = newMCPService(&mcp.Initializer{})
	s.state.Store(int32(StateInitializing)) // simulate run() initial phase

	s.handleMCPEvent(&mcp.InitEvent{Type: mcp.InitCanceled})

	if got := s.State(); got != StateReady {
		t.Errorf("State() = %v after canceled, want ready", got)
	}
	if got := countSessionReadyFrames(output); got != 1 {
		t.Errorf("session-ready frames = %d, want exactly 1", got)
	}
}

// MarkAborted + syncState mirrors the run() channel-close branch:
// the events channel closed without a clean event — the session still
// settles to Ready so the user can proceed.
func TestSessionState_MarkAbortedTransitionsToReady(t *testing.T) {
	output := &MockOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			Config: Config{
				Output: output,
			},
		},
		sharedState: sharedState{},
	}
	s.mcpService = newMCPService(&mcp.Initializer{})
	s.state.Store(int32(StateInitializing)) // simulate run() initial phase

	s.mcpService.MarkAborted()
	s.syncState()

	if got := s.State(); got != StateReady {
		t.Errorf("State() = %v after MarkAborted, want ready", got)
	}
	if got := countSessionReadyFrames(output); got != 1 {
		t.Errorf("session-ready frames = %d, want exactly 1", got)
	}
}

// syncState is idempotent: events that don't settle MCP init leave the
// session in Initializing.
func TestSessionState_SyncStateIgnoresInProgressEvents(t *testing.T) {
	output := &MockOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			Config: Config{
				Output: output,
			},
		},
		sharedState: sharedState{},
	}
	s.mcpService = newMCPService(&mcp.Initializer{})
	s.state.Store(int32(StateInitializing)) // simulate run() initial phase

	s.syncState()

	if got := s.State(); got != StateInitializing {
		t.Errorf("State() = %v before init settles, want initializing", got)
	}
	if got := countSessionReadyFrames(output); got != 0 {
		t.Errorf("session-ready frames = %d before init settles, want 0", got)
	}
}

// The ready broadcast fires exactly once per session, no matter how many
// times the state is re-synced or re-set.
func TestSessionState_ReadyBroadcastExactlyOnce(t *testing.T) {
	output := &MockOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			Config: Config{
				Output: output,
			},
		},
		sharedState: sharedState{},
	}
	s.mcpService = newMCPService(&mcp.Initializer{})
	s.state.Store(int32(StateInitializing)) // simulate run() initial phase

	s.syncState()          // Initializing → Ready: broadcast #1
	s.syncState()          // idempotent — no second broadcast
	s.setState(StateReady) // no-op — phase unchanged

	if got := countSessionReadyFrames(output); got != 1 {
		t.Errorf("session-ready frames = %d, want exactly 1", got)
	}
	if s.State() != StateReady {
		t.Error("State() = not ready after ready broadcast, want ready")
	}
}

// beginTask gates on the lifecycle state, not on MCP internals.
func TestBeginTask_GatedOnSessionState(t *testing.T) {
	output := &MockOutput{}
	ms := newModelService(newModelManager(""), newRuntimeManager(""), loopDeps{})
	ms.publishRuntime(&chat.Loop{})
	ms.provider = &mockProviderStepFail{}

	sessionCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Session{
		sessionConfig: sessionConfig{
			modelService: ms,
			Config: Config{
				Output: output,
			},
		},
		sharedState: sharedState{sessionCtx: sessionCtx},
	}

	// StateStarting → rejected with state-mcp-not-ready (wire-stable code).
	_, err := s.beginTask("")
	var ce *cmdErr
	if !errors.As(err, &ce) || ce.Code != "state-mcp-not-ready" {
		t.Fatalf("beginTask() error = %v, want cmdErr state-mcp-not-ready", err)
	}

	// StateReady → accepted.
	s.state.Store(int32(StateReady))
	ctx, err := s.beginTask("")
	if err != nil {
		t.Fatalf("beginTask() after ready: %v", err)
	}
	if ctx == nil {
		t.Fatal("beginTask() returned nil context")
	}
	if s.activeTask == nil {
		t.Error("activeTask should be set after successful beginTask")
	}
}

// ============================================================================
// The terminal frame — StateClosed
// ============================================================================

// Exiting announces the terminal state exactly once, after everything else
// the session had to say: a client that treats "closed" as "the protocol is
// over" must not have output arrive behind it.
func TestSessionState_ClosedFrameIsLastAndSentOnce(t *testing.T) {
	output := &MockOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()

	s := &Session{
		sessionConfig: sessionConfig{
			// run() writes the startup broadcast, which reads the model service.
			modelService: newModelService(newModelManager(""), newRuntimeManager(""), loopDeps{}),
			Config: Config{
				Input:  r,
				Output: output,
			},
		},
		runState: runState{
			Contents:     make([]chat.ContentPart, 0),
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []chat.ContentPart, 1),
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

	// A task reports completion — the last thing the session writes before
	// it is asked to leave — then the input ends and run() returns.
	s.taskResultCh <- nil
	if err := w.Close(); err != nil {
		t.Fatalf("close input: %v", err)
	}
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("run() did not exit")
	}

	joined := strings.Join(output.Messages, "")
	if got := countSessionFrames(output, "closed"); got != 1 {
		t.Errorf("closed frames = %d, want exactly 1 in %q", got, joined)
	}
	if got := countSessionReadyFrames(output); got != 1 {
		t.Errorf("ready frames = %d, want exactly 1", got)
	}
	if s.State() != StateClosed {
		t.Errorf("State() = %v after run() returned, want closed", s.State())
	}
	closedAt := strings.LastIndex(joined, `"state":"closed"`)
	if closedAt < 0 {
		t.Fatalf("no closed frame in %q", joined)
	}
	if taskAt := strings.LastIndex(joined, `"type":"task"`); taskAt > closedAt {
		t.Errorf("task output follows the closed frame:\n%s", joined)
	}
}

// The terminal frame does not depend on having been ready: a session that
// ends while MCP init is still in flight still announces that it is over.
// That is what lets an adapter wait for a frame instead of inferring the end
// from its own EOF — the ready frame it was waiting for is not coming.
func TestSessionState_ClosedFrameWithoutEverBeingReady(t *testing.T) {
	output := &MockOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			Config: Config{Output: output},
		},
		sharedState: sharedState{},
	}
	s.mcpService = newMCPService(&mcp.Initializer{})
	s.state.Store(int32(StateInitializing)) // init never settled

	s.setState(StateClosed) // what run()'s defer does on the way out

	if got := countSessionFrames(output, "closed"); got != 1 {
		t.Errorf("closed frames = %d, want exactly 1", got)
	}
	if got := countSessionReadyFrames(output); got != 0 {
		t.Errorf("ready frames = %d, want 0 (init never settled)", got)
	}
	if s.State() != StateClosed {
		t.Errorf("State() = %v, want closed", s.State())
	}

	// A closed session accepts nothing — the existing "must be ready" gate
	// refuses new work without a check of its own.
	if _, err := s.beginTask(""); err == nil {
		t.Error("beginTask() accepted work after the session closed")
	}
}
