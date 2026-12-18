package app

import (
	"regexp"
	"strings"
	"testing"
)

// TestSystemPromptStatesTheVerifyRule pins the base prompt's one statement
// about what the model owes the truth: check with tools before claiming, and
// say so when it did not. It names no tool — the actions are verbs, and the
// rule holds for every --builtin-tools list — and it is unconditional: it sits
// in systemPromptBase, not behind a machine fact.
func TestSystemPromptStatesTheVerifyRule(t *testing.T) {
	prompt := strings.ToLower(systemPromptBase)

	for _, want := range []string{"verify with tools", "read the file", "run the command", "check the result", "say so"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("base prompt no longer states the verify rule (%q missing):\n%s", want, systemPromptBase)
		}
	}
}

// TestSystemPromptStatesSearchBeforeReadWithoutNamingATool pins the search
// rule the base prompt states — locate code and patterns before reading files
// in detail — and the way it must be stated.
//
// The rule is about order, not about a tool: there is no built-in tool called
// `search` (v25 removed it), and searching is whatever the model has — `rg` or
// `grep` in the shell, an MCP-provided search tool, or anything else. One
// prompt string serves all of them, so a name written here would be false on
// the machine or the --builtin-tools list that lacks it. The base prompt
// therefore names nothing, and the only sentence allowed to name a binary is
// the rg hint, which baseSystemPrompt adds only when rg can be run (see
// TestBaseSystemPromptNamesRgOnlyWhenUsable).
func TestSystemPromptStatesSearchBeforeReadWithoutNamingATool(t *testing.T) {
	prompt := strings.ToLower(systemPromptBase)

	for _, want := range []string{"search before reading", "locate code and patterns", "detailed inspection"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("base prompt no longer states the search-before-read rule (%q missing):\n%s", want, systemPromptBase)
		}
	}

	for _, named := range []string{`\brg\b`, `\bripgrep\b`, `\bgrep\b`, `\bfind\b`, `\bsearch\b\s+tool`} {
		if regexp.MustCompile(named).MatchString(prompt) {
			t.Errorf("base prompt names a search tool or binary (/%s/): the rule is written for whatever the model has, and a name here is false wherever that tool is absent. Naming rg is the rg hint's job, and only when rg is usable:\n%s", named, systemPromptBase)
		}
	}
}

// TestSystemPromptStatesToolCallOrderWithoutNamingAMode pins the one rule the
// base prompt has to state about tool calls, and the way it must be stated.
//
// The guarantee that holds for every model.conf is the weak one: a step's calls
// may run concurrently and in any order, so a call that needs another call's
// result belongs in a later step. `serial-tool-calls: true` gives a model the
// stronger promise — declared order — but the prompt is one string, built once
// (app.Setup) and handed unchanged to every model the session switches to. So a
// prompt written for serial mode would be telling the model to rely on a
// property that the same session loses the moment the user picks a model that
// does not set the option, and the history carries the consequences of that
// reliance across the switch.
//
// Hence: state what the model may rely on, never an execution mode. A rewrite
// that says "tool calls run in parallel" (or "run in order") is false under the
// other setting, and this test is what stops one from landing quietly.
func TestSystemPromptStatesToolCallOrderWithoutNamingAMode(t *testing.T) {
	prompt := strings.ToLower(systemPromptBase)

	for _, want := range []string{"concurrently", "any order", "later step"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("base prompt no longer states the tool-call order contract (%q missing):\n%s", want, systemPromptBase)
		}
	}

	for _, mode := range []string{"serial", "parallel", "one at a time", "in order"} {
		if strings.Contains(prompt, mode) {
			t.Errorf("base prompt names an execution mode (%q). It is one string for every model.conf, so a mode-specific promise is false for the other mode, and a model that switched mid-session keeps relying on it:\n%s",
				mode, systemPromptBase)
		}
	}
}
