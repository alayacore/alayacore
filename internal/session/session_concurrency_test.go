package session

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/wire"
)

// The Session's ownership rules are a comment and a struct grouping: run()
// owns runState, the task goroutine talks to it over channels, and the methods
// any goroutine may call (State, Done, CancelTask) read only what is published
// atomically. Nothing enforces it, and a -race run reports a violation only
// when a test happens to hit the interleaving.
//
// This test goes looking for one. A real run loop with tasks churning, while
// other goroutines do what an adapter does — push prompts and commands into the
// input, ask the session its state, cancel — so a field touched from the wrong
// goroutine is caught by the race detector (make test-race) instead of by a
// user.

// stressProvider answers every request at once with one text part. It has no
// state, so the only shared memory in the run is the Session's.
type stressProvider struct{}

func (stressProvider) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	return chat.Events(chat.TextDeltaEvent{Delta: "answer", Key: "block:0"}, chat.TextCompleteEvent{Key: "block:0"}, chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 1, OutputTokens: 1}, StopReason: "stop"}), nil
}

func (stressProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func TestSessionSurvivesConcurrentCallers(t *testing.T) {
	output := &syncOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()

	provider := stressProvider{}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 10})

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, provider, 0),
			Config: Config{
				Input:   r,
				Output:  output,
				NoDelta: true,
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

	const prompters, pollers, rounds = 4, 4, 60

	// One frame pair must stay a pair: two goroutines interleaving a UX with
	// another's UE would be a different input than either sent.
	var writeMu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < prompters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < rounds; n++ {
				writeMu.Lock()
				err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("", "prompt"))
				if err == nil {
					err = wire.WriteFrame(w, wire.TagUserEnd, "")
				}
				writeMu.Unlock()
				if err != nil {
					return // the pipe closed: the run is ending
				}
			}
		}()
	}

	// What may be called from outside run() while the loop runs: CancelTask,
	// which is what the adapters' signal handlers reach, and Done(), which is
	// how rawio waits for the session to end.
	//
	// The lifecycle phase is not on this list and cannot be: run() owns it, and
	// an adapter learns it from the SM frame rather than by reading the field.
	// A poller that read it would be racing the one goroutine allowed to write.
	for i := 0; i < pollers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < rounds; n++ {
				select {
				case <-s.Done():
					return
				default:
				}
				_ = s.CancelTask()
			}
		}()
	}
	wg.Wait()

	_ = w.Close()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("run() did not exit after the input closed; output:\n%s", output.String())
	}

	// The run has to have been doing something, or the test above proves
	// nothing: a prompt was accepted and answered by the provider.
	if !strings.Contains(output.String(), "answer") {
		t.Errorf("no task was answered during the run; output:\n%s", output.String())
	}
}
