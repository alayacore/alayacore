package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
)

// midTaskProvider drives a task that grows past the threshold on its first
// step, then summarizes when asked:
//   - a normal step asks for a tool (so the loop continues) and reports a
//     context size over the threshold;
//   - the summarize request (its history carries the summarize prompt) answers
//     with a summary;
//   - the step after compaction (its history carries the trailing "Continue")
//     answers with the plain final text.
type midTaskProvider struct {
	mu             sync.Mutex
	summarizeCount int
	requests       [][]chat.ContentPart
}

func (m *midTaskProvider) StreamMessages(_ context.Context, history []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	hasSummarize, hasContinue := false, false
	for _, p := range history {
		tp, ok := p.(*chat.TextPart)
		if !ok {
			continue
		}
		// "Continue" is the resume task and nothing else: the compacted
		// history's opening user message is the summary request, so matching this
		// word matches the resume.
		switch tp.Text {
		case summarizePrompt:
			hasSummarize = true
		case "Continue":
			hasContinue = true
		}
	}
	m.mu.Lock()
	if hasSummarize {
		m.summarizeCount++
	}
	cp := make([]chat.ContentPart, len(history))
	copy(cp, history)
	m.requests = append(m.requests, cp)
	m.mu.Unlock()

	var events []chat.StreamEvent
	switch {
	case hasSummarize:
		events = []chat.StreamEvent{
			chat.TextDeltaEvent{Delta: "SUMMARY OF EARLIER WORK", Key: "block:0"},
			chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 100, OutputTokens: 5}},
		}
	case hasContinue:
		events = []chat.StreamEvent{
			chat.TextDeltaEvent{Delta: "done", Key: "block:0"},
			chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 20, OutputTokens: 5}},
		}
	default:
		events = []chat.StreamEvent{
			chat.TextDeltaEvent{Delta: "working", Key: "block:0"},
			chat.ToolInputStartEvent{ID: "c1", Name: "t", Key: "block:1"},
			chat.ToolInputDeltaEvent{ID: "c1", Delta: `{}`, Key: "block:1"},
			chat.ToolInputCompleteEvent{ID: "c1", Key: "block:1"},
			chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 100, OutputTokens: 5}, StopReason: "tool_use"},
		}
	}
	return chat.Events(events...), nil
}

func (m *midTaskProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func (m *midTaskProvider) summarizeCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.summarizeCount
}

func (m *midTaskProvider) lastRequest() []chat.ContentPart {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.requests) == 0 {
		return nil
	}
	return m.requests[len(m.requests)-1]
}

// compactFailProvider asks for a tool on its first normal step (pushing the
// context over the threshold), answers every summarize request with nothing (so
// summarization fails after its one retry), then finishes on the next normal
// step.
type compactFailProvider struct {
	mu             sync.Mutex
	normalCalls    int
	summarizeCount int
}

func (m *compactFailProvider) StreamMessages(_ context.Context, history []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	hasSummarize := false
	for _, p := range history {
		if tp, ok := p.(*chat.TextPart); ok && tp.Text == summarizePrompt {
			hasSummarize = true
		}
	}
	m.mu.Lock()
	if hasSummarize {
		m.summarizeCount++
	} else {
		m.normalCalls++
	}
	n := m.normalCalls
	m.mu.Unlock()

	var events []chat.StreamEvent
	switch {
	case hasSummarize:
		// No text, no tool call: summarizeContents retries once, then rejects this.
		events = []chat.StreamEvent{
			chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 100, OutputTokens: 0}},
		}
	case n == 1:
		events = []chat.StreamEvent{
			chat.TextDeltaEvent{Delta: "working", Key: "block:0"},
			chat.ToolInputStartEvent{ID: "c1", Name: "t", Key: "block:1"},
			chat.ToolInputDeltaEvent{ID: "c1", Delta: `{}`, Key: "block:1"},
			chat.ToolInputCompleteEvent{ID: "c1", Key: "block:1"},
			chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 100, OutputTokens: 5}, StopReason: "tool_use"},
		}
	default:
		events = []chat.StreamEvent{
			chat.TextDeltaEvent{Delta: "recovered", Key: "block:0"},
			chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 20, OutputTokens: 5}},
		}
	}
	return chat.Events(events...), nil
}

func (m *compactFailProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func (m *compactFailProvider) summarizeCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.summarizeCount
}

// normalRequestCount counts the requests that were not summarize requests. A
// task that fails to compact ends before its next normal step, so this stays at
// 1 mid-task and 0 at the task start.
func (m *compactFailProvider) normalRequestCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.normalCalls
}

// TestAutoSummarizeMidTaskFailureEndsTheTurn: a failed mid-task summarization
// ends the task. Carrying on would send the oversized request the user's
// --auto-summarize threshold exists to prevent, so the step after the failed
// compaction is never issued — and the uncompressed history survives intact, so
// :continue resumes from it rather than from a truncated one.
func TestAutoSummarizeMidTaskFailureEndsTheTurn(t *testing.T) {
	provider := &compactFailProvider{}
	output := &syncOutput{}
	loop := chat.NewLoop(chat.LoopConfig{
		Provider: provider,
		Tools: []chat.Tool{{
			Definition: chat.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
			Execute:    func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) { return nil, nil },
		}},
		MaxSteps: 10,
	})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 100), // 65% = 65
			Config:       Config{NoDelta: true, AutoSummarize: 65, Output: output, SessionFile: filepath.Join(t.TempDir(), "s.alaya")},
		},
		sharedState: sharedState{
			steeringReqCh: make(chan steeringReq),
			ContextTokens: 10,
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 20),
		},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}

	// runOneTask has its own 5s deadline and calls t.Fatal from the test
	// goroutine, so a hang here fails the test rather than blocking forever.
	runOneTask(t, session, []chat.ContentPart{&chat.TextPart{Text: "do it"}})

	if got := provider.summarizeCalls(); got != 2 {
		t.Fatalf("summarizeCalls = %d, want 2 (the attempt and its retry)", got)
	}
	if got := provider.normalRequestCount(); got != 1 {
		t.Fatalf("normalCalls = %d, want 1 (the task ends instead of sending the next step)", got)
	}
	if containsText(session.Contents, "recovered") {
		t.Fatalf("the step after the failed compaction was issued: %v", texts(session.Contents))
	}
	if !containsText(session.Contents, "working") {
		t.Fatalf("failed compaction should leave the uncompressed history: %v", texts(session.Contents))
	}

	// The error value follows Go's error-string convention, but the adapter is
	// shown the same sentence the task-start paths write.
	errFrames := systemMsgFrames(t, output.String(), string(protocol.MsgTypeError))
	if len(errFrames) != 1 {
		t.Fatalf("error frames = %d, want one for the failed compaction", len(errFrames))
	}
	if !strings.Contains(string(errFrames[0]), `"text":"Auto-summarization failed: summarization produced no text"`) {
		t.Errorf("error frame = %s, want the Auto-summarization sentence", errFrames[0])
	}
}

// TestAutoSummarizationErrorValueIsLowercase pins the error-value side of the
// split: the value is lowercase and keeps the underlying failure unwrap-able,
// while the display sentence is built separately.
func TestAutoSummarizationErrorValueIsLowercase(t *testing.T) {
	inner := errors.New("provider failed")
	err := &autoSummarizationError{err: inner}

	if got, want := err.Error(), "auto-summarization failed: provider failed"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if !errors.Is(err, inner) {
		t.Error("autoSummarizationError does not unwrap to the underlying failure")
	}
	if got, want := autoSummarizationFailed(inner), "Auto-summarization failed: provider failed"; got != want {
		t.Errorf("autoSummarizationFailed() = %q, want %q", got, want)
	}
}

// TestAutoSummarizeTaskStartFailureSkipsTheTurn: the same rule at the task
// start. The compaction runs before the user's parts are appended, so a failure
// ends the task with the prompt never sent and the history untouched.
func TestAutoSummarizeTaskStartFailureSkipsTheTurn(t *testing.T) {
	provider := &compactFailProvider{}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 10})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 100),
			Config:       Config{NoDelta: true, AutoSummarize: 65, Output: io.Discard},
		},
		sharedState: sharedState{ContextTokens: 70, steeringReqCh: make(chan steeringReq)}, // over the 65% threshold
		runState:    runState{taskEventCh: make(chan taskEvent, 20)},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}

	runOneTask(t, session, []chat.ContentPart{&chat.TextPart{Text: "do it"}})

	if got := provider.summarizeCalls(); got != 2 {
		t.Fatalf("summarizeCalls = %d, want 2 (the attempt and its retry)", got)
	}
	if got := provider.normalRequestCount(); got != 0 {
		t.Fatalf("normalCalls = %d, want 0 (the prompt must not be sent after a failed compaction)", got)
	}
	if containsText(session.Contents, "do it") {
		t.Fatalf("the user's prompt was appended despite the failed compaction: %v", texts(session.Contents))
	}
	if !containsText(session.Contents, "hi") {
		t.Fatalf("the history should be preserved: %v", texts(session.Contents))
	}
}

// TestAutoSummarizeTaskStartFailureSkipsContinue covers the same rule on the
// :continue entry point, whose copy of it is its own branch: a retried task runs
// the task-start summarize first, and its failure has to end the task there too.
func TestAutoSummarizeTaskStartFailureSkipsContinue(t *testing.T) {
	provider := &compactFailProvider{}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 10})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 100),
			Config:       Config{NoDelta: true, AutoSummarize: 65, Output: io.Discard},
		},
		sharedState: sharedState{ContextTokens: 70, steeringReqCh: make(chan steeringReq)}, // over the 65% threshold
		runState: runState{
			taskEventCh:  make(chan taskEvent, 20),
			taskResultCh: make(chan taskResult, 1),
		},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.TextPart{Text: "partial", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
	}

	go session.runTaskContinue(context.Background())
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-session.taskEventCh:
			session.handleTaskEvent(ev)
		case result := <-session.taskResultCh:
			session.drainAndHandleDone(t, result)
			if got := provider.summarizeCalls(); got != 2 {
				t.Fatalf("summarizeCalls = %d, want 2 (the attempt and its retry)", got)
			}
			if got := provider.normalRequestCount(); got != 0 {
				t.Fatalf("normalRequestCount = %d, want 0 (the task must not proceed)", got)
			}
			// The task ended before runTaskContinue's own step, so the
			// "Continue" it appends for an assistant tail was never added.
			if containsText(session.Contents, "Continue") {
				t.Fatalf("the task proceeded past the failed compaction: %v", texts(session.Contents))
			}
			if !containsText(session.Contents, "partial") {
				t.Fatalf("the history should be preserved: %v", texts(session.Contents))
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for the :continue task")
		}
	}
}

func texts(parts []chat.ContentPart) []string {
	var out []string
	for _, p := range parts {
		if tp, ok := p.(*chat.TextPart); ok {
			out = append(out, string(tp.Role)+":"+tp.Text)
		}
	}
	return out
}

// TestAutoSummarizeRunsAtContinueStart pins that :continue — a task like any
// other — runs the task-start auto-summarize, not only the mid-task one. Before
// that check, a retried task whose history was already over the threshold would
// send its first request uncompressed.
func TestAutoSummarizeRunsAtContinueStart(t *testing.T) {
	provider := &midTaskProvider{}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 10})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 100),
			Config:       Config{NoDelta: true, AutoSummarize: 65, Output: io.Discard},
		},
		sharedState: sharedState{ContextTokens: 70, steeringReqCh: make(chan steeringReq)}, // over the 65% threshold
		runState:    runState{taskEventCh: make(chan taskEvent, 20), taskResultCh: make(chan taskResult, 1)},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.TextPart{Text: "partial", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
	}

	serveSteering(t, session)
	go session.runTaskContinue(context.Background())
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-session.taskEventCh:
			session.handleTaskEvent(ev)
		case result := <-session.taskResultCh:
			session.drainAndHandleDone(t, result)
			if got := provider.summarizeCalls(); got != 1 {
				t.Fatalf("summarizeCalls = %d, want 1 (task-start summarize on :continue)", got)
			}
			if !containsText(session.Contents, "SUMMARY OF EARLIER WORK") {
				t.Fatalf("final contents missing the summary: %v", texts(session.Contents))
			}
			if !containsText(session.Contents, "done") {
				t.Fatalf("final contents missing the resumed answer: %v", texts(session.Contents))
			}
			return
		case <-deadline:
			t.Fatal("timed out waiting for :continue task")
		}
	}
}

// TestAutoSummarizeCompactsMidTask is the whole point of the feature: a single
// long task whose context crosses the threshold must summarize part-way through
// — not only at the start of a task — and then keep running on the summary.
func TestAutoSummarizeCompactsMidTask(t *testing.T) {
	provider := &midTaskProvider{}
	output := &syncOutput{}
	loop := chat.NewLoop(chat.LoopConfig{
		Provider: provider,
		Tools: []chat.Tool{{
			Definition: chat.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
			Execute:    func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) { return nil, nil },
		}},
		MaxSteps: 10,
	})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 100),
			// SessionFile set so the pre-summarize backup actually runs: it is
			// the path that reads the context size from the task goroutine, and
			// this test is where a race on that read would surface (-race).
			// Output captures the frames so the test can check the trailing
			// "Continue" is echoed to the adapter.
			Config: Config{NoDelta: true, AutoSummarize: 65, Output: output,
				SessionFile: filepath.Join(t.TempDir(), "s.alaya")},
		},
		sharedState: sharedState{
			steeringReqCh: make(chan steeringReq),
			ContextTokens: 10, // below threshold: the task-start check stays quiet
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 20),
		},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}

	runOneTask(t, session, []chat.ContentPart{&chat.TextPart{Text: "do it"}})

	if got := provider.summarizeCalls(); got != 1 {
		t.Fatalf("summarizeCalls = %d, want 1 (mid-task compaction did not fire)", got)
	}
	if !containsText(session.Contents, "SUMMARY OF EARLIER WORK") {
		t.Fatalf("final contents missing the summary: %v", texts(session.Contents))
	}
	if !containsText(session.Contents, "done") {
		t.Fatalf("final contents missing the resumed answer: %v", texts(session.Contents))
	}
	if containsText(session.Contents, "working") {
		t.Fatalf("pre-compaction content survived into the final history: %v", texts(session.Contents))
	}

	// The request after compaction must end on a user message. Anthropic rejects
	// a request ending on an assistant message outright (prefill, 400 on its
	// current models), and where one is still accepted it reads as "keep writing
	// this message" rather than as a task to resume.
	tail := provider.lastRequest()
	if len(tail) == 0 || tail[len(tail)-1].GetRole() != chat.RoleUser {
		t.Fatalf("post-compaction request ends on %v, want a user message", tail)
	}

	// The trailing "Continue" is part of the session's Contents, so the adapter
	// must have been shown it too — otherwise it would appear only after a
	// session reload, and the reloaded conversation would differ from the live
	// one.
	if !strings.Contains(output.String(), "Continue") {
		t.Fatalf("trailing Continue was not echoed to the adapter; output:\n%s", output.String())
	}

	// The summarize prompt is the one part the loop builds that no record
	// holds: the callers discard it, and the summary replaces the history it was
	// appended to. So it is not echoed as a user message — an ID the adapter was
	// shown but Contents does not hold is one :fork cannot resolve.
	firstLine, _, _ := strings.Cut(summarizePrompt, "\n")
	if strings.Contains(output.String(), firstLine) {
		t.Fatalf("the summarize prompt was echoed as a user message; output:\n%s", output.String())
	}
}

// TestAutoSummarizeMidTaskSkippedBelowThreshold guards the other side: when the
// step's context stays under the threshold, no mid-task summarize happens.
func TestAutoSummarizeMidTaskSkippedBelowThreshold(t *testing.T) {
	provider := &midTaskProvider{}
	loop := chat.NewLoop(chat.LoopConfig{
		Provider: provider,
		Tools: []chat.Tool{{
			Definition: chat.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
			Execute:    func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) { return nil, nil },
		}},
		MaxSteps: 10,
	})
	session := &Session{
		sessionConfig: sessionConfig{
			// 65% of 10000 = 6500, far above the mock's ~105 tokens: the task
			// runs to its end without a compaction.
			modelService: testModelService(loop, nil, 10000),
			Config:       Config{NoDelta: true, AutoSummarize: 65},
		},
		sharedState: sharedState{
			steeringReqCh: make(chan steeringReq),
			ContextTokens: 10,
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 20),
		},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}

	runOneTask(t, session, []chat.ContentPart{&chat.TextPart{Text: "do it"}})

	if got := provider.summarizeCalls(); got != 0 {
		t.Fatalf("summarizeCalls = %d, want 0 (context never crossed the threshold)", got)
	}
	if !containsText(session.Contents, "working") {
		t.Fatalf("uncompacted content missing: %v", texts(session.Contents))
	}
}
