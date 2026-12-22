package terminal

// What a selected row in an overlay list looks like: its fields are underlined
// and bold (docs/tui.md → Cursor highlight states the rule), and no selection
// adds a third color to the box. A model row marks every field it shows; a help
// row marks key and description.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/protocol"
)

// styledOffset maps a byte offset in the rendered row's plain text to the offset
// in the styled one, counting over the escape sequences between the two.
func styledOffset(rendered string, plainAt int) int {
	i, seen := 0, 0
	for i < len(rendered) && seen < plainAt {
		if rendered[i] == 0x1b && i+1 < len(rendered) && rendered[i+1] == '[' {
			end := strings.IndexByte(rendered[i:], 'm')
			if end < 0 {
				return i
			}
			i += end + 1
			continue
		}
		i++
		seen++
	}
	return i
}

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

func TestSelectedModelRowUnderlinesAndBoldsEveryField(t *testing.T) {
	styles := DefaultStyles()
	ms := NewModelSelector(styles).LoadModels([]protocol.ModelInfo{
		{ID: 1, Name: "claude-sonnet-4", ProtocolType: protocol.ProtocolAnthropicMessages, ContextLimit: 200000},
		{ID: 2, Name: "gpt-4o", ProtocolType: protocol.ProtocolOpenAIChatCompletions, ContextLimit: 128000},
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

	// Every field of the row is underlined and bold: the index, the name, the
	// context limit and the protocol. A mark that stopped at the name would leave
	// the other three looking like a row of their own.
	rowStart := strings.LastIndex(body[:name], "\n") + 1
	fields := []struct {
		name string
		at   int
	}{
		{"index", rowStart},
		{"context limit", strings.Index(body, "195.3K")},
		{"protocol", strings.Index(body, "Anthropic Messages")},
	}
	for _, field := range fields {
		if field.at < 0 {
			t.Fatalf("%s is not in the view: %q", field.name, stripANSI(body))
		}
		sgr := sgrAt(body, field.at)
		if !strings.Contains(sgr, ";4") {
			t.Errorf("the selected row's %s is not underlined, SGR %q: %q", field.name, sgr, stripANSI(body))
		}
		if !strings.Contains(sgr, ";1") && !strings.HasPrefix(sgr, "\x1b[1") {
			t.Errorf("the selected row's %s is not bold, SGR %q: every underlined field is bold", field.name, sgr)
		}
	}

	// The padding that aligns the columns is not text and is not marked: a mark
	// over the blanks would be ruling a line under what the row does not say.
	plain := stripANSI(body)
	padAt := strings.Index(plain, "claude-sonnet-4") + len("claude-sonnet-4")
	if padAt >= len(plain) || plain[padAt] != ' ' {
		t.Fatalf("expected padding after the name in the plain row: %q", plain)
	}
	if sgr := sgrAt(body, styledOffset(body, padAt)); strings.Contains(sgr, ";4") || strings.Contains(sgr, ";1") || strings.HasPrefix(sgr, "\x1b[1") {
		t.Errorf("the padding after the name is marked, SGR %q: %q", sgr, plain)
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
			name: "help overlay", first: ":mcp-authorize",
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

func TestSelectedHelpRowUnderlinesKeyAndDescription(t *testing.T) {
	styles := DefaultStyles()
	hw := NewHelpOverlay(styles).Open()
	hw.Width = 60
	hw.keyColumnWidth = 20

	item := HelpItem{Key: "Tab", Description: "Toggle focus"}
	selected := hw.renderItem(item, true)
	plain := hw.renderItem(item, false)

	// The key carries both marks: the row's underline and the weight.
	keySGR := sgrAt(selected, 0)
	if !strings.Contains(keySGR, ";4") {
		t.Errorf("the selected row's key is not underlined, SGR %q: %q", keySGR, stripANSI(selected))
	}
	if !strings.Contains(keySGR, ";1") && !strings.HasPrefix(keySGR, "\x1b[1") {
		t.Errorf("the selected row's key is not bold, SGR %q: %q", keySGR, stripANSI(selected))
	}
	// The description carries both marks too: the row's underline and the weight.
	desc := strings.Index(selected, "Toggle focus")
	if desc < 0 {
		t.Fatalf("no description in the row: %q", stripANSI(selected))
	}
	descSGR := sgrAt(selected, desc)
	if !strings.Contains(descSGR, ";4") {
		t.Errorf("the selected row's description is not underlined, SGR %q: %q", descSGR, stripANSI(selected))
	}
	if !strings.Contains(descSGR, ";1") && !strings.HasPrefix(descSGR, "\x1b[1") {
		t.Errorf("the selected row's description is not bold, SGR %q: every underlined field is bold", descSGR)
	}
	// The padding that aligns the columns is not text and is not marked.
	if sgr := sgrAt(selected, styledOffset(selected, len("Tab"))); strings.Contains(sgr, ";4") || strings.Contains(sgr, ";1") || strings.HasPrefix(sgr, "\x1b[1") {
		t.Errorf("the padding after the key is marked, SGR %q: %q", sgr, stripANSI(selected))
	}
	// An unselected row carries no attributes at all.
	if sgr := sgrAt(plain, 0); strings.Contains(sgr, ";1") || strings.Contains(sgr, ";4") {
		t.Errorf("an unselected row is styled, SGR %q: %q", sgr, stripANSI(plain))
	}
}
