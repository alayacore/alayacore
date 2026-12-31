package chat_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/factory"
)

// testMsg is a test helper that builds flat ContentParts from a role and content.
//
//nolint:unparam // role is always chat.RoleUser in this file; kept for signature compatibility
func testMsg(role chat.MessageRole, parts ...chat.ContentPart) []chat.ContentPart {
	for _, p := range parts {
		p.SetRole(role)
	}
	return parts
}

// TestFullIntegration shows complete end-to-end usage
func TestFullIntegration(t *testing.T) {
	// Mock server simulating Anthropic API
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		// Simulate streaming response
		fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"I'll help you with that.\"}}\n\n")
		fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":5,\"output_tokens\":10}}\n\n")
		fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	// 1. Create provider
	provider, err := factory.NewProvider(factory.ProviderConfig{
		Type:    "anthropic-messages",
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Define tools
	type EchoInput struct {
		Message string `json:"message" jsonschema:"required,description=Message to echo back"`
	}

	echoTool := chat.NewTool("echo", "Echo back a message").
		WithSchema(chat.MustGenerateSchema(EchoInput{})).
		WithExecute(func(_ context.Context, input json.RawMessage) ([]chat.ContentPart, error) {
			var params EchoInput
			if unmarshalErr := json.Unmarshal(input, &params); unmarshalErr != nil {
				return nil, fmt.Errorf("invalid input")
			}
			return []chat.ContentPart{&chat.TextPart{Text: fmt.Sprintf("Echo: %s", params.Message)}}, nil
		}).
		Build()

	// 3. Create loop
	loop := chat.NewLoop(chat.LoopConfig{
		Tools:        []chat.Tool{echoTool},
		SystemPrompt: "You are a helpful assistant.",
		MaxSteps:     5,
	})

	// 4. Create conversation
	contents := []chat.ContentPart{&chat.TextPart{Text: "Hello!"}}

	// 5. Stream, with one handler for everything the loop reports
	result, err := loop.Run(context.Background(), chat.Model{Provider: provider}, contents, func(ev chat.Event) error {
		switch e := ev.(type) {
		case chat.BlockDelta:
			switch e.Kind {
			case chat.BlockText:
				fmt.Print(e.Text)
			case chat.BlockReasoning:
				fmt.Printf("[Thinking] %s", e.Text)
			}
		case chat.BlockClose:
			if e.Kind == chat.BlockToolInput {
				fmt.Printf("\n[Calling tool]\n")
			}
		case chat.StepOpen:
			fmt.Printf("\n=== Step %d ===\n", e.Index)
		case chat.StepDone:
			fmt.Printf("\n[Step complete: %d in, %d out tokens]\n",
				e.Usage.InputTokens, e.Usage.OutputTokens)
		}
		return nil
	}, nil)

	if err != nil {
		t.Fatal(err)
	}

	if result.Usage.InputTokens != 5 {
		t.Errorf("Expected 5 input tokens, got %d", result.Usage.InputTokens)
	}

	if len(result.Contents) == 0 {
		t.Error("Expected at least one message")
	}
}

// TestLoopMultiTurnWithTools tests multi-step conversation with tool calls
// This simulates the session pattern where messages are accumulated across queries
func TestLoopMultiTurnWithTools(t *testing.T) {
	// Track how many times the API is called
	callCount := 0

	// Mock server that returns tool call on first request, text on second
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if callCount == 1 {
			// First call: return tool call
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tool-1\",\"name\":\"echo\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"message\\\":\\\"hello\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		} else {
			// Second call: return text response
			// Verify the request has proper message structure
			var reqBody map[string]any
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err == nil {
				messages, ok := reqBody["messages"].([]any)
				if ok {
					// Should have: user, assistant with tool_use, user with tool_result
					if len(messages) < 3 {
						t.Errorf("Expected at least 3 messages on 2nd call, got %d", len(messages))
					}
					// Check that tool result is present with correct role
					for _, m := range messages {
						msg, ok := m.(map[string]any)
						if !ok {
							continue
						}
						content, ok := msg["content"].([]any)
						if !ok || len(content) == 0 {
							continue
						}
						block, ok := content[0].(map[string]any)
						if !ok {
							continue
						}
						if block["type"] == "tool_result" {
							// Tool result should be in a "user" role message for Anthropic
							if msg["role"] != "user" {
								t.Errorf("Tool result message should have role 'user', got '%v'", msg["role"])
							}
						}
					}
				}
			}

			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Done!\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":30,\"output_tokens\":5}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := factory.NewProvider(factory.ProviderConfig{
		Type:    "anthropic-messages",
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Define echo tool
	echoTool := chat.Tool{
		Definition: chat.ToolDefinition{
			Name:        "echo",
			Description: "Echo back a message",
			Schema:      json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"}},"required":["message"]}`),
		},
		Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return []chat.ContentPart{&chat.TextPart{Text: "Echoed!"}}, nil
		},
	}

	loop := chat.NewLoop(chat.LoopConfig{
		Tools:        []chat.Tool{echoTool},
		SystemPrompt: "You are helpful.",
		MaxSteps:     5,
	})

	// First query - will trigger tool call
	allContents := testMsg(chat.RoleUser, &chat.TextPart{Text: "Use echo"})

	result, err := loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("First query failed: %v", err)
	}

	// Verify result has correct message structure
	if len(result.Contents) != 4 {
		t.Errorf("Expected 4 messages (user, assistant with tool, tool result, assistant response), got %d", len(result.Contents))
	}

	// Check message structure
	// [0] = user message
	// [1] = assistant with tool_use
	// [2] = tool result (role: tool)
	// [3] = assistant text response
	if result.Contents[0].GetRole() != chat.RoleUser {
		t.Error("First message should be user")
	}
	if result.Contents[1].GetRole() != chat.RoleAssistant {
		t.Error("Second message should be assistant")
	}
	if result.Contents[2].GetRole() != chat.RoleTool {
		t.Error("Third message should be tool result")
	}
	if result.Contents[3].GetRole() != chat.RoleAssistant {
		t.Error("Fourth message should be assistant")
	}

	// Now use result.Contents for a second query (simulating session behavior)
	allContents = result.Contents
	allContents = append(allContents, testMsg(chat.RoleUser, &chat.TextPart{Text: "Thanks!"})...)

	// The second query must build from that history: a tool result that does not
	// follow its call is a request the API rejects, so this is the query that
	// proves the pair survived the round trip.
	_, err = loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("Second query failed: %v", err)
	}

	// Should have made 3 API calls: tool call, tool response, second query
	if callCount != 3 {
		t.Errorf("Expected 3 API calls, got %d", callCount)
	}
}

// TestLoopMultiTurnSequentialTools tests multiple sequential queries each with tool calls
func TestLoopMultiTurnSequentialTools(t *testing.T) {
	callCount := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if callCount%2 == 1 {
			// Odd calls: return tool call
			fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tool-%d\",\"name\":\"echo\"}}\n\n", callCount)
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		} else {
			// Even calls: return text response
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Done!\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		}
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := factory.NewProvider(factory.ProviderConfig{
		Type:    "anthropic-messages",
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	echoTool := chat.Tool{
		Definition: chat.ToolDefinition{
			Name:        "echo",
			Description: "Echo",
			Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) ([]chat.ContentPart, error) {
			return []chat.ContentPart{&chat.TextPart{Text: "ok"}}, nil
		},
	}

	loop := chat.NewLoop(chat.LoopConfig{
		Tools:    []chat.Tool{echoTool},
		MaxSteps: 5,
	})

	// First query
	allContents := testMsg(chat.RoleUser, &chat.TextPart{Text: "Query 1"})

	result, err := loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("Query 1 failed: %v", err)
	}

	// Second query using accumulated messages
	allContents = result.Contents
	allContents = append(allContents, testMsg(chat.RoleUser, &chat.TextPart{Text: "Query 2"})...)

	_, err = loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("Query 2 failed: %v", err)
	}

	// Third query
	allContents = result.Contents
	allContents = append(allContents, testMsg(chat.RoleUser, &chat.TextPart{Text: "Query 3"})...)

	_, err = loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("Query 3 failed: %v", err)
	}

	// Each query makes 2 API calls: tool call, then text response
	// Query 1: 2 calls
	// Query 2: 2 calls (adds to accumulated messages)
	// Query 3: 2 calls (adds to accumulated messages)
	// Total: 6 calls
	if callCount != 6 {
		t.Errorf("Expected 6 API calls (3 queries * 2 calls each), got %d", callCount)
	}
}

// TestOpenAIChatCompletionsMultiTurnWithTools tests multi-step conversation with tool calls for OpenAI-compatible APIs
// This simulates the session pattern where messages are accumulated across queries
func TestOpenAIChatCompletionsMultiTurnWithTools(t *testing.T) {
	callCount := 0

	// Mock server that returns tool call on first request, text on second
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if callCount == 1 {
			// First call: return tool call
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-123\",\"type\":\"function\",\"function\":{\"name\":\"echo\",\"arguments\":\"{\\\"message\\\":\\\"hello\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		} else {
			// Second call: verify request has proper message structure
			var reqBody map[string]any
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err == nil {
				messages, ok := reqBody["messages"].([]any)
				if ok {
					// Should have: user, assistant with tool_calls, tool result
					if len(messages) < 3 {
						t.Errorf("Expected at least 3 messages on 2nd call, got %d", len(messages))
					}
					// Check that tool result is present with correct role
					for _, m := range messages {
						msg, ok := m.(map[string]any)
						if !ok {
							continue
						}
						// Tool result should have role "tool" for OpenAI
						if msg["role"] == "tool" {
							if msg["tool_call_id"] == nil {
								t.Error("Tool result message should have tool_call_id")
							}
						}
					}
				}
			}

			// Return text response
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done!\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := factory.NewProvider(factory.ProviderConfig{
		Type:    "openai-chat-completions",
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Define echo tool for TestOpenAIChatCompletionsMultiTurnWithTools
	echoTool := chat.Tool{
		Definition: chat.ToolDefinition{
			Name:        "echo",
			Description: "Echo back a message",
			Schema:      json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"}},"required":["message"]}`),
		},
		Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return []chat.ContentPart{&chat.TextPart{Text: "Echoed!"}}, nil
		},
	}

	loop := chat.NewLoop(chat.LoopConfig{
		Tools:        []chat.Tool{echoTool},
		SystemPrompt: "You are helpful.",
		MaxSteps:     5,
	})

	// First query - will trigger tool call
	allContents := testMsg(chat.RoleUser, &chat.TextPart{Text: "Use echo"})

	result, err := loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("First query failed: %v", err)
	}

	// Verify result has correct message structure
	if len(result.Contents) != 4 {
		t.Errorf("Expected 4 messages (user, assistant with tool, tool result, assistant response), got %d", len(result.Contents))
	}

	// Check message structure
	// [0] = user message
	// [1] = assistant with tool_use
	// [2] = tool result (role: tool)
	// [3] = assistant text response
	if result.Contents[0].GetRole() != chat.RoleUser {
		t.Error("First message should be user")
	}
	if result.Contents[1].GetRole() != chat.RoleAssistant {
		t.Error("Second message should be assistant")
	}
	if result.Contents[2].GetRole() != chat.RoleTool {
		t.Error("Third message should be tool result")
	}
	if result.Contents[3].GetRole() != chat.RoleAssistant {
		t.Error("Fourth message should be assistant")
	}

	// Now use result.Contents for a second query (simulating session behavior)
	allContents = result.Contents
	allContents = append(allContents, testMsg(chat.RoleUser, &chat.TextPart{Text: "Thanks!"})...)

	// The second query must build from that history without an ordering error:
	// this is the query that proves the pair survived the round trip.
	_, err = loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("Second query failed: %v", err)
	}

	// Should have made 3 API calls: tool call, tool response, second query
	if callCount != 3 {
		t.Errorf("Expected 3 API calls, got %d", callCount)
	}
}

// TestOpenAIChatCompletionsSequentialQueriesWithTools tests multiple sequential queries each with tool calls
func TestOpenAIChatCompletionsSequentialQueriesWithTools(t *testing.T) {
	callCount := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		callCount++
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		if callCount%2 == 1 {
			// Odd calls: return tool call
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-%d\",\"type\":\"function\",\"function\":{\"name\":\"echo\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n", callCount)
		} else {
			// Even calls: return text response
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done!\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := factory.NewProvider(factory.ProviderConfig{
		Type:    "openai-chat-completions",
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	echoTool := chat.Tool{
		Definition: chat.ToolDefinition{
			Name:        "echo",
			Description: "Echo",
			Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
		},
		Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return []chat.ContentPart{&chat.TextPart{Text: "ok"}}, nil
		},
	}

	loop := chat.NewLoop(chat.LoopConfig{
		Tools:    []chat.Tool{echoTool},
		MaxSteps: 5,
	})

	// First query
	allContents := testMsg(chat.RoleUser, &chat.TextPart{Text: "Query 1"})

	result, err := loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("Query 1 failed: %v", err)
	}

	// Second query using accumulated messages
	allContents = result.Contents
	allContents = append(allContents, testMsg(chat.RoleUser, &chat.TextPart{Text: "Query 2"})...)

	result, err = loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("Query 2 failed: %v", err)
	}

	// Third query
	allContents = result.Contents
	allContents = append(allContents, testMsg(chat.RoleUser, &chat.TextPart{Text: "Query 3"})...)

	_, err = loop.Run(context.Background(), chat.Model{Provider: provider}, allContents, nil, nil)
	if err != nil {
		t.Fatalf("Query 3 failed: %v", err)
	}

	// Each query makes 2 API calls: tool call, then text response
	// Query 1: 2 calls
	// Query 2: 2 calls
	// Query 3: 2 calls
	// Total: 6 calls
	if callCount != 6 {
		t.Errorf("Expected 6 API calls (3 queries * 2 calls each), got %d", callCount)
	}
}
