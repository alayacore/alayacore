package terminal

// The text a user types — the prompt box's draft and an overlay filter's
// query — is user text, so it renders in the terminal's default foreground
// and unweighted, like the body it becomes once submitted. The box's rule
// carries the focus; bold in this UI marks a selection, a key or a name, not
// typed text.

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/protocol"
)

func TestUserTextInInputBoxesIsPlain(t *testing.T) {
	styles := DefaultStyles()

	// assertPlainRow finds the row carrying text and checks the SGR in effect
	// on the text itself: a reset (or nothing) — no color, no bold. The empty
	// prompt prefix the field renders with its own style is not the text, and
	// does not count against it.
	assertPlainRow := func(t *testing.T, view, text string) {
		t.Helper()
		for _, raw := range strings.Split(view, "\n") {
			at := strings.Index(raw, text)
			if at < 0 || !strings.Contains(stripANSI(raw), text) {
				continue
			}
			sgr := sgrAt(raw, at)
			if sgr != "" && sgr != "\x1b[m" {
				t.Errorf("typed text %q should be plain (default foreground, no weight), got SGR %q in %q", text, sgr, raw)
			}
			return
		}
		t.Fatalf("no row carries %q in the view:\n%q", text, stripANSI(view))
	}

	prompt := NewPromptInput(styles).WithWidth(40).WithValue("hello draft")
	assertPlainRow(t, prompt.View().Content, "hello draft")

	ms := NewModelSelector(styles).LoadModels([]protocol.ModelInfo{
		{ID: 1, Name: "gpt-4o", ProtocolType: protocol.ProtocolOpenAIChatCompletions},
	}, 1).Open().WithSize(60, 10)
	ms.FilterInput = ms.FilterInput.WithValue("gpt")
	assertPlainRow(t, ms.View().Content, "gpt")
}

// TestInputBoxesBlurToTheSameRegister: a box that is not the live target —
// the prompt when the display has the keyboard or the window lost focus, a
// selector's filter when the keyboard is on its list or the window lost focus
// — draws its rule, text and placeholder in the dim register, the same way for
// every input in the UI.
func TestInputBoxesBlurToTheSameRegister(t *testing.T) {
	styles := DefaultStyles()
	dim := NewStyle().Foreground(styles.ColorDim)

	prompt := NewPromptInput(styles).WithWidth(40).WithValue("hello draft").WithActive(false)
	if view := prompt.View().Content; !strings.Contains(view, dim.Render("hello draft")) {
		t.Errorf("a blurred prompt draft should be dim, got %q", view)
	}

	ms := NewModelSelector(styles).LoadModels([]protocol.ModelInfo{
		{ID: 1, Name: "gpt-4o", ProtocolType: protocol.ProtocolOpenAIChatCompletions},
	}, 1).Open().WithSize(60, 10)
	ms.FilterInput = ms.FilterInput.WithValue("gpt")

	// The window loses focus.
	ms = ms.WithFocus(false)
	if view := ms.View().Content; !strings.Contains(view, dim.Render("gpt")) {
		t.Errorf("a window-unfocused filter should be dim, got %q", view)
	}

	// The keyboard moves to the list.
	ms = ms.WithFocus(true)
	ms.FilteredListCore = ms.HandleTabKey()
	if view := ms.View().Content; !strings.Contains(view, dim.Render("gpt")) {
		t.Errorf("a list-focused filter should be dim, got %q", view)
	}
	ms.FilterInput = ms.FilterInput.WithValue("")
	if view := ms.View().Content; !strings.Contains(view, dim.Render("Search models...")) {
		t.Errorf("a blurred filter placeholder should be dim, got %q", view)
	}
}
