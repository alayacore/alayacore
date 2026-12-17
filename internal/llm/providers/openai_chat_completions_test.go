package providers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/llm/providers"
)

func TestOpenAIChatCompletionsProvider(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("Missing API key")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("Cannot flush")
		}

		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\" there\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"!\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n\n")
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
	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "You are helpful", "")
	if err != nil {
		t.Fatalf("Failed to stream: %v", err)
	}

	var textReceived string

	for event := range events {
		if e, ok := event.(llm.TextDeltaEvent); ok {
			textReceived += e.Delta
		}
	}

	// Verify
	if textReceived != "Hello there!" {
		t.Errorf("Expected 'Hello there!', got '%s'", textReceived)
	}
}

func TestOpenAIChatCompletionsProviderMultiLineData(t *testing.T) {
	// Regression test: some providers split a JSON event's data across
	// multiple "data:" lines (legal per the SSE spec). The scanner must
	// join them into a single event — the previous per-line emission
	// parsed each fragment as its own event, failing JSON parsing.
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello there\"},\n")
		fmt.Fprint(w, "data: \"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatalf("Failed to create provider: %v", err)
	}

	events, err := provider.StreamMessages(context.Background(), testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"}), nil, "", "")
	if err != nil {
		t.Fatalf("Failed to stream: %v", err)
	}

	var textReceived string
	for event := range events {
		if e, ok := event.(llm.TextDeltaEvent); ok {
			textReceived += e.Delta
		}
	}

	if textReceived != "Hello there" {
		t.Errorf("Expected 'Hello there', got '%s'", textReceived)
	}
}

func TestToolCallStreaming(t *testing.T) {
	// Test that tool calls are properly streamed
	server := newMockSSEServer(t, func(w io.Writer) {
		// Send tool call
		toolCall := map[string]any{
			"choices": []any{
				map[string]any{
					"delta": map[string]any{
						"tool_calls": []any{
							map[string]any{
								"id":   "call-123",
								"type": "function",
								"function": map[string]any{
									"name":      "test_tool",
									"arguments": "{\"arg\":\"value\"}",
								},
							},
						},
					},
				},
			},
		}
		data, err := json.Marshal(toolCall)
		if err != nil {
			t.Errorf("Failed to marshal toolCall: %v", err)
			return
		}
		fmt.Fprintf(w, "data: %s\n\n", string(data))
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "test"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	toolCalls := streamedToolParts(events)

	if len(toolCalls) != 1 {
		t.Fatalf("Expected 1 tool call, got %d", len(toolCalls))
	}

	if toolCalls[0].Name != "test_tool" {
		t.Errorf("Expected tool name 'test_tool', got '%s'", toolCalls[0].Name)
	}

	if toolCalls[0].ID != "call-123" {
		t.Errorf("Expected tool call ID 'call-123', got '%s'", toolCalls[0].ID)
	}

	// Verify arguments are properly unquoted and can be unmarshaled
	var args struct {
		Arg string `json:"arg"`
	}
	if err := json.Unmarshal(toolCalls[0].Input, &args); err != nil {
		t.Errorf("Failed to unmarshal tool call arguments: %v (input was: %s)", err, toolCalls[0].Input)
	}
	if args.Arg != "value" {
		t.Errorf("Expected arg 'value', got '%s'", args.Arg)
	}
}

func TestToolCallStreamingRawJSONArguments(t *testing.T) {
	// Regression test: some OpenAI-compatible providers send tool call
	// arguments as raw JSON objects (not JSON-string-encoded literals).
	// unquoteToolArg must fall back to the raw bytes instead of dropping
	// the fragment — otherwise every tool call from such providers would
	// complete with an empty input.
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-raw\",\"type\":\"function\",\"function\":{\"name\":\"read-file\",\"arguments\":\"\"}}]}}]}\n\n")
		// Raw JSON object chunk (no surrounding quotes).
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"\",\"function\":{\"arguments\":{\"path\":\"/tmp/f.txt\"}}}]}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	events, err := provider.StreamMessages(context.Background(), testMsg(llm.RoleUser, &llm.TextPart{Text: "read /tmp/f.txt"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	toolCalls := streamedToolParts(events)

	if len(toolCalls) != 1 {
		t.Fatalf("Expected 1 tool call, got %d", len(toolCalls))
	}

	// The raw-JSON fragment must be preserved, not dropped.
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(toolCalls[0].Input, &args); err != nil {
		t.Fatalf("Failed to unmarshal tool call arguments: %v (input was: %s)", err, toolCalls[0].Input)
	}
	if args.Path != "/tmp/f.txt" {
		t.Errorf("Expected path '/tmp/f.txt', got %q (input was: %s)", args.Path, toolCalls[0].Input)
	}
}

func TestToolCallStreamingChunked(t *testing.T) {
	// Test that tool calls with chunked arguments are properly accumulated
	// This simulates Qwen and other providers that split arguments across multiple deltas
	// Important: subsequent chunks have empty "id" but correct "index"
	server := newMockSSEServer(t, func(w io.Writer) {
		// First chunk: name + id + index (arguments empty)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-456\",\"type\":\"function\",\"function\":{\"name\":\"execute-command\",\"arguments\":\"\"}}]}}]}\n\n")
		// Subsequent chunks: arguments are raw JSON fragments (not quoted strings)
		// The API sends the JSON object being built up piece by piece
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"\",\"function\":{\"arguments\":\"{\\\"command\\\": \\\"uname -a\\\"}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Run uname -a"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	toolCalls := streamedToolParts(events)

	if len(toolCalls) != 1 {
		t.Fatalf("Expected 1 tool call, got %d", len(toolCalls))
	}

	if toolCalls[0].Name != "execute-command" {
		t.Errorf("Expected tool name 'execute-command', got '%s'", toolCalls[0].Name)
	}

	// Verify arguments were accumulated and can be unmarshaled
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(toolCalls[0].Input, &args); err != nil {
		t.Errorf("Failed to unmarshal tool call arguments: %v (input was: %s)", err, toolCalls[0].Input)
	}
	if args.Command != "uname -a" {
		t.Errorf("Expected command 'uname -a', got '%s'", args.Command)
	}
}

func TestToolCallStreamingWithNullArguments(t *testing.T) {
	// Regression test: some providers send "arguments": null as a no-op chunk.
	// This should be silently ignored, not appended to the accumulated arguments.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)

		// First chunk: name + id + index
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-789\",\"type\":\"function\",\"function\":{\"name\":\"read-file\",\"arguments\":\"\"}}]}}]}\n\n")
		// Second chunk: valid arguments
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"\",\"function\":{\"arguments\":\"{\\\"path\\\": \\\"README.md\\\"}\"}}]}}]}\n\n")
		// Third chunk: provider sends null as a no-op
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"\",\"function\":{\"arguments\":null}}]}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")

		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Read README"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	toolCalls := streamedToolParts(events)

	if len(toolCalls) != 1 {
		t.Fatalf("Expected 1 tool call, got %d", len(toolCalls))
	}

	// Verify arguments are valid JSON without trailing "null"
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(toolCalls[0].Input, &args); err != nil {
		t.Fatalf("Failed to unmarshal tool call arguments: %v (input was: %s)", err, toolCalls[0].Input)
	}
	if args.Path != "README.md" {
		t.Errorf("Expected path 'README.md', got '%s'", args.Path)
	}
}

func TestToolInputStartEventOpenAIChatCompletions(t *testing.T) {
	// Verify ToolInputStartEvent is emitted before ToolInputPart for OpenAI.
	// This allows the UI to show a tool window immediately when the tool name
	// is known, before the potentially large arguments finish streaming.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		// Chunk 1: tool name + id (empty arguments)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call-999\",\"type\":\"function\",\"function\":{\"name\":\"write-file\",\"arguments\":\"\"}}]}}]}\n\n")
		flusher.Flush()
		// Chunk 2: arguments part 1
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"path\\\":\\\"/tmp/f.txt\\\",\"}}]}}]}\n\n")
		flusher.Flush()
		// Chunk 3: arguments part 2
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"content\\\":\\\"hello\\\"}\"}}]}}]}\n\n")
		flusher.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	events, err := provider.StreamMessages(context.Background(), testMsg(llm.RoleUser, &llm.TextPart{Text: "test"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var order []string
	toolNames := make(map[string]string)
	for event := range events {
		switch e := event.(type) {
		case llm.ToolInputStartEvent:
			toolNames[e.ID] = e.Name
			order = append(order, fmt.Sprintf("start(%s)", e.Name))
		case llm.ToolInputCompleteEvent:
			order = append(order, fmt.Sprintf("complete(%s)", toolNames[e.ID]))
		}
	}

	if len(order) < 2 {
		t.Fatalf("Expected at least 2 events (start + complete), got %d: %v", len(order), order)
	}
	if order[0] != "start(write-file)" {
		t.Errorf("Expected first event to be start(write-file), got %s", order[0])
	}
	if order[len(order)-1] != "complete(write-file)" {
		t.Errorf("Expected last event to be complete(write-file), got %s", order[len(order)-1])
	}
}

func TestOpenAIChatCompletionsContentFilter(t *testing.T) {
	// Test OpenAI content_filter finish reason handling
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Some content\"}}]}\n\n")
		// Then content_filter
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"\"},\"finish_reason\":\"content_filter\"}]}\n\n")
	})

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var gotError bool
	for _, iterErr := range events {
		if iterErr != nil {
			gotError = true
		}
	}

	if !gotError {
		t.Error("Expected StreamErrorEvent for content_filter finish reason")
	}
}

func TestOpenAIChatCompletionsLengthFinishReason(t *testing.T) {
	// Test OpenAI length finish reason (should NOT error - it's valid)
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Truncated\"},\"finish_reason\":\"length\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var gotError bool
	var gotStepComplete bool
	var gotStopReason string
	for event, iterErr := range events {
		if iterErr != nil {
			gotError = true
		}
		if e, ok := event.(llm.StepCompleteEvent); ok {
			gotStepComplete = true
			gotStopReason = e.StopReason
		}
	}

	if gotError {
		t.Error("Should not get error for 'length' finish reason at provider level")
	}
	if !gotStepComplete {
		t.Error("Expected StepCompleteEvent for 'length' finish reason")
	}
	if gotStopReason != "length" {
		t.Errorf("Expected StopReason=%q, got %q", "length", gotStopReason)
	}
}

func TestOpenAIChatCompletionsAPIError(t *testing.T) {
	// Test OpenAI API error handling
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error": {"message": "Rate limit exceeded"}}`))
	}))
	defer server.Close()

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})

	_, err = provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err == nil {
		t.Error("Expected error for rate limit")
	}
}

func TestOpenAIChatCompletionsNetworkError(t *testing.T) {
	// Test OpenAI network_error finish reason handling
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Partial\"}}]}\n\n")
		// Then send network_error
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"\"},\"finish_reason\":\"network_error\"}]}\n\n")
	})

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var gotError bool
	for _, iterErr := range events {
		if iterErr != nil {
			gotError = true
		}
	}

	if !gotError {
		t.Error("Expected StreamErrorEvent for network_error finish reason")
	}
}

func TestOpenAIChatCompletionsWithSystemPrompt(t *testing.T) {
	// Test that system prompt is included in OpenAI requests
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request body
		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Error(err)
			return
		}

		messages, ok := reqBody["messages"].([]any)
		if !ok || len(messages) == 0 {
			t.Error("Expected messages array")
		}

		// First message should be system
		firstMsg, ok := messages[0].(map[string]any)
		if !ok || firstMsg["role"] != "system" {
			t.Error("Expected first message to be system")
		}
		if firstMsg["content"] != "You are helpful" {
			t.Errorf("Expected system content 'You are helpful', got '%v'", firstMsg["content"])
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "You are helpful", "")
	if err != nil {
		t.Fatal(err)
	}

	for range events {
		// Drain the channel
	}
}

func TestOpenAIChatCompletionsWithReasoning(t *testing.T) {
	// Test OpenAI provider with reasoning support (DeepSeek, Qwen, etc.)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)

		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"Analyzing...\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\" computing...\"}}]}\n\n")
		// Then regular content
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Result: 123.\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")

		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Calculate"})

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var reasoningText string
	var textReceived string
	var stepComplete *llm.StepCompleteEvent

	for event := range events {
		if e, ok := event.(llm.TextDeltaEvent); ok {
			textReceived += e.Delta
		} else if e, ok := event.(llm.ReasoningDeltaEvent); ok {
			reasoningText += e.Delta
		} else if e, ok := event.(llm.StepCompleteEvent); ok {
			stepComplete = &e
		}
	}

	if reasoningText != "Analyzing... computing..." {
		t.Errorf("Expected reasoning text 'Analyzing... computing...', got '%s'", reasoningText)
	}

	if textReceived != "Result: 123." {
		t.Errorf("Expected text 'Result: 123.', got '%s'", textReceived)
	}

	if stepComplete == nil {
		t.Fatal("Expected StepCompleteEvent")
	}

	// Verify the recorded task holds both reasoning and text
	msg := stepRecord(t, provider)
	if len(msg) < 2 {
		t.Fatalf("Expected at least 2 content parts (reasoning + text), got %d", len(msg))
	}

	// First should be reasoning
	if rp, ok := msg[0].(*llm.ReasoningPart); !ok {
		t.Error("First content part should be ReasoningPart")
	} else if rp.Text != "Analyzing... computing..." {
		t.Errorf("Reasoning text mismatch: %s", rp.Text)
	}

	// Second should be text
	if tp, ok := msg[1].(*llm.TextPart); !ok {
		t.Error("Second content part should be TextPart")
	} else if tp.Text != "Result: 123." {
		t.Errorf("Text mismatch: %s", tp.Text)
	}
}

// TestOpenAIChatCompletionsReasoningField covers where reasoning text is read from: the
// delta key named by model.conf `reasoning-field` (BaseConfig.ReasoningField).
//
// That key is not part of the OpenAI schema — ChatCompletionStreamResponseDelta
// defines only content/role/tool_calls/function_call — so every server that
// ships reasoning invented one: DeepSeek uses reasoning_content (GLM, MiniMax
// and Qwen-family copy it), vLLM renamed it to reasoning and no longer emits
// the old name, OpenRouter serves reasoning with reasoning_content as a
// documented alias. Which name a deployment answers with is declared per
// model.conf entry instead of guessed: a guess has no sound tie-break once two
// names are populated at once, and a hardcoded candidate list only grows by
// shipping a new binary.
//
// Unset means providers.DefaultReasoningField (reasoning_content), so existing
// configs keep working unchanged. A configured name is used exclusively.
func TestOpenAIChatCompletionsReasoningField(t *testing.T) {
	tests := []struct {
		name          string
		field         string   // BaseConfig.ReasoningField ("" = unset)
		deltas        []string // one raw delta object per SSE chunk
		wantReasoning string
		wantText      string
	}{
		{
			name:          "unset reads reasoning_content (default)",
			field:         "",
			deltas:        []string{`{"reasoning_content":"Analyzing..."}`, `{"reasoning_content":" done"}`, `{"content":"Answer."}`},
			wantReasoning: "Analyzing... done",
			wantText:      "Answer.",
		},
		{
			// The pre-rename vLLM failure mode, now explicit: the default
			// does not chase vLLM's spelling, so a vLLM endpoint needs
			// reasoning-field: "reasoning".
			name:          "unset does not read reasoning (vLLM needs config)",
			field:         "",
			deltas:        []string{`{"reasoning":"Analyzing..."}`, `{"content":"Answer."}`},
			wantReasoning: "",
			wantText:      "Answer.",
		},
		{
			name:          "reasoning-field: reasoning reads vLLM",
			field:         "reasoning",
			deltas:        []string{`{"reasoning":"Analyzing..."}`, `{"reasoning":" done"}`, `{"content":"Answer."}`},
			wantReasoning: "Analyzing... done",
			wantText:      "Answer.",
		},
		{
			name:          "explicit name is exclusive, alias ignored",
			field:         "reasoning",
			deltas:        []string{`{"reasoning":"from-reasoning","reasoning_content":"from-reasoning_content"}`, `{"content":"Answer."}`},
			wantReasoning: "from-reasoning",
			wantText:      "Answer.",
		},
		{
			name:          "configured name absent yields no reasoning event",
			field:         "reasoning",
			deltas:        []string{`{"reasoning_content":"wrong endpoint config"}`, `{"content":"Answer."}`},
			wantReasoning: "",
			wantText:      "Answer.",
		},
		{
			// OpenRouter's reasoning_details is an array of typed blocks
			// (reasoning.summary / .text / .encrypted). Reading it needs
			// type-aware parsing; a name must not turn it into garbage.
			name:          "structured value under the key is ignored",
			field:         "reasoning_details",
			deltas:        []string{`{"reasoning_details":[{"type":"reasoning.text","text":"thinking"}]}`, `{"content":"Answer."}`},
			wantReasoning: "",
			wantText:      "Answer.",
		},
		{
			name:          "reasoning and text alternating",
			field:         "reasoning",
			deltas:        []string{`{"reasoning":"t1"}`, `{"content":"x1"}`, `{"reasoning":"t2"}`, `{"content":"x2"}`},
			wantReasoning: "t1t2",
			wantText:      "x1x2",
		},
		{
			// content and tool_calls are stripped from the raw key set, so
			// a mis-set name cannot redirect the answer into reasoning.
			name:          "reasoning-field: content cannot steal answer text",
			field:         "content",
			deltas:        []string{`{"content":"Answer."}`},
			wantReasoning: "",
			wantText:      "Answer.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newMockSSEServer(t, func(w io.Writer) {
				for _, d := range tt.deltas {
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}]}\n\n", d)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			})

			provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
				APIKey:         "test",
				BaseURL:        server.URL,
				ReasoningField: tt.field,
			})
			if err != nil {
				t.Fatal(err)
			}

			events, err := provider.StreamMessages(context.Background(),
				testMsg(llm.RoleUser, &llm.TextPart{Text: "Calculate"}), nil, "", "")
			if err != nil {
				t.Fatal(err)
			}

			var gotReasoning, gotText, gotReasoningComplete string
			var emptyReasoningDeltas int
			var stepComplete *llm.StepCompleteEvent

			for event := range events {
				switch e := event.(type) {
				case llm.ReasoningDeltaEvent:
					gotReasoning += e.Delta
					if e.Delta == "" {
						emptyReasoningDeltas++
					}
				case llm.TextDeltaEvent:
					gotText += e.Delta
				case llm.ReasoningCompleteEvent:
					// The boundary carries no text; the joined deltas are the
					// content, and this is what a provider must deliver.
					gotReasoningComplete = gotReasoning
				case llm.StepCompleteEvent:
					stepComplete = &e
				}
			}

			if gotReasoning != tt.wantReasoning {
				t.Errorf("streamed reasoning = %q, want %q", gotReasoning, tt.wantReasoning)
			}
			if gotText != tt.wantText {
				t.Errorf("streamed text = %q, want %q", gotText, tt.wantText)
			}
			if emptyReasoningDeltas > 0 {
				t.Errorf("got %d empty reasoning delta events, want 0", emptyReasoningDeltas)
			}

			// The complete event backs the authoritative AR frame.
			if tt.wantReasoning == "" {
				if gotReasoningComplete != "" {
					t.Errorf("ReasoningCompleteEvent = %q, want none", gotReasoningComplete)
				}
			} else if gotReasoningComplete != tt.wantReasoning {
				t.Errorf("ReasoningCompleteEvent = %q, want %q", gotReasoningComplete, tt.wantReasoning)
			}

			if stepComplete == nil {
				t.Fatal("expected StepCompleteEvent")
			}
			var parts []string
			for _, p := range stepRecord(t, provider) {
				switch cp := p.(type) {
				case *llm.ReasoningPart:
					parts = append(parts, "reasoning:"+cp.Text)
				case *llm.TextPart:
					parts = append(parts, "text:"+cp.Text)
				}
			}
			// Raw step content always carries both slots — reasoning is block 0,
			// text block 1 — even when one is empty, so delta indices match
			// content array positions (gotcha 5). The agent strips the empty
			// placeholder after assigning history IDs, not the provider.
			// Only blocks that carried content enter the record: a slot the
			// stream never filled is not an empty part in the conversation, and
			// never was — the agent used to strip those placeholders before
			// persisting, so asserting them here tested a discarded artifact.
			var wantParts []string
			if tt.wantReasoning != "" {
				wantParts = append(wantParts, "reasoning:"+tt.wantReasoning)
			}
			if tt.wantText != "" {
				wantParts = append(wantParts, "text:"+tt.wantText)
			}
			if !reflect.DeepEqual(parts, wantParts) {
				t.Errorf("content parts = %q, want %q", parts, wantParts)
			}
		})
	}
}

// TestOpenAIChatCompletionsReasoningFieldAppliesToSendSide pins the symmetry of
// reasoning-field: which key a deployment uses for reasoning is one property of
// that deployment, so it governs where reasoning is READ from and, in a
// tool-call chain, the key replayed reasoning is SENT under (gotchas 3 and 7).
// An asymmetric reading of the setting would mean telling alayacore "this
// endpoint calls it reasoning" and having it answer with reasoning_content.
func TestOpenAIChatCompletionsReasoningFieldAppliesToSendSide(t *testing.T) {
	tests := []struct {
		name        string
		field       string // BaseConfig.ReasoningField ("" = default)
		wantSentKey string
	}{
		{name: "unset sends reasoning_content", field: "", wantSentKey: "reasoning_content"},
		{name: "explicit default sends reasoning_content", field: "reasoning_content", wantSentKey: "reasoning_content"},
		{name: "vLLM-style setting sends reasoning", field: "reasoning", wantSentKey: "reasoning"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requestBody map[string]any
			server := newReasoningCaptureServer(t, &requestBody,
				"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"+
					"data: [DONE]\n\n",
			)

			provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
				ReasoningLevel: llm.NewReasoningLevel(config.ReasoningLevelNormal),
				APIKey:         "test-key",
				BaseURL:        server.URL,
				ReasoningField: tt.field,
			})
			if err != nil {
				t.Fatal(err)
			}

			// A prior assistant message that reasoned, then a fresh user message.
			messages := append(
				testMsg(llm.RoleAssistant,
					&llm.ReasoningPart{Text: "I thought about it"},
					&llm.TextPart{Text: "earlier answer"}),
				testMsg(llm.RoleUser, &llm.TextPart{Text: "and now?"})...,
			)

			events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
			if err != nil {
				t.Fatal(err)
			}
			for range events {
			}

			assistant := findAssistantMessage(t, requestBody)
			if got := assistant[tt.wantSentKey]; got != "I thought about it" {
				t.Errorf("sent %s = %v, want %q (whole message: %v)", tt.wantSentKey, got, "I thought about it", assistant)
			}

			// The other spelling must be gone, not left alongside: a strict
			// server rejects the unknown key, and a lenient one would be fed a
			// name we were told not to use.
			other := "reasoning"
			if tt.wantSentKey == "reasoning" {
				other = "reasoning_content"
			}
			if _, present := assistant[other]; present {
				t.Errorf("key %q must not be sent when reasoning-field is %q: %v", other, tt.wantSentKey, assistant)
			}
		})
	}
}

// TestOpenAIChatCompletionsReasoningKeyCarriesOnlyReasoningTheRecordHas covers both directions
// of the replay rule at the wire: the key appears when the history holds
// reasoning, under whichever name `reasoning-field` declares, and does not appear
// at all when the message reasoned nothing.
func TestOpenAIChatCompletionsReasoningKeyCarriesOnlyReasoningTheRecordHas(t *testing.T) {
	send := func(t *testing.T, messages []llm.ContentPart) map[string]any {
		t.Helper()
		var requestBody map[string]any
		server := newReasoningCaptureServer(t, &requestBody,
			"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"+
				"data: [DONE]\n\n",
		)
		provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
			ReasoningLevel: llm.NewReasoningLevel(config.ReasoningLevelNormal),
			APIKey:         "test-key",
			BaseURL:        server.URL,
			ReasoningField: "reasoning",
		})
		if err != nil {
			t.Fatal(err)
		}

		events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for range events {
		}
		return findAssistantMessage(t, requestBody)
	}

	t.Run("no reasoning in the record, no key on the wire", func(t *testing.T) {
		assistant := send(t, append(
			append(
				testMsg(llm.RoleAssistant, &llm.ToolInputPart{
					ID:    "call_1",
					Name:  "read-file",
					Input: json.RawMessage(`{"path":"go.mod"}`),
				}),
				testMsg(llm.RoleTool, &llm.ToolOutputPart{
					ID:     "call_1",
					Output: []llm.ContentPart{&llm.TextPart{Text: "module github.com/alayacore/alayacore"}},
				})...,
			),
			testMsg(llm.RoleUser, &llm.TextPart{Text: "next"})...,
		))
		for _, key := range []string{"reasoning", "reasoning_content"} {
			if v, present := assistant[key]; present {
				t.Errorf("%q = %#v on a message that reasoned nothing; want the key absent", key, v)
			}
		}
	})

	t.Run("reasoning in the record, sent under the configured key", func(t *testing.T) {
		assistant := send(t, testMsg(llm.RoleAssistant,
			&llm.ReasoningPart{Text: "the user greets me"},
			&llm.TextPart{Text: "hello"},
		))
		if v, _ := assistant["reasoning"].(string); v != "the user greets me" {
			t.Errorf("reasoning = %#v, want the record's text under the configured key", assistant["reasoning"])
		}
		if _, stale := assistant["reasoning_content"]; stale {
			t.Errorf("reasoning must not also appear under the default key: %v", assistant)
		}
	})
}

// findAssistantMessage returns the first assistant message of a captured
// request body as a map, so key-level assertions work regardless of which
// reasoning spelling is in effect.
func findAssistantMessage(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	msgs, ok := body["messages"].([]any)
	if !ok {
		t.Fatalf("messages missing or wrong type: %T", body["messages"])
	}
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if mm["role"] == "assistant" {
			return mm
		}
	}
	t.Fatalf("no assistant message in %v", msgs)
	return nil
}

func TestOpenAIChatCompletionsTextWithToolCallsConversion(t *testing.T) {
	// Test that text content is preserved when converting assistant messages
	// with tool calls back to wire format (for multi-step tool call chains).
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request body preserves text content alongside tool calls
		var reqBody map[string]any
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Error(err)
			return
		}

		messages, ok := reqBody["messages"].([]any)
		if !ok {
			t.Fatal("Expected messages array")
		}

		var assistantMsg map[string]any
		for _, msg := range messages {
			m, ok := msg.(map[string]any)
			if ok && m["role"] == "assistant" {
				assistantMsg = m
				break
			}
		}

		if assistantMsg == nil {
			t.Fatal("Expected assistant message")
		}

		// Verify text content is preserved
		content, hasContent := assistantMsg["content"]
		if !hasContent || content == nil {
			t.Error("CRITICAL BUG: Assistant message content is nil! Text is lost when tool calls are present")
		} else if contentStr, ok := content.(string); ok {
			if contentStr != "Let me check that." {
				t.Errorf("Expected text 'Let me check that.', got '%s'", contentStr)
			}
		} else {
			t.Errorf("Expected content to be string, got %T", content)
		}

		// Verify tool calls are present
		toolCalls, hasToolCalls := assistantMsg["tool_calls"]
		if !hasToolCalls || toolCalls == nil {
			t.Error("Expected tool_calls to be present")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done.\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a multi-step conversation where assistant returned text + tool call
	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Check the weather"})
	messages = append(messages, testMsg(llm.RoleAssistant,
		&llm.TextPart{Text: "Let me check that."},
		&llm.ToolInputPart{ID: "call_123", Name: "get_weather", Input: json.RawMessage(`{"location":"SF"}`)},
	)...)
	messages = append(messages, testMsg(llm.RoleTool,
		&llm.ToolOutputPart{ID: "call_123", Output: []llm.ContentPart{&llm.TextPart{Text: "Sunny, 72°F"}}},
	)...)

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Drain events
	for range events {
	}
}

func TestOpenAIChatCompletionsToolResultMessageFormat(t *testing.T) {
	// Test that tool result messages are properly formatted for OpenAI API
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

		// Should have: system (optional), user message, assistant with tool_calls, tool result
		if len(messages) < 3 {
			t.Fatalf("Expected at least 3 messages, got %d", len(messages))
		}

		// Find the tool result message (role: "tool")
		var foundToolResult bool
		for _, m := range messages {
			msg, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if msg["role"] == "tool" {
				foundToolResult = true
				if msg["tool_call_id"] == nil {
					t.Error("Tool result message should have tool_call_id")
				}
				if msg["content"] == nil {
					t.Error("Tool result message should have content")
				}
				break
			}
		}
		if !foundToolResult {
			t.Error("Expected to find a tool result message with role 'tool'")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a conversation with tool call and result
	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Use the tool"})
	messages = append(messages, testMsg(llm.RoleAssistant,
		&llm.ToolInputPart{ID: "call-123", Name: "test_tool", Input: json.RawMessage(`{"input": "value"}`)},
	)...)
	messages = append(messages, testMsg(llm.RoleTool,
		&llm.ToolOutputPart{ID: "call-123", Output: []llm.ContentPart{&llm.TextPart{Text: "Tool executed successfully"}}},
	)...)

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	for _, iterErr := range events {
		if iterErr != nil {
			t.Fatalf("Stream error: %v", iterErr)
		}
	}
}

func TestOpenAIChatCompletionsMultiToolResultMessageFormat(t *testing.T) {
	// Test that multiple tool results in a single message are converted to separate API messages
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

		// Should have: user, assistant with 2 tool_calls, 2 tool results
		// That's 4 messages minimum
		if len(messages) < 4 {
			t.Fatalf("Expected at least 4 messages, got %d", len(messages))
		}

		// Count tool result messages (role: "tool")
		var toolResultCount int
		var toolCallIDs []string
		for _, m := range messages {
			msg, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if msg["role"] == "tool" {
				toolResultCount++
				if msg["tool_call_id"] == nil {
					t.Error("Tool result message should have tool_call_id")
				}
				if id, ok := msg["tool_call_id"].(string); ok {
					toolCallIDs = append(toolCallIDs, id)
				}
				if msg["content"] == nil {
					t.Error("Tool result message should have content")
				}
			}
		}

		if toolResultCount != 2 {
			t.Errorf("Expected 2 tool result messages, got %d", toolResultCount)
		}

		// Verify both tool call IDs are present
		foundCall1 := false
		foundCall2 := false
		for _, id := range toolCallIDs {
			if id == "call-1" {
				foundCall1 = true
			}
			if id == "call-2" {
				foundCall2 = true
			}
		}
		if !foundCall1 {
			t.Error("Expected tool result for call-1")
		}
		if !foundCall2 {
			t.Error("Expected tool result for call-2")
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)

		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer server.Close()

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a conversation with 2 tool calls and 2 results in a single tool message
	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Run two tools"})
	messages = append(messages, testMsg(llm.RoleAssistant,
		&llm.ToolInputPart{ID: "call-1", Name: "tool_a", Input: json.RawMessage(`{}`)},
		&llm.ToolInputPart{ID: "call-2", Name: "tool_b", Input: json.RawMessage(`{}`)},
	)...)
	messages = append(messages, testMsg(llm.RoleTool,
		&llm.ToolOutputPart{ID: "call-1", Output: []llm.ContentPart{&llm.TextPart{Text: "Result A"}}},
		&llm.ToolOutputPart{ID: "call-2", Output: []llm.ContentPart{&llm.TextPart{Text: "Result B"}}},
	)...)

	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	for _, iterErr := range events {
		if iterErr != nil {
			t.Fatalf("Stream error: %v", iterErr)
		}
	}
}

// ============================================================================
// Reasoning config merge tests — data-driven via model.conf reasoning_N
// ============================================================================
//
// These tests replace the previous hardcoded reasoning_effort behavior.
// Now thinking-related wire fields are NOT emitted unless the user
// supplies a reasoning_N JSON block for the current level. The provider
// merges those blocks into the request body verbatim, so a provider's
// specific vocabulary lives in model.conf rather than in the binary.
//
// OpenAI uses reasoning_effort; the Anthropic shape is exercised in
// anthropic_messages_test.go.

// TestOpenAIChatCompletionsNoReasoningConfig verifies that with no reasoning_N
// configured, the OpenAI request body has neither thinking nor
// reasoning_effort — letting the server pick its own defaults.
func TestOpenAIChatCompletionsNoReasoningConfig(t *testing.T) {
	var requestBody map[string]any
	server := newReasoningCaptureServer(t, &requestBody,
		"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: [DONE]\n\n",
	)

	for _, level := range []int{0, 1, 2} {
		provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
			ReasoningLevel: llm.NewReasoningLevel(level),
			APIKey:         "test-key",
			BaseURL:        server.URL,
		})
		if err != nil {
			t.Fatal(err)
		}

		messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})
		events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for range events {
		}

		if _, ok := requestBody["thinking"]; ok {
			t.Errorf("level %d: thinking should NOT appear when reasoning_N is unset", level)
		}
		if _, ok := requestBody["reasoning_effort"]; ok {
			t.Errorf("level %d: reasoning_effort should NOT appear when reasoning_N is unset", level)
		}
	}
}

// TestOpenAIChatCompletionsReasoningConfigMerged verifies that the user's reasoning_N
// JSON is merged into the OpenAI request body — the canonical DeepSeek
// shape with reasoning_effort.
func TestOpenAIChatCompletionsReasoningConfigMerged(t *testing.T) {
	var requestBody map[string]any
	server := newReasoningCaptureServer(t, &requestBody,
		"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: [DONE]\n\n",
	)

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		ReasoningLevel: llm.NewReasoningLevel(1),
		APIKey:         "test-key",
		BaseURL:        server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	provider.SetReasoningConfigs(map[int]json.RawMessage{
		0: json.RawMessage(`{"thinking":{"type":"disabled"}}`),
		1: json.RawMessage(`{"thinking":{"type":"enabled"},"reasoning_effort":"high"}`),
		2: json.RawMessage(`{"thinking":{"type":"enabled"},"reasoning_effort":"xhigh"}`),
	})

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})
	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}

	if got := requestBody["reasoning_effort"]; got != "high" {
		t.Errorf("reasoning_effort = %v, want high", got)
	}
	thinking, ok := requestBody["thinking"].(map[string]any)
	if !ok {
		t.Fatal("thinking should be present from reasoning-1 config")
	}
	if thinking["type"] != "enabled" {
		t.Errorf("thinking.type = %v, want enabled", thinking["type"])
	}
}

// TestOpenAIChatCompletionsReasoningConfigXHigh verifies level 2 picks up the
// reasoning-2 "xhigh" payload — the OpenAI-specific max spelling.
func TestOpenAIChatCompletionsReasoningConfigXHigh(t *testing.T) {
	var requestBody map[string]any
	server := newReasoningCaptureServer(t, &requestBody,
		"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: [DONE]\n\n",
	)

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		ReasoningLevel: llm.NewReasoningLevel(2),
		APIKey:         "test-key",
		BaseURL:        server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	provider.SetReasoningConfigs(map[int]json.RawMessage{
		2: json.RawMessage(`{"thinking":{"type":"enabled"},"reasoning_effort":"xhigh"}`),
	})

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})
	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}

	if got := requestBody["reasoning_effort"]; got != "xhigh" {
		t.Errorf("reasoning_effort = %v, want xhigh", got)
	}
}

// TestReasoningConfigPassesThroughUnknownFields verifies that the
// merge is transparent to provider-specific fields. A user can supply
// keys the provider code has never seen and they reach the wire
// unchanged — that's the whole point of moving reasoning config out of
// the typed struct.
func TestReasoningConfigPassesThroughUnknownFields(t *testing.T) {
	var requestBody map[string]any
	server := newReasoningCaptureServer(t, &requestBody,
		"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: [DONE]\n\n",
	)

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		ReasoningLevel: llm.NewReasoningLevel(1),
		APIKey:         "test-key",
		BaseURL:        server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	provider.SetReasoningConfigs(map[int]json.RawMessage{
		1: json.RawMessage(`{"thinking":{"type":"enabled"},"reasoning_effort":"high","custom_provider_field":{"foo":"bar"}}`),
	})

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})
	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}

	custom, ok := requestBody["custom_provider_field"].(map[string]any)
	if !ok {
		t.Fatalf("custom_provider_field should pass through, got %T (%v)", requestBody["custom_provider_field"], requestBody["custom_provider_field"])
	}
	if custom["foo"] != "bar" {
		t.Errorf("custom_provider_field.foo = %v, want bar", custom["foo"])
	}
}

// TestSetReasoningConfigsClearsPrior verifies SetReasoningConfigs
// replaces (not appends to) the previous configuration, so a model
// switch updates the wire payload cleanly.
func TestSetReasoningConfigsClearsPrior(t *testing.T) {
	var requestBody map[string]any
	server := newReasoningCaptureServer(t, &requestBody,
		"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: [DONE]\n\n",
	)

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		ReasoningLevel: llm.NewReasoningLevel(1),
		APIKey:         "test-key",
		BaseURL:        server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	// First config: reasoning-1 = high.
	provider.SetReasoningConfigs(map[int]json.RawMessage{
		1: json.RawMessage(`{"reasoning_effort":"high"}`),
	})
	// Replace with: reasoning-1 = medium (different value, no high).
	provider.SetReasoningConfigs(map[int]json.RawMessage{
		1: json.RawMessage(`{"reasoning_effort":"medium"}`),
	})

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})
	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}

	if got := requestBody["reasoning_effort"]; got != "medium" {
		t.Errorf("reasoning_effort = %v, want medium (latest SetReasoningConfigs call must win)", got)
	}
}

// TestSetReasoningConfigsDropsEmptyEntries verifies that nil/empty
// per-level entries are silently dropped so they don't poison the
// merge with invalid JSON.
func TestSetReasoningConfigsDropsEmptyEntries(t *testing.T) {
	var requestBody map[string]any
	server := newReasoningCaptureServer(t, &requestBody,
		"data: {\"choices\":[{\"delta\":{\"content\":\"OK\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: [DONE]\n\n",
	)

	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{
		ReasoningLevel: llm.NewReasoningLevel(1),
		APIKey:         "test-key",
		BaseURL:        server.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	provider.SetReasoningConfigs(map[int]json.RawMessage{
		0: nil,                   // dropped
		1: json.RawMessage(`{}`), // present-but-empty: also skipped via len() check
		2: json.RawMessage(`{"reasoning_effort":"xhigh"}`),
	})

	messages := testMsg(llm.RoleUser, &llm.TextPart{Text: "Hi"})
	events, err := provider.StreamMessages(context.Background(), messages, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}

	if _, ok := requestBody["reasoning_effort"]; ok {
		t.Errorf("level 1 has empty config, must not emit reasoning_effort: %v", requestBody["reasoning_effort"])
	}
}
