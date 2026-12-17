package config

import (
	"os"
	"path/filepath"
	"testing"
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

func TestParseCommandTimeoutFlag(t *testing.T) {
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
		{"explicit no limit", []string{"--command-timeout=0"}, 0},
		{"explicit 30 seconds", []string{"--command-timeout", "30"}, 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			os.Args = append([]string{"alayacore"}, tt.args...)
			s := Parse()
			if s.CommandTimeout != tt.want {
				t.Errorf("CommandTimeout = %d, want %d", s.CommandTimeout, tt.want)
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
