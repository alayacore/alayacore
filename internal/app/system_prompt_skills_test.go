package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/tools"
)

// The skills section ends by naming the shell tool's workdir argument. That
// half belongs to the shell tool, which may not be in the request —
// --builtin-tools=read,write and --builtin-tools= both lack it — so it is
// said only when the tool is enabled, the way the rg sentence is. The folder
// is named either way: it is what a relative path in a skill resolves
// against, whatever runs the command.
func TestSkillsSectionNamesShellWorkdirOnlyWhenUsable(t *testing.T) {
	const workdir = "shell tool's workdir"

	if with := systemPromptSkills(true); !strings.Contains(with, workdir) {
		t.Errorf("shell enabled: the skills section no longer names the workdir argument:\n%s", with)
	}

	for _, section := range []string{systemPromptSkills(true), systemPromptSkills(false)} {
		if !strings.Contains(section, "<location>") {
			t.Errorf("the skills section lost the folder it points at:\n%s", section)
		}
	}

	if without := systemPromptSkills(false); strings.Contains(strings.ToLower(without), "shell") {
		t.Errorf("shell disabled: the skills section still names the shell tool:\n%s", without)
	}
}

// The gate has to hold at the caller, not only in the helper: Setup builds the
// prompt from the enabled tools, and a prompt for a tool set without shell
// must not name it even when skills are loaded.
func TestSetupSkillsSectionFollowsTheEnabledTools(t *testing.T) {
	cont := t.TempDir()
	dir := filepath.Join(cont, "demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "---\nname: demo\ndescription: a skill for the prompt test\n---\nbody\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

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
				Skills:       []string{cont},
				BuiltinTools: tools.ToolFilter{Selected: tc.selected},
			})
			if err != nil {
				t.Fatal(err)
			}

			prompt := cfg.SystemPrompt
			if !strings.Contains(prompt, "<available_skills>") {
				t.Fatalf("setup produced no skills block:\n%s", prompt)
			}
			if named := strings.Contains(prompt, "shell tool's workdir"); named != tc.wantShell {
				t.Errorf("shell workdir named = %v, want %v:\n%s", named, tc.wantShell, prompt)
			}

			// The fragment is joined, not padded: one blank line at each seam,
			// never two.
			for _, seam := range []string{"\n\n\n<available_skills>", "</available_skills>\n\n\n"} {
				if strings.Contains(prompt, seam) {
					t.Errorf("the skills block is padded by an extra newline (%q):\n%q", seam, prompt)
				}
			}
		})
	}
}
