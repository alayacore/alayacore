package session

// Tests for content publishing (contentsEvent — the whole conversation, at every
// point the history is well formed):
//
//   - TestStepPublishDeltas               — run() accumulates Contents from
//     per-step deltas; user prompt is published at task start; the final
//     replacement converges.
//   - TestRunTaskSummarize_NoTransientPollution — summarization internals
//     (prompt/response) must not leak into Contents; only the final
//     [Continue, summary] replacement appears.
//   - TestDoAutoSummarizePublishesReplacement — mid-task auto-summarize
//     publishes a replacement event (success only), then the task
//     continues publishing the user prompt and step deltas.
//   - TestSaveDuringStreaming_EndToEnd   — :save while a task is mid-run
//     (run under -race) persists the completed steps and nothing more;
//     the task-completion auto-save then contains everything.

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// containsText reports whether any TextPart in parts contains s.
func containsText(parts []chat.ContentPart, s string) bool {
	for _, p := range parts {
		if tp, ok := p.(*chat.TextPart); ok && strings.Contains(tp.Text, s) {
			return true
		}
	}
	return false
}

func TestStepPublishDeltas(t *testing.T) {
	provider := &mockProviderStepFail{
		responses: []stepResponse{
			{text: "Step 1.", toolCalls: []chat.ToolInputPart{{ID: "c1", Name: "t", Input: []byte(`{}`)}}},
			{text: "Step 2."},
		},
	}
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
			modelService: testModelService(loop, nil, 1000),
			Config:       Config{NoDelta: true},
		},
		sharedState: sharedState{
			histCounter: 200,
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 20),
		},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.TextPart{Text: "hello", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
	}

	serveAsk(t, session)
	go session.runTaskNormal(context.Background(), []chat.ContentPart{
		&chat.TextPart{Text: "do it"},
	})

	deadline := time.After(5 * time.Second)
	// What each publish must already hold, by the time it lands. Every one is a
	// superset of the last: a publish is the whole conversation, never the step's
	// new parts, so the prompt published at task start is still in the one that
	// carries step 2.
	want := [][]string{
		{"do it"},
		{"do it", "Step 1."},
		{"do it", "Step 1.", "Step 2."},
	}
	published := 0
	for {
		select {
		case ev := <-session.taskEventCh:
			session.handleTaskEvent(ev)
			if e, ok := ev.(contentsEvent); ok {
				if published >= len(want) {
					t.Fatalf("unexpected contentsEvent #%d", published+1)
				}
				for _, token := range want[published] {
					if !containsText(e.Contents, token) {
						t.Fatalf("contentsEvent #%d lacks %q: %v", published+1, token, e.Contents)
					}
				}
				if !containsText(session.Contents, want[published][0]) {
					t.Fatalf("Contents missing %q after contentsEvent #%d: %v",
						want[published][0], published+1, session.Contents)
				}
				published++
			}
			if _, ok := ev.(taskResultEvent); ok {
				// The result is the task's last event, so it arrives after every
				// check above has run: the final replacement has been applied and
				// there is no pending work left to drain. The order is the order
				// the sends went out in.
				if published != len(want) {
					t.Fatalf("contentsEvents = %d, want %d (the prompt and one per step)", published, len(want))
				}
				for _, token := range []string{"hi", "hello", "do it", "Step 1.", "Step 2."} {
					if !containsText(session.Contents, token) {
						t.Fatalf("final Contents missing %q: %v", token, session.Contents)
					}
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for task events/result")
		}
	}
}

func TestRunTaskSummarize_NoTransientPollution(t *testing.T) {
	provider := &mockProviderStepFail{
		responses: []stepResponse{
			{text: "Summary of the conversation."},
		},
	}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 10})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 1000),
			Config:       Config{NoDelta: true},
		},
		sharedState: sharedState{
			histCounter: 200,
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 20),
		},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.TextPart{Text: "hello", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
	}

	go session.runTaskSummarize(context.Background())

	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-session.taskEventCh:
			session.handleTaskEvent(ev)
			// Summarization is a replacement operation: its internals
			// (prompt part, response deltas) must never touch Contents. A
			// summarize publishes nothing at all until its result lands, so
			// any contentsEvent here is a leak.
			if e, ok := ev.(contentsEvent); ok {
				t.Fatalf("summarize published contentsEvent: %v", e.Contents)
			}
			if _, ok := ev.(taskResultEvent); ok {
				// The result is what legitimately replaces Contents, so it is
				// checked before the rule below rather than after: the summary's
				// internals must not touch Contents, and then the result does.
				if len(session.Contents) != 2 {
					t.Fatalf("final Contents = %v, want [summary request, summary]", session.Contents)
				}
				// The summary is an assistant message, so the compacted history
				// opens on the user message it answers: the summary request.
				if tp, ok := session.Contents[0].(*chat.TextPart); !ok ||
					tp.Text != "Summarize the conversation so far." || tp.Role != chat.RoleUser {
					t.Fatalf("final[0] = %#v, want the user summary request", session.Contents[0])
				}
				if tp, ok := session.Contents[1].(*chat.TextPart); !ok || !strings.Contains(tp.Text, "Summary") {
					t.Fatalf("final[1] = %#v, want summary text", session.Contents[1])
				}
				return
			}
			// Everything ahead of the result may not touch Contents: the summary's
			// prompt, its deltas and any replacement are its internals.
			if len(session.Contents) != 2 ||
				!containsText(session.Contents, "hi") || !containsText(session.Contents, "hello") {
				t.Fatalf("Contents mutated during summarize: %v", session.Contents)
			}
		case <-deadline:
			t.Fatal("timed out waiting for summarize task")
		}
	}
}

func TestDoAutoSummarizePublishesReplacement(t *testing.T) {
	provider := &mockProviderStepFail{
		responses: []stepResponse{
			{text: "Summary of the conversation."}, // auto-summarize (before user parts)
			{text: "Final answer."},                // the actual prompt
		},
	}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 10})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 1000),
			Config:       Config{NoDelta: true, AutoSummarize: 100},
		},
		sharedState: sharedState{
			histCounter:   200,
			ContextTokens: 1000,
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 20),
		},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.TextPart{Text: "hello", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
	}

	serveAsk(t, session)
	go session.runTaskNormal(context.Background(), []chat.ContentPart{
		&chat.TextPart{Text: "do it"},
	})

	// Expected event order from the task goroutine:
	//   contextTokensEvent (summarize — publishes nothing)
	//   contentsEvent   ([summary request, summary])
	//   contentsEvent   (user "do it", on the compacted history)
	//   contentsEvent   (final answer)
	//   contextTokensEvent (the final step's count)
	//   taskResultEvent (last)
	deadline := time.After(5 * time.Second)
	phase := 0
	for {
		select {
		case ev := <-session.taskEventCh:
			session.handleTaskEvent(ev)
			switch e := ev.(type) {
			case contentsEvent:
				switch phase {
				case 0: // the compaction's replacement
					phase = 1
					if len(session.Contents) != 2 ||
						!containsText(session.Contents, "Summarize the conversation so far.") || !containsText(session.Contents, "Summary") {
						t.Fatalf("Contents after replacement = %v, want [summary request, summary]", session.Contents)
					}
				case 1: // the prompt, appended to the compacted history
					phase = 2
					if !containsText(e.Contents, "do it") {
						t.Fatalf("contentsEvent = %#v, want the user \"do it\"", e.Contents)
					}
					if !containsText(session.Contents, "do it") {
						t.Fatalf("user prompt missing after the publish: %v", session.Contents)
					}
				case 2: // the final answer
					if !containsText(e.Contents, "Final answer.") {
						t.Fatalf("contentsEvent = %#v, want the final answer", e.Contents)
					}
					phase = 3
				default:
					t.Fatalf("contentsEvent at unexpected phase %d", phase)
				}
			case contextTokensEvent:
				// The summarize's step and the final step's. Neither carries
				// content; the summarize's is the only one that publishes
				// nothing at all.
				if phase != 0 && phase != 3 {
					t.Fatalf("contextTokensEvent at unexpected phase %d", phase)
				}
			}
			if _, ok := ev.(taskResultEvent); ok {
				for _, want := range []string{"Summarize the conversation so far.", "Summary", "do it", "Final answer."} {
					if !containsText(session.Contents, want) {
						t.Fatalf("final Contents missing %q: %v", want, session.Contents)
					}
				}
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for auto-summarize task")
		}
	}
}

// stepBlockingProvider yields step 1 (text + tool call), then blocks on
// release before yielding step 2.
type stepBlockingProvider struct {
	release   chan struct{}
	callCount int
}

func (m *stepBlockingProvider) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	m.callCount++
	if m.callCount == 1 {
		return chat.Events(chat.TextDeltaEvent{Delta: "Step 1.", Key: "block:0"}, chat.TextCompleteEvent{Key: "block:0"}, chat.ToolInputStartEvent{ID: "c1", Name: "t", Key: "block:1"}, chat.ToolInputDeltaEvent{ID: "c1", Delta: `{}`, Key: "block:1"}, chat.ToolInputCompleteEvent{ID: "c1", Key: "block:1"}, chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 10, OutputTokens: 10}}), nil
	}
	<-m.release
	return chat.Events(chat.TextDeltaEvent{Delta: "Step 2.", Key: "block:0"}, chat.TextCompleteEvent{Key: "block:0"}, chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 10, OutputTokens: 10}}), nil
}

func (m *stepBlockingProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func TestSaveDuringStreaming_EndToEnd(t *testing.T) {
	output := &syncOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	defer w.Close()

	savePath := filepath.Join(t.TempDir(), "session.alaya")

	provider := &stepBlockingProvider{release: make(chan struct{})}
	loop := chat.NewLoop(chat.LoopConfig{
		Provider: provider,
		Tools: []chat.Tool{{
			Definition: chat.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
			Execute:    func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) { return nil, nil },
		}},
		MaxSteps: 10,
	})

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, provider, 0),
			Config: Config{
				Input:       r,
				Output:      output,
				NoDelta:     true,
				SessionFile: savePath,
			},
		},
		runState: runState{
			Contents:    make([]chat.ContentPart, 0),
			taskEventCh: make(chan taskEvent, 64),
		},
		sharedState: sharedState{
			sessionCtx:    ctx,
			sessionCancel: cancel,
			confirmChs:    make(map[string]chan bool),
			askCh:         make(chan ask),
		},
		runDoneCh: make(chan struct{}),
	}
	s.mcpService = newMCPService(nil)
	s.Start()

	// Deliver a prompt (what plainio/terseio do).
	if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("1", "hello")); err != nil {
		t.Fatalf("write UT: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagUserEnd, ""); err != nil {
		t.Fatalf("write UE: %v", err)
	}

	// Wait for the step 2 start marker: run() writes the current-step=2
	// task frame AFTER storing step 1's conversation (the contentsEvent that
	// precedes the step's contextTokensEvent, which is what broadcasts the step
	// counter) and BEFORE the provider blocks in step 2. So once this frame
	// appears, a :save is guaranteed to include step 1 and exclude step 2.
	waitFor(t, func() bool { return strings.Contains(output.String(), `"current-step":2`) }, "step 1 published (step 2 start marker)")

	// :save mid-task → the file must contain the user prompt and step 1,
	// but NOT step 2 (the task is still running and blocked).
	cmd, err := json.Marshal(protocol.CmdMsg{CommandID: "s1", Name: "save", Args: savePath})
	if err != nil {
		t.Fatalf("marshal save cmd: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagCommandIn, string(cmd)); err != nil {
		t.Fatalf("write CI save: %v", err)
	}
	waitFor(t, func() bool { return fileContains(savePath, "Step 1.") }, "save written with step 1")
	if fileContains(savePath, "Step 2.") {
		t.Fatal("save contained step 2 before it was produced")
	}
	if !fileContains(savePath, "hello") {
		t.Fatal("save missing user prompt")
	}

	// Release step 2 → the task completes → auto-save contains everything.
	close(provider.release)
	waitFor(t, func() bool { return fileContains(savePath, "Step 2.") }, "auto-save with step 2")

	_ = w.Close()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after task completion")
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if cond() {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func fileContains(path, s string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return strings.Contains(string(b), s)
}
