package terminal

import (
	"fmt"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

func TestGenericHandler_FormatCall_WithArgs(t *testing.T) {
	h := &GenericHandler{name: "my_tool"}

	// Normal input with actual arguments should show the args
	result := h.FormatCall([]byte(`{"key":"value"}`))
	expected := "my_tool: {\"key\":\"value\"}\n"
	if result.Block != expected || result.Annotation != "" {
		t.Errorf("FormatCall with args = %+v, want block %q and no annotation", result, expected)
	}
}

// TestGenericHandlerCompactsPrettyJSON verifies pretty-printed JSON
// arguments (hard newlines inside the payload) are compacted to a single
// line — otherwise the parameter shows hard line breaks mid-parameter and
// copying yields newlines in the middle of the tool call.
func TestGenericHandlerCompactsPrettyJSON(t *testing.T) {
	h := &GenericHandler{name: "custom_tool"}

	pretty := []byte("{\n  \"command\": \"ls\",\n  \"path\": \"/tmp\"\n}")
	got := h.FormatCall(pretty)
	want := "custom_tool: {\"command\":\"ls\",\"path\":\"/tmp\"}\n"
	if got.Block != want {
		t.Errorf("FormatCall(pretty) = %q, want %q", got.Block, want)
	}
	if strings.Contains(got.Block, "\n") && got.Block != want {
		t.Errorf("FormatCall output contains unexpected newlines: %q", got.Block)
	}

	// Non-JSON input (defensive fallback) passes through unchanged.
	if got := h.FormatCall([]byte("plain text")); got.Block != "custom_tool: plain text\n" {
		t.Errorf("FormatCall(non-JSON) = %q", got.Block)
	}
}

// TestEditHandlerBlankLineChangeKeepsItsMarker pins the shape of a diff
// whose whole change is a blank line. The call is one that actually happened,
// as recorded: old-string ends with a newline and new-string does not, so the
// two lines above it are identical and the entire edit is the removal of one
// empty line. That row carries "- " like any other removal — the text after the
// marker is empty, which is why the marker, not the text, has to say what
// happened to the line.
func TestEditHandlerBlankLineChangeKeepsItsMarker(t *testing.T) {
	h := &EditHandler{}
	input := `{"path":"internal/mcp/client.go",` +
		`"old-string":"// loadTransport returns the current transport, or nil.\nfunc (c *Client) loadTransport() Transport {\n",` +
		`"new-string":"// loadTransport returns the current transport, or nil.\nfunc (c *Client) loadTransport() Transport {"}`

	got := h.FormatCall([]byte(input))
	want := "edit: internal/mcp/client.go\n" +
		"  // loadTransport returns the current transport, or nil.\n" +
		"  func (c *Client) loadTransport() Transport {\n" +
		"- "
	if got.Block != want {
		t.Errorf("FormatCall:\n  got:  %q\n  want: %q", got.Block, want)
	}
}

// TestEditHandlerFormatCallHugeInput pins the size cap. A pair of huge
// arguments — the shape that once allocated an 800MB table and took the session
// down with it — is not diffed at all, and the block says so in one row. It
// must not draw every line as removed and added instead: that is a claim about
// the change nobody made, and the longest way to say nothing.
func TestEditHandlerFormatCallHugeInput(t *testing.T) {
	h := &EditHandler{}
	// JSON-escaped already: the block is one line per entry, joined.
	makeBlock := func(prefix string, n int) string {
		lines := make([]string, n)
		for i := range lines {
			lines[i] = fmt.Sprintf("%s-%d", prefix, i)
		}
		return strings.Join(lines, `\n`)
	}
	// Both sides exceed the cap (2*text.MaxDiffLines+1 lines each) and share no end
	// at all, so the whole pair is the undiffable middle.
	n := 2*text.MaxDiffLines + 1
	input := `{"path":"f","old-string":"` + makeBlock("old", n) + `","new-string":"` + makeBlock("new", n) + `"}`

	result := h.FormatCall([]byte(input))
	want := fmt.Sprintf("edit: f\n… %d lines hidden, too large to diff", 2*n)
	if result.Block != want {
		t.Errorf("FormatCall:\n  got:  %q\n  want: %q", result.Block, want)
	}
}

// TestReadHandlerFormatCallShowsRange: the read line spells its range as
// "key = value" pairs after the path, the same spelling the workdir annotation
// uses.
func TestReadHandlerFormatCallShowsRange(t *testing.T) {
	h := &ReadHandler{}

	got := h.FormatCall([]byte(`{"path":"/tmp/a.go","start-line":5,"num-lines":10}`))
	if want := "read: /tmp/a.go, start = 5, count = 10\n"; got.Block != want {
		t.Errorf("FormatCall = %q, want %q", got.Block, want)
	}

	got = h.FormatCall([]byte(`{"path":"/tmp/a.go"}`))
	if want := "read: /tmp/a.go\n"; got.Block != want {
		t.Errorf("FormatCall without range = %q, want %q", got.Block, want)
	}
}

// shell names a directory now, and where a command ran is part of
// what it was: "./scripts/fetch.sh" in the skill's folder and in the project are
// different calls that would otherwise print identically.
func TestShellHandlerFormatCallShowsWorkDir(t *testing.T) {
	h := &ShellHandler{}

	plain := h.FormatCall([]byte(`{"command":"ls -la"}`))
	if want := "shell: ls -la\n"; plain.Block != want || plain.Annotation != "" {
		t.Errorf("without workdir = %+v, want block %q and no annotation", plain, want)
	}

	// The workdir is the call's own annotation, after the command, so it cannot
	// be read as one of the command's own arguments (see dirMarker).
	withDir := h.FormatCall([]byte(`{"command":"./scripts/fetch.sh","workdir":"/home/me/skills/weather"}`))
	if want := "shell: ./scripts/fetch.sh\n"; withDir.Block != want {
		t.Errorf("with workdir block = %q, want %q", withDir.Block, want)
	}
	if want := "workdir = /home/me/skills/weather"; withDir.Annotation != want {
		t.Errorf("with workdir annotation = %q, want %q", withDir.Annotation, want)
	}
	if want := "shell: ./scripts/fetch.sh\nworkdir = /home/me/skills/weather\n"; withDir.full() != want {
		t.Errorf("with workdir full() = %q, want %q", withDir.full(), want)
	}

	// An empty workdir is the same call as no workdir; it must not print "workdir = ".
	if got := h.FormatCall([]byte(`{"command":"ls","workdir":""}`)); got.Block != "shell: ls\n" || got.Annotation != "" {
		t.Errorf("empty workdir = %+v", got)
	}

	if got := h.FormatCall([]byte(`{broken`)); got.Block != "shell: <parse error>" || got.Annotation != "" {
		t.Errorf("unparsable input = %+v", got)
	}
}

// TestShellHandlerFormatCallKeepsCommandText: the command keeps the line
// breaks and tabs the call wrote — the unfolded window draws them as content —
// and a literal backslash-n the command contains stays those two characters.
func TestShellHandlerFormatCallKeepsCommandText(t *testing.T) {
	h := &ShellHandler{}

	display := h.FormatCall([]byte(`{"command":"for i in 1 2; do\n\techo $i\ndone"}`))
	if want := "shell: for i in 1 2; do\n\techo $i\ndone\n"; display.Block != want {
		t.Errorf("multi-line command block = %q, want %q", display.Block, want)
	}
	if display.Annotation != "" {
		t.Errorf("no workdir should carry no annotation, got %q", display.Annotation)
	}

	lit := h.FormatCall([]byte(`{"command":"printf 'a\\nb'"}`))
	if want := "shell: printf 'a\\nb'\n"; lit.Block != want {
		t.Errorf("literal backslash-n block = %q, want %q", lit.Block, want)
	}
}
