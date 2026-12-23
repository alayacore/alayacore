package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// TestStepClockIsSharedByEchoAndRecord pins the reason Session.stepStartedAt
// exists: the timestamp a frame is echoed with and the one persisted on the
// part come from the same clock, so a reloaded message shows the time it was
// shown live — not a second time.Now() taken after the step's tools ran.
func TestStepClockIsSharedByEchoAndRecord(t *testing.T) {
	s := &Session{sessionConfig: sessionConfig{modelService: &modelService{}}}
	stamp := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	s.stepStartedAt = stamp

	if got, want := s.wireMetaNow(7).Time, stamp.Format(time.RFC3339); got != want {
		t.Errorf("echo time = %q, want the step clock %q", got, want)
	}

	part := &llm.TextPart{Text: "hi"}
	s.stampParts([]llm.ContentPart{part})
	if !part.GetTime().Equal(stamp) {
		t.Errorf("recorded time = %v, want the step clock %v", part.GetTime(), stamp)
	}
}

// TestStepClockFallsBackWhenUnset: a Session with no step in flight has no
// step clock, so both sides fall back to the clock at the moment of use rather
// than producing a zero time. (A real step always stamps one: onBeforeSend for
// a user prompt, stampStepClock for a summarize.)
func TestStepClockFallsBackWhenUnset(t *testing.T) {
	s := &Session{sessionConfig: sessionConfig{modelService: &modelService{}}}

	if s.wireMetaNow(1).Time == "" {
		t.Error("echo time is empty with no step clock; want a fallback timestamp")
	}
	part := &llm.TextPart{Text: "hi"}
	s.stampParts([]llm.ContentPart{part})
	if part.GetTime().IsZero() {
		t.Error("recorded time is zero with no step clock; want a fallback timestamp")
	}
}

// TestSummarizeFramesShareOneStepTime: a summarize has no OnBeforeSend (that
// hook is the user prompt's history rewrite, and providing it would make a cut
// summarize resumable), but its frames still carry one message time: the step
// clock is stamped at the step's start. So the AX that opens the summary's
// block and the AX that closes it agree — the window the start frame opened
// does not have its timestamp moved when the block ends.
func TestSummarizeFramesShareOneStepTime(t *testing.T) {
	s := summarizeShapeSession(textAndReasoningProvider{})
	out := &syncOutput{}
	s.Output = out
	s.NoDelta = false

	if _, _, ok, err := s.summarizeAnswer(context.Background(), summarizeInput()); err != nil || !ok {
		t.Fatalf("summarizeAnswer: ok=%v err=%v", ok, err)
	}

	var times []string
	rest := strings.NewReader(out.String())
	for {
		tag, value, err := wiretest.NextFrame(rest)
		if err != nil {
			break
		}
		if tag != wire.TagAssistantX {
			continue
		}
		var d protocol.ContentData
		if json.Unmarshal([]byte(value), &d) != nil || d.Type != protocol.TypeText {
			continue
		}
		times = append(times, d.Time)
	}
	if len(times) != 2 {
		t.Fatalf("AX text frames = %d, want 2 (start and close): %v", len(times), times)
	}
	if times[0] == "" || times[0] != times[1] {
		t.Errorf("summary block times = %v, want one non-empty time on both frames", times)
	}
}

// TestContentFrameRejectsAKindOnTheWrongSide: the tag names the side and the
// item names the kind, so a kind on the wrong side is rejected rather than
// stored — otherwise a reasoning item sent under UX would be a user-role part
// in memory but assistant content in the file (contentPartJSON writes a
// ReasoningPart as AX whatever its role). The same rule covers a tool result's
// nested items, which are model input too.
func TestContentFrameRejectsAKindOnTheWrongSide(t *testing.T) {
	cases := []struct {
		name    string
		tag     string
		body    string
		wantErr bool
	}{
		{"reasoning under UX", wire.TagUserX, `{"type":"reasoning","text":"x"}`, true},
		{"image under AX", wire.TagAssistantX, `{"type":"image","uri":"x"}`, true},
		{"video under AX", wire.TagAssistantX, `{"type":"video","uri":"x"}`, true},
		{"text under UX", wire.TagUserX, `{"type":"text","text":"x"}`, false},
		{"image under UX", wire.TagUserX, `{"type":"image","uri":"x"}`, false},
		{"reasoning under AX", wire.TagAssistantX, `{"type":"reasoning","text":"x"}`, false},
		{"text under AX", wire.TagAssistantX, `{"type":"text","text":"x"}`, false},
		{"reasoning in a tool result", wire.TagUserF,
			`{"call-id":"t1","output":[{"type":"reasoning","text":"x"}]}`, true},
		{"image in a tool result", wire.TagUserF,
			`{"call-id":"t1","output":[{"type":"image","uri":"x"}]}`, false},
		{"text in a tool result", wire.TagUserF,
			`{"call-id":"t1","output":[{"type":"text","text":"x"}]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := contentPartFromJSON(tc.tag, []byte(tc.body))
			if (err != nil) != tc.wantErr {
				t.Errorf("contentPartFromJSON(%s, %s) err = %v, wantErr = %v", tc.tag, tc.body, err, tc.wantErr)
			}
		})
	}
}

// TestContentFrameRejectsAnUnknownKind pins the contract stated in
// protocol/kinds.go: the core has no part type to hold a kind it does not model
// (ContentPart is a sealed set), so an unknown kind is rejected rather than
// silently dropped. An adapter degrades instead — skip or label — but the core
// fails closed, because a value that becomes history has to mean something. A
// silent drop here would be the worse failure: the frame would vanish with no
// trace, and the conversation would differ from the one the model was sent.
func TestContentFrameRejectsAnUnknownKind(t *testing.T) {
	cases := []struct {
		name string
		tag  string
		body string
	}{
		{"unknown kind under UX", wire.TagUserX, `{"type":"holo","text":"x"}`},
		{"unknown kind under AX", wire.TagAssistantX, `{"type":"holo","text":"x"}`},
		{"unknown kind in a tool result", wire.TagUserF,
			`{"call-id":"t1","output":[{"type":"holo"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := contentPartFromJSON(tc.tag, []byte(tc.body)); err == nil {
				t.Errorf("contentPartFromJSON(%s, %s) accepted an unknown kind instead of rejecting it", tc.tag, tc.body)
			}
		})
	}
}
