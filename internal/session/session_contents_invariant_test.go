package session

// What the published conversation must look like, checked on every event.
//
// run() stores what it is given: every contentsEvent replaces Contents outright,
// and nothing in run() merges, appends or keeps an offset. So the shape of the
// conversation is entirely the task's to get right, and these are the two ways
// it can get it wrong:
//
//   - a published history that holds the same part twice. Nothing in run() would
//     notice, and :save would write a file with a part in it twice.
//   - a step whose output never reaches a publish. The task's final result
//     carries everything, so a test that only looks at the end passes — while a
//     :save in between writes a file missing the step the user is watching.
//
// The first used to be the interesting one: publishing a step's *delta* against
// a baseline run() and the task had to agree on meant a part could be published
// twice, and that agreement was held by one integer. Publishing the whole
// conversation removes the integer, so what is left to check is the task's own
// history — which is still worth checking, because the task builds it from
// several sources (the loop's accumulation, a compaction's replacement, a
// spliced batch) and nothing else looks at the result.
//
// Identity is the pointer, never the text: a conversation may honestly carry the
// same words twice, and only the same object twice is a publishing bug.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
)

// assertNoPartTwice fails when Contents holds the same part object twice.
func assertNoPartTwice(t *testing.T, s *Session, when string) {
	t.Helper()
	seen := make(map[chat.ContentPart]struct{}, len(s.Contents))
	for _, p := range s.Contents {
		if _, dup := seen[p]; dup {
			t.Fatalf("%s: %T (history ID %d) is in Contents twice: %s",
				when, p, p.GetHistoryID(), summary(s.Contents))
		}
		seen[p] = struct{}{}
	}
}

// partTexts returns the text of every TextPart in parts, in order.
func partTexts(parts []chat.ContentPart) []string {
	var out []string
	for _, p := range parts {
		if tp, ok := p.(*chat.TextPart); ok {
			out = append(out, tp.Text)
		}
	}
	return out
}

// drainTaskEvents plays run()'s event loop until the task lands, applying every
// event and then handing it to onEvent.
//
// The channel is buffered, so the task is never blocked on the test — but
// nothing is *applied* until this reads it, which is what makes "after this
// event" a moment a test can actually look at.
func drainTaskEvents(t *testing.T, s *Session, onEvent func(ev taskEvent)) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-s.taskEventCh:
			s.handleTaskEvent(ev)
			onEvent(ev)
			if _, ok := ev.(taskResultEvent); ok {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for task events")
		}
	}
}

// TestContentsInvariant_EveryPartPublishedExactlyOnce drives one task across
// every path that adds to the conversation: the prompt, a tool step, and a
// steering batch spliced into the next step's boundary.
//
// The steering is queued while its tool is still running, so the splice is
// certain to happen — a batch that never reaches a boundary would test nothing
// here and pass for the wrong reason.
func TestContentsInvariant_EveryPartPublishedExactlyOnce(t *testing.T) {
	output := &syncOutput{}
	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})

	provider := &steeringProvider{steps: []steeringStep{
		{text: "Let me check.", toolCall: &chat.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}},
		{text: steeringAnswer},
	}}
	tool := chat.Tool{
		Definition: chat.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			close(toolStarted)
			<-releaseTool
			return []chat.ContentPart{&chat.TextPart{Text: "the tool result"}}, nil
		},
	}
	s := steeringSession(t, output, provider, []chat.Tool{tool}, []chat.ContentPart{
		&chat.TextPart{Text: "earlier", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	})

	go s.runTaskNormal(context.Background(), []chat.ContentPart{&chat.TextPart{Text: "do it"}})
	<-toolStarted
	if !s.queueSteering([]chat.ContentPart{&chat.TextPart{Text: steeringText}}) {
		t.Fatal("queueSteering refused a prompt that fits")
	}
	close(releaseTool)

	drainTaskEvents(t, s, func(ev taskEvent) {
		assertNoPartTwice(t, s, fmt.Sprintf("after %T", ev))
	})

	// Everything every path was meant to contribute is there, once each.
	for _, want := range []string{"earlier", "do it", steeringText, "Let me check.", steeringAnswer} {
		if n := countText(s.Contents, want); n != 1 {
			t.Errorf("%q appears %d times in Contents, want 1: %s", want, n, summary(s.Contents))
		}
	}
}

// TestContentsInvariant_CompactedStepIsPublished covers the shape a presence
// test cannot see.
//
// A mid-task compaction replaces the conversation, and the step that resumes on
// it must still publish. Skip that publish and the resumed answer reaches
// Contents only when the task ends — a :save in between writes a file missing
// the answer the user is already watching.
func TestContentsInvariant_CompactedStepIsPublished(t *testing.T) {
	provider := &midTaskProvider{}
	// 10 tokens against a window of 100: the task-start check stays quiet, and
	// the first step's reported usage (105) crosses the 65% threshold, so the
	// compaction lands between the steps — the path under test.
	s := newAutoSummarizeTestSession(provider, 100, 10)
	s.Config.Output = io.Discard
	s.Config.SessionFile = filepath.Join(t.TempDir(), "s.alaya")
	s.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}
	serveAsk(t, s)

	var published []string
	go s.runTaskNormal(context.Background(), []chat.ContentPart{&chat.TextPart{Text: "do it"}})
	drainTaskEvents(t, s, func(ev taskEvent) {
		assertNoPartTwice(t, s, fmt.Sprintf("after %T", ev))
		if e, ok := ev.(contentsEvent); ok {
			published = append(published, partTexts(e.Contents)...)
		}
	})

	// Without this the test could pass by never reaching compaction at all.
	if n := provider.summarizeCalls(); n != 1 {
		t.Fatalf("summarizeCalls = %d, want 1 — the mid-task compaction this test is about did not run", n)
	}
	if !slices.Contains(published, "done") {
		t.Fatalf("the step that resumed on the compacted history was never published; "+
			"published texts = %v, Contents = %s", published, summary(s.Contents))
	}
}
