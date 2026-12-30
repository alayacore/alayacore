// Package factory creates LLM providers from configuration.
package factory

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/providers"
	"github.com/alayacore/alayacore/internal/protocol"
)

// ProviderConfig configures a provider
type ProviderConfig struct {
	Type       string // a protocol type — see protocol.ProtocolTypes
	APIKey     string
	BaseURL    string
	Model      string
	HTTPClient *http.Client
	MaxTokens  int // Maximum output tokens (0 = provider default)

	// ReasoningConfigs is the user-supplied per-level provider wire-format
	// JSON merged into the request body. Keyed by reasoning level (0=off,
	// 1=normal, 2=max); nil/empty entries mean "no fields added for this
	// level".
	ReasoningConfigs map[int]json.RawMessage

	// ReasoningLevel is where the provider reads the level for each request — a
	// function so the session answers with the value it owns rather than handing
	// over something that has to be kept in step (see providers.BaseConfig).
	ReasoningLevel func() int

	// ReasoningField is the response-side delta key carrying reasoning text
	// (model.conf `reasoning-field`). Empty means the provider default,
	// providers.DefaultReasoningField.
	ReasoningField string
}

// NewProvider creates a provider based on configuration
func NewProvider(config ProviderConfig) (chat.Provider, error) {
	cfg := providers.BaseConfig{
		APIKey:           config.APIKey,
		BaseURL:          config.BaseURL,
		Model:            config.Model,
		HTTPClient:       config.HTTPClient,
		MaxTokens:        config.MaxTokens,
		ReasoningLevel:   config.ReasoningLevel,
		ReasoningConfigs: config.ReasoningConfigs,
		ReasoningField:   config.ReasoningField,
	}

	switch config.Type {
	case protocol.ProtocolAnthropicMessages:
		return providers.NewAnthropicMessages(cfg)
	case protocol.ProtocolGoogleGenerateContent:
		return providers.NewGoogleGenerateContent(cfg)
	case protocol.ProtocolOpenAIChatCompletions:
		return providers.NewOpenAIChatCompletions(cfg)
	case protocol.ProtocolOpenAIResponses:
		return providers.NewOpenAIResponses(cfg)
	default:
		return nil, fmt.Errorf("provider: unknown protocol type %q", config.Type)
	}
}
