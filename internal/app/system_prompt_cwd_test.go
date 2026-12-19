package app

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/tools"
)

// The CWD line must say what a bare directory leaves to inference: that a shell
// command already starts there. Told only the directory, a model can read the
// line as the place to move to and prepend `cd <dir> &&` to a command that
// would have run in <dir> anyway — a habit seen with smaller local models in a
// fresh context, before history could be blamed.
//
// The line states the fact only. "do not prepend cd" is a rule, and the rule is
// stated once — in the shell tool's own description, where the call is written
// (TestPromptFragmentsStateTheCwdDefault in tools/shell pins it). A second copy
// here would read as two homes for one rule and could drift from the other.
func TestSystemPromptCWDStatesShellAlreadyStartsThere(t *testing.T) {
	with := systemPromptCWD("/work/project", true)

	const want = "Current working directory: /work/project (shell commands already start here)"
	if with != want {
		t.Errorf("shell enabled: line = %q, want %q", with, want)
	}
	if strings.Contains(with, "do not prepend cd") {
		t.Errorf("the system prompt states the rule the shell description owns: %q", with)
	}
}

// With no shell tool in the request the clause would name a tool that is not
// there, so the line is the bare directory — the gate the rg sentence and the
// skills workdir clause follow.
func TestSystemPromptCWDOmitsShellClauseWithoutShellTool(t *testing.T) {
	without := systemPromptCWD("/work/project", false)

	if want := "Current working directory: /work/project"; without != want {
		t.Errorf("shell disabled: line = %q, want %q", without, want)
	}
}

// The gate has to hold at the caller, not only in the helper: Setup builds the
// prompt from the enabled tools, and a prompt for a tool set without shell must
// not carry the clause even though the directory line itself is always present.
func TestSetupCWDClauseFollowsTheEnabledTools(t *testing.T) {
	for _, tc := range []struct {
		name      string
		selected  []string
		wantShell bool
	}{
		{"read and shell", []string{"read", "shell"}, true},
		{"read only", []string{"read"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Setup(&config.Settings{
				BuiltinTools: tools.ToolFilter{Selected: tc.selected},
			})
			if err != nil {
				t.Fatal(err)
			}

			prompt := cfg.SystemPrompt
			if !strings.Contains(prompt, "Current working directory: ") {
				t.Fatalf("setup produced no CWD line:\n%s", prompt)
			}
			if has := strings.Contains(prompt, "already start here"); has != tc.wantShell {
				t.Errorf("shell clause present = %v, want %v:\n%s", has, tc.wantShell, prompt)
			}
		})
	}
}
