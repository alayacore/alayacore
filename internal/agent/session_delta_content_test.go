package agent

// The AX frames mean different things on the two streams, and `NoDelta` decides
// which — while the block's opening frame is the same in both.
//
// Every text or reasoning block opens with an AX carrying the history id, the
// content kind and the message time, and no text: the start frame. It is the
// window's origin — an adapter builds the block's window from it and takes the
// row's timestamp from its time, so a fragment never creates a window and an
// adapter never reads its own clock. (The content-plane counterpart of a tool
// call's AF start.)
//
// Then the mode decides where the content rides:
//
//   - deltas on: the content arrives in Ax fragments; the AX that closes the
//     block is empty (a terminator), so the start and the close are both
//     markers around the fragments;
//   - --no-delta: no fragment is sent; the AX that closes the block carries the
//     full text;
//   - replay: one AX carries the full text (no start frame — a file has one
//     frame per part).
//
// So the invariant is "content present ⟺ fragments absent" for the frame that
// carries content — the start frame is always empty, the closing frame has the
// text exactly when there were no fragments. This file pins the producer's
// half: making the closing frames always carry the text leaves a display that
// silently keeps whatever the fragments built instead of the text the model
// produced, and making the start frame carry text (or dropping it) breaks the
// adapter's rule that only authoritative frames open windows and carry the
// message time.

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// textAndReasoningProvider streams one reasoning block and one text block, each
// opened by a fragment and closed by its complete event: the shape that puts an
// Ar/AR pair and an At/AT pair on the output stream. Positions are 1-based, and
// separate, so the two blocks are two blocks rather than one.
type textAndReasoningProvider struct{}

func (textAndReasoningProvider) StreamMessages(_ context.Context, _ []llm.ContentPart, _ []llm.ToolDefinition, _, _ string) (iter.Seq2[llm.StreamEvent, error], error) {
	return func(yield func(llm.StreamEvent, error) bool) {
		if !yield(llm.ReasoningDeltaEvent{Delta: "think", Key: "r0", Position: 1}, nil) {
			return
		}
		if !yield(llm.ReasoningCompleteEvent{Key: "r0", Position: 1}, nil) {
			return
		}
		if !yield(llm.TextDeltaEvent{Delta: "hello", Key: "t0", Position: 2}, nil) {
			return
		}
		if !yield(llm.TextCompleteEvent{Key: "t0", Position: 2}, nil) {
			return
		}
		yield(llm.StepCompleteEvent{Usage: llm.Usage{OutputTokens: 3}}, nil)
	}, nil
}

func (textAndReasoningProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestBlockFramesInBothModes runs the same task in both modes and reads the
// frames the session actually writes. Each mode asserts both directions,
// because either one alone can be satisfied by a mistake: "the closing frame
// is empty" by never sending the text at all, and "the closing frame has the
// text" by sending it there as well as in the fragments.
func TestBlockFramesInBothModes(t *testing.T) {
	for _, tc := range []struct {
		name string
		// noDelta is the flag the content half of the invariant hangs on.
		noDelta bool
	}{
		{"deltas on: the closing frames are terminators", false},
		{"--no-delta: the closing frames are the content", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Where the text has to be: in the fragments when there are fragments,
			// and in the closing frame when there are not. One value, one place —
			// that is the invariant, and asserting only one of the two places can
			// be satisfied by a mistake.
			textFragments, textComplete := "hello", ""
			reasoningFragments, reasoningComplete := "think", ""
			if tc.noDelta {
				textFragments, textComplete = "", "hello"
				reasoningFragments, reasoningComplete = "", "think"
			}

			out := &syncOutput{}
			agent := llm.NewAgent(llm.AgentConfig{Provider: textAndReasoningProvider{}, MaxSteps: 1})
			s := &Session{
				sessionConfig: sessionConfig{
					modelService:  testModelService(agent, nil, 0),
					SessionConfig: SessionConfig{Output: out, NoDelta: tc.noDelta, MaxSteps: 1},
				},
				sharedState: sharedState{histCounter: 10, outputBroken: atomic.Bool{}},
				runState:    runState{taskEventCh: make(chan taskEvent, 20)},
			}
			s.taskResultCh = make(chan []llm.ContentPart, 1)
			s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "hi"}})

			frames := readContentFrames(out.String())

			if got := strings.Join(contents(frames, axText), ""); got != textFragments {
				t.Errorf("the text delta frames carry %q, want %q", got, textFragments)
			}
			if got := strings.Join(contents(frames, axReasoning), ""); got != reasoningFragments {
				t.Errorf("the reasoning delta frames carry %q, want %q", got, reasoningFragments)
			}

			// The block's two AX frames: the empty start, then the closing one
			// (empty in delta mode, the full text in --no-delta). Both are
			// authoritative frames of one block: same id, same message time.
			assertBlockFrames(t, frames, axComplete, textComplete)
			assertBlockFrames(t, frames, arComplete, reasoningComplete)

			// The ids matter as much as the content: an adapter looks a block's
			// window up by the id its frames carry, so an AX numbered differently
			// from its fragments would open a second window for the same block,
			// and show the task twice.
			for _, pair := range []struct{ frag, complete string }{
				{axText, axComplete},
				{axReasoning, arComplete},
			} {
				fragIDs := ids(frames, pair.frag)
				completeIDs := ids(frames, pair.complete)
				if len(completeIDs) == 0 {
					t.Fatalf("%s: no AX frames to name the block", pair.complete)
				}
				for _, id := range append(append([]string{}, completeIDs...), fragIDs...) {
					if id != completeIDs[0] {
						t.Errorf("%s frames name %q, want the block's one id %q",
							pair.complete, id, completeIDs[0])
					}
				}
			}
		})
	}
}

// TestBlockStartFrameIsAlwaysSent: the empty AX that opens a block is written
// in both modes — it is the frame an adapter builds the window from, and the
// one its timestamp comes from, so it does not depend on whether fragments
// follow. It precedes the block's first fragment.
func TestBlockStartFramePrecedesTheFragments(t *testing.T) {
	out := &syncOutput{}
	agent := llm.NewAgent(llm.AgentConfig{Provider: textAndReasoningProvider{}, MaxSteps: 1})
	s := &Session{
		sessionConfig: sessionConfig{
			modelService:  testModelService(agent, nil, 0),
			SessionConfig: SessionConfig{Output: out, MaxSteps: 1},
		},
		sharedState: sharedState{histCounter: 10, outputBroken: atomic.Bool{}},
		runState:    runState{taskEventCh: make(chan taskEvent, 20)},
	}
	s.taskResultCh = make(chan []llm.ContentPart, 1)
	s.runTaskNormal(context.Background(), []llm.ContentPart{&llm.TextPart{Text: "hi"}})

	// The ordered stream, as tags: each block is AX (start), Ax* (its
	// fragments), AX (close) — the start before every fragment it opens.
	var seq []string
	rest := strings.NewReader(out.String())
	for {
		tag, value, err := wiretest.NextFrame(rest)
		if err != nil {
			break
		}
		if tag != wire.TagAssistantX && tag != wire.TagAssistantXDelta {
			continue
		}
		var d protocol.ContentData
		if json.Unmarshal([]byte(value), &d) != nil {
			continue
		}
		seq = append(seq, tag+":"+d.ID+":"+d.Text)
	}
	want := []string{
		"AX:12:", "Ax:12:think", "AX:12:",
		"AX:13:", "Ax:13:hello", "AX:13:",
	}
	if strings.Join(seq, "|") != strings.Join(want, "|") {
		t.Errorf("frame sequence = %v, want %v", seq, want)
	}
}

// frame holds the (id, content, time) of one content frame, in the order the
// session wrote it.
type frame struct{ id, content, time string }

// readContentFrames groups content frames by "tag:kind" — text and reasoning
// deltas share the Ax tag, so the content kind is part of the key.
func readContentFrames(stream string) map[string][]frame {
	out := map[string][]frame{}
	rest := strings.NewReader(stream)
	for {
		tag, value, err := wiretest.NextFrame(rest)
		if err != nil {
			return out
		}
		if tag != wire.TagAssistantXDelta && tag != wire.TagAssistantX {
			continue
		}
		var d protocol.ContentData
		if json.Unmarshal([]byte(value), &d) != nil {
			continue
		}
		key := tag + ":" + d.Type
		out[key] = append(out[key], frame{id: d.ID, content: d.Text, time: d.Time})
	}
}

// Keys for readContentFrames, so the test does not spell out "tag:kind".
const (
	axText      = wire.TagAssistantXDelta + ":" + protocol.TypeText
	axReasoning = wire.TagAssistantXDelta + ":" + protocol.TypeReasoning
	axComplete  = wire.TagAssistantX + ":" + protocol.TypeText
	arComplete  = wire.TagAssistantX + ":" + protocol.TypeReasoning
)

func contents(frames map[string][]frame, key string) []string {
	got := make([]string, 0, len(frames[key]))
	for _, f := range frames[key] {
		got = append(got, f.content)
	}
	return got
}

func ids(frames map[string][]frame, key string) []string {
	got := make([]string, 0, len(frames[key]))
	for _, f := range frames[key] {
		got = append(got, f.id)
	}
	return got
}

// assertBlockFrames checks the two AX frames of one block: an empty start
// (carrying the message time) and a closing frame with want as its text. Both
// carry the same id and the same time — the opening and closing frames of one
// block are one record.
func assertBlockFrames(t *testing.T, frames map[string][]frame, key, want string) {
	t.Helper()
	got := frames[key]
	if len(got) != 2 {
		t.Fatalf("%s: %d AX frames, want 2 (start + close): %v", key, len(got), contents(frames, key))
	}
	if got[0].content != "" {
		t.Errorf("%s: the start frame carries %q, want no text", key, got[0].content)
	}
	if got[1].content != want {
		t.Errorf("%s: the closing frame carries %q, want %q", key, got[1].content, want)
	}
	if got[0].time == "" || got[1].time == "" {
		t.Errorf("%s: frame times = %q, %q; want the message time on both", key, got[0].time, got[1].time)
	}
	if got[0].time != got[1].time {
		t.Errorf("%s: start time %q ≠ closing time %q — one block, one message time", key, got[0].time, got[1].time)
	}
	if got[0].id != got[1].id {
		t.Errorf("%s: start id %q ≠ closing id %q — one block, one window", key, got[0].id, got[1].id)
	}
}
