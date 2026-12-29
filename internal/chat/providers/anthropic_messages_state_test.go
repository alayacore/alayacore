package providers_test

// The signature an Anthropic thinking block is issued arrives on its own delta
// event and nowhere else, and it is the block's protocol state: the record keeps
// it beside the text and the next request replays it on the same block. A
// redacted block is the same fact with no text at all — its whole body is the
// data, so the state is all there is to record.

import (
	"fmt"
	"io"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/providers"
	"github.com/alayacore/alayacore/internal/protocol"
)

// thinkingStream serves one response whose thinking block is described by extra.
func thinkingStream(extra string) func(io.Writer) {
	return func(w io.Writer) {
		ev := func(f string, args ...any) { fmt.Fprintf(w, f, args...) }
		ev("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
		ev("%s", extra)
		ev("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		ev("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"42\"}}\n\n")
		ev("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
		ev("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n")
		ev("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}
}

// recordFromStream runs one step against a body and returns the record it built.
func recordFromStream(t *testing.T, body func(io.Writer)) []chat.ContentPart {
	t.Helper()
	server := newMockSSEServer(t, body)
	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	return stepRecord(t, provider)
}

func TestAnthropicMessagesSignatureReachesTheRecordAndTheNextRequest(t *testing.T) {
	record := recordFromStream(t, thinkingStream(
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n"+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"six times seven\"}}\n\n"+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"EqQBCgIYAhIM\"}}\n\n"+
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"))

	var reasoning *chat.ReasoningPart
	for _, p := range record {
		if r, ok := p.(*chat.ReasoningPart); ok {
			reasoning = r
		}
	}
	if reasoning == nil {
		t.Fatalf("no reasoning part in the record: %v", record)
	}
	if reasoning.Text != "six times seven" {
		t.Errorf("reasoning text = %q", reasoning.Text)
	}
	st := reasoning.GetState()
	if st == nil || st.Protocol != protocol.ProtocolAnthropicMessages {
		t.Fatalf("state = %+v, want the anthropic signature", st)
	}
	if want := `{"kind":"signature","value":"EqQBCgIYAhIM"}`; string(st.Data) != want {
		t.Errorf("state data = %s, want %s", st.Data, want)
	}

	// Replaying the record puts the signature back on the block it came on.
	history := make([]chat.ContentPart, 0, len(record)+1)
	history = append(history, record...)
	history = append(history, &chat.TextPart{Text: "thanks", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}})
	for _, m := range anthropicRequestMessages(t, history) {
		for _, b := range m.Content {
			if b.Type == "thinking" && b.Signature == "EqQBCgIYAhIM" {
				return
			}
		}
	}
	t.Errorf("the next request replayed no signature: %+v", anthropicRequestMessages(t, history))
}

func TestAnthropicMessagesRedactedThinkingIsRecordedAsItsData(t *testing.T) {
	record := recordFromStream(t, thinkingStream(
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"redacted_thinking\",\"data\":\"opaque-block\"}}\n\n"+
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"))

	var reasoning *chat.ReasoningPart
	for _, p := range record {
		if r, ok := p.(*chat.ReasoningPart); ok {
			reasoning = r
		}
	}
	if reasoning == nil {
		t.Fatalf("the redacted block reached the record as nothing: %v", record)
	}
	if reasoning.Text != "" {
		t.Errorf("text = %q, want none: a redacted block has no readable text", reasoning.Text)
	}
	st := reasoning.GetState()
	if st == nil {
		t.Fatal("no state: the data is the whole of a redacted block")
	}
	if want := `{"kind":"redacted","value":"opaque-block"}`; string(st.Data) != want {
		t.Errorf("state data = %s, want %s", st.Data, want)
	}

	history := make([]chat.ContentPart, 0, len(record)+1)
	history = append(history, record...)
	history = append(history, &chat.TextPart{Text: "thanks", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}})
	for _, m := range anthropicRequestMessages(t, history) {
		for _, b := range m.Content {
			if b.Type == "redacted_thinking" && b.Data == "opaque-block" {
				return
			}
		}
	}
	t.Errorf("the next request replayed no redacted block: %+v", anthropicRequestMessages(t, history))
}
