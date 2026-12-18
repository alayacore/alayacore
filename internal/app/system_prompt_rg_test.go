package app

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The rg sentence is the one part of the prompt about the machine rather than
// the source: rg is named only when it is on PATH and the tool that runs it is
// enabled. Both halves are pinned, and the silence is too — a prompt that
// named a binary the machine does not have would buy a failed command.
func TestBaseSystemPromptNamesRgOnlyWhenUsable(t *testing.T) {
	if with := baseSystemPrompt(true, true); !strings.Contains(with, systemPromptRgHint) {
		t.Errorf("rg on PATH and shell enabled: the prompt does not carry the rg sentence:\n%s", with)
	}

	for _, tc := range []struct {
		name      string
		rg, shell bool
	}{
		{"rg missing", false, true},
		{"shell tool disabled", true, false},
		{"neither", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := baseSystemPrompt(tc.rg, tc.shell)
			if prompt != systemPromptBase {
				t.Errorf("the prompt should be the base text verbatim, got:\n%s", prompt)
			}
			if strings.Contains(prompt, "ripgrep") {
				t.Errorf("the prompt names rg although it is not usable:\n%s", prompt)
			}
		})
	}
}

// The rg sentence adds the machine's fact — rg is on PATH, the shell tool runs
// it — and not the search rule a second time: that rule is stated once in
// systemPromptBase, and repeating it when rg is present only dilutes it. When
// rg is absent the rule still stands alone.
func TestRgHintAddsOnlyTheMachineFact(t *testing.T) {
	with := baseSystemPrompt(true, true)
	if n := strings.Count(strings.ToLower(with), "before reading"); n != 1 {
		t.Errorf(`the rg hint repeats the search-before-read rule: "before reading" appears %d times in:`, n)
		t.Logf("prompt:\n%s", with)
	}
}

// ripgrepOnPath reads PATH and nothing else: an executable named rg is what
// makes the sentence true.
func TestRipgrepOnPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if ripgrepOnPath() {
		t.Fatal("an empty directory on PATH must not report rg")
	}

	dir := t.TempDir()
	name := "rg"
	if runtime.GOOS == "windows" {
		name = "rg.exe"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("not a real rg\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if !ripgrepOnPath() {
		t.Errorf("an executable %s on PATH must report rg as present", name)
	}
}
