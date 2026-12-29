package providers

import (
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

// TestAnthropicMessagesGroupsToolResultWithFollowingUserText pins the wire rule that a
// tool_result and a text part that follows it form ONE user message.
//
// This is the exact shape a mid-task summarization produces: the summarize
// prompt is appended right after the pending tool result, so the model reads
// that result before summarizing it. Without the merge, GroupByRole would emit
// two consecutive user messages, which the Messages API rejects.
func TestAnthropicMessagesGroupsToolResultWithFollowingUserText(t *testing.T) {
	text := &chat.TextPart{Text: "working"}
	text.SetRole(chat.RoleAssistant)

	toolUse := &chat.ToolInputPart{ID: "c1", Name: "t", Input: []byte(`{}`)}
	toolUse.SetRole(chat.RoleAssistant)

	toolResult := &chat.ToolOutputPart{ID: "c1", Output: []chat.ContentPart{&chat.TextPart{Text: "file contents"}}}
	toolResult.SetRole(chat.RoleTool)

	prompt := &chat.TextPart{Text: "summarize the conversation"}
	prompt.SetRole(chat.RoleUser)

	msgs := anthropicConvertContents([]chat.ContentPart{text, toolUse, toolResult, prompt})
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2 (assistant text+tool_use, merged user): %+v", len(msgs), msgs)
	}

	last := msgs[1]
	if last.Role != string(chat.RoleUser) {
		t.Fatalf("last role = %q, want %q", last.Role, string(chat.RoleUser))
	}
	if len(last.Content) != 2 {
		t.Fatalf("last user message has %d blocks, want 2 (tool_result then text): %+v", len(last.Content), last.Content)
	}
	if last.Content[0].Type != anthropicBlockTypeToolResult {
		t.Errorf("block 0 type = %q, want %q (tool results come first)", last.Content[0].Type, anthropicBlockTypeToolResult)
	}
	if last.Content[1].Type != anthropicBlockTypeText || last.Content[1].Text != "summarize the conversation" {
		t.Errorf("block 1 = %+v, want the following text part", last.Content[1])
	}
}

// TestAnthropicMessagesSplitsAssistantAndUser turns the same rule around: a plain user
// message after an assistant message stays its own message (the merge only folds a
// user part into a tool task, never two distinct tasks).
func TestAnthropicMessagesSplitsAssistantAndUser(t *testing.T) {
	asst := &chat.TextPart{Text: "answer"}
	asst.SetRole(chat.RoleAssistant)
	user := &chat.TextPart{Text: "next question"}
	user.SetRole(chat.RoleUser)

	msgs := anthropicConvertContents([]chat.ContentPart{asst, user})
	if len(msgs) != 2 {
		t.Fatalf("messages = %d, want 2", len(msgs))
	}
	if msgs[0].Role != string(chat.RoleAssistant) || msgs[1].Role != string(chat.RoleUser) {
		t.Fatalf("roles = %q, %q; want assistant, user", msgs[0].Role, msgs[1].Role)
	}
}
