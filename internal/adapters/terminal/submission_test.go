package terminal

// The submitted-line grammar: one function classifies a line as a prompt or a
// command, so the two never have to agree by convention. The table is the
// definition; the routing test is the contract applied.

import (
	"bytes"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/wire"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

func TestParseSubmission(t *testing.T) {
	tests := []struct {
		name string
		line string
		want Submission
	}{
		{"empty", "", PromptSubmission{Text: ""}},
		{"spaces only", "   ", PromptSubmission{Text: ""}},
		{"plain prompt", "hello world", PromptSubmission{Text: "hello world"}},
		{"leading whitespace is content", "  hi", PromptSubmission{Text: "  hi"}},
		{"an indented block keeps its first line's indentation", "    y := 1\n    z := 2", PromptSubmission{Text: "    y := 1\n    z := 2"}},
		{"trailing whitespace is not", "hi  ", PromptSubmission{Text: "hi"}},
		{"trailing line endings are not", "hi\n", PromptSubmission{Text: "hi"}},
		{"inner lines are untouched", "a  b\n  c  \n", PromptSubmission{Text: "a  b\n  c"}},
		{"bare command", ":quit", CommandSubmission{Raw: "quit", Name: "quit"}},
		{"short command", ":q", CommandSubmission{Raw: "q", Name: "q"}},
		{"command with args", ":save /tmp/x", CommandSubmission{Raw: "save /tmp/x", Name: "save", Args: "/tmp/x"}},
		{"command name with args", ":quit foo", CommandSubmission{Raw: "quit foo", Name: "quit", Args: "foo"}},
		{"colon only", ":", CommandSubmission{}},
		{"leading spaces then colon", "  :help  ", CommandSubmission{Raw: "help", Name: "help"}},
		{"args keep inner spacing", ":save  a  b ", CommandSubmission{Raw: "save  a  b", Name: "save", Args: "a  b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseSubmission(tt.line); got != tt.want {
				t.Errorf("parseSubmission(%q) = %#v, want %#v", tt.line, got, tt.want)
			}
		})
	}
}

// TestBlankDraftIsRefusedOutLoud pins what Enter does with a draft that holds
// nothing but whitespace: nothing is sent, the box is cleared, and the reason is
// said in the transcript. Silence there reads as a key that did not work — the
// draft is not content (`parseSubmission` emptied it), but it is not the empty box
// either, and the two have to be told apart. An empty box stays a no-op.
func TestBlankDraftIsRefusedOutLoud(t *testing.T) {
	m := newTestTerminal()
	var sent bytes.Buffer
	m.sessionPipe = bufferWriteCloser{&sent}
	m.promptBox = m.promptBox.WithValue("  \t ")

	next, cmd := m.handleSubmit()
	if cmd == nil {
		t.Fatal("a whitespace-only draft was accepted in silence")
	}
	msg := cmd()
	refusal, ok := msg.(elm.DisplayErrorMsg)
	if !ok {
		t.Fatalf("a whitespace-only draft answered %T, want a refusal", msg)
	}
	if !strings.Contains(refusal.Message, "whitespace") {
		t.Errorf("refusal = %q, want it to say the draft is whitespace", refusal.Message)
	}
	if sent.Len() != 0 {
		t.Errorf("a whitespace-only draft sent a frame: %q", sent.String())
	}
	if got := next.promptBox.Value(); got != "" {
		t.Errorf("the refused draft stayed in the box: %q", got)
	}

	// An empty box is still the no-op it was: Enter there is not an error.
	empty := newTestTerminal()
	empty.sessionPipe = bufferWriteCloser{&sent}
	if _, cmd := empty.handleSubmit(); cmd != nil {
		t.Error("Enter on an empty box produced a command")
	}

	// A draft with attachments sends with no text: the refusal is about the text
	// being whitespace, not about the text being short.
	withAttachment := newTestTerminal()
	withAttachment.sessionPipe = bufferWriteCloser{&sent}
	withAttachment.promptBox = withAttachment.promptBox.WithValue("   ")
	withAttachment.pendingAttachments = []attachment{{path: "/tmp/a.png", kind: wire.KindImage}}
	if _, cmd := withAttachment.handleSubmit(); cmd == nil {
		t.Error("a draft carrying an attachment was refused")
	}
}

// TestSubmissionGrammarRoutesLocally pins the split the grammar decides: a local
// command is handled by the adapter, while the same name carrying arguments is
// the session's command and never opens a local dialog.
func TestSubmissionGrammarRoutesLocally(t *testing.T) {
	m := newTestTerminal()
	m.promptBox = m.promptBox.WithValue(":q")
	m = feedMsg(t, m, elm.KeyPressMsg{Code: keys.KeyEnter})
	if !m.confirmOverlay.IsOpen() {
		t.Fatal(":q did not open the local quit confirm")
	}

	m = newTestTerminal()
	m.promptBox = m.promptBox.WithValue(":quit foo")
	m = feedMsg(t, m, elm.KeyPressMsg{Code: keys.KeyEnter})
	if m.confirmOverlay.IsOpen() {
		t.Fatal(":quit foo was treated as the local quit; arguments must go to the session")
	}
	if m.promptBox.Value() != "" {
		t.Errorf("a command should clear the input, got %q", m.promptBox.Value())
	}
}

// A local command with no session command behind it answers for its own
// arguments. Forwarding one — which is what ":help me" did — hands a name the
// session has never heard of to the only side that cannot explain it, and the
// user reads "unknown command: help" about a command they just used.
//
// The set is derived from the table, so a control added without a session
// counterpart is covered the moment it is written down.
func TestLocalCommandsWithoutASessionCommandRefuseTheirArguments(t *testing.T) {
	checked := 0
	for _, lc := range localCommands {
		if _, inSession := commands.DefinitionOf(lc.name); inSession {
			continue // a wrapper: it defers, and the session owns that shape
		}
		checked++
		t.Run(lc.name, func(t *testing.T) {
			m := newTestTerminal()
			m.promptBox = m.promptBox.WithValue(":" + lc.name + " more")

			next, cmd := m.handleSubmit()
			if cmd == nil {
				t.Fatalf(":%s with an argument was accepted in silence", lc.name)
			}
			msg := cmd()
			refusal, ok := msg.(elm.DisplayErrorMsg)
			if !ok {
				t.Fatalf(":%s with an argument answered %T, want a refusal", lc.name, msg)
			}
			if want := ":" + lc.name + " takes no arguments"; !strings.Contains(refusal.Message, want) {
				t.Errorf("refusal = %q, want it to say %q", refusal.Message, want)
			}
			// Nothing acted and nothing was sent, but the line is consumed like
			// every other command's: a refusal that left it in the box would be
			// the only one that did.
			if got := next.promptBox.Value(); got != "" {
				t.Errorf("input = %q, want the refused command consumed like any other", got)
			}
			if next.helpOverlay.IsOpen() {
				t.Error("a refused :help opened the overlay anyway")
			}
		})
	}
	if checked == 0 {
		t.Error("no local command was checked — the table no longer has one the session does not")
	}
}
