// Package factory creates LLM providers from configuration.
package factory

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/llm/providers"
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

	// ReasoningLevel is the level object the provider reads for each request,
	// passed through so the session and its provider share one value rather than
	// holding two (see llm.ReasoningLevel).
	ReasoningLevel *llm.ReasoningLevel

	// ReasoningField is the response-side delta key carrying reasoning text
	// (model.conf `reasoning-field`). Empty means the provider default,
	// providers.DefaultReasoningField.
	ReasoningField string

	// SerialToolCalls runs a step's tool calls one at a time and asks the
	// OpenAI-protocol endpoint (Chat Completions or Responses) for the same.
	// It arrives verbatim from model.conf
	// `serial-tool-calls`, whose negative spelling is what lets its absent form
	// be the behavior alayacore has always had.
	SerialToolCalls bool
}

// NewProvider creates a provider based on configuration
func NewProvider(config ProviderConfig) (llm.Provider, error) {
	cfg := providers.BaseConfig{
		APIKey:           config.APIKey,
		BaseURL:          config.BaseURL,
		Model:            config.Model,
		HTTPClient:       config.HTTPClient,
		MaxTokens:        config.MaxTokens,
		ReasoningLevel:   config.ReasoningLevel,
		ReasoningConfigs: config.ReasoningConfigs,
		ReasoningField:   config.ReasoningField,
		SerialToolCalls:  config.SerialToolCalls,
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
