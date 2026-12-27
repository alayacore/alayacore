package agent

// The notice a cancel leaves behind is user-facing, and this is where this tree
// pins a user-facing sentence: the wording, and the claim it must not make —
// see llm.OnUnfinishedToolCalls for what the count covers.

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

func TestCancelNoticeStatesWhatTheCountIs(t *testing.T) {
	tests := []struct {
		count int
		want  string
	}{
		{1, "1 tool call was left without a result when you canceled; any still running may still complete and write"},
		{3, "3 tool calls were left without a result when you canceled; any still running may still complete and write"},
	}

	for _, tt := range tests {
		var buf bytes.Buffer
		s := &Session{
			sessionConfig: sessionConfig{
				SessionConfig: SessionConfig{Output: &buf},
			},
			sharedState: sharedState{outputBroken: atomic.Bool{}},
		}

		if err := s.handleUnfinishedToolCalls(tt.count); err != nil {
			t.Fatalf("count %d: %v", tt.count, err)
		}

		tag, value, err := wiretest.NextFrame(&buf)
		if err != nil {
			t.Fatalf("count %d: ReadFrame: %v", tt.count, err)
		}
		if tag != wire.TagSystemMsg {
			t.Fatalf("count %d: tag = %q, want a system msg", tt.count, tag)
		}
		env, err := protocol.ParseSystemMsg(value)
		if err != nil {
			t.Fatalf("count %d: ParseSystemMsg: %v", tt.count, err)
		}
		if env.Type != string(protocol.MsgTypeNotice) {
			t.Fatalf("count %d: notice type = %q, want %q", tt.count, env.Type, protocol.MsgTypeNotice)
		}
		var msg protocol.NoticeMsg
		if err := json.Unmarshal(env.Data, &msg); err != nil {
			t.Fatalf("count %d: unmarshal: %v", tt.count, err)
		}
		if msg.Text != tt.want {
			t.Errorf("count %d:\n  got  %q\n  want %q", tt.count, msg.Text, tt.want)
		}
		// The claim the count cannot carry, pinned out of the sentence.
		if strings.Contains(msg.Text, "were still running") {
			t.Errorf("count %d: the notice claims the calls were running: %q", tt.count, msg.Text)
		}
	}
}
