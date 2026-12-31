package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

// A step's tool calls overlap: each one is confirmed and executed as soon as its
// arguments complete, so several are inside their tools at once. That is the
// behavior the whole file's premise rests on, so it is pinned here rather than
// assumed by the tests that run tools.

// callsThenText is a provider that asks for the named tools in one step, then
// answers with text so the loop terminates.
func callsThenText(names ...string) *mockProviderWithTextAndTools {
	calls := make([]ToolInputPart, 0, len(names))
	for i, n := range names {
		calls = append(calls, ToolInputPart{ID: fmt.Sprintf("call_%d", i+1), Name: n, Input: []byte("{}")})
	}
	return &mockProviderWithTextAndTools{responses: []mockResponse{
		{toolCalls: calls},
		{text: "done"},
	}}
}

func runStream(t *testing.T, a *Loop, model Model) (*RunResult, error) {
	t.Helper()
	return a.Run(context.Background(), model, []ContentPart{
		&TextPart{Text: "go", ContentPartMeta: ContentPartMeta{Role: RoleUser}},
	}, nil, nil)
}

// TestToolCallsOverlap: every tool blocks until all three are inside, so the
// deadline is the assertion — a driver that ran them one at a time would wait
// forever on the first.
func TestToolCallsOverlap(t *testing.T) {
	const barrierTimeout = 3 * time.Second
	arrived := make(chan struct{})
	var mu sync.Mutex
	inside := 0

	tracked := func() {
		mu.Lock()
		inside++
		if inside == 3 {
			close(arrived)
		}
		mu.Unlock()
		select {
		case <-arrived:
		case <-time.After(barrierTimeout):
			mu.Lock()
			t.Errorf("only %d tools entered before the deadline; calls are not overlapping", inside)
			mu.Unlock()
		}
	}

	tools := make([]Tool, 0, 3)
	for _, n := range []string{"a", "b", "c"} {
		tools = append(tools, Tool{
			Definition: ToolDefinition{Name: n, Schema: []byte(`{"type":"object"}`)},
			Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
				tracked()
				return []ContentPart{&TextPart{Text: "did " + n}}, nil
			},
		})
	}

	loop := NewLoop(LoopConfig{

		Tools: tools,
	})
	res, err := runStream(t, loop, Model{Provider: callsThenText("a", "b", "c")})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if got := len(resultsIn(res.Contents)); got != 3 {
		t.Errorf("%d results in history, want 3", got)
	}
}
