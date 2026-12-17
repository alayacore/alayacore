// Package terminal provides the terminal user interface for AlayaCore.
//
// The terminal package implements the TUI on a self-hosted minimal stack
// (own event loop, key parser, screen management, and style layer — no
// Bubble Tea / lipgloss dependency). It serves as the primary interface
// for interacting with the AI assistant. It handles:
//
//   - User input (text prompts and commands)
//   - Display of assistant responses with styling
//   - Model selection and switching
//   - Focus management between input and display windows
//
// Architecture Overview:
//
//	The terminal UI follows the Elm-style architecture:
//	  - Terminal: The main model that composes all components
//	  - DisplayModel: Renders assistant output with virtual scrolling
//	  - PromptInput: Handles user text input with external editor support
//	  - Status bar: Shows session status (tokens, model info)
//	  - ModelSelector: Modal for switching between AI models
//
// Communication with the session layer uses frame protocol:
//   - Input: io.WriteCloser sends frames to the session
//   - Output: OutputWriter parses frame and renders styled content
//
// Glyph and Emoji Notes:
//
//	Drawn symbols follow the glyph policy in constants.go (East-Asian
//	width, single codepoint, one cell per fixed-width row) — read it there
//	before adding a symbol. The one rule worth repeating at this level:
//	only single-codepoint emoji, because a U+FE0F or a ZWJ sequence gives
//	the host a second opinion about the cell count (constants.go, rule 3).
//
// Source Layout:
//
//	One flat directory. Start at tui.go (the root model); everything else
//	groups by concern rather than by file, so a new file rarely needs a line
//	here. Six layers have been taken out of it, below this package and
//	imported by it: internal/cellwidth (the one width table, its cutters and
//	its breakers), text/ (the wrap that keeps ANSI styles across a break, tabs,
//	markdown tables, the line diff, UTF-8 repair), keys/ (the key vocabulary:
//	Key, KeyMod, Chord, the key codes), screen/ (the terminal surface — alt
//	screen, cursor, the raw frame renderer), termio/ (the TTY itself: open, raw
//	mode, the byte read) and elm/ (the Elm core: Msg/Cmd/Model/View, the event
//	loop, the message set and the input reader). None is re-implemented here,
//	and this package spells them where they live — elm.Msg, elm.KeyPressMsg,
//	keys.Chord — rather than aliasing them back.
//
//	  - input     — the bindings and the dispatch stack (keys.go,
//	                keybinds.go, input_layers.go); bytes → keys and the
//	                loop that reads them are elm/
//	  - rendering — the window model and its pipeline (window.go,
//	                window_buffer.go, wrap.go — the half that renders with a
//	                Style, display.go, scroll_view.go, live_edge.go), the
//	                renderers (window_renderer.go names the file each of them
//	                lives in), and the two layers under it: text/ (the wrap,
//	                tabs, tables and diff) and screen/ (the terminal surface)
//	  - surfaces  — prompt_input.go / input_field.go, overlay.go, the
//	                selectors (model_selector.go, theme_selector.go,
//	                help_overlay.go, attachment_overlay.go),
//	                confirm_dialog.go, filtered_list.go
//	  - look      — styles.go / style.go (SGR layer), spinner.go,
//	                constants.go (glyph policy); the themes folder is prepared
//	                by internal/theme's Manager
//	  - I/O       — output.go, tool_render.go / tool_handler.go, editor.go;
//	                the TTY itself is termio/, the editor handoff and suspend
//	                are elm/
//
//	docs/tui-architecture.md maps the whole stack.
//
// Theme data types (Theme struct, DefaultTheme, LoadTheme) and the core
// Manager live in internal/theme — shared with future GUI adapters.
//
// Usage:
//
//	terminal := NewTerminal(Options{
//		Out: output, Input: input, AppConfig: config,
//		Width: width, Height: height,
//		Theme: theme.DefaultTheme(), ThemeName: "theme-dark",
//	})
//	finalModel, err := Run(terminal)
package terminal
