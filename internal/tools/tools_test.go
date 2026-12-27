package tools

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	code := m.Run()

	// Clean up temp files created by tests (truncation paths in
	// saveToTmpFile). Tests don't go through main.go's Cleanup().
	Cleanup()

	os.Exit(code)
}

// TestDefaultToolsEveryName pins that the registry's own names, listed, yield
// the whole registry in the registry's order — the order the request carries.
func TestDefaultToolsEveryName(t *testing.T) {
	names := make([]string, 0, len(BuiltinTools))
	for _, reg := range BuiltinTools {
		names = append(names, reg.Name)
	}
	tools, err := DefaultTools(ToolFilter{Selected: names})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := make([]string, 0, len(tools))
	for _, tool := range tools {
		got = append(got, tool.Definition.Name)
	}
	if !slices.Equal(got, names) {
		t.Errorf("tools = %v, want %v in registry order", got, names)
	}
}

func TestDefaultToolsNone(t *testing.T) {
	tools, err := DefaultTools(ToolFilter{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tools) != 0 {
		t.Errorf("expected 0 tools, got %d", len(tools))
	}
}

func TestDefaultToolsFilter(t *testing.T) {
	tools, err := DefaultTools(ToolFilter{Selected: []string{"read", "write"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tools) != 2 {
		t.Errorf("expected 2 tools, got %d", len(tools))
	}
}

func TestDefaultToolsUnknown(t *testing.T) {
	_, err := DefaultTools(ToolFilter{Selected: []string{"read", "blah"}})
	if err == nil {
		t.Fatal("expected error for unknown tool name")
	}
	if !strings.Contains(err.Error(), "blah") {
		t.Errorf("expected error to mention 'blah', got: %v", err)
	}
	if !strings.Contains(err.Error(), "unknown built-in tool") {
		t.Errorf("expected error to mention 'unknown built-in tool', got: %v", err)
	}
}

// TestRegistryNameIsTheToolName: a registration's Name is what --builtin-tools
// and --tool-confirm match, and the constructor's Definition.Name is what the
// model calls. They are one word in two places, and a rename that reached one
// and not the other would leave a filter that silently selects nothing — the
// two spellings the vocabulary exists to prevent. Checked for every entry so a
// tool added later is covered without anyone remembering this test.
func TestRegistryNameIsTheToolName(t *testing.T) {
	for _, reg := range BuiltinTools {
		if got := reg.New().Definition.Name; got != reg.Name {
			t.Errorf("BuiltinTools entry %q builds a tool named %q — the filter name and the tool the model calls must be one word", reg.Name, got)
		}
	}
}
