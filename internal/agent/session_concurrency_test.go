package agent

import (
	"context"
	"encoding/json"
	"io"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/llm"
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

func (stressProvider) StreamMessages(_ context.Context, _ []llm.ContentPart, _ []llm.ToolDefinition, _, _ string) (iter.Seq2[llm.StreamEvent, error], error) {
	return func(yield func(llm.StreamEvent, error) bool) {
		if !yield(llm.TextDeltaEvent{Delta: "answer", Key: "block:0"}, nil) {
			return
		}
		if !yield(llm.TextCompleteEvent{Key: "block:0"}, nil) {
			return
		}
		yield(llm.StepCompleteEvent{Usage: llm.Usage{InputTokens: 1, OutputTokens: 1}, StopReason: "stop"}, nil)
	}, nil
}

func (stressProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func TestSessionSurvivesConcurrentCallers(t *testing.T) {
	output := &syncOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, w := io.Pipe()

	provider := stressProvider{}
	agent := llm.NewAgent(llm.AgentConfig{Provider: provider, MaxSteps: 10})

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
	waitForState(t, s, SessionReady)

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

	// What any goroutine may call while the loop runs.
	for i := 0; i < pollers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < rounds; n++ {
				_ = s.State()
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
