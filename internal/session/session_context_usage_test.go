package session

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

// usageGoesQuietProvider answers every request the same way and reports usage
// only while it is told to. The silent half models the providers
// docs/context-tracking.md describes as omitting the `usage` chunk entirely:
// the step still completes, the numbers are simply not there.
//
// This is a different shape from recordProvider's omitUsage, which zeroes the
// input tokens and still reports its output. A step with OutputTokens still
// set is not silent — the total stays above zero — so it cannot exercise the
// guard below, which is only ever reached when every field is absent.
type usageGoesQuietProvider struct {
	mu       sync.Mutex
	report   bool
	requests int
}

func (p *usageGoesQuietProvider) goQuiet() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.report = false
}

func (p *usageGoesQuietProvider) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	p.mu.Lock()
	report := p.report
	p.requests++
	p.mu.Unlock()

	usage := chat.Usage{}
	if report {
		usage = chat.Usage{InputTokens: 100, OutputTokens: 5}
	}
	return chat.Events(
		chat.TextDeltaEvent{Delta: "answer", Key: "block:0"},
		chat.TextCompleteEvent{Key: "block:0"},
		chat.StepCompleteEvent{Usage: usage},
	), nil
}

func (p *usageGoesQuietProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestAStepWithNoUsageLeavesTheContextCountAlone is the guard in
// handleTaskEvent's stepFinishEvent case: a step that reports nothing must
// leave the count where it was, not read it back as zero.
//
// The count matters because it is what the task-start threshold reads, so a
// provider that goes quiet once would otherwise switch auto-summarize off for
// the rest of the session — the same stall TestAutoSummarizeStallWhenUsageOmitted
// documents, but there the count survives because output tokens are still
// reported, and that test says nothing about this guard.
//
// The limit sits far above anything the task reports so auto-summarize never
// fires: this is about the number, not about what triggers on it.
func TestAStepWithNoUsageLeavesTheContextCountAlone(t *testing.T) {
	provider := &usageGoesQuietProvider{report: true}
	session := newAutoSummarizeTestSession(provider, 100_000, 100)

	runOneTask(t, session, []chat.ContentPart{&chat.TextPart{Text: "p1"}})
	if got := session.ContextTokens; got != 105 {
		t.Fatalf("after a step that reported usage: ContextTokens = %d, want 105", got)
	}

	provider.goQuiet()
	runOneTask(t, session, []chat.ContentPart{&chat.TextPart{Text: "p2"}})
	if got := session.ContextTokens; got != 105 {
		t.Fatalf("a step reporting no usage left ContextTokens = %d, want it to stay at 105; "+
			"a silent provider must not read as an empty context", got)
	}
}
