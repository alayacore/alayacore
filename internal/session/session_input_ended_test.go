package session

// What happens to a task that is already running when the input stream ends.
//
// The adapter cancels it rather than waiting: with the keyboard gone there is no
// `c` to press, so a task left running is one the user cannot stop, and when it
// ends is not knowable. Canceling is also what saves the work — a task that
// unwinds hands processPrompt's accumulated contents back through taskResultCh,
// and handleTaskDone writes them. So the steps that already ran are in the file.
//
// These checks hold that to the case it exists for: a task several steps in, a
// stream that ends, and the steps already paid for still on disk afterwards.

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// stepwiseProvider answers with a step of text and a tool call, so the task keeps
// going, until it reaches the call that never returns — the third, standing in for
// a task still running when the terminal goes away. thirdStarted says that call
// has begun, which is the moment the stream ends in the real sequence.
type stepwiseProvider struct {
	mu           sync.Mutex
	calls        int
	thirdStarted chan struct{}
	once         sync.Once
}

func (p *stepwiseProvider) StreamMessages(ctx context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	p.mu.Lock()
	p.calls++
	n := p.calls
	p.mu.Unlock()

	if n >= 3 {
		p.once.Do(func() { close(p.thirdStarted) })
		return chat.StreamFunc(func() (chat.StreamEvent, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}), nil
	}

	id := "call_" + strconv.Itoa(n)
	return chat.Events(chat.TextDeltaEvent{Delta: "step " + strconv.Itoa(n) + " answered.", Key: "text"}, chat.TextCompleteEvent{Key: "text"}, chat.ToolInputStartEvent{ID: id, Name: "noop", Key: "tool"}, chat.ToolInputDeltaEvent{ID: id, Delta: `{}`, Key: "tool"}, chat.ToolInputCompleteEvent{ID: id, Key: "tool"}, chat.StepCompleteEvent{StopReason: "tool_use"}), nil
}

func (p *stepwiseProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestCanceledTaskKeepsTheStepsItAlreadyRun is the case the cancel exists for.
// The task is two steps in and a third is running; the stream ends, the adapter
// cancels, and the session must end with the two finished steps on disk. Leaving
// the task to run would either discard them — the process dies first — or hold
// the process open indefinitely for a step nobody can stop.
func TestCanceledTaskKeepsTheStepsItAlreadyRun(t *testing.T) {
	output := &syncOutput{}
	provider := &stepwiseProvider{thirdStarted: make(chan struct{})}
	path := filepath.Join(t.TempDir(), "session.md")

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r, w := io.Pipe()
	t.Cleanup(func() { _ = w.Close() })

	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 5, Tools: []chat.Tool{{
		Definition: chat.ToolDefinition{Name: "noop"},
		Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return []chat.ContentPart{&chat.TextPart{Text: "tool result"}}, nil
		},
	}}})
	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, provider, 0),
			Config: Config{
				Input:       r,
				Output:      output,
				NoDelta:     true,
				SessionFile: path,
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

	if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("1", "hello")); err != nil {
		t.Fatalf("write UX: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagUserEnd, ""); err != nil {
		t.Fatalf("write UE: %v", err)
	}

	// The task is running and will not finish on its own.
	select {
	case <-provider.thirdStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the task never reached its third step")
	}

	// What the terminal does: cancel, then close the stream.
	writeCI(t, w, "c1", "cancel")
	if err := w.Close(); err != nil {
		t.Fatalf("closing the input: %v", err)
	}

	select {
	case <-s.runDoneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end after the cancel")
	}

	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the session file: %v", err)
	}
	body := string(saved)
	for _, want := range []string{"step 1 answered.", "step 2 answered.", "tool result"} {
		if !strings.Contains(body, want) {
			t.Errorf("the session file is missing %q after the cancel:\n%s", want, body)
		}
	}
}
