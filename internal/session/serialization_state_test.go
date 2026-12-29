package session

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
)

// Protocol state is the half of a part's metadata that belongs to the session
// file: what a protocol handed us with a part and expects back. A frame is
// display, so the state never reaches an adapter — and the file is history, so
// dropping it there would make the conversation unreplayable.

// The state a file carries is read back byte for byte, and written again
// unchanged: what the protocol handed us is what goes back to it, not a
// re-encoding of it.
func TestSessionFileKeepsProtocolStateByteForByte(t *testing.T) {
	const (
		thinking = `"state":{"protocol":"anthropic-messages","data":{"kind":"signature","value":"EqQBCgIYAhIM"}}`
		// Data is the protocol's own encoding: this one is a string where the
		// thinking block's is an object, and neither is this layer's business.
		call = `"state":{"protocol":"anthropic-messages","data":"opaque-string"}`
	)
	path := writeSessionFile(t,
		`UX{"type":"text","text":"explain this function"}`,
		`AX{"type":"reasoning","text":"checking the file first",`+thinking+`}`,
		`AF{"call-id":"toolu_01","name":"read","input":{"path":"main.go"},`+call+`}`,
		`UF{"call-id":"toolu_01","output":[{"type":"text","text":"package main"}]}`,
	)

	data, err := loadSession(path)
	if err != nil {
		t.Fatalf("loadSession: %v", err)
	}
	if len(data.Contents) != 4 {
		t.Fatalf("loaded %d parts, want 4", len(data.Contents))
	}

	want := []struct {
		protocol string
		data     string
	}{
		{"", ""},
		{protocol.ProtocolAnthropicMessages, `{"kind":"signature","value":"EqQBCgIYAhIM"}`},
		{protocol.ProtocolAnthropicMessages, `"opaque-string"`},
		{"", ""},
	}
	for i, w := range want {
		st := data.Contents[i].GetState()
		if w.protocol == "" {
			if st != nil {
				t.Errorf("part %d carries state %+v, want none", i, st)
			}
			continue
		}
		if st == nil {
			t.Fatalf("part %d lost its state on load", i)
		}
		if st.Protocol != w.protocol || string(st.Data) != w.data {
			t.Errorf("part %d state = {%q %s}, want {%q %s}", i, st.Protocol, st.Data, w.protocol, w.data)
		}
	}

	// Writing the record back out must reproduce both states unchanged.
	out, err := formatSessionMarkdown(&sessionData{Contents: data.Contents})
	if err != nil {
		t.Fatalf("formatSessionMarkdown: %v", err)
	}
	for _, frag := range []string{thinking, call} {
		if !strings.Contains(string(out), frag) {
			t.Errorf("re-saved file lost %s\n%s", frag, out)
		}
	}
}

// The domain's protocol state and the wire's are one JSON: the state a file
// carries is written from one type and read into the other. The keys are the
// contract, so they are compared rather than trusted to stay in step.
func TestProtocolStateJSONKeysMatch(t *testing.T) {
	domain := jsonFieldNames(reflect.TypeOf(chat.ProtocolState{}))
	wire := jsonFieldNames(reflect.TypeOf(protocol.PartState{}))

	for name := range domain {
		if !wire[name] {
			t.Errorf("chat.ProtocolState serializes %q but protocol.PartState does not — the file would lose it", name)
		}
	}
	for name := range wire {
		if !domain[name] {
			t.Errorf("protocol.PartState serializes %q but chat.ProtocolState does not — a file could carry what the domain cannot hold", name)
		}
	}
	if len(domain) == 0 || len(wire) == 0 {
		t.Fatalf("reflection found no fields (domain %d, wire %d) — the guard itself is broken", len(domain), len(wire))
	}
}

// A frame is display: the adapter draws content and has no use for a signature,
// so the state stays out of it. The id argument is the same switch read the other
// way — a live history id never reaches a file, a signature never reaches a frame.
func TestContentFrameNeverCarriesProtocolState(t *testing.T) {
	part := &chat.ReasoningPart{Text: "thinking"}
	part.SetState(&chat.ProtocolState{Protocol: protocol.ProtocolAnthropicMessages, Data: []byte(`{"kind":"signature","value":"x"}`)})

	_, frame, err := contentPartJSON(part, "7")
	if err != nil {
		t.Fatalf("contentPartJSON: %v", err)
	}
	if strings.Contains(frame, "state") {
		t.Errorf("frame carries protocol state: %s", frame)
	}

	_, file, err := contentPartJSON(part, "")
	if err != nil {
		t.Fatalf("contentPartJSON (file): %v", err)
	}
	if !strings.Contains(file, `"state"`) {
		t.Errorf("file lost protocol state: %s", file)
	}
}

// Three shapes a file can carry are refused rather than loaded, because what
// survives this point is history: a protocol this build does not speak, a state
// with no payload, and a state on a part no protocol hands state out for.
func TestLoadSessionRejectsUnusableProtocolState(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{
			name: "unknown protocol",
			line: `AX{"type":"reasoning","text":"t","state":{"protocol":"no-such-protocol","data":"x"}}`,
			want: "unknown protocol",
		},
		{
			name: "no payload",
			line: `AX{"type":"reasoning","text":"t","state":{"protocol":"anthropic-messages"}}`,
			want: "carries no data",
		},
		{
			name: "on user content",
			line: `UX{"type":"text","text":"hi","state":{"protocol":"anthropic-messages","data":"x"}}`,
			want: "cannot be carried by user content",
		},
		{
			name: "on a tool result",
			line: `UF{"call-id":"c","output":[{"type":"text","text":"r"}],"state":{"protocol":"anthropic-messages","data":"x"}}`,
			want: "cannot be carried by a tool result",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeSessionFile(t, tc.line)
			_, err := loadSession(path)
			if err == nil {
				t.Fatal("loadSession accepted a state no protocol can have produced")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

// A forked session is the record's prefix, and the state travels with the parts
// it belongs to: a fork taken mid-tool-call has to be replayable on the protocol
// that produced those calls, or it is a file that loads and then cannot ask
// anything.
func TestForkKeepsProtocolState(t *testing.T) {
	reasoning := &chat.ReasoningPart{Text: "think", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: 2}}
	reasoning.SetState(&chat.ProtocolState{
		Protocol: protocol.ProtocolAnthropicMessages,
		Data:     json.RawMessage(`{"kind":"signature","value":"EqQBCgIYAhIM"}`),
	})
	s := newForkTestSession([]chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 1}},
		reasoning,
		&chat.TextPart{Text: "answer", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: 3}},
	})

	outPath := tempSessionPath(t, "fork-state")
	if _, err := s.handleFork([]string{"3", outPath}); err != nil {
		t.Fatalf("fork: %v", err)
	}
	loaded, err := loadSession(outPath)
	if err != nil {
		t.Fatalf("load forked session: %v", err)
	}
	if len(loaded.Contents) != 3 {
		t.Fatalf("forked %d parts, want 3", len(loaded.Contents))
	}
	st := loaded.Contents[1].GetState()
	if st == nil || st.Protocol != protocol.ProtocolAnthropicMessages {
		t.Fatalf("the fork lost the signature: %+v", st)
	}
	if want := `{"kind":"signature","value":"EqQBCgIYAhIM"}`; string(st.Data) != want {
		t.Errorf("forked state data = %s, want %s", st.Data, want)
	}
}
