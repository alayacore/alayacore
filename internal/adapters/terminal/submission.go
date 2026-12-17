package terminal

// The grammar of a submitted input line. A line is either a prompt or a
// ":"-command — that is the whole language — and deciding which, and splitting a
// command into a name and its arguments, is one function instead of a CutPrefix
// in the submit path and a second split in the command path.

import (
	"strings"

	"github.com/alayacore/alayacore/internal/commands"
)

// Submission is what a submitted line is. Sealed: only this package defines
// implementations.
type Submission interface{ isSubmission() }

// PromptSubmission is text to send to the model.
type PromptSubmission struct{ Text string }

func (PromptSubmission) isSubmission() {}

// CommandSubmission is a ":"-command. Raw is the text after the colon, trimmed —
// what the session receives when the command is not one the adapter handles
// itself. Name and Args are its split form, for matching the adapter-local
// commands.
type CommandSubmission struct {
	Raw  string
	Name string
	Args string
}

func (CommandSubmission) isSubmission() {}

// parseSubmission classifies one input line. The leading ':' (after trimming)
// makes it a command; anything else is prompt text. The command's name is its
// first whitespace-separated token and the rest is the arguments.
//
// Prompt text is not trimmed the way the classification is: leading whitespace
// in a draft is content — the indentation of a typed or pasted block — so only
// the line endings and trailing spaces a draft collects at its end go, which is
// all plainio and terseio remove either. A whitespace-only draft classifies as
// empty text here, which is what a caller sends or refuses on: keybinds.go →
// handleSubmit refuses it out loud rather than sending it (docs/tui.md → "Input &
// Actions"), and the piped adapters (plainio, terseio), which have no box to
// clear and no reader to tell, send nothing for it, as for an empty line.
func parseSubmission(line string) Submission {
	if trimmed := strings.TrimSpace(line); trimmed != "" && trimmed[0] == ':' {
		rest := strings.TrimSpace(trimmed[1:])
		name, args := commands.SplitCommand(rest)
		return CommandSubmission{Raw: rest, Name: name, Args: args}
	}
	text := strings.TrimRight(line, " \t\r\n")
	if text == "" {
		return PromptSubmission{}
	}
	return PromptSubmission{Text: text}
}
