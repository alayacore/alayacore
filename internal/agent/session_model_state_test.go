package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
)

// The conversation's reasoning items carry openai-responses state whose issuer
// is not recorded — the tag names the protocol, not the organization or model
// family — so a switch to a Responses model cannot be checked and must be
// said out loud instead: another organization answers 400
// invalid_encrypted_content, and an incompatible family drops that reasoning.
// The notice is the only place the user sees this before the next prompt
// spends it on the failure.

func responsesStateWithText() *llm.ReasoningPart {
	part := &llm.ReasoningPart{
		Text:            "thinking",
		ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant},
	}
	part.SetState(&llm.ProtocolState{
		Protocol: protocol.ProtocolOpenAIResponses,
		Data:     json.RawMessage(`{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAAA"}`),
	})
	return part
}

// newStateSwitchSession builds a session with the given models (the first one
// active) and conversation contents, and returns it with the captured output.
func newStateSwitchSession(t *testing.T, contents []llm.ContentPart, models []modelConfig) (*Session, *MockOutput) {
	t.Helper()
	output := &MockOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ms := newModelService(newModelManager(""), newRuntimeManager(""))
	ms.manager.models = models
	ms.manager.activeID = models[0].ID

	return &Session{
		runState: runState{Contents: contents},
		sessionConfig: sessionConfig{
			modelService: ms,
			SessionConfig: SessionConfig{
				Input:  &nopInput{},
				Output: output,
			},
		},
		sharedState: sharedState{sessionCtx: ctx},
	}, output
}

// The models a switch can land on: a second Responses model (another endpoint
// and key, as another provider would be), a Chat Completions one, a Gemini one
// (another endpoint and key), and the Responses model the conversation's state
// was issued by.
func switchTestModels() []modelConfig {
	return []modelConfig{
		{ID: 1, Name: "Responses A", ProtocolType: protocol.ProtocolOpenAIResponses, BaseURL: "https://a.test/v1", APIKey: "key-a", ModelID: "gpt-5"},
		{ID: 2, Name: "Responses B", ProtocolType: protocol.ProtocolOpenAIResponses, BaseURL: "https://b.test/v1", APIKey: "key-b", ModelID: "gpt-5"},
		{ID: 3, Name: "Chat", ProtocolType: protocol.ProtocolOpenAIChatCompletions, BaseURL: "https://c.test/v1", APIKey: "key-c", ModelID: "gpt-4o"},
		{ID: 4, Name: "Gemini A", ProtocolType: protocol.ProtocolGoogleGenerateContent, BaseURL: "https://g.test", APIKey: "key-g", ModelID: "gemini-3-pro"},
		{ID: 5, Name: "Gemini B", ProtocolType: protocol.ProtocolGoogleGenerateContent, BaseURL: "https://h.test", APIKey: "key-h", ModelID: "gemini-3-pro"},
	}
}

func TestModelSetWarnsThatResponsesStateBelongsToItsIssuer(t *testing.T) {
	s, output := newStateSwitchSession(t, []llm.ContentPart{responsesStateWithText()}, switchTestModels())

	if _, err := s.handleModelSet([]string{"2"}); err != nil {
		t.Fatalf("model-set: %v", err)
	}
	joined := strings.Join(output.Messages, "")
	for _, want := range []string{"organization", "model family", "invalid_encrypted_content"} {
		if !strings.Contains(joined, want) {
			t.Errorf("switching to another Responses model did not say %q: %s", want, joined)
		}
	}
}

// A switch that changes nothing about the target says nothing: selecting the
// active model again is not a move to another organization.
func TestModelSetToTheActiveModelIsQuiet(t *testing.T) {
	s, output := newStateSwitchSession(t, []llm.ContentPart{responsesStateWithText()}, switchTestModels())

	if _, err := s.handleModelSet([]string{"1"}); err != nil {
		t.Fatalf("model-set: %v", err)
	}
	if joined := strings.Join(output.Messages, ""); strings.Contains(joined, "invalid_encrypted_content") {
		t.Errorf("re-selecting the active model warned about its own state: %s", joined)
	}
}

// Switching to another protocol is not this warning: the state is ignored and
// the part's text is replayed (see providers.md), so there is nothing to say.
func TestModelSetToAnotherProtocolDoesNotWarn(t *testing.T) {
	s, output := newStateSwitchSession(t, []llm.ContentPart{responsesStateWithText()}, switchTestModels())

	if _, err := s.handleModelSet([]string{"3"}); err != nil {
		t.Fatalf("model-set: %v", err)
	}
	if joined := strings.Join(output.Messages, ""); strings.Contains(joined, "invalid_encrypted_content") {
		t.Errorf("switching to another protocol warned about Responses state: %s", joined)
	}
}

// No Responses state in the record means nothing can fail: a switch to a
// Responses model is silent.
func TestModelSetToResponsesWithoutStateDoesNotWarn(t *testing.T) {
	contents := []llm.ContentPart{
		&llm.TextPart{Text: "hi", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.ReasoningPart{Text: "plain thinking", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}},
	}
	s, output := newStateSwitchSession(t, contents, switchTestModels())

	if _, err := s.handleModelSet([]string{"2"}); err != nil {
		t.Fatalf("model-set: %v", err)
	}
	if joined := strings.Join(output.Messages, ""); strings.Contains(joined, "invalid_encrypted_content") {
		t.Errorf("a record with no Responses state warned: %s", joined)
	}
}

// State from another protocol is not this warning either: the Responses model
// leaves such a reasoning part out (no error) — only a Responses item can fail
// to decrypt.
func TestModelSetToResponsesWithForeignStateDoesNotWarn(t *testing.T) {
	foreign := &llm.ReasoningPart{Text: "thinking", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}}
	foreign.SetState(&llm.ProtocolState{
		Protocol: protocol.ProtocolAnthropicMessages,
		Data:     json.RawMessage(`{"kind":"signature","value":"sig"}`),
	})
	s, output := newStateSwitchSession(t, []llm.ContentPart{foreign}, switchTestModels())

	if _, err := s.handleModelSet([]string{"2"}); err != nil {
		t.Fatalf("model-set: %v", err)
	}
	if joined := strings.Join(output.Messages, ""); strings.Contains(joined, "invalid_encrypted_content") {
		t.Errorf("a record with only another protocol's state warned: %s", joined)
	}
}

// A reload that kept the same entry is not a move to another target: nothing
// changed, so nothing is said. The reload that changed the key (another
// organization, as far as this client can tell) is a different target, and the
// notice is the same one a switch to it would get.
func TestModelLoadWarnsOnlyWhenTheEntryChanged(t *testing.T) {
	const conf = `name: "Responses A"
protocol-type: "openai-responses"
base-url: "https://a.test/v1"
api-key: "key-a"
model-id: "gpt-5"
`
	path := filepath.Join(t.TempDir(), "model.conf")
	if err := os.WriteFile(path, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	output := &MockOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ms := newModelService(newModelManager(path), newRuntimeManager(""))
	ms.ResolveActiveModel()
	s := &Session{
		runState: runState{Contents: []llm.ContentPart{responsesStateWithText()}},
		sessionConfig: sessionConfig{
			modelService:  ms,
			SessionConfig: SessionConfig{Input: &nopInput{}, Output: output},
		},
		sharedState: sharedState{sessionCtx: ctx},
	}

	if _, err := s.handleModelLoad(); err != nil {
		t.Fatalf("model-load (unchanged): %v", err)
	}
	if joined := strings.Join(output.Messages, ""); strings.Contains(joined, "invalid_encrypted_content") {
		t.Errorf("a reload that kept the same model warned: %s", joined)
	}

	output.Messages = nil
	if err := os.WriteFile(path, []byte(strings.Replace(conf, "key-a", "key-b", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.handleModelLoad(); err != nil {
		t.Fatalf("model-load (changed key): %v", err)
	}
	if joined := strings.Join(output.Messages, ""); !strings.Contains(joined, "invalid_encrypted_content") {
		t.Errorf("a reload that changed the api-key did not warn: %s", joined)
	}
}

// A Gemini thought signature is issuer-scoped too — the model family and
// Google Cloud project that issued it — so a switch to another
// google-generate-content model gets its own notice, with what the service is
// documented to do: omit the thoughts, request still succeeding. A signature
// from another backend has been reported to answer 400.
func TestModelSetWarnsThatGeminiThoughtSignaturesBelongToTheirIssuer(t *testing.T) {
	g := &llm.ReasoningPart{Text: "thinking", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}}
	g.SetState(&llm.ProtocolState{
		Protocol: protocol.ProtocolGoogleGenerateContent,
		Data:     json.RawMessage(`"sig-abc"`),
	})
	s, output := newStateSwitchSession(t, []llm.ContentPart{g}, switchTestModels())

	if _, err := s.handleModelSet([]string{"4"}); err != nil {
		t.Fatalf("model-set: %v", err)
	}
	joined := strings.Join(output.Messages, "")
	for _, want := range []string{"model family", "project", "thought signature"} {
		if !strings.Contains(joined, want) {
			t.Errorf("switching to a Gemini model did not say %q: %s", want, joined)
		}
	}

	// State of another protocol is not this warning: a Gemini model leaves a
	// Responses reasoning part out without an error, so a Responses-only
	// conversation switched to Gemini says nothing.
	s2, output2 := newStateSwitchSession(t, []llm.ContentPart{responsesStateWithText()}, switchTestModels())
	if _, err := s2.handleModelSet([]string{"4"}); err != nil {
		t.Fatalf("model-set: %v", err)
	}
	if joined := strings.Join(output2.Messages, ""); strings.Contains(joined, "thought signature") {
		t.Errorf("a Responses-only record switching to Gemini warned about Gemini state: %s", joined)
	}
}
