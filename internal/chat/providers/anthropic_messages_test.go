package providers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/providers"
	"github.com/alayacore/alayacore/internal/protocol"
)

func TestAnthropicMessagesProvider(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request
		if r.Header.Get("x-api-key") != "test-key" {
			t.Error("Missing API key")
		}
		if r.Header.Get("anthropic-version") == "" {
			t.Error("Missing anthropic version")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("Cannot flush")
		}

		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_123\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Hello\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\" world\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":15}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":10,\"output_tokens\":15}}\n\n")

		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatalf("Failed to create provider: %v", err)
	}

	// Stream messages
	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Hi"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "You are helpful", "")
	if err != nil {
		t.Fatalf("Failed to stream: %v", err)
	}

	var textReceived string
	var usageReceived *chat.Usage

	all, _ := drain(events)
	for _, event := range all {
		if e, ok := event.(chat.TextDeltaEvent); ok {
			textReceived += e.Delta
		} else if e, ok := event.(chat.StepCompleteEvent); ok {
			usageReceived = &e.Usage
		}
	}

	// Verify
	if textReceived != "Hello world" {
		t.Errorf("Expected 'Hello world', got '%s'", textReceived)
	}

	if usageReceived == nil {
		t.Error("No usage received")
	} else if usageReceived.InputTokens != 10 || usageReceived.OutputTokens != 15 {
		t.Errorf("Unexpected usage: %+v", usageReceived)
	}
}

func TestAnthropicMessagesToolCallStreaming(t *testing.T) {
	// Test that tool calls are properly streamed from Anthropic
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_123\",\"name\":\"get_weather\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"location\\\":\\\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"San Francisco\\\"}\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"input_tokens\":50,\"output_tokens\":20}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "What's the weather?"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	toolCalls := streamedToolParts(events)
	stepComplete := stepEventOf(t, provider)

	if len(toolCalls) != 1 {
		t.Fatalf("Expected 1 tool call, got %d", len(toolCalls))
	}

	if toolCalls[0].Name != "get_weather" {
		t.Errorf("Expected tool name 'get_weather', got '%s'", toolCalls[0].Name)
	}

	if toolCalls[0].ID != "toolu_123" {
		t.Errorf("Expected tool call ID 'toolu_123', got '%s'", toolCalls[0].ID)
	}

	var input map[string]string
	if err := json.Unmarshal(toolCalls[0].Input, &input); err != nil {
		t.Fatalf("Failed to parse tool input: %v", err)
	}
	if input["location"] != "San Francisco" {
		t.Errorf("Expected location 'San Francisco', got '%s'", input["location"])
	}

	if stepComplete == nil {
		t.Fatal("Expected StepCompleteEvent")
	}
	if stepComplete.Usage.InputTokens != 50 {
		t.Errorf("Expected 50 input tokens, got %d", stepComplete.Usage.InputTokens)
	}
}

func TestToolInputStartEventAnthropicMessages(t *testing.T) {
	// Verify ToolInputStartEvent is emitted before ToolInputPart for Anthropic.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_abc\",\"name\":\"write\"}}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"/tmp/f.txt\\\",\"}}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"content\\\":\\\"hello\\\"}\"}}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	events, err := provider.StreamMessages(context.Background(), testMsg(chat.RoleUser, &chat.TextPart{Text: "test"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var order []string
	toolNames := make(map[string]string)
	all, _ := drain(events)
	for _, event := range all {
		switch e := event.(type) {
		case chat.ToolInputStartEvent:
			toolNames[e.ID] = e.Name
			order = append(order, fmt.Sprintf("start(%s)", e.Name))
		case chat.ToolInputCompleteEvent:
			order = append(order, fmt.Sprintf("complete(%s)", toolNames[e.ID]))
		}
	}

	if len(order) < 2 {
		t.Fatalf("Expected at least 2 events (start + complete), got %d: %v", len(order), order)
	}
	if order[0] != "start(write)" {
		t.Errorf("Expected first event to be start(write), got %s", order[0])
	}
	if order[len(order)-1] != "complete(write)" {
		t.Errorf("Expected last event to be complete(write), got %s", order[len(order)-1])
	}
}

func TestAnthropicMessagesReasoningStreaming(t *testing.T) {
	// Test that reasoning/thinking content is properly streamed
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"Let me think...\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		// Send text block
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"The answer is 42.\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10,\"output_tokens\":30}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "What is the answer?"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var reasoningText string
	var textReceived string
	var stepComplete *chat.StepCompleteEvent

	all, _ := drain(events)
	for _, event := range all {
		if e, ok := event.(chat.TextDeltaEvent); ok {
			textReceived += e.Delta
		} else if e, ok := event.(chat.ReasoningDeltaEvent); ok {
			reasoningText += e.Delta
		} else if e, ok := event.(chat.StepCompleteEvent); ok {
			stepComplete = &e
		}
	}

	if reasoningText != "Let me think..." {
		t.Errorf("Expected 'Let me think...', got '%s'", reasoningText)
	}

	if textReceived != "The answer is 42." {
		t.Errorf("Expected 'The answer is 42.', got '%s'", textReceived)
	}

	if stepComplete == nil {
		t.Fatal("Expected StepCompleteEvent")
	}

	msg := stepRecord(t, provider)
	if len(msg) != 2 {
		t.Fatalf("Expected 2 content parts, got %d", len(msg))
	}

	// First should be reasoning
	if reasonPart, ok := msg[0].(*chat.ReasoningPart); !ok {
		t.Error("First content part should be ReasoningPart")
	} else if reasonPart.Text != "Let me think..." {
		t.Errorf("Reasoning text mismatch: %s", reasonPart.Text)
	}

	// Second should be text
	if textPart, ok := msg[1].(*chat.TextPart); !ok {
		t.Error("Second content part should be TextPart")
	} else if textPart.Text != "The answer is 42." {
		t.Errorf("Text mismatch: %s", textPart.Text)
	}
}

func TestAnthropicMessagesThinkingOmittedMode(t *testing.T) {
	// The "display: omitted" mode: the thinking block has no thinking_delta
	// events and arrives as a signature_delta then immediately stop, with text
	// streaming right after it. The signature is the block's whole record — a
	// thinking block replayed without it is refused by the API, so it is a
	// reasoning part with no text rather than no part at all.

	server := newMockSSEServer(t, func(w io.Writer) {
		// Thinking block: no thinking_delta, just stop
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"abc123\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")

		// Text block streams immediately after
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"The GCD is 21.\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")

		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":10}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = provider.StreamMessages(context.Background(), testMsg(chat.RoleUser, &chat.TextPart{Text: "GCD of 1071 and 462?"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var (
		reasoningParts int
		textParts      int
		state          *chat.ProtocolState
	)
	// The task's record, assembled by chat.Loop from this provider's stream.
	for _, part := range stepRecord(t, provider) {
		switch part.(type) {
		case *chat.ReasoningPart:
			reasoningParts++
			state = part.GetState()
		case *chat.TextPart:
			textParts++
		}
	}

	// In omitted mode the server sends no thinking text, and the block is
	// recorded for the one thing it carries: its signature.
	if reasoningParts != 1 {
		t.Fatalf("Expected 1 reasoning part, got %d", reasoningParts)
	}
	if textParts != 1 {
		t.Errorf("Expected 1 text part, got %d", textParts)
	}
	if state == nil || state.Protocol != protocol.ProtocolAnthropicMessages {
		t.Errorf("Expected the anthropic protocol state on the reasoning part, got %+v", state)
	}
}

func TestAnthropicMessagesAPIError(t *testing.T) {
	// Test API error handling
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error": {"message": "Invalid API key"}}`))
	}))
	defer server.Close()

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "invalid-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Hi"})

	_, err = provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err == nil {
		t.Error("Expected error for invalid API key")
	}
}

func TestAnthropicMessagesRefusalStopReason(t *testing.T) {
	// Test Anthropic refusal stop reason handling
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_123\",\"role\":\"assistant\",\"content\":[]}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"I cannot\"}}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"}}\n\n")
	})

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Hi"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var gotError bool
	if _, iterErr := drain(events); iterErr != nil {
		gotError = true
	}

	if !gotError {
		t.Error("Expected StreamErrorEvent for refusal stop reason")
	}
}

func TestAnthropicMessagesUnknownStopReason(t *testing.T) {
	// Test Anthropic unknown stop reason handling
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_123\",\"role\":\"assistant\",\"content\":[]}}\n\n")
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Some text\"}}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"unknown_reason\"}}\n\n")
	})

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Hi"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var gotError bool
	if _, iterErr := drain(events); iterErr != nil {
		gotError = true
	}

	if !gotError {
		t.Error("Expected StreamErrorEvent for unknown stop reason")
	}
}

func TestAnthropicMessagesValidStopReasons(t *testing.T) {
	// Test that valid Anthropic stop reasons don't trigger errors
	validReasons := []string{"end_turn", "max_tokens", "stop_sequence", "tool_use", "pause_turn"}

	for _, reason := range validReasons {
		t.Run(reason, func(t *testing.T) {
			server := newMockSSEServer(t, func(w io.Writer) {
				fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_123\",\"role\":\"assistant\",\"content\":[]}}\n\n")
				fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
				fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Response\"}}\n\n")
				fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
				fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"%s\"},\"usage\":{\"output_tokens\":10}}\n\n", reason)
				fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			})

			provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
				APIKey:  "test-key",
				BaseURL: server.URL,
			})
			if err != nil {
				t.Fatal(err)
			}

			messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Hi"})

			events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
			if err != nil {
				t.Fatal(err)
			}

			all, iterErr := drain(events)
			var gotError bool
			if iterErr != nil {
				gotError = true
			}
			var gotStepComplete bool
			var gotStopReason string
			for _, event := range all {
				if e, ok := event.(chat.StepCompleteEvent); ok {
					gotStepComplete = true
					gotStopReason = e.StopReason
				}
			}

			if gotError {
				t.Errorf("Should not get error for valid stop reason '%s'", reason)
			}
			if !gotStepComplete {
				t.Errorf("Expected StepCompleteEvent for valid stop reason '%s'", reason)
			}
			if gotStopReason != reason {
				t.Errorf("Expected StopReason=%q, got %q", reason, gotStopReason)
			}
		})
	}
}

func TestAnthropicMessagesWithTools(t *testing.T) {
	// Test that tools are properly sent to Anthropic API
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request body
		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Error(err)
			return
		}

		tools, ok := reqBody["tools"].([]any)
		if !ok || len(tools) != 1 {
			t.Error("Expected 1 tool in request")
		}

		tool, ok := tools[0].(map[string]any)
		if !ok || tool["name"] != "test_tool" {
			t.Error("Expected tool name 'test_tool'")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Done.\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Use the tool"})

	tools := []chat.ToolDefinition{
		{
			Name:        "test_tool",
			Description: "A test tool",
			Schema:      json.RawMessage(`{"type":"object","properties":{"input":{"type":"string"}}}`),
		},
	}

	events, err := provider.StreamMessages(context.Background(), messages, tools, "", "")
	if err != nil {
		t.Fatal(err)
	}

	drain(events)
}

func TestAnthropicMessagesToolResultMessageFormat(t *testing.T) {
	// Test that tool result messages are properly formatted for Anthropic API
	// Tool results must be in a "user" role message, not "tool" role
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request body
		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Error(err)
			return
		}

		messages, ok := reqBody["messages"].([]any)
		if !ok {
			t.Fatal("Expected messages array")
		}

		// Should have: user message, assistant with tool_use, user with tool_result
		if len(messages) < 3 {
			t.Fatalf("Expected at least 3 messages, got %d", len(messages))
		}

		// Check assistant message has tool_use
		assistantMsg, ok := messages[1].(map[string]any)
		if !ok || assistantMsg["role"] != "assistant" {
			t.Fatal("Expected second message to be assistant")
		}

		// Check tool result message is "user" role (not "tool")
		toolResultMsg, ok := messages[2].(map[string]any)
		if !ok {
			t.Fatal("Expected third message to be an object")
		}
		if toolResultMsg["role"] != "user" {
			t.Errorf("Expected tool result message role to be 'user', got '%v'", toolResultMsg["role"])
		}

		// Check content has tool_result type
		content, ok := toolResultMsg["content"].([]any)
		if !ok || len(content) == 0 {
			t.Fatal("Expected tool result message to have content")
		}
		firstContent, ok := content[0].(map[string]any)
		if !ok || firstContent["type"] != "tool_result" {
			t.Errorf("Expected content type 'tool_result', got '%v'", firstContent["type"])
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Done.\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":20,\"output_tokens\":5}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a conversation with tool call and result
	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Use the tool"})
	messages = append(messages, testMsg(chat.RoleAssistant,
		&chat.ToolInputPart{ID: "tool-123", Name: "test_tool", Input: json.RawMessage(`{"input": "value"}`)},
	)...)
	messages = append(messages, testMsg(chat.RoleTool,
		&chat.ToolOutputPart{ID: "tool-123", Output: []chat.ContentPart{&chat.TextPart{Text: "Tool executed successfully"}}},
	)...)

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	if _, iterErr := drain(events); iterErr != nil {
		t.Fatalf("Stream error: %v", iterErr)
	}
}

func TestAnthropicMessagesMultiToolCall(t *testing.T) {
	// Test multiple tool calls in a single response
	server := newMockSSEServer(t, func(w io.Writer) {
		// First tool call
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tool-1\",\"name\":\"get_weather\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"city\\\":\\\"NYC\\\"}\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")

		// Second tool call
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tool-2\",\"name\":\"get_weather\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"city\\\":\\\"LA\\\"}\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")

		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Get weather for NYC and LA"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	toolCalls := streamedToolParts(events)

	if len(toolCalls) != 2 {
		t.Fatalf("Expected 2 tool calls, got %d", len(toolCalls))
	}

	if toolCalls[0].ID != "tool-1" {
		t.Errorf("Expected tool call ID 'tool-1', got '%s'", toolCalls[0].ID)
	}
	if toolCalls[0].Name != "get_weather" {
		t.Errorf("Expected tool name 'get_weather', got '%s'", toolCalls[0].Name)
	}

	if toolCalls[1].ID != "tool-2" {
		t.Errorf("Expected tool call ID 'tool-2', got '%s'", toolCalls[1].ID)
	}
}

func TestAnthropicMessagesToolResultError(t *testing.T) {
	// Test that tool result errors are properly formatted
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request body
		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Error(err)
			return
		}

		messages, ok := reqBody["messages"].([]any)
		if !ok {
			t.Fatal("Expected messages array")
		}

		// Find tool result and check is_error field
		for _, m := range messages {
			msg, ok := m.(map[string]any)
			if !ok || msg["role"] != "user" {
				continue
			}
			content, ok := msg["content"].([]any)
			if !ok || len(content) == 0 {
				continue
			}
			block, ok := content[0].(map[string]any)
			if !ok || block["type"] != "tool_result" {
				continue
			}
			// Check is_error is true
			if block["is_error"] != true {
				t.Error("Expected is_error to be true for error tool result")
			}
			break
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"I see the error.\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Conversation with error tool result
	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Use the tool"})
	messages = append(messages, testMsg(chat.RoleAssistant,
		&chat.ToolInputPart{ID: "tool-123", Name: "test_tool", Input: json.RawMessage(`{}`)},
	)...)
	messages = append(messages, testMsg(chat.RoleTool,
		&chat.ToolOutputPart{ID: "tool-123", Output: []chat.ContentPart{&chat.TextPart{Text: "Something went wrong"}}, IsError: true},
	)...)

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	if _, iterErr := drain(events); iterErr != nil {
		t.Fatalf("Stream error: %v", iterErr)
	}
}

// ============================================================================
// Reasoning config merge tests — data-driven via model.conf reasoning_N
// ============================================================================
//
// These tests replace the previous hardcoded thinking/output_config
// behavior. Now thinking-related wire fields are NOT emitted unless the
// user supplies a reasoning_N JSON block for the current level. The
// provider merges those blocks into the request body verbatim, so a
// provider's specific vocabulary lives in model.conf rather than in the
// binary.
//
// Anthropic uses output_config.effort; the OpenAI shape is exercised in
// openai_chat_completions_test.go.

// TestAnthropicMessagesNoReasoningConfig verifies that with no reasoning_N
// configured, the request body has neither thinking nor output_config.
// This is the new default behavior — letting the server pick its own
// defaults instead of always sending a synthetic {"type":"disabled"}.
func TestAnthropicMessagesNoReasoningConfig(t *testing.T) {
	var requestBody map[string]any
	server := newReasoningCaptureServer(t, &requestBody,
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"content\":[]}}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	)

	for _, level := range []int{0, 1, 2} {
		provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
			ReasoningLevel: chat.NewReasoningLevel(level),
			APIKey:         "test-key",
			BaseURL:        server.URL,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Intentionally no SetReasoningConfigs.

		messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Hi"})
		events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		drain(events)

		if _, ok := requestBody["thinking"]; ok {
			t.Errorf("level %d: thinking should NOT appear when reasoning_N is unset", level)
		}
		if _, ok := requestBody["output_config"]; ok {
			t.Errorf("level %d: output_config should NOT appear when reasoning_N is unset", level)
		}
	}
}

// TestAnthropicMessagesReasoningConfigMerged verifies that the user's
// reasoning_N JSON is merged into the request body at the matching
// reasoning level. Level 1 in the test uses output_config.effort="high"
// — the canonical Anthropic shape.
func TestAnthropicMessagesReasoningConfigMerged(t *testing.T) {
	var requestBody map[string]any
	server := newReasoningCaptureServer(t, &requestBody,
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"content\":[]}}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	)

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		ReasoningLevel: chat.NewReasoningLevel(1),
		APIKey:         "test-key",
		BaseURL:        server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	provider.SetReasoningConfigs(map[int]json.RawMessage{
		0: json.RawMessage(`{"thinking":{"type":"disabled"}}`),
		1: json.RawMessage(`{"thinking":{"type":"enabled"},"output_config":{"effort":"high"}}`),
		2: json.RawMessage(`{"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}`),
	})

	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Hi"})
	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	drain(events)

	thinking, ok := requestBody["thinking"].(map[string]any)
	if !ok {
		t.Fatal("thinking should be present from reasoning-1 config")
	}
	if thinking["type"] != "enabled" {
		t.Errorf("thinking.type = %v, want enabled", thinking["type"])
	}
	oc, ok := requestBody["output_config"].(map[string]any)
	if !ok {
		t.Fatal("output_config should be present from reasoning-1 config")
	}
	if oc["effort"] != "high" {
		t.Errorf("output_config.effort = %v, want high", oc["effort"])
	}
}

// TestAnthropicMessagesReasoningConfigMax verifies reasoning level 2 picks up
// reasoning-2's effort="max" payload.
func TestAnthropicMessagesReasoningConfigMax(t *testing.T) {
	var requestBody map[string]any
	server := newReasoningCaptureServer(t, &requestBody,
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"role\":\"assistant\",\"content\":[]}}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	)

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		ReasoningLevel: chat.NewReasoningLevel(2),
		APIKey:         "test-key",
		BaseURL:        server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	provider.SetReasoningConfigs(map[int]json.RawMessage{
		2: json.RawMessage(`{"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}`),
	})

	messages := testMsg(chat.RoleUser, &chat.TextPart{Text: "Hi"})
	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	drain(events)

	oc, ok := requestBody["output_config"].(map[string]any)
	if !ok {
		t.Fatal("output_config should be present from reasoning-2 config")
	}
	if oc["effort"] != "max" {
		t.Errorf("output_config.effort = %v, want max", oc["effort"])
	}
}
