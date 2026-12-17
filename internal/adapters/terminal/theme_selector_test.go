package terminal

import (
	"testing"

	"github.com/alayacore/alayacore/internal/theme"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

// selectedThemeEntry returns the theme at SelectedIdx, or nil when there is
// none. Production asks the selector for its selection only through EnterTarget.
func selectedThemeEntry(ts ThemeSelector) *ThemeEntry {
	if ts.SelectedIdx < 0 || ts.SelectedIdx >= len(ts.filteredThemes) {
		return nil
	}
	return &ts.filteredThemes[ts.SelectedIdx]
}

func TestThemeSelectorCancelRestoresOriginalTheme(t *testing.T) {
	styles := NewStyles(theme.DefaultTheme())
	ts := NewThemeSelector(styles)

	themes := []ThemeEntry{
		{Name: "theme-dark"},
		{Name: "theme-light"},
		{Name: "theme-custom"},
	}

	ts = ts.Open(themes, "theme-dark")

	if ts.GetOriginalThemeName() != "theme-dark" {
		t.Errorf("Expected original theme 'theme-dark', got '%s'", ts.GetOriginalThemeName())
	}

	// Tab to switch focus from filter to list, then navigate down.
	ts, _ = ts.Update(elm.KeyPressMsg(keys.Key{Code: keys.KeyTab}))
	ts, _ = ts.Update(elm.KeyPressMsg(keys.Key{Code: 'j'}))

	selected := selectedThemeEntry(ts)
	if selected == nil || selected.Name != "theme-light" {
		t.Errorf("Expected selected theme 'theme-light', got '%v'", selected)
	}

	ts, _ = ts.Update(elm.KeyPressMsg(keys.Key{Code: keys.KeyEscape}))

	if ts.IsOpen() {
		t.Errorf("Expected theme selector to be closed after ESC")
	}
	if ts.GetOriginalThemeName() != "theme-dark" {
		t.Errorf("Original theme should still be 'theme-dark' after cancel, got '%s'", ts.GetOriginalThemeName())
	}
}

func TestThemeSelectorEnterSavesTheme(t *testing.T) {
	styles := NewStyles(theme.DefaultTheme())
	ts := NewThemeSelector(styles)

	themes := []ThemeEntry{
		{Name: "theme-dark"},
		{Name: "theme-light"},
	}

	ts = ts.Open(themes, "theme-dark")

	// Tab to switch focus from filter to list, then navigate down.
	ts, _ = ts.Update(elm.KeyPressMsg(keys.Key{Code: keys.KeyTab}))
	ts, _ = ts.Update(elm.KeyPressMsg(keys.Key{Code: 'j'}))

	ts, _ = ts.Update(elm.KeyPressMsg(keys.Key{Code: keys.KeyEnter}))

	if ts.IsOpen() {
		t.Errorf("Expected theme selector to be closed after Enter")
	}
	selected := selectedThemeEntry(ts)
	if selected == nil || selected.Name != "theme-light" {
		t.Errorf("Expected selected theme 'theme-light', got '%v'", selected)
	}
}

// TestThemePreviewStaleTickIgnoredAfterCancel is a Terminal-level regression
// test for the preview debounce race: navigating in the theme selector
// schedules a 150ms preview tick, and canceling before it fires must not
// apply the preview after the overlay closed (the cancel path restores the
// original theme, then the stale tick would re-apply the preview).
func TestThemePreviewStaleTickIgnoredAfterCancel(t *testing.T) {
	original := theme.DefaultTheme()
	preview := *original
	preview.Warning = "#123456" // arbitrary field just to mutate a copy
	previewData := &preview

	terminal := NewTerminal(Options{
		Out: NewTerminalOutput(DefaultStyles()), Input: nopWriteCloser{},
		Width: 80, Height: 24,
		Theme: original, ThemeManager: theme.NewManager(""), ThemeName: "theme-dark",
	})
	ow := terminal.out.(*outputWriter)
	ow.status.updateThemeList([]ThemeEntry{
		{Name: "theme-dark", Theme: original},
		{Name: "theme-preview", Theme: previewData},
	})
	ow.status.updateTheme("theme-dark", original)

	m, cmd := terminal.Update(elm.KeyPressMsg(keys.Key{Code: 't', Mod: keys.ModCtrl}))
	if cmd != nil {
		t.Fatalf("open selector returned a Cmd: %T", cmd)
	}
	terminal = m.(Terminal)

	// Tab to the list, then navigate to the preview theme — this schedules
	// the debounce tick. (Tab itself also schedules a preview tick for the
	// initial selection; it is irrelevant here.)
	m, _ = terminal.Update(elm.KeyPressMsg(keys.Key{Code: keys.KeyTab}))
	terminal = m.(Terminal)
	m, cmd = terminal.Update(elm.KeyPressMsg(keys.Key{Code: 'j'}))
	terminal = m.(Terminal)
	if cmd == nil {
		t.Fatal("expected a preview debounce Cmd after navigation")
	}
	pending := cmd

	// Cancel before the debounce fires.
	m, _ = terminal.Update(elm.KeyPressMsg(keys.Key{Code: keys.KeyEscape}))
	terminal = m.(Terminal)

	// The stale tick fires late (fires the 150ms timer) — it must be
	// ignored: handleThemePreview only applies when the tick's ID still
	// matches, and the close bumped it.
	msg := pending() // Batch folds to the single Tick when the inner Cmd is nil
	if batch, ok := msg.(elm.BatchMsg); ok {
		msg = nil
		for _, c := range batch {
			if c == nil {
				continue
			}
			if r := c(); r != nil {
				msg = r
			}
		}
	}
	pm, ok := msg.(elm.ThemePreviewMsg)
	if !ok {
		t.Fatalf("pending Cmd produced %T, want elm.ThemePreviewMsg", msg)
	}
	m, _ = terminal.Update(pm)
	terminal = m.(Terminal)
	if terminal.previewAppliedTheme != nil {
		t.Errorf("stale preview applied after cancel: %v", terminal.previewAppliedTheme)
	}
}
