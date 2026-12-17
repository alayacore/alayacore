package providers_test

// The Anthropic-format wire sends the thinking blocks the record holds and
// nothing else: a reasoning part becomes a `thinking` block (first in the
// message, per the API), and a message that produced no reasoning gets no block.
// A part carrying the state the API issued goes back with it — a thinking block
// without its signature is refused by the API — and a redacted block goes back
// as its data alone.

import (
	"encoding/json"
	"testing"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
)

// An assistant message that produced no reasoning carries no thinking block, and
// one that did carries exactly the block it produced — first, as the API wants.
func TestAnthropicMessagesSendsNoThinkingBlockForAnAssistantMessageWithoutReasoning(t *testing.T) {
	history := []llm.ContentPart{
		&llm.TextPart{Text: "hi", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.TextPart{Text: "hello", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}},
		&llm.TextPart{Text: "again", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	}

	messages := anthropicRequestMessages(t, history)
	if len(messages) != 3 {
		t.Fatalf("messages = %d, want 3", len(messages))
	}
	for _, block := range messages[1].Content {
		if block.Type == "thinking" {
			t.Fatalf("assistant message carries an invented thinking block: %+v", messages[1].Content)
		}
	}
}

func TestAnthropicMessagesSendsTheThinkingBlockItHas(t *testing.T) {
	history := []llm.ContentPart{
		&llm.TextPart{Text: "hi", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.ReasoningPart{Text: "half a thought", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}},
		&llm.TextPart{Text: "Continue", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	}

	messages := anthropicRequestMessages(t, history)
	if len(messages) != 3 {
		t.Fatalf("messages = %d, want 3", len(messages))
	}
	first := messages[1].Content
	if len(first) == 0 || first[0].Type != "thinking" {
		t.Fatalf("first block = %+v, want the reasoning as a thinking block", first)
	}
	if first[0].Thinking != "half a thought" {
		t.Errorf("thinking = %q, want the reasoning text", first[0].Thinking)
	}
	if first[0].Signature != "" {
		t.Errorf("signature = %q, want none: this part carries no state", first[0].Signature)
	}
}

// The signature a thinking block was issued travels back on that block, and a
// redacted block travels back as its data: the state is the protocol's, replayed
// as received.
func TestAnthropicMessagesSendsTheStateItsBlocksWereIssued(t *testing.T) {
	signed := &llm.ReasoningPart{Text: "half a thought", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}}
	signed.SetState(&llm.ProtocolState{
		Protocol: protocol.ProtocolAnthropicMessages,
		Data:     json.RawMessage(`{"kind":"signature","value":"EqQBCgIYAhIM"}`),
	})
	redacted := &llm.ReasoningPart{ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}}
	redacted.SetState(&llm.ProtocolState{
		Protocol: protocol.ProtocolAnthropicMessages,
		Data:     json.RawMessage(`{"kind":"redacted","value":"opaque-block"}`),
	})

	history := []llm.ContentPart{
		&llm.TextPart{Text: "hi", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		signed,
		redacted,
		&llm.TextPart{Text: "Continue", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	}

	messages := anthropicRequestMessages(t, history)
	if len(messages) != 3 {
		t.Fatalf("messages = %d, want 3", len(messages))
	}
	blocks := messages[1].Content
	if len(blocks) != 2 {
		t.Fatalf("assistant content = %+v, want a thinking block and a redacted one", blocks)
	}
	if blocks[0].Type != "thinking" || blocks[0].Signature != "EqQBCgIYAhIM" {
		t.Errorf("thinking block = %+v, want the signature it was issued", blocks[0])
	}
	if blocks[1].Type != "redacted_thinking" || blocks[1].Data != "opaque-block" {
		t.Errorf("redacted block = %+v, want its data", blocks[1])
	}
}

// State written by another protocol is not this provider's to read: a session
// that ran on another wire and switched back carries parts tagged with that
// protocol's state, and the Anthropic request must be built from the text alone.
// Sending someone else's signature would be inventing one.
func TestAnthropicMessagesIgnoresAnotherProtocolsState(t *testing.T) {
	foreign := &llm.ReasoningPart{Text: "half a thought", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}}
	foreign.SetState(&llm.ProtocolState{
		Protocol: "google-generate-content",
		Data:     json.RawMessage(`"CskCAQ"`),
	})

	messages := anthropicRequestMessages(t, []llm.ContentPart{
		&llm.TextPart{Text: "hi", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		foreign,
		&llm.TextPart{Text: "Continue", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	})
	if len(messages) != 3 {
		t.Fatalf("messages = %d, want 3", len(messages))
	}
	block := messages[1].Content[0]
	if block.Type != "thinking" || block.Thinking != "half a thought" {
		t.Errorf("block = %+v, want the reasoning replayed as text", block)
	}
	if block.Signature != "" {
		t.Errorf("signature = %q: another protocol's state was sent as this one's", block.Signature)
	}
}
