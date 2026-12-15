package terminal

// What a selected row in an overlay list looks like. Weight and an underline, on the
// part that names the item — a model's name, a help row's key — and nothing on the
// columns beside it: a context limit reads the same whichever row is selected, and a
// third color for a row was a register the box does not have.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/protocol"
)

// sgrAt returns the SGR sequence in effect at the given byte offset of rendered.
func sgrAt(rendered string, at int) string {
	if strings.HasPrefix(rendered[at:], "\x1b[") {
		if end := strings.IndexByte(rendered[at:], 'm'); end >= 0 {
			return rendered[at : at+end+1]
		}
	}
	open := strings.LastIndex(rendered[:at], "\x1b[")
	if open < 0 {
		return ""
	}
	if end := strings.IndexByte(rendered[open:], 'm'); end >= 0 {
		return rendered[open : open+end+1]
	}
	return ""
}

func TestSelectedModelRowMarksItsNameOnly(t *testing.T) {
	styles := DefaultStyles()
	ms := NewModelSelector(styles).LoadModels([]protocol.ModelInfo{
		{ID: 1, Name: "claude-sonnet-4", ProtocolType: "anthropic-messages", ContextLimit: 200000},
		{ID: 2, Name: "gpt-4o", ProtocolType: "openai-chat-completions", ContextLimit: 128000},
	}, 1).Open().WithSize(52, 8)
	ms.SelectionArmed = true

	body := ms.View().Content
	name := strings.Index(body, "claude-sonnet-4")
	if name < 0 {
		t.Fatalf("the selected model is not in the view: %q", stripANSI(body))
	}
	selected := sgrAt(body, name)
	if !strings.Contains(selected, ";1") && !strings.HasPrefix(selected, "\x1b[1") {
		t.Errorf("the selected row's name is not bold, SGR %q", selected)
	}
	if !strings.Contains(selected, ";4") && !strings.HasPrefix(selected, "\x1b[4") {
		t.Errorf("the selected row's name is not underlined, SGR %q", selected)
	}

	// The columns beside the name are not part of the mark.
	ctx := strings.Index(body, "195.3K")
	if sgr := sgrAt(body, ctx); strings.Contains(sgr, ";4") {
		t.Errorf("the selected row's context column is underlined too, SGR %q: %q", sgr, stripANSI(body))
	}

	// An unselected row carries no attributes at all.
	other := strings.Index(body, "gpt-4o")
	if sgr := sgrAt(body, other); strings.Contains(sgr, ";1") || strings.Contains(sgr, ";4") {
		t.Errorf("an unselected row is styled, SGR %q: %q", sgr, stripANSI(body))
	}
}

// A selector opens with nothing selected; the first user act — typing, a paste,
// or Tab — makes the highlighted row the one Enter acts on. Drawing the mark
// before that would promise an action Enter does not take.
func TestListOverlaysMarkOnlyAnArmedRow(t *testing.T) {
	styles := DefaultStyles()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		first string
		view  func(armed bool) string
	}{
		{
			name: "model selector", first: "Alpha",
			view: func(armed bool) string {
				ms := NewModelSelector(styles).LoadModels([]protocol.ModelInfo{
					{ID: 1, Name: "Alpha", ProtocolType: "openai-chat-completions"},
					{ID: 2, Name: "Beta", ProtocolType: "openai-chat-completions"},
				}, 1).Open()
				ms.SelectionArmed = armed
				return ms.View().Content
			},
		},
		{
			name: "theme selector", first: "alpha",
			view: func(armed bool) string {
				ts := NewThemeSelector(styles).Open([]ThemeEntry{{Name: "alpha"}, {Name: "beta"}}, "alpha")
				ts.SelectionArmed = armed
				return ts.View().Content
			},
		},
		{
			name: "help overlay", first: ":mcp_authorize",
			view: func(armed bool) string {
				hw := NewHelpOverlay(styles).Open()
				hw.SelectionArmed = armed
				return hw.View().Content
			},
		},
		{
			name: "attachment picker", first: "alpha.txt",
			view: func(armed bool) string {
				aw := NewAttachmentOverlay(styles)
				aw.lastDir = dir
				aw = aw.Open()
				aw.SelectionArmed = armed
				return aw.View().Content
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.view(false)
			at := strings.Index(body, tc.first)
			if at < 0 {
				t.Fatalf("the first row is not in the view: %q", stripANSI(body))
			}
			if sgr := sgrAt(body, at); strings.Contains(sgr, ";1") || strings.Contains(sgr, ";4") {
				t.Errorf("a freshly opened list marks a row, SGR %q: %q", sgr, stripANSI(body))
			}

			body = tc.view(true)
			at = strings.Index(body, tc.first)
			if at < 0 {
				t.Fatalf("the first row is not in the armed view: %q", stripANSI(body))
			}
			if sgr := sgrAt(body, at); !strings.Contains(sgr, ";4") {
				t.Errorf("an armed list does not mark its row, SGR %q: %q", sgr, stripANSI(body))
			}
		})
	}
}

func TestSelectedHelpRowMarksItsKeyOnly(t *testing.T) {
	styles := DefaultStyles()
	hw := NewHelpOverlay(styles).Open()
	hw.Width = 60
	hw.keyColumnWidth = 20

	item := HelpItem{Key: "Tab", Description: "Toggle focus"}
	selected := hw.renderItem(item, true)
	plain := hw.renderItem(item, false)

	if sgr := sgrAt(selected, 0); !strings.Contains(sgr, ";4") {
		t.Errorf("the selected row's key is not underlined, SGR %q: %q", sgr, stripANSI(selected))
	}
	// The description sits after the key column, and is not part of the mark.
	desc := strings.Index(selected, "Toggle focus")
	if desc < 0 {
		t.Fatalf("no description in the row: %q", stripANSI(selected))
	}
	if sgr := sgrAt(selected, desc); strings.Contains(sgr, ";4") {
		t.Errorf("the selected row's description is underlined too, SGR %q: %q", sgr, stripANSI(selected))
	}
	// An unselected row carries no attributes at all.
	if sgr := sgrAt(plain, 0); strings.Contains(sgr, ";1") || strings.Contains(sgr, ";4") {
		t.Errorf("an unselected row is styled, SGR %q: %q", sgr, stripANSI(plain))
	}
}
