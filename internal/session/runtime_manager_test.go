package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeManager(t *testing.T) {
	tmpDir := t.TempDir()

	runtimePath := filepath.Join(tmpDir, "runtime.conf")

	rm := newRuntimeManager(runtimePath)
	if rm.getActiveModel() != "" {
		t.Errorf("Expected empty active model, got: %s", rm.getActiveModel())
	}

	if err := rm.setActiveModel("Test Model"); err != nil {
		t.Errorf("Failed to set active model: %v", err)
	}
	if rm.getActiveModel() != "Test Model" {
		t.Errorf("Expected 'Test Model', got: %s", rm.getActiveModel())
	}

	if _, err := os.Stat(runtimePath); os.IsNotExist(err) {
		t.Error("Runtime config file was not created")
	}

	rm2 := newRuntimeManager(runtimePath)
	if rm2.getActiveModel() != "Test Model" {
		t.Errorf("Expected 'Test Model' after reload, got: %s", rm2.getActiveModel())
	}
}

// A runtime config that exists but cannot be read is reported rather than
// swallowed: the session falls back to the first model, and without a message
// that fallback is indistinguishable from a machine that never saved a choice.
func TestRuntimeManagerUnreadableFileIsReported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime.conf")
	// A directory where the config file goes: it exists, and reading it as a
	// file fails for root too, so the test cannot pass vacuously.
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}

	rm := newRuntimeManager(path)

	errs := rm.getLoadErrors()
	if len(errs) == 0 {
		t.Fatal("an unreadable runtime config was not reported")
	}
	if !strings.Contains(strings.Join(errs, "\n"), "runtime.conf") {
		t.Errorf("load errors = %v, want the file named", errs)
	}
	if got := rm.getActiveModel(); got != "" {
		t.Errorf("active model = %q, want the empty fallback", got)
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Error("the loader replaced a path that already existed")
	}
}

func TestParseRuntimeConfig(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		expected string
	}{
		{
			name:     "with double quotes",
			content:  `active-model: "My Model"`,
			expected: "My Model",
		},
		{
			name:     "with single quotes",
			content:  `active-model: 'My Model'`,
			expected: "My Model",
		},
		{
			name:     "without quotes",
			content:  `active-model: My Model`,
			expected: "My Model",
		},
		{
			name:     "with comments",
			content:  "# Comment\nactive-model: \"My Model\"\n# Another comment",
			expected: "My Model",
		},
		{
			name:     "empty content",
			content:  "",
			expected: "",
		},
		{
			name:     "no active-model field",
			content:  "other_field: value",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, _ := parseRuntimeConfig(tt.content, "runtime.conf")
			if config.ActiveModel != tt.expected {
				t.Errorf("Expected %q, got %q", tt.expected, config.ActiveModel)
			}
		})
	}
}

func TestFormatRuntimeConfig(t *testing.T) {
	config := runtimeConfig{ActiveModel: "Test Model"}
	result := formatRuntimeConfig(config)

	if !strings.Contains(result, `active-model: "Test Model"`) {
		t.Errorf("Expected output to contain active-model, got: %s", result)
	}
}

func TestRuntimeManagerCreatesFileOnLoad(t *testing.T) {
	tmpDir := t.TempDir()

	runtimePath := filepath.Join(tmpDir, "runtime.conf")

	if _, err := os.Stat(runtimePath); !os.IsNotExist(err) {
		t.Fatal("Runtime file should not exist initially")
	}

	// A manager constructed and never written to still leaves a file behind: the
	// first run has to end with a config the user can edit.
	rm := newRuntimeManager(runtimePath)

	if _, err := os.Stat(runtimePath); os.IsNotExist(err) {
		t.Error("Runtime config file was not created on Load")
	}

	if rm.getActiveModel() != "" {
		t.Errorf("Expected empty active model, got: %s", rm.getActiveModel())
	}
}
