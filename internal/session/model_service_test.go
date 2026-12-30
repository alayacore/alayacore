package session

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/config"
)

// TestResolveActiveModelSyncsContextLimit guards against the status bar
// showing context usage without the total limit (e.g. "400.0K" instead of
// "400.0K/1M 40.0%"): contextLimit must be populated from the resolved
// model during ResolveActiveModel, because loop creation (SwitchModel) is
// lazy (first task) and the startup model broadcast happens before it.
func TestResolveActiveModelSyncsContextLimit(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "model.conf")
	config := `name: "Big Model"
protocol-type: "openai-chat-completions"
base-url: "https://api.example.com"
api-key: "key1"
model-id: "big-model"
context-limit: 1000000
`
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	ms := newModelService(newModelManager(configPath), newRuntimeManager(""), loopDeps{}, nil)
	ms.ResolveActiveModel()

	if got := ms.contextLimit.Load(); got != 1000000 {
		t.Errorf("contextLimit = %d, want 1000000 (must be synced from resolved model before SwitchModel)", got)
	}
	if model := ms.ActiveModel(); model == nil {
		t.Fatal("expected a resolved active model")
	}
}

// TestNewSessionStartupBroadcastCarriesContextLimit reproduces the reported
// status bar bug end-to-end: the model system message broadcast at session
// construction must include the active model's context-limit so the TUI can
// render "tokens/limit (pct%)". Before the fix it broadcast context-limit 0
// (SwitchModel had not run yet), leaving the status bar at "tokens" only.
func TestNewSessionStartupBroadcastCarriesContextLimit(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "model.conf")
	config := `name: "Big Model"
protocol-type: "openai-chat-completions"
base-url: "https://api.example.com"
api-key: "key1"
model-id: "big-model"
context-limit: 1000000
`
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	output := &syncOutput{}
	r, w := io.Pipe()

	s := buildSession(Config{
		Input:           r,
		Output:          output,
		ModelConfigPath: configPath,
	}, nil)

	if got := s.modelService.contextLimit.Load(); got != 1000000 {
		t.Errorf("modelService.contextLimit = %d, want 1000000", got)
	}
	if got := s.contextLimit(); got != 1000000 {
		t.Errorf("contextLimit() = %d, want 1000000 (auto-summarize threshold source)", got)
	}

	// The startup broadcast is written by run(), not by the constructor: a
	// session that has not started has nothing to say, and a start can still be
	// refused after the session exists. So the frame is on the wire only once the
	// session has run — and Done() firing means the writer has drained, which is
	// what makes it safe to read the output here.
	s.mcpService = newMCPService(nil)
	s.Start()
	_ = w.Close()
	select {
	case <-s.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("run() did not exit")
	}

	joined := output.String()
	if !strings.Contains(joined, `"context-limit":1000000`) {
		t.Errorf("startup model broadcast must carry context-limit 1000000, got:\n%s", joined)
	}
}

// TestProviderBuiltByTheSessionReadsTheSessionLevel pins the seam that makes the
// reasoning level one value instead of two: createProviderFromConfig hands the
// provider the way to ask for it, and the answer comes from ms.reasoningLevel.
//
// Drop that one line and nothing fails. The provider answers 0 for itself — off —
// so :reasoning-level-set stops reaching the wire while the status bar, the CO
// and the session file all keep reporting the level the user chose. That is a
// silent setting, not a crash, which is exactly why it needs a test rather than
// a comment.
//
// The second half matters as much as the first: after the level changes, the SAME
// provider must build the next body from the new level. A value captured at
// construction would keep sending the old one for as long as that provider lived.
func TestProviderBuiltByTheSessionReadsTheSessionLevel(t *testing.T) {
	var lastBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastBody = nil
		_ = json.NewDecoder(r.Body).Decode(&lastBody)
		w.Header().Set("Content-Type", "text/event-stream")
		// The minimum a stream needs to end cleanly: no blocks to close.
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()

	// The answer is the field, which is what run() holds and the ask returns.
	var ms *modelService
	ms = newModelService(newModelManager(""), newRuntimeManager(""), loopDeps{},
		func() int { return ms.reasoningLevel })
	ms.reasoningLevel = config.ReasoningLevelMax

	provider, err := ms.createProviderFromConfig(&modelConfig{
		ProtocolType: "anthropic-messages",
		APIKey:       "test-key",
		BaseURL:      server.URL,
		ModelID:      "test-model",
		Reasoning1:   json.RawMessage(`{"output_config":{"effort":"high"}}`),
		Reasoning2:   json.RawMessage(`{"output_config":{"effort":"max"}}`),
	})
	if err != nil {
		t.Fatalf("createProviderFromConfig: %v", err)
	}

	effortNow := func(t *testing.T) any {
		t.Helper()
		part := &chat.TextPart{Text: "hi"}
		part.SetRole(chat.RoleUser)
		events, err := provider.StreamMessages(context.Background(), []chat.ContentPart{part}, nil, "", "")
		if err != nil {
			t.Fatalf("StreamMessages: %v", err)
		}
		// The reply is read to its end so the provider has parsed the body; what
		// this test looks at is the request the provider built, not the answer.
		for range events {
		}
		outputConfig, ok := lastBody["output_config"].(map[string]any)
		if !ok {
			t.Fatalf("the request carries no output_config at all, so the provider is not reading the session's level: %v", lastBody)
		}
		return outputConfig["effort"]
	}

	if got := effortNow(t); got != "max" {
		t.Errorf("effort = %v, want \"max\" (level 2 is what the session answers)", got)
	}

	ms.reasoningLevel = config.ReasoningLevelNormal
	if got := effortNow(t); got != "high" {
		t.Errorf("effort = %v, want \"high\" — the provider captured the level instead of asking for it", got)
	}
}
