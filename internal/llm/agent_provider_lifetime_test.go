package llm

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// A reply that keeps going until it is told to stop.
//
// It stands in for the only kind of provider that can outlive its step: one whose
// server is still talking after the consumer has moved on. What matters is not
// what it sends but when it stops — and that is the whole of what used to be
// stream.Close, now carried by the context instead.
type neverEndingProvider struct {
	started     chan struct{}
	stopped     chan struct{}
	announceOne sync.Once
	reportStop  sync.Once
}

func (p *neverEndingProvider) StreamMessages(ctx context.Context, _ []ContentPart, _ []ToolDefinition, _, _ string) (Stream, error) {
	ch := make(chan StreamResult)
	go func() {
		defer close(ch)
		defer p.reportStop.Do(func() { close(p.stopped) })
		p.announceOne.Do(func() { close(p.started) })
		for {
			select {
			case ch <- StreamResult{Event: TextDeltaEvent{Delta: "more", Key: "b0"}}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (*neverEndingProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestEndingTheStepEndsTheProvider pins what replaced stream.Close.
//
// A reply used to be released by the consumer calling Close on the way out of the
// step. A reply delivered by a goroutine has no such method to call, so the
// guarantee has to come from somewhere: the context the provider was given ends
// with the attempt, and the goroutine selects on it at every send.
//
// The test is built so the task is still alive when the step ends — the consumer
// stops reading on purpose — because that is the case where a provider given the
// caller's context would keep running. It would be reading a reply nobody wants,
// holding a response body open, for as long as the task lives.
func TestEndingTheStepEndsTheProvider(t *testing.T) {
	provider := &neverEndingProvider{
		started: make(chan struct{}),
		stopped: make(chan struct{}),
	}
	agent := NewAgent(AgentConfig{Provider: provider, MaxSteps: 3})

	sentinel := errors.New("the consumer is done")
	done := make(chan error, 1)
	go func() {
		_, err := agent.Run(context.Background(), nil, func(ev Event) error {
			// Only once the reply is actually arriving. Failing on the step's own
			// announcement would end the step before the provider was ever asked,
			// and this test would then be about nothing.
			if _, streaming := ev.(BlockDelta); streaming {
				return sentinel
			}
			return nil
		}, nil)
		done <- err
	}()

	<-provider.started // the reply is being sent, and will not stop on its own

	var runErr error
	select {
	case runErr = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the consumer stopped reading and the step never ended")
	}

	// The task's own context is very much alive here: nothing canceled it. Only
	// the step ended.
	select {
	case <-provider.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the provider kept sending after the step ended — its goroutine outlived the step")
	}

	if !errors.Is(runErr, sentinel) {
		t.Errorf("Run error = %v, want the consumer's own", runErr)
	}
}
