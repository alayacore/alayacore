// Package terminal provides the terminal user interface for AlayaCore.
//
// It is built on a self-hosted minimal stack — its own event loop, key parser,
// screen management and style layer — with no Bubble Tea or lipgloss
// dependency. The six layers it is built from live beside it (elm, keys,
// screen, termio, text, cellwidth) and this package spells them where they
// live (elm.Msg, keys.Chord) rather than aliasing them back.
//
// Drawn symbols follow the glyph policy in docs/tui.md → "Glyphs and Terminal
// Width"; glyphs_test.go is what enforces it here. Read both before adding one. docs/tui-architecture.md maps the whole stack.
package terminal
