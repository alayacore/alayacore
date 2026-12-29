package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseModelConfig_InvalidProtocolType(t *testing.T) {
	input := `name: "Bad Proto"
protocol-type: "foobar"
base-url: "https://api.example.com"
api-key: "key"
model-id: "model"`

	models, msgs := parseModelConfig(input, "model.conf")
	if len(models) != 0 {
		t.Fatalf("expected 0 models (broken model should be skipped), got %d", len(models))
	}
	found := false
	for _, m := range msgs {
		if strings.Contains(m, "unknown protocol-type") && strings.Contains(m, "foobar") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected error about unknown protocol-type, got: %v", msgs)
	}
}

func TestParseModelConfig_MissingRequiredFields(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantError   string
		dontWantErr string
		wantModels  int
	}{
		{
			name: "missing protocol-type",
			input: `name: "No Proto"
base-url: "https://api.example.com"
model-id: "model"`,
			wantError:  "missing required field protocol-type",
			wantModels: 0,
		},
		{
			name: "missing base-url",
			input: `name: "No URL"
protocol-type: "openai-chat-completions"
model-id: "model"`,
			wantError:  "missing required field base-url",
			wantModels: 0,
		},
		{
			name: "missing model-id",
			input: `name: "No Model"
protocol-type: "openai-chat-completions"
base-url: "https://api.example.com"`,
			wantError:  "missing required field model-id",
			wantModels: 0,
		},
		{
			name: "missing api-key",
			input: `name: "No Key"
protocol-type: "openai-chat-completions"
base-url: "https://api.example.com"
model-id: "model"`,
			wantError:  "missing required field api-key",
			wantModels: 0,
		},
		{
			name: "all required present",
			input: `name: "Complete"
protocol-type: "openai-chat-completions"
base-url: "https://api.example.com"
api-key: "k"
model-id: "model"`,
			dontWantErr: "missing required field",
			wantModels:  1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			models, msgs := parseModelConfig(tt.input, "model.conf")
			if len(models) != tt.wantModels {
				t.Errorf("expected %d models, got %d", tt.wantModels, len(models))
			}
			if tt.wantError != "" {
				found := false
				for _, m := range msgs {
					if strings.Contains(m, tt.wantError) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected error containing %q, got: %v", tt.wantError, msgs)
				}
			}
			if tt.dontWantErr != "" {
				for _, m := range msgs {
					if strings.Contains(m, tt.dontWantErr) {
						t.Errorf("unexpected error: %s", m)
						break
					}
				}
			}
		})
	}
}

func TestParseModelConfig_InvalidBaseURL(t *testing.T) {
	input := `name: "Bad URL"
protocol-type: "openai-chat-completions"
base-url: ":://bad"
api-key: "key"
model-id: "model"`

	models, msgs := parseModelConfig(input, "model.conf")
	if len(models) != 0 {
		t.Fatalf("expected 0 models (broken model should be skipped), got %d", len(models))
	}
	found := false
	for _, m := range msgs {
		if strings.Contains(m, "invalid base-url") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected error about invalid base-url, got: %v", msgs)
	}
}

// A base-url the request layer cannot use is caught where the file is read, not
// from inside a task. url.Parse on its own accepted every case below except the
// last: a bare word is a valid *relative reference*, so "localhost:11434" passed
// validation and came back much later as `unsupported protocol scheme ""` from a
// request whose message named neither the file nor the entry to fix.
func TestParseModelConfig_BaseURLMustBeARequestTarget(t *testing.T) {
	tests := []struct {
		name    string
		baseURL string
		want    string // substring of the rejection
	}{
		{
			name:    "no scheme at all",
			baseURL: "api.example.com/v1",
			want:    "it has no scheme",
		},
		{
			name:    "host and port written as a URL names the corrected form",
			baseURL: "localhost:11434",
			want:    `scheme "localhost" is not http or https — for a host and port, write "https://localhost:11434"`,
		},
		{
			name:    "a scheme this client does not speak",
			baseURL: "ftp://example.com",
			want:    `scheme "ftp" is not http or https`,
		},
		{
			name:    "a scheme with no host",
			baseURL: "http:///v1",
			want:    "it names no host",
		},
		{
			name:    "unparseable",
			baseURL: ":://invalid",
			want:    "missing protocol scheme",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := fmt.Sprintf(`name: "M"
protocol-type: "openai-chat-completions"
base-url: %q
api-key: "k"
model-id: "m"`, tt.baseURL)

			models, msgs := parseModelConfig(input, "model.conf")
			if len(models) != 0 {
				t.Fatalf("expected the model to be rejected, got %d usable", len(models))
			}
			if len(msgs) != 1 || !strings.Contains(msgs[0], tt.want) {
				t.Errorf("messages = %v, want one containing %q", msgs, tt.want)
			}
		})
	}
}

// The shapes a real endpoint uses must all still pass: loopback with a port, a
// path, an IPv6 literal, and an upper-case scheme (url.Parse normalizes it).
func TestParseModelConfig_BaseURLAcceptsRealEndpoints(t *testing.T) {
	for _, baseURL := range []string{
		"http://127.0.0.1:11434",
		"https://api.example.com/v1",
		"http://[::1]:8080",
		"HTTP://example.com",
	} {
		input := fmt.Sprintf(`name: "M"
protocol-type: "openai-chat-completions"
base-url: %q
api-key: "k"
model-id: "m"`, baseURL)

		models, msgs := parseModelConfig(input, "model.conf")
		if len(models) != 1 {
			t.Errorf("%q was rejected: %v", baseURL, msgs)
		}
	}
}

func TestParseModelConfig_ParseErrors(t *testing.T) {
	input := `name: "Bad Int"
protocol-type: "openai-chat-completions"
base-url: "https://api.example.com"
api-key: "k"
model-id: "model"
context-limit: abc`

	_, msgs := parseModelConfig(input, "model.conf")
	found := false
	for _, m := range msgs {
		if strings.Contains(m, "context-limit") && strings.Contains(m, "invalid integer") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected parse error about invalid integer for context-limit, got: %v", msgs)
	}
}

func TestParseModelConfig_MixedValidAndInvalid(t *testing.T) {
	input := `name: "Bad"
protocol-type: "foobar"
base-url: "https://api.example.com"
api-key: "k"
model-id: "model"
---
name: "Good"
protocol-type: "openai-chat-completions"
base-url: "https://api.example.com"
api-key: "k"
model-id: "gpt-4"
`
	models, msgs := parseModelConfig(input, "model.conf")
	if len(models) != 1 {
		t.Fatalf("expected 1 model (bad one skipped), got %d", len(models))
	}
	if models[0].Name != "Good" {
		t.Errorf("expected model name %q, got %q", "Good", models[0].Name)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d: %v", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0], "unknown protocol-type") {
		t.Errorf("expected protocol-type error, got: %s", msgs[0])
	}
}

func TestModelManagerGetLoadErrors(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "model.conf")

	badConfig := `name: "Bad Model"
protocol-type: "unknown_type"
base-url: ":://invalid"
model-id: ""
`
	if err := os.WriteFile(configPath, []byte(badConfig), 0600); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	mm := newModelManager(configPath)
	msgs := mm.getLoadErrors()

	if len(msgs) == 0 {
		t.Fatal("expected errors from invalid config, got none")
	}

	var foundProto, foundURL, foundModelName bool
	for _, m := range msgs {
		if strings.Contains(m, "unknown protocol-type") {
			foundProto = true
		}
		if strings.Contains(m, "invalid base-url") {
			foundURL = true
		}
		if strings.Contains(m, "missing required field model-id") {
			foundModelName = true
		}
	}
	if !foundProto {
		t.Errorf("missing protocol-type error in: %v", msgs)
	}
	if !foundURL {
		t.Errorf("missing base-url error in: %v", msgs)
	}
	if !foundModelName {
		t.Errorf("missing model-id error in: %v", msgs)
	}

	// Broken model should not be in the list
	if mm.ModelCount() != 0 {
		t.Errorf("expected 0 models, got %d", mm.ModelCount())
	}
}

func TestModelManagerNoErrorsOnValidConfig(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "model.conf")

	goodConfig := `name: "Good Model"
protocol-type: "openai-chat-completions"
base-url: "https://api.example.com"
api-key: "key"
model-id: "gpt-4"
`
	if err := os.WriteFile(configPath, []byte(goodConfig), 0600); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}

	mm := newModelManager(configPath)
	msgs := mm.getLoadErrors()

	if len(msgs) != 0 {
		t.Errorf("expected no errors from valid config, got: %v", msgs)
	}
	if mm.ModelCount() != 1 {
		t.Errorf("expected 1 model, got %d", mm.ModelCount())
	}
}
