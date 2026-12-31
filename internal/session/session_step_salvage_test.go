package session

// The window splicedBatch.landed() closes, and the only one that closes it.
//
// A boundary that splices a batch and then fails leaves the batch owed — that is
// what owed() is for. But a batch is owed only until its step LANDS: after that
// it went out with the request the step ran on, and reporting it again puts a
// stale conversation back over one the model already answered.
//
// The window where the two could be confused is narrow, and it is the reason
// landed() exists at all. Step 1 lands. The boundary after it fails — and a
// compaction failure returns from beforeSend BEFORE it records anything, so the
// record still holds the previous boundary's batch. Without landed() clearing it
// when step 1 finished, owed() would hand that older conversation back as the
// task's result and replace step 1's answer with it.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

func TestSplicedBatchIsForgottenWhenItsStepLands(t *testing.T) {
	provider := &compactFailProvider{}
	tool := chat.Tool{
		Definition: chat.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return []chat.ContentPart{&chat.TextPart{Text: "the tool result"}}, nil
		},
	}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, Tools: []chat.Tool{tool}, MaxSteps: 10})
	// 100 tokens against a window of 100: step 1's reported usage (105) is over
	// the 65% threshold, so the boundary after it compacts — and that summarize
	// answers with nothing, which fails after the one retry.
	ms := testModelService(loop, provider, 100)

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: ms,
			Config:       Config{NoDelta: true, AutoSummarize: 65},
		},
		sharedState: sharedState{
			histCounter:   200,
			ContextTokens: 10, // below the threshold: the task-start check stays quiet
			sessionCtx:    context.Background(),
		},
		runState: runState{taskEventCh: make(chan taskEvent, 64)},
	}
	s.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "earlier", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}
	serveAsk(t, s)

	// Queued before the task, so the FIRST boundary splices it — before step 1
	// runs, which is what puts a batch on the record ahead of the step that then
	// lands and is followed by the failing boundary.
	if !s.queueSteering([]chat.ContentPart{&chat.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}

	go s.runTaskNormal(context.Background(), []chat.ContentPart{
		&chat.TextPart{Text: "do it"},
	})
	drainTaskEvents(t, s, func(taskEvent) {})

	// The compaction really did run and really did fail — otherwise this would
	// pass by never reaching the window.
	if n := provider.summarizeCalls(); n == 0 {
		t.Fatal("the compaction never ran; this test never reached the window it is about")
	}
	// Step 1's answer survived, and the batch spliced ahead of it did not come
	// back over the top of it.
	if !containsText(s.Contents, "working") {
		t.Fatalf("step 1's answer was replaced by a stale record: %s", summary(s.Contents))
	}
	if n := countText(s.Contents, steeringText); n != 1 {
		t.Fatalf("%q appears %d times in Contents, want 1: %s", steeringText, n, summary(s.Contents))
	}
}
