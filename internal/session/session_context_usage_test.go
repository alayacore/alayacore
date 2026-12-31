package session

import (
	"context"
	"encoding/json"
	"path/filepath"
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
// handleTaskEvent's contextTokensEvent case: a step that reports nothing must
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

// quietAfterFirstProvider reports usage once and then goes completely quiet —
// every Usage field absent, the shape docs/context-tracking.md describes for
// providers that omit the usage chunk. It keeps the task stepping with a tool
// call, so the mid-task boundary runs again after the first compaction instead
// of the task simply ending.
type quietAfterFirstProvider struct {
	mu      sync.Mutex
	main    int
	sumCall int
}

func (p *quietAfterFirstProvider) StreamMessages(_ context.Context, history []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	isSummarize := false
	for _, part := range history {
		if tp, ok := part.(*chat.TextPart); ok && tp.Text == summarizePrompt {
			isSummarize = true
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	var events []chat.StreamEvent
	if isSummarize {
		p.sumCall++
		events = []chat.StreamEvent{
			chat.TextDeltaEvent{Delta: "SUMMARY OF EARLIER WORK", Key: "block:0"},
			chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 10, OutputTokens: 5}},
		}
	} else {
		p.main++
		// Only the first request carries numbers. Silence after that is the
		// case under test: nothing will ever lower the count on its own.
		usage := chat.Usage{}
		if p.main == 1 {
			usage = chat.Usage{InputTokens: 100, OutputTokens: 5}
		}
		if p.main <= 3 {
			events = []chat.StreamEvent{
				chat.TextDeltaEvent{Delta: "working", Key: "block:0"},
				chat.ToolInputStartEvent{ID: "c1", Name: "t", Key: "block:1"},
				chat.ToolInputDeltaEvent{ID: "c1", Delta: `{}`, Key: "block:1"},
				chat.ToolInputCompleteEvent{ID: "c1", Key: "block:1"},
				chat.StepCompleteEvent{Usage: usage, StopReason: "tool_use"},
			}
		} else {
			events = []chat.StreamEvent{
				chat.TextDeltaEvent{Delta: "done", Key: "block:0"},
				chat.StepCompleteEvent{Usage: usage},
			}
		}
	}
	return chat.Events(events...), nil
}

func (p *quietAfterFirstProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

func (p *quietAfterFirstProvider) summarizeCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sumCall
}

// TestACompactionIsNotRepeatedByStepsThatReportNoUsage pins the other half of
// the same rule. The count a silent step leaves behind describes the history
// that compaction just replaced, so it must not carry into the next boundary:
// read against the threshold it is still over, and the task would summarize the
// summary, then summarize that. Silence is what makes it stick — a provider
// still reporting numbers would drop below the threshold on its own.
func TestACompactionIsNotRepeatedByStepsThatReportNoUsage(t *testing.T) {
	provider := &quietAfterFirstProvider{}
	output := &syncOutput{}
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
			modelService: testModelService(loop, provider, 100),
			// 65% of 100, so the first step's 105 is over it and the task-start
			// check stays quiet at the 10 below.
			Config: Config{NoDelta: true, AutoSummarize: 65, Output: output,
				SessionFile: filepath.Join(t.TempDir(), "s.alaya")},
		},
		sharedState: sharedState{ContextTokens: 10, sessionCtx: context.Background()},
		runState:    runState{taskEventCh: make(chan taskEvent, 20)},
	}
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}

	runOneTask(t, session, []chat.ContentPart{&chat.TextPart{Text: "do it"}})

	if got := provider.summarizeCalls(); got != 1 {
		t.Fatalf("summarize calls = %d, want 1: the two steps after the compaction report no usage, "+
			"and a count describing the replaced history must not fire the threshold again", got)
	}
	if !containsText(session.Contents, "SUMMARY OF EARLIER WORK") {
		t.Fatalf("final contents missing the summary: %v", texts(session.Contents))
	}
	if !containsText(session.Contents, "done") {
		t.Fatalf("final contents missing the answer after the compaction: %v", texts(session.Contents))
	}
}

// TestContextTokensCountsEveryBucket pins the sum the context size is computed
// from.
//
// The four buckets are disjoint by construction: each provider reports a total
// that already includes its cached count and subtracts it before storing, so no
// token lands in two of them (docs/context-tracking.md → "Cache tokens are
// additive"). That is what makes adding them one total rather than a double
// count — and it is also why leaving one out is quiet: the number stays
// plausible, just smaller than the context the model was actually sent.
//
// The first case is the one that matters. Every bucket is non-zero and the total
// differs from any three of them by a distinct amount, so dropping any single
// bucket from the sum changes the answer. The threshold that decides
// auto-summarize reads this number, and a provider that leans on cache reads
// would look like it had room it did not have.
func TestContextTokensCountsEveryBucket(t *testing.T) {
	tests := []struct {
		name string
		u    chat.Usage
		want int64
	}{
		{"all four", chat.Usage{
			InputTokens: 900, OutputTokens: 200, CacheReadTokens: 8000, CacheCreationTokens: 500,
		}, 9600},
		{"a cache-heavy context is still a context", chat.Usage{CacheReadTokens: 8000}, 8000},
		{"nothing reported", chat.Usage{}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contextTokens(tt.u); got != tt.want {
				t.Errorf("contextTokens(%+v) = %d, want %d", tt.u, got, tt.want)
			}
		})
	}
}
