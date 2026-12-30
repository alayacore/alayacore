package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

type stepResponse struct {
	text      string
	toolCalls []chat.ToolInputPart
	failErr   error
}

type mockProviderStepFail struct {
	responses []stepResponse
	callCount int
}

func (m *mockProviderStepFail) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	if m.callCount >= len(m.responses) {
		return nil, errors.New("mock: unexpected call beyond configured responses")
	}
	resp := m.responses[m.callCount]
	m.callCount++
	if resp.failErr != nil {
		return nil, resp.failErr
	}
	// A stub provider states only what the wire carried. chat.Loop assembles
	// the step's record from these events, so a fake cannot describe the task
	// in terms the events do not support.
	events := make([]chat.StreamEvent, 0, len(resp.toolCalls)*3+2)
	if resp.text != "" {
		events = append(events,
			chat.TextDeltaEvent{Delta: resp.text, Key: "block:0"},
			chat.TextCompleteEvent{Key: "block:0"},
		)
	}
	for i, tc := range resp.toolCalls {
		key := fmt.Sprintf("block:%d", i+1) // 0 is the text block
		events = append(events,
			chat.ToolInputStartEvent{ID: tc.ID, Name: tc.Name, Key: key},
			chat.ToolInputDeltaEvent{ID: tc.ID, Delta: string(tc.Input), Key: key},
			chat.ToolInputCompleteEvent{ID: tc.ID, Key: key},
		)
	}
	events = append(events, chat.StepCompleteEvent{
		Usage: chat.Usage{InputTokens: 10, OutputTokens: 20},
	})
	return chat.Events(events...), nil
}

func (m *mockProviderStepFail) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func TestRunTaskPreservesPartialResultsOnError(t *testing.T) {
	provider := &mockProviderStepFail{
		responses: []stepResponse{
			{text: "Step 1.", toolCalls: []chat.ToolInputPart{{ID: "c1", Name: "t", Input: []byte(`{}`)}}},
			{text: "Step 2.", toolCalls: []chat.ToolInputPart{{ID: "c2", Name: "t", Input: []byte(`{}`)}}},
			{failErr: errors.New("provider fail on step 3")},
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
			modelService: testModelService(loop, nil, 0),
			Config:       Config{NoDelta: true},
		},
		sharedState: sharedState{
			histCounter:  200,
			outputBroken: atomic.Bool{},
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 20),
		},
	}
	// runTaskNormal sends results to taskResultCh — read it.
	session.taskResultCh = make(chan taskResult, 1)
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.TextPart{Text: "hello", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
	}
	serveSteering(t, session)

	session.runTaskNormal(context.Background(), []chat.ContentPart{
		&chat.TextPart{Text: "do it"},
	})
	result := <-session.taskResultCh

	assistantCount := 0
	toolCallCount := 0
	for _, p := range result.contents {
		if _, ok := p.(*chat.ToolInputPart); ok {
			toolCallCount++
		}
		if p.GetRole() == chat.RoleAssistant {
			assistantCount++
		}
	}
	if assistantCount < 3 {
		t.Fatalf("expected >=3 assistant parts (prev + 2 steps), got %d", assistantCount)
	}
	if toolCallCount != 2 {
		t.Fatalf("expected 2 tool calls, got %d", toolCallCount)
	}
}

func TestDoAutoSummarizePreservesContentsOnError(t *testing.T) {
	// Summarization failed immediately (no successful step).
	provider := &mockProviderStepFail{
		responses: []stepResponse{
			{failErr: errors.New("provider failed on summarization")},
		},
	}
	loop := chat.NewLoop(chat.LoopConfig{
		Provider: provider,
		MaxSteps: 1,
	})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 0),
			Config:       Config{NoDelta: true},
		},
		sharedState: sharedState{
			histCounter:  300,
			outputBroken: atomic.Bool{},
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 20),
		},
	}
	contents := []chat.ContentPart{
		&chat.TextPart{Text: "existing content", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}
	result, err := session.doAutoSummarize(context.Background(), contents)
	if err == nil {
		t.Fatal("doAutoSummarize returned nil error on a failed summarization")
	}

	if len(result) == 0 {
		t.Fatal("doAutoSummarize returned empty on error")
	}
	if tp, ok := result[0].(*chat.TextPart); !ok || tp.Text != "existing content" {
		t.Errorf("expected original content preserved, got %v", result[0])
	}
}

func TestDoAutoSummarizeBuildSummaryFails(t *testing.T) {
	// The summarize calls a tool and then ends with an empty step, so it writes
	// no text. The retry is a fresh request — it does not carry the failed
	// attempt — and is scripted empty too, so summarizeContents fails.
	provider := &mockProviderStepFail{
		responses: []stepResponse{
			{toolCalls: []chat.ToolInputPart{{ID: "s1", Name: "t", Input: []byte(`{}`)}}},
			{}, // empty step — no text, no tool calls
			{}, // the retry, empty too
		},
	}
	loop := chat.NewLoop(chat.LoopConfig{
		Provider: provider,
		Tools: []chat.Tool{{
			Definition: chat.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
			Execute:    func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) { return nil, nil },
		}},
		MaxSteps: 5,
	})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 0),
			Config:       Config{NoDelta: true},
		},
		sharedState: sharedState{
			histCounter:  400,
			outputBroken: atomic.Bool{},
		},
		runState: runState{
			taskEventCh: make(chan taskEvent, 20),
		},
	}
	contents := []chat.ContentPart{
		&chat.TextPart{Text: "original", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}
	result, err := session.doAutoSummarize(context.Background(), contents)
	if err == nil {
		t.Fatal("doAutoSummarize returned nil error when the summary produced no text")
	}

	// summarizeContents failed (no text) — original history preserved.
	if len(result) != 1 {
		t.Fatalf("expected 1 part (original history), got %d", len(result))
	}
	if tp, ok := result[0].(*chat.TextPart); !ok || tp.Text != "original" {
		t.Errorf("expected original content preserved, got %v", result[0])
	}
}

func TestDeltaWriterHandleToolOutputDelta(t *testing.T) {
	var buf bytes.Buffer
	dw := &deltaWriter{s: &Session{
		sessionConfig: sessionConfig{
			Config: Config{Output: &buf},
		},
		sharedState: sharedState{outputBroken: atomic.Bool{}},
	}}

	if err := dw.handleToolOutputDelta("call_1", " 99%", 42); err != nil {
		t.Fatalf("handleToolOutputDelta: %v", err)
	}

	// Verify the emitted frame is a Uf frame with the expected payload.
	tag, value, err := wire.Decode(buf.Bytes())
	if err != nil {
		t.Fatalf("decode the emitted frame: %v", err)
	}
	if tag != wire.TagUserFDelta {
		t.Fatalf("tag = %q, want %q", tag, wire.TagUserFDelta)
	}

	var od protocol.ToolOutputDeltaData
	if err := json.Unmarshal([]byte(value), &od); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if od.ID != "42" {
		t.Errorf("historyID = %q, want %q", od.ID, "42")
	}
	if od.CallID != "call_1" || od.Text != " 99%" {
		t.Errorf("payload = %+v, want call-id=call_1 text=\" 99%%\"", od)
	}
}

// panicProvider streams a reasoning block and an answer, then panics mid-flight
// — the shape of a bug in a provider's parser or in chat.Loop's own dispatch.
type panicProvider struct{}

func (panicProvider) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	i := 0
	return chat.StreamFunc(func() (chat.StreamEvent, error) {
		i++
		switch i {
		case 1:
			return chat.ReasoningDeltaEvent{Delta: "a thought", Key: "reasoning"}, nil
		case 2:
			return chat.TextDeltaEvent{Delta: "half an answ", Key: "text"}, nil
		}
		panic("provider parser exploded")
	}), nil
}

func (panicProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// The content a user watched stream in must survive a panic all the way to the
// session's history, not just to chat.Loop's return value. chat.Loop converts the
// panic into the step's error (see TestStreamSalvagesContentOnPanic); this covers
// the other half — that the failed step's parts still travel out through the task
// result, which is what handleTaskDone assigns to Contents and writes to the
// session file.
func TestRunTaskKeepsStreamedContentOnPanic(t *testing.T) {
	loop := chat.NewLoop(chat.LoopConfig{Provider: panicProvider{}, MaxSteps: 3})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 0),
			Config:       Config{NoDelta: true},
		},
		sharedState: sharedState{histCounter: 100},
		runState:    runState{taskEventCh: make(chan taskEvent, 20)},
	}
	session.taskResultCh = make(chan taskResult, 1)
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}

	serveSteering(t, session)

	session.runTaskNormal(context.Background(), []chat.ContentPart{
		&chat.TextPart{Text: "do it", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	})

	var got []string
	for _, p := range (<-session.taskResultCh).contents {
		switch v := p.(type) {
		case *chat.ReasoningPart:
			got = append(got, "reasoning:"+v.Text)
		case *chat.TextPart:
			if p.GetRole() == chat.RoleAssistant {
				got = append(got, "text:"+v.Text)
			}
		}
	}
	want := "reasoning:a thought,text:half an answ"
	if joined := strings.Join(got, ","); joined != want {
		t.Errorf("history after the panic = [%s], want [%s]", joined, want)
	}
}

// cutStreamProvider answers the first request by streaming part of an answer and
// then losing the connection, and answers the continuation — the request whose
// history carries the boundary's "Continue" — in full. It is the shape a session
// sees when a provider goes away mid-answer, and ending the task there would put
// nothing but "unexpected EOF" on screen.
type cutStreamProvider struct {
	calls    int
	requests [][]chat.ContentPart
}

func (p *cutStreamProvider) StreamMessages(_ context.Context, history []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	p.calls++
	p.requests = append(p.requests, append([]chat.ContentPart(nil), history...))
	continued := false
	for _, part := range history {
		if tp, ok := part.(*chat.TextPart); ok && tp.Text == "Continue" {
			continued = true
		}
	}
	if !continued {
		// The first request: the answer is cut after partial text, which is what
		// leaves the history ending on the assistant's own message.
		i := 0
		return chat.StreamFunc(func() (chat.StreamEvent, error) {
			i++
			if i == 1 {
				return chat.TextDeltaEvent{Delta: "half an answer", Key: "block:0"}, nil
			}
			return nil, io.ErrUnexpectedEOF
		}), nil
	}
	// The resumed one: the boundary has made the request well-formed and the
	// model finishes.
	return chat.Events(
		chat.TextDeltaEvent{Delta: "the rest", Key: "block:0"},
		chat.TextCompleteEvent{Key: "block:0"},
		chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 10, OutputTokens: 5}},
	), nil
}

func (p *cutStreamProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// partialToolCutProvider streams a tool call and then loses the connection while
// its arguments are still arriving — the shape that leaves a tool window open on
// the adapter's screen with nothing behind it. The next call answers in text.
//
// Nothing of the cut step is recorded (the call never completed, so it cannot
// become a part), which is why the continuation is the same request: there is no
// assistant part for a "Continue" to follow.
type partialToolCutProvider struct {
	calls int
}

func (p *partialToolCutProvider) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	p.calls++
	cut := p.calls == 1
	if cut {
		i := 0
		return chat.StreamFunc(func() (chat.StreamEvent, error) {
			i++
			switch i {
			case 1:
				return chat.ToolInputStartEvent{ID: "call_1", Name: "edit", Key: "block:0", Position: 1}, nil
			case 2:
				return chat.ToolInputDeltaEvent{ID: "call_1", Delta: `{"path":"/tmp/x","old`, Key: "block:0"}, nil
			}
			return nil, io.ErrUnexpectedEOF
		}), nil
	}
	return chat.Events(
		chat.TextDeltaEvent{Delta: "carried on", Key: "block:0"},
		chat.TextCompleteEvent{Key: "block:0"},
		chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 10, OutputTokens: 5}},
	), nil
}

func (p *partialToolCutProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// A step cut while a tool call was still streaming leaves a window on the
// adapter's screen that no result can ever answer. The step settles it on the way
// out — before the retry notice explains the wait, so what the user reads above
// that notice is a finished window, not a spinner that may still be running.
func TestRunTaskSettlesAHalfStreamedToolCall(t *testing.T) {
	provider := &partialToolCutProvider{}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 10})
	out := &syncOutput{}
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 0),
			Config:       Config{NoDelta: true, Output: out},
		},
		sharedState: sharedState{histCounter: 500, outputBroken: atomic.Bool{}},
		runState:    runState{taskEventCh: make(chan taskEvent, 20)},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}

	runOneTask(t, session, []chat.ContentPart{&chat.TextPart{Text: "do it"}})

	if provider.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (the cut step, then its continuation)", provider.calls)
	}

	// The two frames a user watching the screen needs, in order: the window's
	// settlement, then the notice that explains the wait.
	var order []string
	var settled *protocol.ToolOutputData
	r := strings.NewReader(out.String())
	for {
		tag, value, err := wiretest.NextFrame(r)
		if err != nil {
			break
		}
		switch tag {
		case wire.TagUserF:
			var d protocol.ToolOutputData
			if json.Unmarshal([]byte(value), &d) == nil && d.CallID == "call_1" {
				order = append(order, "settled "+d.CallID)
				if settled == nil {
					settled = &d
				}
			}
		case wire.TagSystemMsg:
			env, err := protocol.ParseSystemMsg(value)
			if err == nil && env.Type == string(protocol.MsgTypeNotice) {
				order = append(order, "notice")
			}
		}
	}
	if got := strings.Join(order, ", "); got != "settled call_1, notice" {
		t.Fatalf("frames = %q, want the settlement before the notice, once each", got)
	}
	// The settlement frame answers the window the AF start opened, and it answers
	// it with an error: a window settled as a success would show ✓.
	if !settled.IsError {
		t.Error("the settlement frame is not marked as an error; the window would not show ✗")
	}
	var text string
	for _, item := range settled.Output {
		text += item.Text
	}
	if !strings.Contains(text, "tool call did not complete") {
		t.Errorf("settlement text = %q, want it to say the call did not complete", text)
	}
	// The half-streamed call cannot be replayed, so it is not in the history the
	// continuation was built from.
	for _, p := range session.Contents {
		if tc, ok := p.(*chat.ToolInputPart); ok {
			t.Errorf("history holds tool call %q, want none: its arguments never finished", tc.ID)
		}
	}
}

// smTexts returns the text of every SM frame of one type in captured output, in
// write order.
func smTexts(t *testing.T, out, msgType string) []string {
	t.Helper()
	var texts []string
	r := strings.NewReader(out)
	for {
		tag, value, err := wiretest.NextFrame(r)
		if err != nil {
			return texts
		}
		if tag != wire.TagSystemMsg {
			continue
		}
		env, err := protocol.ParseSystemMsg(value)
		if err != nil || env.Type != msgType {
			continue
		}
		var m struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(env.Data, &m) != nil {
			continue
		}
		texts = append(texts, m.Text)
	}
}

// A cut stream mid-task is resumed without the user: the salvage stays in
// history, the step boundary appends the same "Continue" :continue would — with a
// history ID, echoed like any part added at a boundary — and the task finishes
// instead of failing. This is the session half of a resume (onBeforeSend, the
// Prepare Loop.Run is handed), and the half that makes the continuation a
// well-formed request rather than prefill.
func TestRunTaskResumesACutStream(t *testing.T) {
	provider := &cutStreamProvider{}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 10})
	out := &syncOutput{}
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 0),
			Config:       Config{NoDelta: true, Output: out},
		},
		sharedState: sharedState{histCounter: 500, outputBroken: atomic.Bool{}},
		runState:    runState{taskEventCh: make(chan taskEvent, 20)},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}

	runOneTask(t, session, []chat.ContentPart{&chat.TextPart{Text: "do it"}})

	if provider.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 (the cut step, then its continuation)", provider.calls)
	}
	got := make([]string, 0, len(session.Contents))
	var continueID uint64
	for _, p := range session.Contents {
		tp, ok := p.(*chat.TextPart)
		if !ok {
			continue
		}
		got = append(got, string(p.GetRole())+":"+tp.Text)
		if tp.Text == "Continue" {
			continueID = p.GetHistoryID()
		}
	}
	want := "user:hi,user:do it,assistant:half an answer,user:Continue,assistant:the rest"
	if joined := strings.Join(got, ","); joined != want {
		t.Fatalf("contents after the resume = %s, want %s", joined, want)
	}
	if countText(session.Contents, "half an answer") != 1 {
		t.Errorf("the partial answer appears %d times, want 1 (a resume keeps it, it does not re-send it)",
			countText(session.Contents, "half an answer"))
	}
	// The Continue part is a part like any other: numbered, and echoed under the
	// ID the adapter holds a window for.
	if continueID == 0 {
		t.Fatal("the Continue part was never numbered")
	}
	var echoed bool
	for _, id := range echoedUserIDs(t, out.String()) {
		if id == wireID(continueID) {
			echoed = true
		}
	}
	if !echoed {
		t.Errorf("the adapter was never shown the Continue part (id %d)", continueID)
	}

	// Announced before the wait, because words the user did not type have to be
	// explained where they appear; and no failure, because the task landed.
	notices := smTexts(t, out.String(), string(protocol.MsgTypeNotice))
	var announced bool
	for _, n := range notices {
		if strings.HasPrefix(n, "provider stream was cut off — retrying in ") {
			announced = true
		}
	}
	if !announced {
		t.Errorf("notices = %v, want one announcing the resume", notices)
	}
	if errs := smTexts(t, out.String(), string(protocol.MsgTypeError)); len(errs) != 0 {
		t.Errorf("errors = %v, want none: the continuation finished the task", errs)
	}
}
