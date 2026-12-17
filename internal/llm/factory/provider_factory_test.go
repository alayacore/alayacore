package factory

import (
	"reflect"
	"testing"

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

func TestFactoryAnthropicMessagesWithAllOptions(t *testing.T) {
	config := ProviderConfig{
		Type:    protocol.ProtocolAnthropicMessages,
		APIKey:  "test-key",
		BaseURL: "https://custom.anthropic.com",
		Model:   "claude-3-opus-20240229",
	}

	provider, err := NewProvider(config)
	if err != nil {
		t.Fatalf("Failed to create provider: %v", err)
	}

	if _, ok := provider.(*providers.AnthropicMessagesProvider); !ok {
		t.Fatalf("Expected AnthropicMessagesProvider, got %T", provider)
	}
}
