package session

import (
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
)

// TestSessionSavePreservesTextWithToolCalls verifies that text content parts
// are preserved when saving/loading sessions with tool calls.
func TestSessionSavePreservesTextWithToolCalls(t *testing.T) {
	var id uint64
	nextID := func() uint64 { id++; return id }

	contents := []chat.ContentPart{
		&chat.TextPart{
			Text:            "What's the weather?",
			ContentPartMeta: chat.ContentPartMeta{HistoryID: nextID(), Role: chat.RoleUser},
		},
		&chat.TextPart{
			Text:            "Let me check that for you.",
			ContentPartMeta: chat.ContentPartMeta{HistoryID: nextID(), Role: chat.RoleAssistant},
		},
		&chat.ToolInputPart{
			ID:              "call_123",
			Name:            "get_weather",
			Input:           []byte(`{"location":"SF"}`),
			ContentPartMeta: chat.ContentPartMeta{HistoryID: nextID(), Role: chat.RoleAssistant},
		},
		&chat.ToolOutputPart{
			ID:              "call_123",
			Output:          []chat.ContentPart{&chat.TextPart{Text: "Sunny, 72F"}},
			ContentPartMeta: chat.ContentPartMeta{HistoryID: nextID(), Role: chat.RoleTool},
		},
		&chat.TextPart{
			Text:            "The weather in SF is sunny and 72F.",
			ContentPartMeta: chat.ContentPartMeta{HistoryID: nextID(), Role: chat.RoleAssistant},
		},
	}

	data := &sessionData{
		sessionMeta: sessionMeta{
			MessageVersion: protocol.MessageVersion,
		},
		Contents: contents,
	}

	raw, err := formatSessionMarkdown(data)
	if err != nil {
		t.Fatalf("Failed to format session: %v", err)
	}

	t.Logf("Serialized session size: %d bytes", len(raw))

	loaded, err := parseSessionData(raw)
	if err != nil {
		t.Fatalf("Failed to parse session: %v", err)
	}

	// Verify content parts are preserved
	if len(loaded.Contents) != len(contents) {
		t.Fatalf("Content part count mismatch: got %d, want %d", len(loaded.Contents), len(contents))
	}

	// Check first assistant part (index 1) - text
	if tp, ok := loaded.Contents[1].(*chat.TextPart); ok {
		if tp.Text != "Let me check that for you." {
			t.Errorf("Assistant text mismatch: %q", tp.Text)
		}
	} else {
		t.Error("Content[1] is not a TextPart")
	}

	// Check assistant tool call (index 2)
	if tc, ok := loaded.Contents[2].(*chat.ToolInputPart); ok {
		if tc.Name != "get_weather" {
			t.Errorf("Tool name mismatch: %s", tc.Name)
		}
	} else {
		t.Error("Content[2] is not a ToolInputPart")
	}

	// Check tool result (index 3)
	if tr, ok := loaded.Contents[3].(*chat.ToolOutputPart); ok {
		if tr.ID != "call_123" {
			t.Errorf("Tool result ID mismatch: %s", tr.ID)
		}
	} else {
		t.Error("Content[3] is not a ToolOutputPart")
	}

	// Check final assistant text (index 4)
	if tp, ok := loaded.Contents[4].(*chat.TextPart); ok {
		if tp.Text != "The weather in SF is sunny and 72F." {
			t.Errorf("Final assistant text mismatch: %q", tp.Text)
		}
	} else {
		t.Error("Content[4] is not a TextPart")
	}
}
