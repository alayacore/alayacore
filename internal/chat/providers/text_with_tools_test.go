package providers_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/providers"
)

// TestTextWithToolCalls verifies that when an assistant responds with both
// text content AND tool calls, both are preserved in the StepCompleteEvent
func TestTextWithToolCalls(t *testing.T) {
	// Create mock server that returns text + tool call
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)

		// OpenAI-style response: text followed by tool call
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Let me help\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\" with that.\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_123\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"location\\\":\\\"SF\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":20}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")

		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatalf("Failed to create provider: %v", err)
	}

	// Stream messages
	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "What's the weather?"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "You are helpful", "")
	if err != nil {
		t.Fatalf("Failed to stream: %v", err)
	}

	var textReceived strings.Builder
	var stepComplete *chat.StepCompleteEvent

	all, _ := drain(events)
	for _, event := range all {
		if e, ok := event.(chat.TextDeltaEvent); ok {
			textReceived.WriteString(e.Delta)
		} else if e, ok := event.(chat.StepCompleteEvent); ok {
			stepComplete = &e
		}
	}

	// Verify streaming text
	if textReceived.String() != "Let me help with that." {
		t.Errorf("Expected streaming text 'Let me help with that.', got '%s'", textReceived.String())
	}

	if stepComplete == nil {
		t.Fatal("No StepCompleteEvent received")
	}

	// Verify the recorded task holds both text AND the tool call. The record is
	// assembled by chat.Loop from the stream, so it is taken from a real step.
	msg := stepRecord(t, provider)

	hasText := false
	hasToolCall := false
	for _, part := range msg {
		switch p := part.(type) {
		case *chat.TextPart:
			hasText = true
			if p.Text != "Let me help with that." {
				t.Errorf("TextPart content mismatch: %q", p.Text)
			}
		case *chat.ToolInputPart:
			hasToolCall = true
		}
	}

	if !hasText {
		t.Error("the record has no TextPart: the text is lost when tool calls are present")
	}
	if !hasToolCall {
		t.Error("the record has no ToolInputPart")
	}
}
