package agent

// Tests for steering: a prompt that arrives while a task is running is spliced
// into that task at its next step boundary, instead of being refused.
//
// What these pin, in the order the design depends on them:
//
//   - TestSteeringInjectedAtStepBoundary      — the splice lands after the tool
//     result, the words reach Contents exactly once and the history ID the
//     adapter was shown resolves there (no dangling ID).
//   - TestSteeringSplicedPartIsAUserMessage   — the spliced part is a user part
//     at the instant the request carrying it is built (an empty role fails the
//     whole API request), so the role is set at the splice, before the send.
//   - TestSteeringEchoedBeforeTheAnswerItSteered — the words are echoed before
//     the answer they steered: windows render in frame order, so a late echo
//     would show the prompt under the reasoning it caused.
//   - TestSteeringPublishedBeforeItsStepFinishes — the words reach Contents at
//     the splice, not at the step's finish, so a :save/:fork mid-step sees what
//     the transcript already shows.
//   - TestSteeringLeftoverDeliveredAsNextPrompt — a task that ends without a
//     next step still delivers the words: they become the next prompt.
//   - TestSteeringSplicedStaysWhenTurnFails   — a batch that reached a step is
//     in the conversation: a later failure leaves it in Contents, with the ID
//     the adapter was shown resolving there.
//   - TestSteeringSplicedAtFirstStepThenStepFails — the put-back's base is the
//     history the step was sent on, not fullContents: a first-step splice that
//     then fails keeps the history instead of being replaced by the words.
//   - TestSteeringQueuedDuringFailingRequestIsDropped — the words that never
//     reached a step are the ones a failed task drops.
//   - TestPostFailureSteeringSurvivesTheDrain  — and only those: a prompt typed
//     after the failure is queued while the failed task unwinds, and becomes the
//     next task instead of going with the one that dropped it.
//   - TestSteeringNotTakenBySummarizeCall     — a summarize call (an internal
//     helper of a task) must not drain the queue.
//   - TestSteeringSpliceIsOnceOnly            — a spliced batch is numbered and
//     echoed once, and later steps re-publish nothing.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// steeringStep is one scripted provider call: the text it streams, the tool
// call it makes, a gate the *request* waits on before the stream is returned
// (the shape of a request in flight), and an optional pre-stream failure.
type steeringStep struct {
	text     string
	toolCall *llm.ToolInputPart
	preWait  <-chan struct{}
	failErr  error
}

// steeringProvider is a scripted provider that records the history every call
// was sent on, so a test can assert on what the model actually saw.
//
// It records two views of each call, and the difference matters: calls holds the
// history slice (whose elements are the live part pointers, so a field some
// later step mutates reads back at its new value), while rolesAtSend captures
// each part's role at the instant the call was issued — the moment a real
// provider serializes its wire messages. A role stamped after the request had
// gone would be invisible in calls alone.
type steeringProvider struct {
	mu    sync.Mutex
	steps []steeringStep
	calls [][]llm.ContentPart
	roles [][]llm.MessageRole
}

func (p *steeringProvider) StreamMessages(ctx context.Context, history []llm.ContentPart, _ []llm.ToolDefinition, _, _ string) (iter.Seq2[llm.StreamEvent, error], error) {
	p.mu.Lock()
	i := len(p.calls)
	if i >= len(p.steps) {
		p.mu.Unlock()
		return nil, fmt.Errorf("steeringProvider: unexpected call %d", i+1)
	}
	step := p.steps[i]
	cp := make([]llm.ContentPart, len(history))
	copy(cp, history)
	p.calls = append(p.calls, cp)
	roles := make([]llm.MessageRole, len(history))
	for j, part := range history {
		roles[j] = part.GetRole()
	}
	p.roles = append(p.roles, roles)
	p.mu.Unlock()

	// A request in flight: the call is recorded (so a test can see what it was
	// sent on), then the "transport" blocks. A request issued on a canceled
	// context never reaches the provider — this is what a real transport does,
	// and the canceled-step tests depend on it.
	if step.preWait != nil {
		<-step.preWait
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if step.failErr != nil {
		return nil, step.failErr
	}
	return func(yield func(llm.StreamEvent, error) bool) {
		if step.text != "" {
			if !yield(llm.TextDeltaEvent{Delta: step.text, Key: "block:0"}, nil) {
				return
			}
			if !yield(llm.TextCompleteEvent{Key: "block:0"}, nil) {
				return
			}
		}
		if step.toolCall != nil {
			if !yield(llm.ToolInputStartEvent{ID: step.toolCall.ID, Name: step.toolCall.Name, Key: "block:1"}, nil) {
				return
			}
			if !yield(llm.ToolInputDeltaEvent{ID: step.toolCall.ID, Delta: string(step.toolCall.Input), Key: "block:1"}, nil) {
				return
			}
			if !yield(llm.ToolInputCompleteEvent{ID: step.toolCall.ID, Key: "block:1"}, nil) {
				return
			}
		}
		yield(llm.StepCompleteEvent{Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}, nil)
	}, nil
}

func (p *steeringProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// request returns the history the n-th provider call (0-based) was sent on.
//
// Its elements are the live part pointers, so a field a later step mutates reads
// back at its new value rather than the value it was sent with. That is why the
// role assertion reads rolesAtSend: a role stamped after the request had gone
// would be hidden here.
func (p *steeringProvider) request(n int) []llm.ContentPart {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[n]
}

// rolesAtSend returns each part's role as it was when the n-th call (0-based)
// was issued — the moment a real provider serializes its wire messages, and the
// only moment a role stamped late can be told apart from one stamped in time.
func (p *steeringProvider) rolesAtSend(n int) []llm.MessageRole {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.roles[n]
}

func (p *steeringProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

// steeringSession builds a session that is already Ready with an initialized
// agent, so a promoted leftover really starts its next task through beginTask —
// exactly as it does under run().
func steeringSession(t *testing.T, output *syncOutput, provider llm.Provider, tools []llm.Tool, contents []llm.ContentPart) *Session {
	t.Helper()

	agent := llm.NewAgent(llm.AgentConfig{Provider: provider, Tools: tools, MaxSteps: 10})
	sessionCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(agent, provider, 0),
			SessionConfig: SessionConfig{
				Output:   output,
				NoDelta:  true,
				MaxSteps: 10,
			},
		},
		sharedState: sharedState{
			sessionCtx:    sessionCtx,
			sessionCancel: cancel,
			histCounter:   200,
			outputBroken:  atomic.Bool{},
		},
		runState: runState{
			Contents:     contents,
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []llm.ContentPart, 1),
			cancelReqCh:  make(chan chan bool, 1),
		},
	}
	s.state.Store(int32(SessionReady))
	return s
}

// driveRun plays run()'s event loop for a test: it applies task events, commits
// each finished task through handleTaskDone, and keeps going while that commit
// started another task (the leftover-steering promotion). It returns once
// nothing is in flight.
func driveRun(t *testing.T, s *Session) {
	t.Helper()
	for {
		select {
		case ev := <-s.taskEventCh:
			s.handleTaskEvent(ev)
		case contents := <-s.taskResultCh:
			s.handleTaskDone(contents)
			if s.activeTask == nil {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("driveRun timed out waiting for task events")
		}
	}
}

// echoedUserIDs returns, in order, the history IDs of the UT frames written to
// the adapter — the IDs a client would hold windows for.
func echoedUserIDs(t *testing.T, out string) []string {
	t.Helper()
	var ids []string
	r := strings.NewReader(out)
	for {
		tag, value, err := wiretest.NextFrame(r)
		if err != nil {
			return ids
		}
		if tag != wire.TagUserX {
			continue
		}
		var d protocol.ContentData
		if json.Unmarshal([]byte(value), &d) != nil {
			continue
		}
		if d.ID != "" {
			ids = append(ids, d.ID)
		}
	}
}

// countText returns how many TextParts in parts carry exactly the given text.
func countText(parts []llm.ContentPart, want string) int {
	n := 0
	for _, p := range parts {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == want {
			n++
		}
	}
	return n
}

// cancelNow cancels through the session's own entry point and fails the test if
// the cancel itself fails: every steering test's arrangement starts with a cancel
// that must succeed, and what the test is about is what happened to the queue.
func cancelNow(t *testing.T, s *Session, fate steeringOnCancel) {
	t.Helper()
	name := "dropQueuedSteering"
	if fate == keepQueuedSteering {
		name = "keepQueuedSteering"
	}
	if _, err := s.cancelTask(fate); err != nil {
		t.Fatalf("cancelTask(%s) = %v, want success", name, err)
	}
}

// queuedParts is how many parts the queue holds — a peek, for a test that must
// assert the queue survived something. takeSteering would answer the same
// question by draining it, which is the opposite of what such a test needs.
func queuedParts(s *Session) int {
	s.steeringMu.Lock()
	defer s.steeringMu.Unlock()
	return len(s.steering)
}

// indexOfSteering returns the index of the steering text in parts, or -1.
func indexOfSteering(parts []llm.ContentPart) int {
	for i, p := range parts {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == steeringText {
			return i
		}
	}
	return -1
}

func indexOfToolOutput(parts []llm.ContentPart) int {
	for i, p := range parts {
		if _, ok := p.(*llm.ToolOutputPart); ok {
			return i
		}
	}
	return -1
}

// summary renders parts compactly for failure messages: the pointers a %v prints
// say nothing about what was actually in the history.
func summary(parts []llm.ContentPart) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, p := range parts {
		if i > 0 {
			b.WriteString(", ")
		}
		switch v := p.(type) {
		case *llm.TextPart:
			fmt.Fprintf(&b, "%s(%q)", v.Role, v.Text)
		case *llm.ToolInputPart:
			fmt.Fprintf(&b, "tool_use(%s)", v.Name)
		case *llm.ToolOutputPart:
			fmt.Fprintf(&b, "tool_result(%s)", v.ID)
		default:
			b.WriteString("?")
		}
	}
	b.WriteByte(']')
	return b.String()
}

const steeringText = "actually, use Y instead"

// The answer the model gives in the step the words are spliced into. Distinct
// so the frame-order test can point at it.
const steeringAnswer = "the answer that came after the words"

// The splice lands after the tool result the model just asked for, reaches the
// model in the next step's request, and enters Contents exactly once — with the
// history ID the adapter was shown, so a :fork on that ID resolves.
func TestSteeringInjectedAtStepBoundary(t *testing.T) {
	output := &syncOutput{}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Let me check.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "Done, using Y."},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}

	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})

	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})

	// The tool is running: this is the window a steering prompt arrives in.
	<-toolStarted
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(releaseTool)

	driveRun(t, s)

	// The next step's request must carry the words, after the tool result the
	// model asked for — never between a call and its answer.
	req := provider.request(1)
	if got := indexOfSteering(req); got < 0 {
		t.Fatalf("steering never reached the model; step 2 request = %s", summary(req))
	} else if tool := indexOfToolOutput(req); got != tool+1 {
		t.Fatalf("steering at %d, tool result at %d: the words must come straight after the result", got, tool)
	}

	// Contents: once, after the tool result, before the answer to it.
	inContents := 0
	for _, p := range s.Contents {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == steeringText {
			inContents++
		}
	}
	if inContents != 1 {
		t.Fatalf("steering appears %d times in Contents, want exactly 1: %s", inContents, summary(s.Contents))
	}
	idxSteer, idxTool := indexOfSteering(s.Contents), indexOfToolOutput(s.Contents)
	if idxTool < 0 || idxSteer != idxTool+1 {
		t.Fatalf("Contents order wrong: steering at %d, tool result at %d", idxSteer, idxTool)
	}
	if next := s.Contents[idxSteer+1]; next.GetRole() != llm.RoleAssistant {
		t.Fatalf("part after the steering = %v, want the assistant's answer", next)
	}

	// The ID the adapter was shown is the ID Contents holds: the whole reason
	// the echo and the Contents entry can never disagree.
	ids := echoedUserIDs(t, output.String())
	if len(ids) != 2 { // the prompt, then the steering
		t.Fatalf("echoed user IDs = %v, want [prompt, steering]", ids)
	}
	steerID := s.Contents[idxSteer].GetHistoryID()
	if want := fmt.Sprintf("%d", steerID); ids[1] != want {
		t.Fatalf("adapter was shown ID %q for the steering, Contents holds %d", ids[1], steerID)
	}
}

// The words must reach Contents the moment they are echoed — at the splice —
// and not when the step that carries them finishes. The transcript shows them
// from the splice, so a :save or :fork during that step must see them too; and
// they must be published exactly once, which is why the step's delta no longer
// carries them.
//
// The task is run with nothing draining its event channel, so the sequence it
// left behind can be read back afterwards — no concurrency, and the ordering is
// the property under test.
func TestSteeringPublishedBeforeItsStepFinishes(t *testing.T) {
	output := &syncOutput{}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Let me check.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: steeringAnswer},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}
	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})

	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})
	<-toolStarted
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(releaseTool)

	// The events the task left queued, in order.
	var seq []string
	drain := func() {
		for {
			select {
			case ev := <-s.taskEventCh:
				switch e := ev.(type) {
				case promptPartsEvent:
					if countText(e.Parts, steeringText) > 0 {
						seq = append(seq, "published")
					}
				case stepFinishEvent:
					if countText(e.NewParts, steeringText) > 0 {
						seq = append(seq, "in-a-step-delta")
					} else {
						seq = append(seq, "step-finished")
					}
				}
			default:
				return
			}
		}
	}
	contents := <-s.taskResultCh
	drain()
	s.handleTaskDone(contents)
	drain()

	first, last := -1, -1
	for i, x := range seq {
		switch x {
		case "published":
			if first >= 0 {
				t.Fatalf("the words were published twice: %v", seq)
			}
			first = i
		case "in-a-step-delta":
			t.Fatalf("the words arrived through a step's delta as well as at the splice: %v", seq)
		case "step-finished":
			last = i
		}
	}
	if first < 0 {
		t.Fatalf("the words were never published to Contents: %v", seq)
	}
	if first > last {
		t.Fatalf("the words were published after the step that carries them finished: %v", seq)
	}
	if n := countText(s.Contents, steeringText); n != 1 {
		t.Fatalf("steering appears %d times in Contents, want exactly 1: %s", n, summary(s.Contents))
	}
}

// The part a splice adds must be a well-formed user message by the time the
// request is built. The providers group the history by role and write that role
// onto each wire message (llm.GroupByRole → openAIConvertContents), so a part
// whose role is still the empty string goes out as an empty-role message and a
// real API rejects the whole request — the 422 "unknown variant" error that
// names a message index rather than the steering that caused it.
//
// The role is therefore given at the splice (onBeforeSend), before the request
// is built — the same place the part is numbered and echoed. This test reads the
// roles captured at send time; request(n) holds the same part pointers, so a
// role stamped after the request would be hidden there.
func TestSteeringSplicedPartIsAUserMessage(t *testing.T) {
	output := &syncOutput{}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Let me check.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "Done."},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}
	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})

	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})
	<-toolStarted
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(releaseTool)

	driveRun(t, s)

	roles := provider.rolesAtSend(1)
	idx := indexOfSteering(provider.request(1))
	if idx < 0 {
		t.Fatalf("steering never reached the model: %s", summary(provider.request(1)))
	}
	if got := roles[idx]; got != llm.RoleUser {
		t.Errorf("the spliced part went out with role %q, want %q — a real provider rejects an empty role", got, llm.RoleUser)
	}
	// One roleless part fails the entire request, so none may be roleless.
	for i, role := range roles {
		if role == "" {
			t.Errorf("request part %d went out with an empty role: %v", i, roles)
		}
	}
}

// The words must be echoed to the adapter BEFORE the answer they steered, never
// after it. The adapter draws windows in the order their frames arrive, so an
// echo that waited for the step's finish would put the prompt *under* the
// reasoning it caused — the transcript claiming the model answered words it had
// not yet been given. This pins the frame order itself, which no Contents-order
// assertion can: Contents receives the part through the step's delta whether the
// echo was early or late.
func TestSteeringEchoedBeforeTheAnswerItSteered(t *testing.T) {
	output := &syncOutput{}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Let me check.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: steeringAnswer},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}
	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})

	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})
	<-toolStarted
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(releaseTool)

	driveRun(t, s)

	out := output.String()
	ut := frameIndexContaining(t, out, wire.TagUserX, steeringText)
	at := frameIndexContaining(t, out, wire.TagAssistantX, steeringAnswer)
	if ut < 0 || at < 0 {
		t.Fatalf("steering UT frame at %d, answer AT frame at %d — both must be present:\n%q", ut, at, out)
	}
	if ut > at {
		t.Fatalf("the steering was echoed at frame %d, after the answer it steered at frame %d — the adapter draws windows in frame order, so the prompt lands under the answer it caused", ut, at)
	}
}

// frameIndexContaining returns the ordinal (0-based, over every frame in out) of
// the first frame with the given tag whose value contains want, or -1.
func frameIndexContaining(t *testing.T, out, tag, want string) int {
	t.Helper()
	r := strings.NewReader(out)
	for i := 0; ; i++ {
		gotTag, value, err := wiretest.NextFrame(r)
		if err != nil {
			return -1
		}
		if gotTag == tag && strings.Contains(value, want) {
			return i
		}
	}
}

// A task that ends without another step (the model answered without calling a
// tool) still delivers the words: they become the next prompt.
func TestSteeringLeftoverDeliveredAsNextPrompt(t *testing.T) {
	output := &syncOutput{}
	stepOneMayFinish := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "First answer.", preWait: stepOneMayFinish},
		{text: "Second answer."},
	}}
	s := steeringSession(t, output, provider, nil, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})

	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})

	// Wait until step 1 is past its OnBeforeSend (the stream is in flight), so
	// the words cannot be spliced into step 1 — they can only be leftover.
	waitFor(t, func() bool { return provider.callCount() == 1 }, "step 1 to start")
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(stepOneMayFinish)

	driveRun(t, s)

	// The first task had no tool call, so it ended before a boundary existed;
	// the words must have become the next prompt rather than being dropped.
	if n := provider.callCount(); n != 2 {
		t.Fatalf("provider calls = %d, want 2 (the task, then the promoted prompt)", n)
	}
	req := provider.request(1)
	if idx := indexOfSteering(req); idx < 0 {
		t.Fatalf("the promoted prompt did not carry the words: %s", summary(req))
	} else if idx != len(req)-1 {
		t.Fatalf("the words are not the trailing user message: %s", summary(req))
	}

	count := 0
	for _, p := range s.Contents {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == steeringText {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("steering appears %d times in Contents, want exactly 1: %s", count, summary(s.Contents))
	}
}

// A batch a step already spliced was sent to the model and echoed to the
// adapter, so it is part of the conversation, and a failure afterwards cannot
// take it back: the words stay in Contents and the ID the adapter was shown
// resolves there. The drop rule covers only what is still queued (see
// TestSteeringQueuedDuringFailingRequestIsDropped); nothing is reported dropped
// here, because nothing was.
func TestSteeringSplicedStaysWhenTurnFails(t *testing.T) {
	output := &syncOutput{}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Let me check.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{failErr: errors.New("provider stream failed: 429 rate limited")},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}

	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})
	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})

	// Hold the tool open so the words are queued before step 2's boundary —
	// otherwise this tests the never-spliced case below.
	<-toolStarted
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(releaseTool)

	driveRun(t, s)

	// The words did reach the step that then failed: that is what makes this a
	// test of the discard rather than of "never got there".
	if indexOfSteering(provider.request(1)) < 0 {
		t.Fatalf("steering was not spliced into the step that then failed: %s", summary(provider.request(1)))
	}
	// Kept: in Contents (the whole history, with the words appended — not
	// replaced by them), echoed exactly once, and the ID the adapter was shown
	// resolves there.
	if countText(s.Contents, "earlier") != 1 || countText(s.Contents, "do it") != 1 {
		t.Fatalf("the failed task lost its history: %s", summary(s.Contents))
	}
	if last, ok := s.Contents[len(s.Contents)-1].(*llm.TextPart); !ok || last.Text != steeringText {
		t.Fatalf("the words must be the trailing part of Contents: %s", summary(s.Contents))
	}
	idx := indexOfSteering(s.Contents)
	if idx < 0 {
		t.Fatalf("a batch the model was already sent is missing from Contents: %s", summary(s.Contents))
	}
	steerID := s.Contents[idx].GetHistoryID()
	seen := 0
	for _, id := range echoedUserIDs(t, output.String()) {
		if id == fmt.Sprintf("%d", steerID) {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("the steering (ID %d) was echoed %d times, want exactly 1", steerID, seen)
	}
	if n := provider.callCount(); n != 2 {
		t.Fatalf("provider calls = %d, want 2 — the failure must not re-send it", n)
	}
	if parts := s.takeSteering(); len(parts) != 0 {
		t.Fatalf("the queue holds %d parts after a failed task, want none", len(parts))
	}
	// Nothing was left in the queue, so nothing was dropped, so nothing is
	// announced as dropped.
	if strings.Contains(output.String(), "steering dropped") {
		t.Errorf("a batch that was spliced was reported dropped: %q", output.String())
	}
}

// The words can be spliced into the FIRST step — reachable when a prompt is
// typed while the task-start auto-summarize runs and is still queued when the
// step's request is built — and that step can then fail. The history and the
// prompt must survive with the words appended: the base they are added to is the
// history the step was sent on, never fullContents, which is empty when no step
// has finished.
func TestSteeringSplicedAtFirstStepThenStepFails(t *testing.T) {
	output := &syncOutput{}
	provider := &steeringProvider{steps: []steeringStep{
		{failErr: errors.New("provider stream failed: 400")},
	}}
	s := steeringSession(t, output, provider, nil, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})
	driveRun(t, s)

	want := []string{"earlier", "do it", steeringText}
	if len(s.Contents) != len(want) {
		t.Fatalf("Contents = %s, want the history plus the words", summary(s.Contents))
	}
	for i, w := range want {
		if tp, ok := s.Contents[i].(*llm.TextPart); !ok || tp.Text != w {
			t.Fatalf("Contents[%d] = %v, want %q: %s", i, s.Contents[i], w, summary(s.Contents))
		}
	}
}

// The same put-back, at a boundary that also compacted. The base is the history
// the step was *sent* on — the compacted form, which is what the boundary
// captured — so the pre-compaction history must not come back. (The step that
// fails is the one the compaction was performed for, which is why this is a
// failure *after* a successful summarize.)
func TestSteeringSplicedAtCompactionBoundaryThenStepFails(t *testing.T) {
	output := &syncOutput{}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Step 1.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "Summary of the conversation."}, // the compaction's summarize call
		{failErr: errors.New("provider stream failed: 400")},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}
	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})
	s.AutoSummarize = 100
	setTestContextLimit(s, 10)

	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})
	<-toolStarted
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(releaseTool)
	driveRun(t, s)

	if countText(s.Contents, "earlier") != 0 || countText(s.Contents, "do it") != 0 {
		t.Fatalf("the pre-compaction history came back: %s", summary(s.Contents))
	}
	if countText(s.Contents, "Summary of the conversation.") != 1 {
		t.Fatalf("the compacted form is missing: %s", summary(s.Contents))
	}
	if last, ok := s.Contents[len(s.Contents)-1].(*llm.TextPart); !ok || last.Text != steeringText {
		t.Fatalf("the words must be the trailing part of Contents: %s", summary(s.Contents))
	}
}

// The case the queue drain cannot cover: the words arrive while the request that
// then fails is already in flight, so no boundary ever takes them. They must go
// with the task all the same — otherwise they would run on as a task of their
// own, which is exactly the "spent a task nobody asked for" shape.
func TestSteeringQueuedDuringFailingRequestIsDropped(t *testing.T) {
	output := &syncOutput{}
	requestInFlight := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Step 1.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "never reached", preWait: requestInFlight, failErr: errors.New("provider stream failed: 400")},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}
	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})
	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})

	// Step 2's request is in flight; its boundary has already passed, so the
	// words stay in the queue.
	waitFor(t, func() bool { return provider.callCount() == 2 }, "the second request to be in flight")
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(requestInFlight)

	driveRun(t, s)

	if indexOfSteering(provider.request(1)) >= 0 {
		t.Fatalf("the in-flight request cannot have carried words typed after it: %s", summary(provider.request(1)))
	}
	for _, p := range s.Contents {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == steeringText {
			t.Fatalf("steering of a failed task survived into Contents: %s", summary(s.Contents))
		}
	}
	if n := provider.callCount(); n != 2 {
		t.Fatalf("provider calls = %d, want 2 — the words must not run on as their own task", n)
	}
	if !strings.Contains(output.String(), "steering dropped") {
		t.Errorf("the discard was silent: %q", output.String())
	}
}

// The other half of the failure rule, and the shape a drain that ran at the
// wrong moment would take. The words the failing task held are dropped; a prompt
// typed *after* that drop is the user's next request, queued while the failed
// task is still unwinding (its result has not been handled, so activeTask is
// still set), and it must become the next task rather than go with the one that
// dropped it. Same rule as TestPostCancelSteeringSurvivesDeferredDiscard, on the
// failure side.
//
// The guard is for a future edit rather than for today's code: the failure drain
// *is* processPrompt's deferred func, so nothing else can take these words.
// Moving that drain out of the defer — to give the drop notice another position
// relative to the error frame, say — is what reopens the window, and this is the
// test that says the window is load-bearing.
func TestPostFailureSteeringSurvivesTheDrain(t *testing.T) {
	output := &syncOutput{}
	requestInFlight := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Step 1.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "never reached", preWait: requestInFlight, failErr: errors.New("provider stream failed: 400")},
		// The third call is the task the post-failure prompt starts.
		{text: "the answer to the prompt typed after the failure"},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}
	s := steeringSession(t, output, provider, []llm.Tool{tool}, nil)

	// The task starts through the real entry point: beginTask is what sets
	// activeTask (and clears steeringDrained with it), and activeTask is what
	// makes the two prompts below arrive as steering instead of each starting a
	// task of its own.
	s.submitPrompt([]llm.ContentPart{&llm.TextPart{Text: "do it"}})

	// Step 2's request is in flight, so its boundary has passed: these words
	// stay in the queue and belong to the task that is about to fail.
	waitFor(t, func() bool { return provider.callCount() == 2 }, "the second request to be in flight")
	s.submitPrompt([]llm.ContentPart{&llm.TextPart{Text: steeringText}})
	close(requestInFlight)

	// Announced: the deferred discard has run and the queue is empty, so what
	// the user types from here on is theirs to keep.
	waitFor(t, func() bool { return strings.Contains(output.String(), "steering dropped") },
		"the failed task's own steering to be dropped")

	// The user, seeing the failure, types what they actually want next — in the
	// window before the task's result is handled, which is where a keyboard is
	// fastest and where an over-eager drain would take it.
	const postFailure = "and use Z"
	s.submitPrompt([]llm.ContentPart{&llm.TextPart{Text: postFailure}})

	driveRun(t, s)

	if n := provider.callCount(); n != 3 {
		t.Fatalf("provider calls = %d, want 3 (the failed task's two, then the prompt typed after it)", n)
	}
	for i := 0; i < provider.callCount(); i++ {
		if indexOfSteering(provider.request(i)) >= 0 {
			t.Fatalf("the failed task's own words reached call %d: %s", i, summary(provider.request(i)))
		}
	}
	req := provider.request(2)
	if last, ok := req[len(req)-1].(*llm.TextPart); !ok || last.Text != postFailure {
		t.Fatalf("the prompt typed after the failure must be the trailing user message of its task: %s", summary(req))
	}
	if n := countText(s.Contents, postFailure); n != 1 {
		t.Errorf("the prompt typed after the failure is in Contents %d times, want 1: %s", n, summary(s.Contents))
	}
	if n := countText(s.Contents, steeringText); n != 0 {
		t.Errorf("the failed task's own words survived into Contents: %s", summary(s.Contents))
	}
	got := output.String()
	if n := strings.Count(got, "steering dropped"); n != 1 {
		t.Errorf("steering dropped reported %d times, want 1 (the failed task's words only): %q", n, got)
	}
	if !strings.Contains(got, `"reason":"failed"`) {
		t.Errorf("the drop does not name the failure as its reason: %q", got)
	}
	if !strings.Contains(got, `"phase":"delivered"`) {
		t.Errorf("the prompt typed after the failure was not reported delivered: %q", got)
	}
}

// The task that never started. When the task-start auto-summarize fails,
// runTaskNormal returns before the prompt is even appended — no step, no
// processPrompt — so the words typed while it ran are dropped by the call site,
// not by processPrompt's defer. Same rule, same notice, and exactly one of them:
// the summarize call's own discard has nothing left to report by then.
func TestSteeringDroppedWhenTaskStartSummarizeFails(t *testing.T) {
	output := &syncOutput{}
	summarizeInFlight := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{preWait: summarizeInFlight, failErr: errors.New("provider stream failed: 400")},
	}}
	s := steeringSession(t, output, provider, nil, []llm.ContentPart{
		&llm.TextPart{Text: "history", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})
	s.AutoSummarize, s.ContextTokens = 100, 10
	setTestContextLimit(s, 10)

	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})

	// The auto-summarize is in flight; this is when the user types.
	waitFor(t, func() bool { return provider.callCount() == 1 }, "the auto-summarize request to be in flight")
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(summarizeInFlight)

	driveRun(t, s)

	if parts := s.takeSteering(); len(parts) != 0 {
		t.Fatalf("a failed task-start summarize left %d parts queued, want none", len(parts))
	}
	if n := strings.Count(output.String(), "steering dropped"); n != 1 {
		t.Fatalf("expected exactly one discard notice, got %d: %q", n, output.String())
	}
	if n := provider.callCount(); n != 1 {
		t.Fatalf("provider calls = %d, want 1 — the words must not run on as their own task", n)
	}
	for _, p := range s.Contents {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == steeringText {
			t.Fatalf("steering survived into Contents: %s", summary(s.Contents))
		}
	}
}

// The take side needs no rule of its own either: a summarize call is simply
// never given the step-boundary hook (processPrompt installs it for a task
// only), so this test's queue stays where it is. Nothing in the steering code
// asks whether the call is a summarize.
//
// The take side does still need to *not happen*, and the reason is not
// bookkeeping: a summarize's history is a copy that either replaces the
// conversation or is thrown away, so words spliced into it would be consumed by
// a request whose result nobody keeps — vanished, with nothing to report,
// because from the queue's point of view they were delivered.
func TestSteeringDroppedWhenSummarizeFails(t *testing.T) {
	output := &syncOutput{}
	provider := &steeringProvider{steps: []steeringStep{
		{failErr: errors.New("provider stream failed: 400")},
	}}
	s := steeringSession(t, output, provider, nil, nil)

	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}

	history := []llm.ContentPart{&llm.TextPart{Text: "history", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}}}
	if _, _, err := s.processPrompt(context.Background(), history, summarizeCall); err == nil {
		t.Fatal("processPrompt(summarizeCall) should have failed")
	}

	if parts := s.takeSteering(); len(parts) != 0 {
		t.Fatalf("a failed summarize left %d parts queued, want none", len(parts))
	}
	if !strings.Contains(output.String(), "steering dropped") {
		t.Errorf("the discard was silent: %q", output.String())
	}
	if indexOfSteering(provider.request(0)) >= 0 {
		t.Fatalf("the summarize request carried the user's words: %s", summary(provider.request(0)))
	}
}

// A summarize call is never a userPrompt, and nothing in the steering code has
// to know that: processPrompt installs the step-boundary hook for a userPrompt
// only, and a summarize never gets it. So the queue is not reachable from one — and the
// reason that matters is not bookkeeping: a summarize's history is a copy that
// either replaces the conversation or is thrown away, so words spliced into it
// would be consumed by a request whose result nobody keeps. They would vanish
// with nothing to report, because from the queue's point of view they were
// delivered.
//
// A summarize runs the *same* multi-step tool loop as a task, so this has to
// hold for every step of it. The test scripts a two-step summarize whose first
// step calls a tool, which is where the words would land if the hook were
// installed: after the summarize prompt and between the model's own tool calls.
//
// And when a summarize fails, what was queued during it is dropped — the same
// rule as a failed task, with the same notice (see
// TestSteeringDroppedWhenSummarizeFails).
func TestSteeringNotTakenBySummarizeCall(t *testing.T) {
	toolRan := make(chan struct{})
	provider := &steeringProvider{steps: []steeringStep{
		{text: "Let me look at something first.", toolCall: &llm.ToolInputPart{ID: "s1", Name: "t", Input: []byte(`{}`)}},
		{text: "a summary"},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolRan)
			return []llm.ContentPart{&llm.TextPart{Text: "what the tool saw"}}, nil
		},
	}
	s := steeringSession(t, &syncOutput{}, provider, []llm.Tool{tool}, nil)

	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}

	history := []llm.ContentPart{&llm.TextPart{Text: "history", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}}}
	if _, _, err := s.processPrompt(context.Background(), history, summarizeCall); err != nil {
		t.Fatalf("processPrompt(summarizeCall): %v", err)
	}

	select {
	case <-toolRan:
	default:
		t.Fatal("the summarize never ran its tool step — this test is not exercising the multi-step case")
	}
	if n := provider.callCount(); n != 2 {
		t.Fatalf("summarize ran %d steps, want 2 (tool call, then the summary)", n)
	}
	for step := 0; step < 2; step++ {
		if indexOfSteering(provider.request(step)) >= 0 {
			t.Fatalf("summarize step %d carried the user's steering words: %s", step+1, summary(provider.request(step)))
		}
	}
	if parts := s.takeSteering(); len(parts) != 1 {
		t.Fatalf("the queue should still hold the words after a summarize, holds %d parts", len(parts))
	}
}

// The whole wire, end to end: a second prompt typed through the real input pump
// while the first one's tool is still running reaches the task's next step
// boundary. Unit tests call runTaskNormal and queueSteering directly; this one
// goes through run(), handleInputMsg, submitPrompt and the auto-save, so a
// wiring mistake between those layers cannot pass unnoticed.
func TestSteeringEndToEndThroughInputPipe(t *testing.T) {
	output := &syncOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()
	defer w.Close()

	savePath := filepath.Join(t.TempDir(), "session.alaya")
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Let me check.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "Done."},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}
	agent := llm.NewAgent(llm.AgentConfig{Provider: provider, Tools: []llm.Tool{tool}, MaxSteps: 10})

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(agent, provider, 0),
			SessionConfig: SessionConfig{
				Input:       r,
				Output:      output,
				NoDelta:     true,
				MaxSteps:    10,
				SessionFile: savePath,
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

	writePrompt(t, w, "first prompt")
	// The window: step 1's tool is running, so step 2's boundary is still ahead.
	<-toolStarted
	writePrompt(t, w, "use Y instead")

	// The session acknowledged it as steering rather than refusing it as BUSY.
	waitFor(t, func() bool { return strings.Contains(output.String(), "steering queued") }, "the steering acknowledgement")

	close(releaseTool)

	// It reached the conversation: the auto-save at task end carries it, after
	// the tool result it was spliced behind.
	waitFor(t, func() bool { return fileContains(savePath, "use Y instead") }, "auto-save with the steered prompt")
	saved := readFile(t, savePath)
	if strings.Index(saved, "use Y instead") < strings.Index(saved, "the tool result") {
		t.Fatalf("the steered prompt must follow the tool result it was spliced behind:\n%s", saved)
	}
	// And it is echoed exactly once, so nothing downstream re-published it.
	if n := strings.Count(output.String(), "use Y instead"); n != 1 {
		t.Fatalf("the steered prompt was echoed %d times, want 1", n)
	}

	_ = w.Close()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after the task completed")
	}
}

// writePrompt sends one complete user message: text then the UE flush.
func writePrompt(t *testing.T, w io.Writer, text string) {
	t.Helper()
	if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("", text)); err != nil {
		t.Fatalf("write UX: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagUserEnd, ""); err != nil {
		t.Fatalf("write UE: %v", err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// A :quit with steering still queued drops it — it will not run — but the drop
// is announced like every other, so the steering contract stays total: every
// queued submission ends in exactly one terminal phase.
func TestQuitDropsLeftoverSteeringWithNotice(t *testing.T) {
	output := &syncOutput{}
	provider := &steeringProvider{steps: []steeringStep{{text: "the answer"}}}
	s := steeringSession(t, output, provider, nil, nil)
	s.activeTask = &taskHandle{cancel: func() {}}

	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: "pending words"}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	s.quitting = true

	// The task ends; the queued words are leftover and the session is quitting.
	s.activeTask = nil
	s.handleTaskDone(nil)

	got := output.String()
	if !strings.Contains(got, `"phase":"dropped"`) || !strings.Contains(got, `"reason":"quit"`) {
		t.Errorf("a quit must report the leftover steering dropped with reason quit: %q", got)
	}
	if n := provider.callCount(); n != 0 {
		t.Fatalf("a quit must not start a task for the leftover steering: %d provider calls", n)
	}
}

// Canceling stops the task *and* what the task was going to be told: leaving
// the queue in place would start a fresh task on its own the moment the
// canceled one unwinds.
func TestCancelDropsQueuedSteering(t *testing.T) {
	output := &syncOutput{}
	provider := &steeringProvider{steps: []steeringStep{{text: "never runs"}}}
	s := steeringSession(t, output, provider, nil, nil)
	s.activeTask = &taskHandle{cancel: func() {}}

	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	cancelNow(t, s, dropQueuedSteering)
	if parts := s.takeSteering(); len(parts) != 0 {
		t.Fatalf("cancel left %d parts queued, want none", len(parts))
	}
	// The drop is announced — the words are the user's, and they are gone.
	if !strings.Contains(output.String(), "steering dropped") {
		t.Errorf("canceling dropped queued steering without saying so: %q", output.String())
	}

	// And the task ending afterwards delivers nothing: no task starts by itself.
	s.activeTask = nil
	s.handleTaskDone(nil)
	if n := provider.callCount(); n != 0 {
		t.Fatalf("provider was called %d times after a cancel, want 0 — canceled steering must not start a task", n)
	}
}

// The other fate a cancel can give the queue, and the reason the command has an
// argument: the user asked for the words by asking to keep them, so the cancel
// stops only the task and the batch becomes the next prompt — reported
// "delivered", never "dropped". This is not the stop button that keeps going,
// because the keep was pressed.
func TestCancelKeepsQueuedSteeringWhenAsked(t *testing.T) {
	output := &syncOutput{}
	provider := &steeringProvider{steps: []steeringStep{{text: "the answer"}}}
	s := steeringSession(t, output, provider, nil, nil)
	s.activeTask = &taskHandle{cancel: func() {}}

	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	cancelNow(t, s, keepQueuedSteering)
	if n := queuedParts(s); n != 1 {
		t.Fatalf("keep-steering left %d parts queued, want 1: the batch was drained", n)
	}
	if got := output.String(); strings.Contains(got, `"phase":"dropped"`) {
		t.Errorf("keep-steering reported the batch dropped: %q", got)
	}

	// The canceled task unwinds: its deferred discard must leave the spared batch
	// alone (that is what steeringDrained is for under keep-steering).
	s.discardQueuedSteering()
	if n := queuedParts(s); n != 1 {
		t.Fatalf("the deferred discard took the batch keep-steering spared: %d parts left", n)
	}

	// The task ends, and the spared batch runs as the next one.
	s.activeTask = nil
	s.handleTaskDone(nil)
	driveRun(t, s)

	if n := provider.callCount(); n != 1 {
		t.Fatalf("provider calls = %d, want 1 (the kept batch as the next task)", n)
	}
	req := provider.request(0)
	if idx := indexOfSteering(req); idx != len(req)-1 {
		t.Fatalf("the kept words are not the trailing user message: %s", summary(req))
	}
	got := output.String()
	if !strings.Contains(got, `"phase":"delivered"`) {
		t.Errorf("the kept batch was not reported delivered: %q", got)
	}
}

// The cancel reaches the task by canceling its context, which wakes the task
// goroutine at once: processPrompt's deferred discard runs as soon as the signal
// lands, not after run() gets control back. The queue's fate is therefore
// settled before the context is canceled — the cancel function below drains the
// queue the way that deferred discard does, at the instant of the cancel. A kept
// batch must survive it, and a dropped one must be reported as the cancel's.
func TestCancelSettlesSteeringBeforeTheTaskUnwinds(t *testing.T) {
	tests := []struct {
		name string
		fate steeringOnCancel
	}{
		{"keep-steering", keepQueuedSteering},
		{"bare cancel", dropQueuedSteering},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := &syncOutput{}
			provider := &steeringProvider{steps: []steeringStep{{text: "never runs"}}}
			s := steeringSession(t, output, provider, nil, nil)
			// Canceling the context wakes the task goroutine; its deferred
			// discard reads steeringDrained at that moment.
			s.activeTask = &taskHandle{cancel: func() { s.discardQueuedSteering() }}

			if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
				t.Fatal("queueSteering refused a prompt that fits")
			}
			cancelNow(t, s, tt.fate)

			got := output.String()
			switch tt.fate {
			case keepQueuedSteering:
				if n := queuedParts(s); n != 1 {
					t.Fatalf("the batch keep-steering spared was dropped while the task unwound: %d parts left", n)
				}
				if strings.Contains(got, `"phase":"dropped"`) {
					t.Errorf("keep-steering reported the batch dropped: %q", got)
				}
			case dropQueuedSteering:
				if n := queuedParts(s); n != 0 {
					t.Fatalf("cancel left %d parts queued, want none", n)
				}
				if !strings.Contains(got, `"reason":"canceled"`) {
					t.Errorf("the drop is not reported as the cancel's: %q", got)
				}
				if strings.Contains(got, "the task ended before it could be delivered") {
					t.Errorf("the task's deferred discard settled the queue before the cancel: %q", got)
				}
			}
		})
	}
}

// keep-steering with an empty queue is the same event as a bare cancel, and it
// must stay silent: a "delivered" for words nobody queued would be a report of a
// submission that never happened, and the terminal-phase contract counts
// submissions, not cancels.
func TestCancelKeepSteeringWithNothingQueuedIsSilent(t *testing.T) {
	output := &syncOutput{}
	provider := &steeringProvider{steps: []steeringStep{{text: "never runs"}}}
	s := steeringSession(t, output, provider, nil, nil)
	s.activeTask = &taskHandle{cancel: func() {}}

	cancelNow(t, s, keepQueuedSteering)
	s.activeTask = nil
	s.handleTaskDone(nil)

	if got := output.String(); strings.Contains(got, `"phase":`) {
		t.Errorf("a keep with nothing queued reported steering: %q", got)
	}
	if n := provider.callCount(); n != 0 {
		t.Fatalf("provider calls = %d, want 0 — an empty queue starts nothing", n)
	}
}

// keep-steering spares the queue from the cancel, not from the session's exit: a
// quit still drops it, with the reason that says so. Every queued submission ends
// in exactly one terminal phase, and this is the case that keeps that true across
// the two features.
func TestCancelKeepSteeringStillDropsOnQuit(t *testing.T) {
	output := &syncOutput{}
	provider := &steeringProvider{steps: []steeringStep{{text: "never runs"}}}
	s := steeringSession(t, output, provider, nil, nil)
	s.activeTask = &taskHandle{cancel: func() {}}

	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: "pending words"}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	cancelNow(t, s, keepQueuedSteering)
	s.quitting = true
	s.activeTask = nil
	s.handleTaskDone(nil)

	got := output.String()
	if !strings.Contains(got, `"phase":"dropped"`) || !strings.Contains(got, `"reason":"quit"`) {
		t.Errorf("a quit must still drop the spared batch with reason quit: %q", got)
	}
	if n := provider.callCount(); n != 0 {
		t.Fatalf("provider calls = %d, want 0 — the session is leaving", n)
	}
}

// The other half of that rule, and the failure mode a "drop on next task end"
// flag would have: a prompt typed *after* the cancel is a fresh intent and must
// survive. Cancel, then type what you actually wanted, is an ordinary sequence.
func TestCancelKeepsSteeringArrivingAfterIt(t *testing.T) {
	output := &syncOutput{}
	provider := &steeringProvider{steps: []steeringStep{{text: "the answer"}}}
	s := steeringSession(t, output, provider, nil, nil)
	s.activeTask = &taskHandle{cancel: func() {}}

	// Cancel with nothing queued.
	cancelNow(t, s, dropQueuedSteering)
	if strings.Contains(output.String(), "steering dropped") {
		t.Error("nothing was queued, so nothing should have been reported dropped")
	}

	// The canceled task is still unwinding; the user types again.
	s.submitPrompt([]llm.ContentPart{&llm.TextPart{Text: "and use Y"}})

	// The task ends; what is queued now is post-cancel intent.
	s.activeTask = nil
	s.handleTaskDone(nil)
	driveRun(t, s)

	if n := provider.callCount(); n != 1 {
		t.Fatalf("provider calls = %d, want 1 (the prompt typed after the cancel)", n)
	}
	req := provider.request(0)
	last, ok := req[len(req)-1].(*llm.TextPart)
	if !ok || last.Text != "and use Y" {
		t.Fatalf("the post-cancel prompt must be delivered as the trailing user message: %s", summary(req))
	}
}

// The cancel rule in the window it actually happens in: the prompt a user types
// after ":cancel" is queued while the canceled task is still unwinding, into the
// same session-wide queue. processPrompt's deferred discard runs in exactly that
// window — it fires whenever the task's context is canceled — so it must leave
// the post-cancel intent alone. cancelSteering already disposed of the task's
// own words at the instant of the cancel; a second drain here is what used to
// sweep up the post-cancel prompt and lose it.
func TestPostCancelSteeringSurvivesDeferredDiscard(t *testing.T) {
	output := &syncOutput{}
	provider := &steeringProvider{steps: []steeringStep{{text: "the answer"}}}
	s := steeringSession(t, output, provider, nil, nil)
	s.activeTask = &taskHandle{cancel: func() {}}

	// The task's own words, then the cancel: drained and announced right there.
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: "old intent"}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	cancelNow(t, s, dropQueuedSteering)

	// The canceled task is still unwinding; the user types what they meant.
	s.submitPrompt([]llm.ContentPart{&llm.TextPart{Text: "and use Y"}})

	// The task goroutine reaches processPrompt's deferred discard, which runs
	// because the task was canceled. It must not take the post-cancel prompt.
	s.discardQueuedSteering()

	// The canceled task ends; the post-cancel prompt becomes the next task.
	s.activeTask = nil
	s.handleTaskDone(nil)
	driveRun(t, s)

	if n := provider.callCount(); n != 1 {
		t.Fatalf("provider calls = %d, want 1 (the prompt typed after the cancel)", n)
	}
	req := provider.request(0)
	last, ok := req[len(req)-1].(*llm.TextPart)
	if !ok || last.Text != "and use Y" {
		t.Fatalf("post-cancel prompt not delivered as the trailing user message: %s", summary(req))
	}
	if strings.Contains(output.String(), "the task ended before it could be delivered") {
		t.Errorf("post-cancel prompt was reported dropped: %q", output.String())
	}
}

// A cancel marks the queue drained for *its own* task only. The next task must
// start clean: if it fails with words still queued, they are dropped like any
// other failed task's, not carried forward on a flag the cancel left set. This
// guards beginTask's per-task reset of steeringDrained — without it, a single
// cancel would suppress every later failure's discard, and the queued words
// would leak into an unintended next task.
func TestSteeringDroppedOnFailureAfterACancel(t *testing.T) {
	output := &syncOutput{}
	requestInFlight := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Step 1.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "never reached", preWait: requestInFlight, failErr: errors.New("provider stream failed: 400")},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}
	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})

	// A canceled task first: cancelTask sets the per-task drain flag.
	s.activeTask = &taskHandle{cancel: func() {}}
	cancelNow(t, s, dropQueuedSteering)
	s.activeTask = nil // the canceling task unwinds

	// The next task starts through the real entry point (beginTask runs here,
	// and must clear the flag) and fails with words queued behind its step 2.
	s.submitPrompt([]llm.ContentPart{&llm.TextPart{Text: "do it"}})
	waitFor(t, func() bool { return provider.callCount() == 2 }, "the failing task's second request to be in flight")
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(requestInFlight)
	driveRun(t, s)

	// The failed task's words are gone, and were not promoted to a new task.
	if n := provider.callCount(); n != 2 {
		t.Fatalf("provider calls = %d, want 2 — the words must not run on as their own task", n)
	}
	for _, p := range s.Contents {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == steeringText {
			t.Fatalf("steering of a failed task survived into Contents: %s", summary(s.Contents))
		}
	}
	if !strings.Contains(output.String(), "steering dropped") {
		t.Errorf("the discard was silent: %q", output.String())
	}
}

// The half of the cancel rule the queue drain cannot cover: a batch the task
// goroutine had already spliced was sent to the model and echoed to the adapter,
// so it is in the conversation. The cancel stops the task, but it cannot unsend
// what the model was already given — the words stay in Contents with the ID the
// adapter was shown, which is what keeps the adapter from holding a window
// nothing resolves.
//
// Only the queue is drained on a cancel (TestCancelDropsQueuedSteering), because
// only the queue could start a task of its own afterwards.
func TestCancelKeepsSplicedBatch(t *testing.T) {
	output := &syncOutput{}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	requestInFlight := make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Let me check.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "never reached", preWait: requestInFlight},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}

	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})
	go s.runTaskNormal(ctx, []llm.ContentPart{&llm.TextPart{Text: "do it"}})

	// Step 1's tool is running, so the words arrive while step 1 is still in
	// flight — too late for step 1's boundary, in time for step 2's.
	<-toolStarted
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(releaseTool)

	// Step 2's request is now in flight with the words spliced in: they have
	// been taken from the queue, so there is nothing left for cancelTask to
	// drain. The user cancels here.
	waitFor(t, func() bool { return provider.callCount() == 2 }, "the second request to be in flight")
	cancel()
	close(requestInFlight)

	driveRun(t, s)

	// It was spliced into the step the cancel cut short — that is what makes
	// this the in-flight half rather than the queued one...
	if indexOfSteering(provider.request(1)) < 0 {
		t.Fatalf("the batch was never spliced into the canceled step: %s", summary(provider.request(1)))
	}
	// ...and it is part of the conversation, not re-sent as its own task: in
	// Contents, with the ID the adapter was shown.
	idx := indexOfSteering(s.Contents)
	if idx < 0 {
		t.Fatalf("a batch the model was already sent is missing from Contents: %s", summary(s.Contents))
	}
	steerID := s.Contents[idx].GetHistoryID()
	seen := 0
	for _, id := range echoedUserIDs(t, output.String()) {
		if id == fmt.Sprintf("%d", steerID) {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("the steering (ID %d) was echoed %d times, want exactly 1", steerID, seen)
	}
	if n := provider.callCount(); n != 2 {
		t.Fatalf("provider calls = %d, want 2 — a cancel must not re-send it", n)
	}
}

// Compaction and steering in the same boundary, in that order. The order is not
// a preference: a compaction replaces the history wholesale, so a steering part
// appended before it would vanish from Contents while the adapter kept the ID it
// was shown. This pins the order, and with it the three things that follow —
// steering never lands in the summarize request, a steering part that is spliced
// after a replacement keeps an ID that resolves, and the synthetic "Continue"
// the replacement would otherwise need (to end the request on a user part rather
// than on the assistant summary) is not added, because the user's own words
// already end it.
func TestSteeringSplicedAfterCompactionInSameBoundary(t *testing.T) {
	output := &syncOutput{}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Step 1.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "Summary of the conversation."}, // the compaction's summarize call
		{text: "Final."},                       // the real step 2
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []llm.ContentPart{&llm.TextPart{Text: "the tool result"}}, nil
		},
	}
	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})
	// ContextTokens starts at 0, so the task-start check is skipped; step 1's
	// usage (15 tokens) pushes the task-local count over the threshold, and the
	// compaction fires at step 2's boundary — the same boundary the steering is
	// waiting for.
	s.AutoSummarize = 100
	setTestContextLimit(s, 10)

	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})
	<-toolStarted
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(releaseTool)

	driveRun(t, s)

	if n := provider.callCount(); n != 3 {
		t.Fatalf("provider calls = %d, want 3 (step 1, the summarize, step 2)", n)
	}
	// The summarize request must not carry the words...
	if indexOfSteering(provider.request(1)) >= 0 {
		t.Fatalf("the summarize request carried the user's words: %s", summary(provider.request(1)))
	}
	// ...and the step after it must, at the tail. The user's words end the
	// request themselves, so the compaction's synthetic "Continue" is not
	// added: a trailing user part is what a request must end on, and the words
	// already are one.
	step2 := provider.request(2)
	if idx := indexOfSteering(step2); idx != len(step2)-1 {
		t.Fatalf("steering must be the last thing the model reads after a compaction: %s", summary(step2))
	}
	for _, p := range step2 {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == "Continue" {
			t.Fatalf("the compaction's synthetic Continue must not be added when the user's own words end the request: %s", summary(step2))
		}
	}

	// Exactly once in Contents, and the ID the adapter was shown resolves there
	// — the whole point of splicing after the replacement rather than before it.
	count := 0
	for _, p := range s.Contents {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == steeringText {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("steering appears %d times in Contents, want exactly 1: %s", count, summary(s.Contents))
	}
	// The steering part's own ID must be one the adapter can resolve: that is
	// exactly what splicing it *after* the replacement buys, and the reason the
	// order is fixed rather than chosen.
	//
	// (Parts from before the compaction are a different story: a compaction
	// discards the history wholesale, and the adapter is never told, so every ID
	// it was shown earlier — the user's prompt included — stops resolving. That
	// is pre-existing, reachable with no steering involved, and out of this test's
	// scope.)
	var steerID uint64
	for _, p := range s.Contents {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == steeringText {
			steerID = p.GetHistoryID()
		}
	}
	advertised := false
	for _, id := range echoedUserIDs(t, output.String()) {
		if id == fmt.Sprintf("%d", steerID) {
			advertised = true
		}
	}
	if !advertised {
		t.Fatalf("the steering part (ID %d) is not the ID the adapter was shown — a compaction swallowed it: %s",
			steerID, summary(s.Contents))
	}
}

// A spliced batch is spliced once: later steps must not re-number or re-echo it.
func TestSteeringSpliceIsOnceOnly(t *testing.T) {
	output := &syncOutput{}

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Step 1.", toolCall: &llm.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: "Step 2.", toolCall: &llm.ToolInputPart{ID: "c2", Name: "t", Input: []byte(`{}`)}},
		{text: "Step 3."},
	}}
	tool := llm.Tool{
		Definition: llm.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			return []llm.ContentPart{&llm.TextPart{Text: "result"}}, nil
		},
	}

	s := steeringSession(t, output, provider, []llm.Tool{tool}, []llm.ContentPart{
		&llm.TextPart{Text: "earlier", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})

	// Queued before the run starts, so it is spliced at step 1's boundary and
	// must survive the two later steps unaltered.
	if !s.queueSteering([]llm.ContentPart{&llm.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}

	go s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "do it"}})
	driveRun(t, s)

	count := 0
	var id uint64
	for _, p := range s.Contents {
		if tp, ok := p.(*llm.TextPart); ok && tp.Text == steeringText {
			count++
			id = p.GetHistoryID()
		}
	}
	if count != 1 {
		t.Fatalf("steering appears %d times in Contents, want exactly 1: %s", count, summary(s.Contents))
	}
	ids := echoedUserIDs(t, output.String())
	seen := 0
	for _, got := range ids {
		if got == fmt.Sprintf("%d", id) {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("the steering was echoed %d times (IDs %v), want exactly 1", seen, ids)
	}
	// The splice must be in every later request too — it is part of the
	// conversation now, not a one-shot injection.
	for _, n := range []int{1, 2} {
		if indexOfSteering(provider.request(n)) < 0 {
			t.Fatalf("step %d request lost the steering: %v", n+1, provider.request(n))
		}
	}
}
