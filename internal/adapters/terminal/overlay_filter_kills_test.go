package terminal

// One field, three boxes.
//
// Each free-text filter box is an InputField (newFilterInput builds them all), and
// FilteredListCore hands it every key that is not one of the box's list-wide
// controls (Esc, Ctrl+C). The line editor's kills are therefore the field's in
// every one of them, and this file drives every overlay that has such a box for
// the reason overlay_nav_test.go does: the drift it pins is one overlay answering
// a key while another does not.
//
// The attachment picker is not one of the three. Its box holds a path, and a path
// gives every delete a floor at the root (attachment_paths_test.go), which is why
// those are asserted there and ^H only here.

import (
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
	"github.com/alayacore/alayacore/internal/protocol"
)

// TestFilterBoxesKillTheLine asks each filter box for ^U and for ^H, on a filter
// with a blank in it: ^U must empty the box, ^H must take one character off the
// end. ^H is the assertion that says the box is an InputField at all — an empty
// result alone cannot tell a line kill from a box that dropped its text.
//
// The filter is typed rather than set, and the rows are counted before and after,
// because a kill the list does not hear is a kill that leaves a stale list on
// screen: the box and the rows have to move together, which only a typed filter
// can show.
func TestFilterBoxesKillTheLine(t *testing.T) {
	const filter = "alpha beta"

	styles := DefaultStyles()
	models := []protocol.ModelInfo{
		{ID: 1, Name: "Model A", ProtocolType: "openai-chat-completions", ModelID: "model-a"},
		{ID: 2, Name: "Model B", ProtocolType: "openai-chat-completions", ModelID: "model-b"},
	}

	cases := []struct {
		name string
		// press opens the overlay, types the filter the way the keyboard does,
		// applies one chord — none at all for noKey — and reports what the box
		// holds and how many rows are listed under it.
		press func(chord keys.Chord) (value string, rows int)
	}{
		{
			name: "model selector",
			press: func(chord keys.Chord) (string, int) {
				ms := NewModelSelector(styles).LoadModels(models, 1).Open()
				ms = typeInto(ms, ModelSelector.Update, filter, chord)
				return ms.FilterInput.Value(), len(ms.filteredModels)
			},
		},
		{
			name: "theme selector",
			press: func(chord keys.Chord) (string, int) {
				ts := NewThemeSelector(styles).Open([]ThemeEntry{{Name: "alpha"}, {Name: "beta"}}, "alpha")
				ts = typeInto(ts, ThemeSelector.Update, filter, chord)
				return ts.FilterInput.Value(), len(ts.filteredThemes)
			},
		},
		{
			name: "help overlay",
			press: func(chord keys.Chord) (string, int) {
				hw := NewHelpOverlay(styles).Open()
				hw = typeInto(hw, HelpOverlay.Update, filter, chord)
				return hw.FilterInput.Value(), hw.filteredLen()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, narrowed := tc.press(noKey)
			value, rows := tc.press(keyCtrlU)
			if value != "" {
				t.Errorf("^U left %q in the box, want it emptied: the line kill is the field's action, not the list's", value)
			}
			if rows <= narrowed {
				t.Errorf("^U left %d rows, want more than the %d the filter matched: the list did not follow the box", rows, narrowed)
			}
			if got, _ := tc.press(keyCtrlH); got != "alpha bet" {
				t.Errorf("^H left %q in the box, want %q: the filter box is an InputField", got, "alpha bet")
			}
		})
	}
}

// typeInto feeds text to an overlay one key press per rune, then the chord, and
// returns the overlay it ended with. The four have no interface in common — only
// the shape of their update function, which is what this asks for.
func typeInto[T any](model T, update func(T, elm.Msg) (T, []Result), text string, chord keys.Chord) T {
	for _, r := range text {
		model, _ = update(model, elm.KeyPressMsg(keys.Key{Code: r}))
	}
	model, _ = update(model, keyMsg(chord))
	return model
}
