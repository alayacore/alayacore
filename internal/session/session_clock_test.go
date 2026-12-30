package session

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// blockTimeProvider streams one step of two blocks — a text block, then a tool
// call — and answers the second step with a final text, so the tool's result is
// collected before the task ends. The test drives it with a stepping clock, so
// every part's time is known exactly.
type blockTimeProvider struct {
	calls int
}

func (p *blockTimeProvider) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	p.calls++
	if p.calls == 1 {
		return chat.Events(chat.TextDeltaEvent{Delta: "hello", Key: "text"}, chat.TextCompleteEvent{Key: "text"}, chat.ToolInputStartEvent{ID: "call_1", Name: "slow", Key: "tool", Position: 2}, chat.ToolInputDeltaEvent{ID: "call_1", Delta: `{}`, Key: "tool", Position: 2}, chat.ToolInputCompleteEvent{ID: "call_1", Key: "tool", Position: 2}, chat.StepCompleteEvent{StopReason: "tool_use"}), nil
	}
	return chat.Events(chat.TextDeltaEvent{Delta: "bye", Key: "text"}, chat.TextCompleteEvent{Key: "text"}, chat.StepCompleteEvent{StopReason: "stop"}), nil
}

func (p *blockTimeProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestFramesAndPartsShareOneBlockTime: what the adapter is shown live and what
// the record stores are one value per block — the block's own time, read from
// the session's clock when the block opened (a user part: when it was
// finalized; a tool result: when the tool ended). Blocks of one step carry
// their own times, and the deltas carry none.
func TestFramesAndPartsShareOneBlockTime(t *testing.T) {
	base := time.Date(2026, 10, 14, 10, 0, 0, 0, time.UTC)
	ticks := 0
	clock := func() time.Time {
		ticks++
		return base.Add(time.Duration(ticks) * time.Second)
	}

	provider := &blockTimeProvider{}
	out := &syncOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			Config: Config{Output: out, MaxSteps: 2},
			clock:  clock,
		},
		sharedState: sharedState{histCounter: 10, outputBroken: atomic.Bool{}},
		runState:    runState{taskEventCh: make(chan taskEvent, 20)},
	}
	s.taskResultCh = make(chan taskResult, 1)

	// The session is built first so the loop can be handed the session's own
	// counter and clock rather than a pair of its own. That is not tidiness: two
	// counters would number the same blocks differently in the frames and the
	// parts, and two clocks would put a different time on each. The loop gets
	// what the session has, which is the whole reason the numbering is one
	// sequence.
	loop := chat.NewLoop(chat.LoopConfig{
		Provider: provider,
		MaxSteps: 2,
		IDs:      s.histIncAndGet,
		Clock:    clock,
		Tools: []chat.Tool{{
			Definition: chat.ToolDefinition{Name: "slow"},
			Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
				return []chat.ContentPart{&chat.TextPart{Text: "done"}}, nil
			},
		}},
	})
	s.modelService = testModelService(loop, nil, 0)
	serveSteering(t, s)

	s.runTaskNormal(context.Background(), []chat.ContentPart{&chat.TextPart{Text: "hi"}})
	contents := (<-s.taskResultCh).contents

	// Every frame that carries a block: one time per history id, and the
	// deltas carry none.
	times := map[string]string{}
	rest := strings.NewReader(out.String())
	for {
		tag, value, err := wiretest.NextFrame(rest)
		if err != nil {
			break
		}
		var meta struct {
			ID   string `json:"id"`
			Time string `json:"time"`
		}
		if json.Unmarshal([]byte(value), &meta) != nil {
			continue
		}
		switch tag {
		case wire.TagAssistantXDelta, wire.TagAssistantFDelta, wire.TagUserFDelta:
			if meta.Time != "" {
				t.Errorf("%s delta carries time %q; deltas carry none", tag, meta.Time)
			}
			continue
		case wire.TagAssistantX, wire.TagAssistantF, wire.TagUserF, wire.TagUserX:
		default:
			continue
		}
		if meta.ID == "" {
			continue
		}
		if prev, ok := times[meta.ID]; ok && prev != meta.Time {
			t.Errorf("frames of block %s carry %q and %q; one block, one time", meta.ID, prev, meta.Time)
		}
		times[meta.ID] = meta.Time
	}

	// Clock readings, in call order: the user part (1), the text block (2),
	// the tool call's block (3), the tool result (4), the next step's text (5).
	want := map[string]time.Time{
		"hi":    base.Add(1 * time.Second),
		"hello": base.Add(2 * time.Second),
		"tool":  base.Add(3 * time.Second),
		"done":  base.Add(4 * time.Second),
		"bye":   base.Add(5 * time.Second),
	}
	for _, p := range contents {
		id := strconv.FormatUint(p.GetHistoryID(), 10)
		if ft, ok := times[id]; ok {
			if got := p.GetTime().Format(time.RFC3339); got != ft {
				t.Errorf("part %d (%T): time %q, its frames carry %q", p.GetHistoryID(), p, got, ft)
			}
		}
		var label string
		switch v := p.(type) {
		case *chat.ToolInputPart:
			label = "tool"
		case *chat.ToolOutputPart:
			label = "done"
		case *chat.TextPart:
			label = v.Text
		}
		if w, ok := want[label]; ok {
			if !p.GetTime().Equal(w) {
				t.Errorf("part %q: time = %v, want %v", label, p.GetTime(), w)
			}
			delete(want, label)
		}
	}
	if len(want) != 0 {
		t.Errorf("parts never seen: %v", want)
	}
	if ticks != 5 {
		t.Errorf("clock readings = %d, want 5 (one per part born: user part, text block, tool call, tool result, next step's text)", ticks)
	}
}

// TestSummarizeFramesShareOneBlockTime: a summarize's streamed blocks carry
// their own times like any other block — the opening AX and the closing AX of
// a summary agree — even though a summarize publishes no step status.
func TestSummarizeFramesShareOneBlockTime(t *testing.T) {
	s := summarizeShapeSession(textAndReasoningProvider{})
	out := &syncOutput{}
	s.Output = out
	s.NoDelta = false

	if _, _, ok, err := s.summarizeAnswer(context.Background(), summarizeInput()); err != nil || !ok {
		t.Fatalf("summarizeAnswer: ok=%v err=%v", ok, err)
	}

	times := map[string]string{}
	rest := strings.NewReader(out.String())
	for {
		tag, value, err := wiretest.NextFrame(rest)
		if err != nil {
			break
		}
		if tag != wire.TagAssistantX {
			continue
		}
		var d struct {
			ID   string `json:"id"`
			Time string `json:"time"`
		}
		if json.Unmarshal([]byte(value), &d) != nil || d.ID == "" {
			continue
		}
		if prev, ok := times[d.ID]; ok && prev != d.Time {
			t.Errorf("AX frames of block %s carry %q and %q; want one time", d.ID, prev, d.Time)
		}
		times[d.ID] = d.Time
	}
	if len(times) == 0 {
		t.Fatal("no AX frames captured")
	}
	for id, tm := range times {
		if tm == "" {
			t.Errorf("block %s: AX frame carries no time", id)
		}
	}
}
