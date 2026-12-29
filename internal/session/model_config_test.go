package session

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/protocol"
)

func TestToModelInfosWireCompatible(t *testing.T) {
	// The wire format for model-list must serialize to exactly the same
	// JSON bytes as modelConfig, so the frame protocol stays compatible.
	//
	// Every field is mirrored, so this comparison catches a forgotten line in
	// toModelInfos. A field added to only one of the two types is caught
	// generically by TestModelInfoAndModelConfigJSONKeysMatch.
	m := modelConfig{
		ID:           3,
		Name:         "Test",
		ProtocolType: "openai-chat-completions",
		BaseURL:      "http://x",
		APIKey:       "k",
		ModelID:      "model-a",
		ContextLimit: 200000,
		MaxTokens:    0, // zero value must still appear in the wire bytes
	}

	domainJSON, err := json.Marshal([]modelConfig{m})
	if err != nil {
		t.Fatal(err)
	}
	wireJSON, err := json.Marshal(toModelInfos([]modelConfig{m}))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(domainJSON, wireJSON) {
		t.Errorf("wire JSON differs from domain JSON:\ndomain: %s\nwire:   %s", domainJSON, wireJSON)
	}

	var wire []map[string]any
	if err := json.Unmarshal(wireJSON, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire) != 1 {
		t.Fatalf("expected 1 model info, got %d", len(wire))
	}
	// Zero-value fields must be present (no omitempty drift).
	if _, ok := wire[0]["max-tokens"]; !ok {
		t.Errorf("max-tokens missing from wire JSON: %s", wireJSON)
	}
	if _, ok := wire[0]["context-limit"]; !ok {
		t.Errorf("context-limit missing from wire JSON: %s", wireJSON)
	}
}

// TestToModelInfosReasoningFieldsPropagated verifies the per-level
// reasoning_N raw JSON survives the domain→wire conversion. Adapters
// read these fields to render the model-list and forward them when
// the user picks a model — losing them in toModelInfos would silently
// disable reasoning on switch.
func TestToModelInfosReasoningFieldsPropagated(t *testing.T) {
	m := modelConfig{
		Name:         "Test",
		ProtocolType: "anthropic-messages",
		BaseURL:      "http://x",
		APIKey:       "k",
		ModelID:      "model-a",
		Reasoning0:   json.RawMessage(`{"thinking":{"type":"disabled"}}`),
		Reasoning1:   json.RawMessage(`{"thinking":{"type":"enabled"},"output_config":{"effort":"high"}}`),
		Reasoning2:   json.RawMessage(`{"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}`),
	}

	infos := toModelInfos([]modelConfig{m})
	if len(infos) != 1 {
		t.Fatalf("expected 1 model info, got %d", len(infos))
	}
	if !bytes.Equal(infos[0].Reasoning0, m.Reasoning0) {
		t.Errorf("Reasoning0 mismatch: got %s, want %s", infos[0].Reasoning0, m.Reasoning0)
	}
	if !bytes.Equal(infos[0].Reasoning1, m.Reasoning1) {
		t.Errorf("Reasoning1 mismatch: got %s, want %s", infos[0].Reasoning1, m.Reasoning1)
	}
	if !bytes.Equal(infos[0].Reasoning2, m.Reasoning2) {
		t.Errorf("Reasoning2 mismatch: got %s, want %s", infos[0].Reasoning2, m.Reasoning2)
	}

	// Round-tripping through JSON must preserve the raw payloads byte-for-byte
	// — adapters may decode them and re-marshal, and drift here would corrupt
	// the per-level wire configuration.
	wireBytes, err := json.Marshal(infos[0])
	if err != nil {
		t.Fatal(err)
	}
	var back protocol.ModelInfo
	if err := json.Unmarshal(wireBytes, &back); err != nil {
		t.Fatal(err)
	}
	for _, pair := range []struct {
		name string
		got  json.RawMessage
		want json.RawMessage
	}{
		{"Reasoning0", back.Reasoning0, m.Reasoning0},
		{"Reasoning1", back.Reasoning1, m.Reasoning1},
		{"Reasoning2", back.Reasoning2, m.Reasoning2},
	} {
		if !bytes.Equal(pair.got, pair.want) {
			t.Errorf("%s round-trip drift: got %s, want %s", pair.name, pair.got, pair.want)
		}
	}
}

// TestReasoningConfigsMap verifies the per-level RawMessage fields are
// collected into a level→raw map the provider consumes, with empty
// levels omitted so providers can short-circuit when nothing is set.
func TestReasoningConfigsMap(t *testing.T) {
	m := &modelConfig{
		Name:       "Test",
		Reasoning0: json.RawMessage(`{"thinking":{"type":"disabled"}}`),
		Reasoning2: json.RawMessage(`{"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}`),
		// Reasoning1 left empty
	}

	configs := m.ReasoningConfigs()
	if _, ok := configs[config.ReasoningLevelOff]; !ok {
		t.Errorf("ReasoningLevelOff missing")
	}
	if _, ok := configs[config.ReasoningLevelNormal]; ok {
		t.Errorf("ReasoningLevelNormal should be absent (empty field)")
	}
	if _, ok := configs[config.ReasoningLevelMax]; !ok {
		t.Errorf("ReasoningLevelMax missing")
	}
}

// TestReasoningConfigsMapAllEmpty verifies that when no reasoning_N is
// configured, ReasoningConfigs returns nil so providers can skip the
// merge entirely.
func TestReasoningConfigsMapAllEmpty(t *testing.T) {
	m := &modelConfig{Name: "Test"}
	if got := m.ReasoningConfigs(); got != nil {
		t.Errorf("expected nil map when all reasoning_N empty, got %v", got)
	}
}

func TestParseModelList_Empty(t *testing.T) {
	models, errs := parseModelList("", "model.conf")
	if len(models) != 0 {
		t.Errorf("expected 0 models, got %d", len(models))
	}
	if len(errs) != 0 {
		t.Errorf("expected 0 errors, got %d: %v", len(errs), errs)
	}

	models, _ = parseModelList("  \n  \n  ", "model.conf")
	if len(models) != 0 {
		t.Errorf("expected 0 models for whitespace, got %d", len(models))
	}
}

func TestParseModelList_Single(t *testing.T) {
	content := `name: "test-model"
protocol-type: "anthropic-messages"
base-url: "http://localhost:11434"
api-key: "nokey"
model-id: "test"
context-limit: 64000
`
	models, errs := parseModelList(content, "model.conf")
	if len(errs) != 0 {
		t.Errorf("expected 0 errors, got %d: %v", len(errs), errs)
	}
	if len(models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(models))
	}
	m := models[0]
	if m.Name != "test-model" {
		t.Errorf("Name = %q, want %q", m.Name, "test-model")
	}
	if m.ProtocolType != "anthropic-messages" {
		t.Errorf("ProtocolType = %q, want %q", m.ProtocolType, "anthropic-messages")
	}
	if m.BaseURL != "http://localhost:11434" {
		t.Errorf("BaseURL = %q, want %q", m.BaseURL, "http://localhost:11434")
	}
	if m.ModelID != "test" {
		t.Errorf("ModelID = %q, want %q", m.ModelID, "test")
	}
	if m.ContextLimit != 64000 {
		t.Errorf("ContextLimit = %d, want %d", m.ContextLimit, 64000)
	}
}

// TestParseModelList_ReasoningConfigs verifies the reasoning_N fields
// are parsed as raw provider-level JSON, parsed correctly across all
// three levels, and converted to the level→raw map the provider
// consumes. This is the entry point for the data-driven thinking config.
func TestParseModelList_ReasoningConfigs(t *testing.T) {
	content := `name: "test"
protocol-type: "anthropic-messages"
base-url: "http://x"
api-key: "k"
model-id: "m"
reasoning-0: {"thinking":{"type":"disabled"}}
reasoning-1: {"thinking":{"type":"enabled"},"output_config":{"effort":"high"}}
reasoning-2: {"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}
`
	models, errs := parseModelList(content, "model.conf")
	if len(errs) != 0 {
		t.Errorf("expected 0 errors, got %d: %v", len(errs), errs)
	}
	if len(models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(models))
	}
	m := models[0]

	wantR0 := json.RawMessage(`{"thinking":{"type":"disabled"}}`)
	wantR1 := json.RawMessage(`{"thinking":{"type":"enabled"},"output_config":{"effort":"high"}}`)
	wantR2 := json.RawMessage(`{"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}`)
	if !bytes.Equal(m.Reasoning0, wantR0) {
		t.Errorf("Reasoning0 = %s, want %s", m.Reasoning0, wantR0)
	}
	if !bytes.Equal(m.Reasoning1, wantR1) {
		t.Errorf("Reasoning1 = %s, want %s", m.Reasoning1, wantR1)
	}
	if !bytes.Equal(m.Reasoning2, wantR2) {
		t.Errorf("Reasoning2 = %s, want %s", m.Reasoning2, wantR2)
	}

	configs := m.ReasoningConfigs()
	for _, c := range []struct {
		level int
		want  json.RawMessage
	}{
		{config.ReasoningLevelOff, wantR0},
		{config.ReasoningLevelNormal, wantR1},
		{config.ReasoningLevelMax, wantR2},
	} {
		got, ok := configs[c.level]
		if !ok {
			t.Errorf("configs[%d] missing", c.level)
			continue
		}
		if !bytes.Equal(got, c.want) {
			t.Errorf("configs[%d] = %s, want %s", c.level, got, c.want)
		}
	}
}

// TestParseModelList_ReasoningMissingFields verifies that omitting any
// reasoning_N field leaves it empty (no error, no synthetic value).
// This is the backward-compat path — existing model.conf files without
// reasoning_N must keep working with the server's defaults.
func TestParseModelList_ReasoningMissingFields(t *testing.T) {
	content := `name: "test"
protocol-type: "openai-chat-completions"
base-url: "http://x"
api-key: "k"
model-id: "m"
`
	models, errs := parseModelList(content, "model.conf")
	if len(errs) != 0 {
		t.Errorf("expected 0 errors, got %d: %v", len(errs), errs)
	}
	if len(models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(models))
	}
	if len(models[0].Reasoning0) != 0 {
		t.Errorf("Reasoning0 should be empty when omitted, got %s", models[0].Reasoning0)
	}
	if len(models[0].Reasoning1) != 0 {
		t.Errorf("Reasoning1 should be empty when omitted, got %s", models[0].Reasoning1)
	}
	if len(models[0].Reasoning2) != 0 {
		t.Errorf("Reasoning2 should be empty when omitted, got %s", models[0].Reasoning2)
	}
	if got := models[0].ReasoningConfigs(); got != nil {
		t.Errorf("ReasoningConfigs should be nil when all reasoning_N absent, got %v", got)
	}
}

func TestParseModelList_Multiple(t *testing.T) {
	content := `name: "model-a"
protocol-type: "openai-chat-completions"
base-url: "http://a"
api-key: "k"
model-id: "m-a"
---
name: "model-b"
protocol-type: "anthropic-messages"
base-url: "http://b"
api-key: "k"
model-id: "m-b"
`
	models, errs := parseModelList(content, "model.conf")
	if len(errs) != 0 {
		t.Errorf("expected 0 errors, got %d: %v", len(errs), errs)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(models))
	}
	if models[0].Name != "model-a" {
		t.Errorf("model[0].Name = %q, want %q", models[0].Name, "model-a")
	}
	if models[1].Name != "model-b" {
		t.Errorf("model[1].Name = %q, want %q", models[1].Name, "model-b")
	}
}

func TestParseModelList_SkipsEmptyBlocks(t *testing.T) {
	content := `name: "first"
protocol-type: "openai-chat-completions"
base-url: "http://a"
api-key: "k"
model-id: "f"
---


---
name: "second"
protocol-type: "openai-chat-completions"
base-url: "http://b"
api-key: "k"
model-id: "s"
`
	models, errs := parseModelList(content, "model.conf")
	if len(errs) != 0 {
		t.Errorf("expected 0 errors, got %d: %v", len(errs), errs)
	}
	if len(models) != 2 {
		t.Fatalf("expected 2 models, got %d", len(models))
	}
}

func TestParseModelList_SkipsCommentedBlocks(t *testing.T) {
	// Lines starting with # have no colon → silently ignored as unknown keys.
	// The block is skipped because Name and ModelID are empty.
	content := `name: "active"
protocol-type: "openai-chat-completions"
base-url: "http://a"
api-key: "k"
model-id: "active"
---
#name: "commented-out"
#protocol-type: "openai-chat-completions"
#base-url: "http://b"
#api-key: "k"
#model-id: "commented"
`
	models, _ := parseModelList(content, "model.conf")
	if len(models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(models))
	}
	if models[0].Name != "active" {
		t.Errorf("expected 'active', got %q", models[0].Name)
	}
}

func TestParseModelList_SkipsNamelessBlocks(t *testing.T) {
	content := `name: "valid"
protocol-type: "openai-chat-completions"
base-url: "http://a"
api-key: "k"
model-id: "valid"
---
# This block has no name or model-id — should be skipped
protocol-type: "anthropic-messages"
base-url: "http://b"
api-key: "k"
`
	models, _ := parseModelList(content, "model.conf")
	if len(models) != 1 {
		t.Fatalf("expected 1 model, got %d", len(models))
	}
	if models[0].Name != "valid" {
		t.Errorf("expected 'valid', got %q", models[0].Name)
	}
}

// TestParseModelList_ReasoningField verifies the response-key setting from the
// file that carries it. Unlike reasoning_N it is a plain string, so the config
// tag (model.conf) and the json tag (the model-list broadcast) both have to be
// right or the setting is silently lost and the provider falls back to the
// default key.
func TestParseModelList_ReasoningField(t *testing.T) {
	content := `name: "vllm"
protocol-type: "openai-chat-completions"
base-url: "http://127.0.0.1:8000/v1"
api-key: "k"
model-id: "deepseek-r1"
reasoning-field: "reasoning"
`
	parsed, errs := parseModelList(content, "model.conf")
	if len(errs) != 0 {
		t.Fatalf("expected 0 errors, got %d: %v", len(errs), errs)
	}
	if len(parsed) != 1 {
		t.Fatalf("expected 1 model, got %d", len(parsed))
	}
	if parsed[0].ReasoningField != "reasoning" {
		t.Errorf("reasoning-field = %q, want %q", parsed[0].ReasoningField, "reasoning")
	}

	// The broadcast has to carry it: a consumer has no default to fall back on,
	// so a dropped key would be indistinguishable from "not configured".
	synced, err := json.Marshal(toModelInfos(parsed))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(synced), `"reasoning-field":"reasoning"`) {
		t.Errorf("broadcast payload missing reasoning-field: %s", synced)
	}

	// Omitted in model.conf → empty, which the provider maps to the default.
	noField, errs := parseModelList("name: x\nprotocol-type: openai-chat-completions\n", "model.conf")
	if len(errs) != 0 {
		t.Fatalf("expected 0 errors, got %v", errs)
	}
	if noField[0].ReasoningField != "" {
		t.Errorf("ReasoningField = %q, want empty when unset", noField[0].ReasoningField)
	}
}

// TestToModelInfosWireCompatible compares bytes for the fields one test case
// happens to fill. This compares the types, so the general mistake — a field
// added on one side only — fails here rather than quietly dropping a user's
// setting the next time a consumer round-trips the model list.
//
// Only the JSON names are compared. Tag *options* are not: the domain's
// `config` tag may leave an option out of model.conf when it is at its default,
// while the json forms must always state it — a difference pinned by the two
// tests above, not by a rule here.
func TestModelInfoAndModelConfigJSONKeysMatch(t *testing.T) {
	domain := jsonFieldNames(reflect.TypeOf(modelConfig{}))
	wire := jsonFieldNames(reflect.TypeOf(protocol.ModelInfo{}))

	for name := range domain {
		if _, ok := wire[name]; !ok {
			t.Errorf("modelConfig serializes %q but protocol.ModelInfo does not — the value is lost on broadcast", name)
		}
	}
	for name := range wire {
		if _, ok := domain[name]; !ok {
			t.Errorf("protocol.ModelInfo serializes %q but modelConfig does not — toModelInfos would have to invent it", name)
		}
	}
	if len(domain) == 0 || len(wire) == 0 {
		t.Fatalf("reflection found no fields (domain %d, wire %d) — the guard itself is broken", len(domain), len(wire))
	}
}

// jsonFieldNames lists the JSON keys a struct marshals to, honoring omitempty
// and the "-" skip marker.
func jsonFieldNames(typ reflect.Type) map[string]bool {
	names := make(map[string]bool)
	for i := 0; i < typ.NumField(); i++ {
		tag := typ.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		key, _, _ := strings.Cut(tag, ",")
		if key == "" {
			continue
		}
		names[key] = true
	}
	return names
}
