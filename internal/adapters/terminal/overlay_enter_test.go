package terminal

// Enter acts on a list overlay only after the user has given it a selection:
// typing or pasting into the filter, or Tab moving the keyboard to the list.
// A freshly opened overlay has neither, so Enter is the slip Enter on an empty
// prompt already is — it does nothing and leaves the overlay open.
//
// One contract, four lists, for the same reason overlay_nav_test.go drives all
// four: each overlay keeps its own key switch, so the drift this pins is one
// overlay growing a default selection while another does not.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/protocol"
)

// enterHarness drives one overlay through the three states this contract names:
// freshly opened, filter edited, and keyboard moved to the list.
type enterHarness struct {
	open     func()
	send     func(elm.Msg) ([]Result, bool)
	typeText func(string)
}

func TestOverlayEnterNeedsUserEngagement(t *testing.T) {
	styles := DefaultStyles()
	models := []protocol.ModelInfo{
		{ID: 1, Name: "Alpha", ProtocolType: "openai-chat-completions"},
		{ID: 2, Name: "Beta", ProtocolType: "openai-chat-completions"},
	}
	themes := []ThemeEntry{{Name: "alpha"}, {Name: "beta"}}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	modelHarness := func() *enterHarness {
		var ms ModelSelector
		return &enterHarness{
			open: func() { ms = NewModelSelector(styles).LoadModels(models, 1).Open() },
			send: func(msg elm.Msg) ([]Result, bool) {
				var results []Result
				ms, results = ms.Update(msg)
				return results, ms.IsOpen()
			},
			typeText: func(text string) { ms = typeInto(ms, ModelSelector.Update, text, noKey) },
		}
	}

	themeHarness := func() *enterHarness {
		var ts ThemeSelector
		return &enterHarness{
			open: func() { ts = NewThemeSelector(styles).Open(themes, "beta") },
			send: func(msg elm.Msg) ([]Result, bool) {
				var results []Result
				ts, results = ts.Update(msg)
				return results, ts.IsOpen()
			},
			typeText: func(text string) { ts = typeInto(ts, ThemeSelector.Update, text, noKey) },
		}
	}

	helpHarness := func() *enterHarness {
		var hw HelpOverlay
		return &enterHarness{
			open: func() { hw = NewHelpOverlay(styles).Open() },
			send: func(msg elm.Msg) ([]Result, bool) {
				var results []Result
				hw, results = hw.Update(msg)
				return results, hw.IsOpen()
			},
			typeText: func(text string) { hw = typeInto(hw, HelpOverlay.Update, text, noKey) },
		}
	}

	attachmentHarness := func() *enterHarness {
		var aw AttachmentOverlay
		return &enterHarness{
			open: func() {
				aw = NewAttachmentOverlay(styles)
				aw.lastDir = dir
				aw = aw.Open()
			},
			send: func(msg elm.Msg) ([]Result, bool) {
				var results []Result
				aw, results = aw.Update(msg)
				return results, aw.IsOpen()
			},
			typeText: func(text string) { aw = typeInto(aw, AttachmentOverlay.Update, text, noKey) },
		}
	}

	cases := []struct {
		name    string
		query   string
		harness func() *enterHarness
	}{
		{name: "model selector", query: "Beta", harness: modelHarness},
		{name: "theme selector", query: "beta", harness: themeHarness},
		{name: "help overlay", query: "quit", harness: helpHarness},
		{name: "attachment picker", query: "alpha", harness: attachmentHarness},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/untouched", func(t *testing.T) {
			h := tc.harness()
			h.open()

			results, open := h.send(keyMsg(keyEnter))
			if len(results) != 0 {
				t.Fatalf("Enter on a freshly opened overlay acted: %#v", results)
			}
			if !open {
				t.Fatal("Enter on a freshly opened overlay closed it")
			}
		})

		t.Run(tc.name+"/filter edited", func(t *testing.T) {
			h := tc.harness()
			h.open()
			h.typeText(tc.query)

			results, open := h.send(keyMsg(keyEnter))
			if len(results) == 0 {
				t.Fatal("Enter after typing did not act on the selected row")
			}
			if open {
				t.Fatal("Enter after typing acted but left the overlay open")
			}
		})

		t.Run(tc.name+"/paste", func(t *testing.T) {
			h := tc.harness()
			h.open()
			if _, open := h.send(elm.PasteMsg{Content: tc.query}); !open {
				t.Fatal("paste closed the overlay")
			}

			results, open := h.send(keyMsg(keyEnter))
			if len(results) == 0 {
				t.Fatal("Enter after a paste did not act on the selected row")
			}
			if open {
				t.Fatal("Enter after a paste acted but left the overlay open")
			}
		})

		t.Run(tc.name+"/tab to list", func(t *testing.T) {
			h := tc.harness()
			h.open()
			if _, open := h.send(keyMsg(keyTab)); !open {
				t.Fatal("Tab closed the overlay")
			}

			results, open := h.send(keyMsg(keyEnter))
			if len(results) == 0 {
				t.Fatal("Enter after Tab did not act on the selected row")
			}
			if open {
				t.Fatal("Enter after Tab acted but left the overlay open")
			}
		})
	}
}
