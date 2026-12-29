package factory

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/llm/providers"
	"github.com/alayacore/alayacore/internal/protocol"
)

// Every protocol the tree says it speaks is one the factory dispatches on, and
// it builds the provider type that protocol's name promises. The list in
// internal/protocol is what the model config validates against and what a
// stored protocol state is checked against, so a name with no case behind it
// here — or one that builds the wrong provider — is a model that passes
// validation and then fails at its first request.
func TestFactoryDispatchesEveryKnownProtocol(t *testing.T) {
	wantType := map[string]reflect.Type{
		protocol.ProtocolAnthropicMessages:     reflect.TypeOf(&providers.AnthropicMessagesProvider{}),
		protocol.ProtocolGoogleGenerateContent: reflect.TypeOf(&providers.GoogleGenerateContentProvider{}),
		protocol.ProtocolOpenAIChatCompletions: reflect.TypeOf(&providers.OpenAIChatCompletionsProvider{}),
		protocol.ProtocolOpenAIResponses:       reflect.TypeOf(&providers.OpenAIResponsesProvider{}),
	}

	for _, protocolType := range protocol.ProtocolTypes {
		provider, err := NewProvider(ProviderConfig{Type: protocolType, APIKey: "k", Model: "m"})
		if err != nil {
			t.Errorf("%s: %v", protocolType, err)
			continue
		}
		if provider == nil {
			t.Errorf("%s: no provider returned", protocolType)
			continue
		}
		want, ok := wantType[protocolType]
		if !ok {
			t.Errorf("%s: the protocol list has a name with no expected provider type here", protocolType)
			continue
		}
		if got := reflect.TypeOf(provider); got != want {
			t.Errorf("%s: built %s, want %s", protocolType, got, want)
		}
		delete(wantType, protocolType)
	}
	for protocolType := range wantType {
		t.Errorf("%s: expected type names a protocol the protocol list does not", protocolType)
	}
}

// The structured options are not just accepted by the constructor — they reach
// the request the provider sends: BaseURL is the host it calls, APIKey is the
// x-api-key header, and Model is the model in the body.
func TestFactoryAnthropicMessagesWithAllOptions(t *testing.T) {
	var gotPath, gotKey, gotVersion, gotModel string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-api-key")
		gotVersion = r.Header.Get("anthropic-version")
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		gotModel = body.Model

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"role\":\"assistant\",\"content\":[]}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(server.Close)

	config := ProviderConfig{
		Type:    protocol.ProtocolAnthropicMessages,
		APIKey:  "test-key",
		BaseURL: server.URL,
		Model:   "claude-3-opus-20240229",
	}

	provider, err := NewProvider(config)
	if err != nil {
		t.Fatalf("Failed to create provider: %v", err)
	}

	if _, ok := provider.(*providers.AnthropicMessagesProvider); !ok {
		t.Fatalf("Expected AnthropicMessagesProvider, got %T", provider)
	}

	events, err := provider.StreamMessages(context.Background(),
		[]llm.ContentPart{&llm.TextPart{Text: "hi", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}}},
		nil, "", "")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	for {
		_, streamErr := events.Next()
		if streamErr != nil {
			if !errors.Is(streamErr, io.EOF) {
				t.Fatalf("stream: %v", streamErr)
			}
			break
		}
	}

	if gotPath != "/v1/messages" {
		t.Errorf("request path = %q, want /v1/messages (BaseURL reached the provider)", gotPath)
	}
	if gotKey != "test-key" {
		t.Errorf("x-api-key = %q, want %q", gotKey, "test-key")
	}
	if gotVersion == "" {
		t.Error("anthropic-version header missing")
	}
	if gotModel != "claude-3-opus-20240229" {
		t.Errorf("request model = %q, want %q", gotModel, "claude-3-opus-20240229")
	}
}
