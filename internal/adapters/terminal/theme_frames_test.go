package terminal

import "testing"

// TestThemeFramesFillTheCache: theme-list caches every palette the frame
// carries, and theme activates one of them by name. Both go through
// protocol.DecodeSystemMsg like every other system message now — the palette
// arrives as raw JSON inside protocol.ThemeEntry, so this adapter is the one
// that reads it as a theme.Theme (protocol/sm.go says why the type cannot live
// there).
func TestThemeFramesFillTheCache(t *testing.T) {
	w := NewTerminalOutput(DefaultStyles())

	// theme-list carries every theme, palettes included; the adapter caches it.
	w.handleSystemFrame(`{"type":"theme-list","data":{"themes":[` +
		`{"name":"theme-dark","theme":{"primary":"#89d4fa","dim":"#313244","muted":"#6c7086","warning":"#f77923","error":"#f38ba8","added":"#a6e3a1","removed":"#f38ba8"}},` +
		`{"name":"theme-light","theme":{"primary":"#1e66f5","dim":"#ccd0da","muted":"#9ca0b0","warning":"#df8e1d","error":"#d20f39","added":"#40a02b","removed":"#d20f39"}}]}}`)

	snap := w.SnapshotStatus()
	if len(snap.CachedThemes) != 2 {
		t.Fatalf("cached themes = %d, want 2", len(snap.CachedThemes))
	}
	light := snap.CachedThemes[1]
	if light.Name != "theme-light" {
		t.Errorf("second cached theme = %q, want theme-light", light.Name)
	}
	if light.Theme == nil || light.Theme.Primary != "#1e66f5" || light.Theme.Removed != "#d20f39" {
		t.Errorf("second cached palette = %+v, want primary #1e66f5 and removed #d20f39", light.Theme)
	}

	// theme names the active entry; the palette is resolved from that cache, so
	// the frame carries no colors of its own.
	w.handleSystemFrame(`{"type":"theme","data":{"name":"theme-light"}}`)

	snap = w.SnapshotStatus()
	if snap.ActiveTheme != "theme-light" {
		t.Errorf("active theme = %q, want theme-light", snap.ActiveTheme)
	}
	if snap.ActiveThemeData == nil || snap.ActiveThemeData.Primary != "#1e66f5" {
		t.Errorf("active palette = %+v, want the cached theme-light colors", snap.ActiveThemeData)
	}
}

// TestThemeListSkipsAnUnreadablePalette: one entry whose palette cannot be read
// is dropped and the rest of the list still lands. A theme file the user wrote
// wrong must not cost the selector every other theme, and the adapter degrades
// rather than dropping the frame (protocol.KindAllowed states the asymmetry).
func TestThemeListSkipsAnUnreadablePalette(t *testing.T) {
	w := NewTerminalOutput(DefaultStyles())

	w.handleSystemFrame(`{"type":"theme-list","data":{"themes":[` +
		`{"name":"broken","theme":{"primary":42}},` +
		`{"name":"theme-dark","theme":{"primary":"#89d4fa"}}]}}`)

	snap := w.SnapshotStatus()
	if len(snap.CachedThemes) != 1 {
		t.Fatalf("cached themes = %d, want 1 (the unreadable entry is skipped)", len(snap.CachedThemes))
	}
	if got := snap.CachedThemes[0].Name; got != "theme-dark" {
		t.Errorf("cached theme = %q, want theme-dark", got)
	}
}
