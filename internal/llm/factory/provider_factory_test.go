package factory

import (
	"testing"

	"github.com/alayacore/alayacore/internal/llm/providers"
	"github.com/alayacore/alayacore/internal/protocol"
)

// Every protocol the tree says it speaks is one the factory dispatches on. The
// list in internal/protocol is what the model config validates against and what a
// stored protocol state is checked against, so a name with no case behind it here
// is a model that passes validation and then fails at its first request.
func TestFactoryDispatchesEveryKnownProtocol(t *testing.T) {
	for _, protocolType := range protocol.ProtocolTypes {
		provider, err := NewProvider(ProviderConfig{Type: protocolType, APIKey: "k", Model: "m"})
		if err != nil {
			t.Errorf("%s: %v", protocolType, err)
			continue
		}
		if provider == nil {
			t.Errorf("%s: no provider returned", protocolType)
		}
	}
}

func TestFactoryAnthropicProvider(t *testing.T) {
	// Test that Anthropic provider is created correctly
	config := ProviderConfig{
		Type:   "anthropic-messages",
		APIKey: "test-key",
		Model:  "claude-3-5-sonnet-20241022",
	}

	provider, err := NewProvider(config)
	if err != nil {
		t.Fatalf("Failed to create provider: %v", err)
	}

	anthropicProvider, ok := provider.(*providers.AnthropicMessagesProvider)
	if !ok {
		t.Fatalf("Expected AnthropicMessagesProvider, got %T", provider)
	}

	if anthropicProvider == nil {
		t.Fatal("AnthropicMessagesProvider is nil")
	}
}

func TestFactoryOpenAIProvider(t *testing.T) {
	// Test that OpenAI provider is created correctly
	config := ProviderConfig{
		Type:   "openai-chat-completions",
		APIKey: "test-key",
		Model:  "gpt-4o",
	}

	provider, err := NewProvider(config)
	if err != nil {
		t.Fatalf("Failed to create provider: %v", err)
	}

	_, ok := provider.(*providers.OpenAIChatCompletionsProvider)
	if !ok {
		t.Fatalf("Expected OpenAIChatCompletionsProvider, got %T", provider)
	}
}

func TestFactoryAnthropicWithAllOptions(t *testing.T) {
	// Test that all options work together
	config := ProviderConfig{
		Type:    "anthropic-messages",
		APIKey:  "test-key",
		BaseURL: "https://custom.anthropic.com",
		Model:   "claude-3-opus-20240229",
	}

	provider, err := NewProvider(config)
	if err != nil {
		t.Fatalf("Failed to create provider: %v", err)
	}

	_, ok := provider.(*providers.AnthropicMessagesProvider)
	if !ok {
		t.Fatalf("Expected AnthropicMessagesProvider, got %T", provider)
	}
}
