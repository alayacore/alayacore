package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/alayacore/alayacore/internal/tools"
)

func TestParseReasoningLevelFlag(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    int
		wantSet bool
	}{
		{"explicit off", []string{"--reasoning-level", "0"}, ReasoningLevelOff, true},
		{"explicit normal", []string{"--reasoning-level=1"}, ReasoningLevelNormal, true},
		{"explicit max", []string{"--reasoning-level", "2"}, ReasoningLevelMax, true},
		{"absent keeps default", nil, DefaultReasoningLevel, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			os.Args = append([]string{"alayacore"}, tt.args...)
			s := Parse()
			if s.ReasoningLevel != tt.want {
				t.Errorf("ReasoningLevel = %d, want %d", s.ReasoningLevel, tt.want)
			}
			if s.ReasoningLevelSet != tt.wantSet {
				t.Errorf("ReasoningLevelSet = %v, want %v", s.ReasoningLevelSet, tt.wantSet)
			}
		})
	}
}

func TestParseToolTimeoutFlag(t *testing.T) {
	// Parse reads os.Args, which is process-global: restore it, or every test
	// that runs after this one in the same binary sees these flags.
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })

	tests := []struct {
		name string
		args []string
		want int
	}{
		{"absent means no limit", nil, 0},
		{"explicit no limit", []string{"--tool-timeout=0"}, 0},
		{"explicit 30 seconds", []string{"--tool-timeout", "30"}, 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			os.Args = append([]string{"alayacore"}, tt.args...)
			s := Parse()
			if s.ToolTimeout != tt.want {
				t.Errorf("ToolTimeout = %d, want %d", s.ToolTimeout, tt.want)
			}
		})
	}
}

func TestParseNoMarkdownFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{"absent means markdown on by default", nil, false},
		{"explicit disable", []string{"--no-markdown"}, true},
		{"explicit disable with equals", []string{"--no-markdown=true"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			os.Args = append([]string{"alayacore"}, tt.args...)
			s := Parse()
			if s.NoMarkdown != tt.want {
				t.Errorf("NoMarkdown = %v, want %v", s.NoMarkdown, tt.want)
			}
		})
	}
}

// --config-path accepts a leading "~" as --session and --skill do: a shell
// expands it on Unix, but cmd.exe and a quoted path carry it literally, and
// every path derived from it (model.conf, runtime.conf, mcp.conf, themes/)
// follows the same directory.
func TestParseConfigPathExpandsTilde(t *testing.T) {
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	os.Args = []string{"alayacore", "--config-path", "~/alaya"}
	s := Parse()
	wantDir := filepath.Join(home, "alaya")
	for name, got := range map[string]string{
		"model":   s.ModelConfig,
		"runtime": s.RuntimeConfig,
		"mcp":     s.MCPConfigPath,
		"themes":  s.ThemesFolder,
	} {
		if filepath.Dir(got) != wantDir {
			t.Errorf("%s path = %q, want it under %q", name, got, wantDir)
		}
	}
}

// TestParseBuiltinToolsFlag pins the tool list each spelling of the flag
// produces, the unwritten one included. It goes through DefaultTools rather than
// reading the filter back: what a run gets is the tool list, in the registry's
// order however the filter listed them, and a default naming a tool the registry
// lacks would otherwise reach the user as "invalid --builtin-tools" on a start
// that passed no such flag.
func TestParseBuiltinToolsFlag(t *testing.T) {
	// Parse reads os.Args, which is process-global: restore it, or every test
	// that runs after this one in the same binary sees these flags.
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })

	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"absent means every built-in tool", nil, []string{"read", "edit", "write", "shell"}},
		{"explicit list", []string{"--builtin-tools=shell,read"}, []string{"read", "shell"}},
		{"empty means no built-in tools", []string{"--builtin-tools="}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			os.Args = append([]string{"alayacore"}, tt.args...)
			got, err := tools.DefaultTools(Parse().BuiltinTools)
			if err != nil {
				t.Fatalf("DefaultTools for %v: %v", tt.args, err)
			}
			names := make([]string, 0, len(got))
			for _, tool := range got {
				names = append(names, tool.Definition.Name)
			}
			if !slices.Equal(names, tt.want) {
				t.Errorf("built-in tools = %v, want %v", names, tt.want)
			}
		})
	}
}
