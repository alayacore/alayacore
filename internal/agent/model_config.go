package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/protocol"
)

// modelConfig represents a model configuration.
// config tags drive model.conf parsing; json tags mirror protocol.ModelInfo so
// the domain and the model-list broadcast cannot drift apart (see toModelInfos
// and TestModelInfoAndModelConfigJSONKeysMatch). adapters decode the broadcast
// type, never this one.
type modelConfig struct {
	ID           int             `json:"id" config:"-"`                                        // Runtime ID (generated, not persisted)
	Name         string          `json:"name" config:"name"`                                   // Display name
	ProtocolType string          `json:"protocol-type" config:"protocol-type"`                 // Wire protocol — see protocol.ProtocolTypes
	BaseURL      string          `json:"base-url" config:"base-url"`                           // API server URL
	APIKey       string          `json:"api-key" config:"api-key"`                             // API key
	ModelID      string          `json:"model-id" config:"model-id"`                           // The model identifier the endpoint resolves
	ContextLimit int             `json:"context-limit" config:"context-limit,omitempty"`       // Maximum context length (0 means unlimited)
	MaxTokens    int             `json:"max-tokens" config:"max-tokens,omitempty"`             // Maximum output tokens (0 means use provider default)
	Reasoning0   json.RawMessage `json:"reasoning-0,omitempty" config:"reasoning-0,omitempty"` // Raw provider-level JSON merged into request body for reasoning level 0 (empty = no fields added)
	Reasoning1   json.RawMessage `json:"reasoning-1,omitempty" config:"reasoning-1,omitempty"` // Raw provider-level JSON merged into request body for reasoning level 1 (empty = no fields added)
	Reasoning2   json.RawMessage `json:"reasoning-2,omitempty" config:"reasoning-2,omitempty"` // Raw provider-level JSON merged into request body for reasoning level 2 (empty = no fields added)

	// ReasoningField names the response delta key carrying reasoning text for
	// this endpoint. Unlike reasoning_N (request body, per level) it has no
	// level variants — a deployment picks one spelling regardless of effort.
	// Empty means providers.DefaultReasoningField ("reasoning_content").
	ReasoningField string `json:"reasoning-field,omitempty" config:"reasoning-field,omitempty"`

	// SerialToolCalls runs a step's tool calls one at a time, in the order the
	// model made them, instead of overlapping them — for models and servers
	// with no notion of parallel tool calling.
	//
	// Named and defaulted negative on purpose. The behavior it turns off is the
	// one alayacore has always had, so false (Go's zero value, and what every
	// model.conf written so far means) must be that old behavior — which a bool
	// can express only when the option is spelled negatively. The positive
	// spelling would have needed a *bool to keep "the user wrote nothing" apart
	// from "the user wrote false".
	//
	// The OpenAI request field it drives is spelled the other way round, since
	// that is Chat Completions' name for it: the single inversion lives in
	// providers/openai_chat_completions.go and providers/openai_responses.go,
	// nowhere else.
	//
	// The json tag has no omitempty so every JSON the domain takes part in —
	// the :model-list broadcast — states the mode rather than leaving a
	// consumer to infer it; the config tag does, so an unchanged model.conf
	// stays free of a line saying nothing.
	SerialToolCalls bool `json:"serial-tool-calls" config:"serial-tool-calls,omitempty"`

	// InputModalities declares the complete set of input modalities this model
	// accepts, drawn from protocol.PlaneKinds(protocol.PlaneUser). It narrows
	// and never widens: what the protocol cannot encode stays degraded by the
	// provider that owns that gate. The matrix and the value list are in
	// docs/configuration.md.
	//
	// Absent (nil) means "not declared" — the protocol decides, which is what
	// every model.conf written before this option had. An empty list is a
	// declaration too, and means no media: text is never filtered, so [] and
	// ["text"] describe the same model.
	//
	// No omitempty on the json tag, on purpose: an empty list would otherwise
	// travel as an absent field, so a consumer reading the :model-list
	// broadcast would see "not declared" where the model said "takes no media"
	// — two different settings spelled the same way on the wire. The config tag
	// does have it, because nil is what an undeclared model is.
	// Both tags sit here so the field order matches protocol.ModelInfo's, which
	// TestToModelInfosWireCompatible compares byte for byte.
	InputModalities []string `json:"input-modalities" config:"input-modalities,omitempty"`

	// invalidKeys names the keys of this block whose value could not be parsed.
	// Unexported: it is a parse-time fact about the block, not part of the model
	// and not something a consumer may set. validateModel rejects the block over
	// the ones in fatalParseKeys — everywhere else a bad value only costs that
	// field, which is what docs/configuration.md documents.
	invalidKeys []string
}

// ReasoningConfigs returns a map of reasoning level → raw provider JSON
// built from the per-level Reasoning0/1/2 fields. Nil entries are omitted
// so callers can use a nil/empty check to decide whether to merge.
func (m *modelConfig) ReasoningConfigs() map[int]json.RawMessage {
	configs := map[int]json.RawMessage{}
	if len(m.Reasoning0) > 0 {
		configs[config.ReasoningLevelOff] = m.Reasoning0
	}
	if len(m.Reasoning1) > 0 {
		configs[config.ReasoningLevelNormal] = m.Reasoning1
	}
	if len(m.Reasoning2) > 0 {
		configs[config.ReasoningLevelMax] = m.Reasoning2
	}
	if len(configs) == 0 {
		return nil
	}
	return configs
}

// toModelInfos converts domain models to the wire format used in system
// messages, so adapters can decode model-list without depending on the
// agent package.
func toModelInfos(models []modelConfig) []protocol.ModelInfo {
	infos := make([]protocol.ModelInfo, len(models))
	for i, m := range models {
		infos[i] = protocol.ModelInfo{
			ID:             m.ID,
			Name:           m.Name,
			ProtocolType:   m.ProtocolType,
			BaseURL:        m.BaseURL,
			APIKey:         m.APIKey,
			ModelID:        m.ModelID,
			ContextLimit:   int64(m.ContextLimit),
			MaxTokens:      m.MaxTokens,
			Reasoning0:     m.Reasoning0,
			Reasoning1:     m.Reasoning1,
			Reasoning2:     m.Reasoning2,
			ReasoningField: m.ReasoningField,
			// Carried straight across, no inversion: both types spell the option
			// the same negative way, so the one place that has to flip it is the
			// Chat Completions body.
			SerialToolCalls: m.SerialToolCalls,
			// nil stays nil and an empty list stays empty: the two mean different
			// things ("not declared" vs "no media at all") and the wire keeps
			// them apart — see the json tag on modelConfig.InputModalities.
			InputModalities: m.InputModalities,
		}
	}
	return infos
}

// parseModelList parses key-value block format into a slice of modelConfig.
// file is the source file name used in error messages (e.g. "model.conf").
// Returns models with a non-empty Name or ModelID, and any parse errors.
// Does NOT validate model fields — callers should validate after this.
func parseModelList(content string, file string) ([]modelConfig, []string) {
	blocks := config.ParseKeyValueBlocks(content)
	models := make([]modelConfig, 0, len(blocks))
	var errs []string

	for blockIdx, block := range blocks {
		blockModels, blockErrs := parseModelBlock(block, blockIdx, file)
		models = append(models, blockModels...)
		errs = append(errs, blockErrs...)
	}

	return models, errs
}

// parseModelBlock parses a single model block. Returns the models the
// block yields (at most one; nil for blank or nameless blocks) and any
// parse errors with the block index baked into the messages.
func parseModelBlock(block string, blockIdx int, file string) ([]modelConfig, []string) {
	block = strings.TrimSpace(block)
	if block == "" {
		return nil, nil
	}

	var m modelConfig
	parseErrs := config.ParseKeyValue(block, &m)
	errs := make([]string, 0, len(parseErrs))
	for _, e := range parseErrs {
		errs = append(errs, fmt.Sprintf("%s block %d: %s", file, blockIdx+1, e.String()))
		// The key travels with the block so validateModel can reject it over
		// the handful of keys whose unparsed value is not "unset" but a mode —
		// see fatalParseKeys.
		if e.Key != "" {
			m.invalidKeys = append(m.invalidKeys, e.Key)
		}
	}

	if m.Name == "" && m.ModelID == "" {
		return nil, errs
	}
	// One spelling downstream: the factory dispatches on this value, the session
	// file tags protocol state with it, and the wire carries it to an adapter —
	// so a user's capitalization is normalized here rather than remembered in
	// three places. A value this build does not speak survives as written, which
	// is what lets validateModel name what the user typed.
	m.ProtocolType = strings.ToLower(strings.TrimSpace(m.ProtocolType))
	return []modelConfig{m}, errs
}
