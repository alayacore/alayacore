package providers_test

// `parallel_tool_calls` is a Chat Completions field. These tests pin the two
// rules that decide when it appears: it is on every request that carries tools
// (never omitted, so a server never holds the mode by default), and it never
// appears on a protocol that has no such field.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/llm/providers"
)

// oneTool is enough to make the request a tool request.
func oneTool() []llm.ToolDefinition {
	return []llm.ToolDefinition{{Name: "read", Schema: json.RawMessage(`{"type":"object"}`)}}
}

// The mode is stated, not left to the endpoint. The request says so out loud
// rather than relying on a server default that varies between deployments (some
// OpenAI-compatible servers default this to off, which is invisible from here
// and reads as "the request does nothing").
func TestOpenAIChatCompletionsRequestAlwaysCarriesParallelToolCalls(t *testing.T) {
	tools := oneTool()

	parallel := postOpenAI(t, tools, "", "")
	if got, ok := parallel["parallel_tool_calls"]; !ok {
		t.Error("field absent by default; it must be sent on every request with tools")
	} else if got != true {
		t.Errorf("default parallel_tool_calls = %#v, want true", got)
	}
}

// With no tools there is nothing to batch, so the field has no meaning — and a
// strict endpoint would be right to reject it as describing a request with no
// tools. It travels with the tools block, which is the only place it can mean
// something.
func TestOpenAIChatCompletionsRequestWithoutToolsCarriesNoParallelToolCalls(t *testing.T) {
	body := postOpenAI(t, nil, "", "")

	if _, ok := body["tools"]; ok {
		t.Error("tools present for a request with no tool definitions")
	}
	if _, ok := body["parallel_tool_calls"]; ok {
		t.Error(`parallel_tool_calls sent with no tools — it describes how calls may be batched, and there are none`)
	}
}

// The Messages API has no such field, and it must not be invented onto this
// wire, where a strict server would refuse the whole request for a field it does
// not define.
func TestAnthropicMessagesRequestNeverCarriesParallelToolCalls(t *testing.T) {
	bodyCh := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			bodyCh <- nil
			return
		}
		bodyCh <- got
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}))

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:  "test-key",
		BaseURL: server.URL,
	})
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	events, err := provider.StreamMessages(context.Background(),
		testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), oneTool(), "", "")
	if err != nil {
		server.Close()
		t.Fatalf("StreamMessages: %v", err)
	}
	for range events {
	}
	body := <-bodyCh
	server.Close()

	if body == nil {
		t.Fatal("no request body captured")
	}
	if _, ok := body["parallel_tool_calls"]; ok {
		t.Error("Anthropic request carried parallel_tool_calls")
	}
	// The tools themselves must still be offered.
	if _, ok := body["tools"]; !ok {
		t.Error("Anthropic request dropped the tools")
	}
}
