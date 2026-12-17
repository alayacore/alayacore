package terminal

// Theme and styling for the terminal UI.
// The Theme struct, DefaultTheme(), and LoadTheme() now live in
// internal/theme — this file derives the Styles set used by the UI.

import (
	"image/color"
	"strings"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
	"github.com/alayacore/alayacore/internal/theme"
)

// ============================================================================
// Styles - Derived Style Set
// ============================================================================

// Styles holds all derived styles for the terminal UI.
//
// IMMUTABILITY: Styles is created by NewStyles and never modified after
// construction. When the theme changes, a new Styles instance is created
// and swapped in atomically via atomic.Pointer in outputWriter. Storing
// a pointer obtained from to.styles.Load() and reading its fields is safe
// because the underlying struct is never mutated in-place — SetStyles
// always replaces the entire instance.
type Styles struct {
	// Output text styles
	ToolContent Style
	Error       Style
	System      Style
	// Attachment is the badge row of a user message — the unfolded window
	// body, its folded summary, and the prompt box: the terminal's own
	// DEFAULT foreground plus bold. It is header material naming what came
	// with the message, not part of the message's text, and it is told from
	// that text by WEIGHT, not by color: the plain body under it is
	// default-weight in the very same default color, so bold is the whole of
	// the difference. That keeps the palette out of it — in particular the
	// muted color of the window's own line (Styles.Label), which the badge
	// used to share and so read as if the attachment names belonged to the
	// tag; and the warning color, the palette's one alert channel, spent on
	// what the reader is asked to decide about (a confirmation, a draft
	// waiting to be sent), never on a routine attachment.
	//
	// It is a field of its own rather than an alias of Label because the
	// window cursor highlight recolors Label and must not recolor the badge
	// (Styles.Selected).
	Attachment Style
	DiffRemove Style
	DiffAdd    Style

	// Display styles
	Input   Style
	Status  Style
	Confirm Style
	// Label is the resting style for the chrome of a window's own line (its
	// label and timestamp, in both fold states: "ASSISTANT", "REASONING",
	// "TOOL CALL", "USER PROMPT", …). It is a field of its own — not derived
	// from System at the call site — because it is exactly what the window
	// cursor highlight recolors: the text that names the window, never the
	// content underneath it. The things that must keep their own style,
	// unswapped by Styles.Selected(), are a folded line's summary (System), a
	// tool window's name (ToolContent — toolNameStyle, window.go), the
	// attachment badges (Attachment), Error — the other name style, which keeps
	// its color when focused and only gains the underline — and the fold
	// marker, the tool status indicator, the ` | ` bar and the `N lines hidden`
	// count, which take the chrome register (chromeStyle).
	Label Style
	// Body is the style for plain body text (assistant messages,
	// reasoning, user message text, tool input/output). It carries NO
	// foreground color in normal mode — body text renders in the
	// terminal's default color, exactly like a shell. Styles.Dimmed()
	// (overlay active) gives it the dim color so unfolded window bodies
	// dim together with the chrome.
	Body Style

	// Component-specific colors (exposed as color.Color for dynamic use)
	// Border colors
	BorderFocused color.Color
	BorderBlurred color.Color

	// Text colors for dynamic use
	ColorAccent  color.Color
	ColorDim     color.Color
	ColorMuted   color.Color
	ColorWarning color.Color

	// dimmed marks the Styles Dimmed() produced. Selected() reads it, because
	// the underline it adds is not a color and would otherwise outlive the
	// accent Dimmed() replaces.
	dimmed bool
}

// RenderOpenBoxLines renders an open box from VISUAL content lines (each
// element one terminal row, no '\n' inside) and returns the box as a
// visual line array: [top rule, ...content lines, bottom rule].
//
// This is the box a FLOATING surface draws — a confirm dialog, the prompt
// input, and the filter box at the top of a selector overlay (model, theme,
// attachment, help). The standalone surfaces need the closing rule because
// nothing follows them: the box is the whole of what the reader sees. In a
// selector the closing rule is instead the one divider between the search
// and the list, which hangs bare under it (RenderListBody).
//
// Transcript windows deliberately do NOT use it. A window is opened by its
// own line carrying its label (Window.buildUnfoldedHeader — text, not a rule)
// and the next window is opened by its own, so a closing rule under the
// content would repeat a delimiter that is already there — see Window.Render.
// Callers must wrap (text.WrapContent) and truncate (text.TruncateWithSuffix) every
// content line themselves, and the content's wrap width is the FULL box
// width. Trailing padding is unnecessary: terminals ignore trailing
// whitespace, so content lines may be shorter than the box.
//
//nolint:revive // text.VisualLine is an internal render type
func (s *Styles) RenderOpenBoxLines(lines []text.VisualLine, width int, borderColor color.Color) []text.VisualLine {
	rule := strings.Repeat("─", max(0, width))
	borderStyle := NewStyle().Foreground(borderColor)
	rule = borderStyle.Render(rule)

	// No row here carries padding, and that is an answer rather than an omission:
	// a box brackets content whose rows each end their own original line, so nothing
	// in it is a soft-wrap predecessor, and the one caller flattens the result to a
	// string without a frame ever reading it.
	out := make([]text.VisualLine, 0, len(lines)+2)
	ruleCells := int32(max(0, width)) //nolint:gosec // G115: a screen width, far below the int32 ceiling
	out = append(out, text.VisualLine{Text: rule, Cells: ruleCells})
	out = append(out, lines...)
	out = append(out, text.VisualLine{Text: rule, Cells: ruleCells})
	return out
}

// RenderOpenBox renders a bordered box for a FLOATING surface — the prompt
// input, a confirm dialog, or a selector overlay's filter box — with only
// top/bottom rules and NO side borders ("open" style). A standalone surface
// has nothing after it, so it has to bracket itself:
//
//	──────────────────────────────────────────
//	content line                           ← caller guarantees ≤ width
//	──────────────────────────────────────────
//
// Plain rules (no corner glyphs) read as clean dividers that bracket the
// content — the most minimal form. With no side borders, corners would
// only emphasize the missing sides; a bare rule avoids that entirely.
//
// Because there are no side borders, the box renderer can no longer
// pad/truncate content to the box width — callers must wrap
// (text.WrapContent) and truncate (text.TruncateWithSuffix) every content line
// themselves, and the content's wrap width is the FULL box width.
// Trailing padding is unnecessary: terminals ignore
// trailing whitespace, so content lines may be shorter than the box.
// height, when given, pads the content area to a fixed number of rows.
func (s *Styles) RenderOpenBox(content string, width int, borderColor color.Color, height ...int) string {
	lines := strings.Split(content, "\n")
	if len(height) > 0 {
		for len(lines) < height[0] {
			lines = append(lines, "")
		}
	}
	// Overlay boxes render every row as a hard line (no soft-wrap runs)
	// here: each original line becomes a standalone box row. An overlay
	// that wants a soft-wrap run — ConfirmDialog.RenderOverlay joins two
	// description rows of a long single-line preview — re-joins rows at
	// emission time, after this box is built.
	vl := make([]text.VisualLine, 0, len(lines))
	for _, l := range lines {
		vl = append(vl, text.VisualLine{Text: l})
	}
	box := s.RenderOpenBoxLines(vl, width, borderColor)
	out := make([]string, 0, len(box))
	for _, b := range box {
		out = append(out, b.Text)
	}
	return strings.Join(out, "\n")
}

// RenderListBody renders the rows of a selector overlay's list with NO rules
// of its own. The filter box above already ends in a rule, and that single
// rule is the whole delimiter the search and the list need between them; the
// help bar is what closes the surface below. A rule on either edge of the list
// would only repeat one of those, so the list hangs bare under the filter box.
//
// Content is padded to a fixed height so the overlay keeps its size whether
// the list is full, short, or empty — the same reason RenderOpenBox's height
// argument exists. Callers wrap and truncate every row themselves.
func (s *Styles) RenderListBody(content string, height int) string {
	lines := strings.Split(content, "\n")
	for len(lines) < height {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// NewStyles creates a Styles instance from a Theme
func NewStyles(t *theme.Theme) *Styles {
	baseStyle := NewStyle()
	return &Styles{
		// Output text styles
		ToolContent: baseStyle.Foreground(Color(t.Muted)),
		Error:       baseStyle.Foreground(Color(t.Error)),
		System:      baseStyle.Foreground(Color(t.Muted)),
		// Attachment: default foreground (no color) + bold — the badge is
		// told from the body text by weight alone, and deliberately not by
		// the window line's muted color (see the field doc).
		Attachment: baseStyle.Bold(true),
		DiffRemove: baseStyle.Foreground(Color(t.Removed)),
		DiffAdd:    baseStyle.Foreground(Color(t.Added)),

		// Display styles
		Input:   baseStyle,
		Status:  baseStyle.Foreground(Color(t.Dim)),
		Confirm: baseStyle.Foreground(Color(t.Warning)).Bold(true),
		// Label: the muted color, like System — kept as its own field so
		// the window cursor highlight can recolor the label without touching the
		// content summary that shares the muted color.
		Label: baseStyle.Foreground(Color(t.Muted)),
		// Body stays colorless (terminal default) — see Styles.Body.
		Body: baseStyle,

		// Component-specific colors
		BorderFocused: Color(t.Primary),
		BorderBlurred: Color(t.Dim),

		ColorAccent:  Color(t.Primary),
		ColorDim:     Color(t.Dim),
		ColorMuted:   Color(t.Muted),
		ColorWarning: Color(t.Warning),
	}
}

// Dimmed returns a copy of Styles with all foreground colors replaced by
// ColorDim. Used to render content in a dimmed visual state when overlays
// are active. Preserves non-color attributes (bold, italic, border style, etc.).
func (s *Styles) Dimmed() *Styles {
	if s == nil {
		return nil
	}
	return &Styles{
		// Output text styles — all foreground → ColorDim
		ToolContent: s.ToolContent.Foreground(s.ColorDim),
		Error:       s.Error.Foreground(s.ColorDim),
		System:      s.System.Foreground(s.ColorDim),
		Attachment:  s.Attachment.Foreground(s.ColorDim),
		DiffRemove:  s.DiffRemove.Foreground(s.ColorDim),
		DiffAdd:     s.DiffAdd.Foreground(s.ColorDim),

		// Display styles
		Input:   s.Input.Foreground(s.ColorDim),
		Status:  s.Status.Foreground(s.ColorDim),
		Confirm: s.Confirm.Foreground(s.ColorDim),
		// Label dims with the rest of the chrome. (Under an overlay it
		// therefore reads the same as the window cursor's own register, which is
		// how the highlight is hidden while a modal owns the screen.)
		Label: s.Label.Foreground(s.ColorDim),
		// Body gains the dim foreground under an overlay so plain body
		// text (which is colorless by default) dims with everything else.
		Body: s.Body.Foreground(s.ColorDim),

		// Colors — unchanged (used as dynamic color references)
		BorderFocused: s.ColorDim,
		BorderBlurred: s.ColorDim,

		ColorAccent:  s.ColorDim,
		ColorDim:     s.ColorDim,
		ColorMuted:   s.ColorDim,
		ColorWarning: s.ColorDim,

		// The accent drawn here is the dim color, which is how the cursor's
		// highlight disappears under an overlay. Selected() reads this to drop
		// the underline with it: a mark that outlived the color would put the
		// cursor back in front of a modal that owns the screen.
		dimmed: true,
	}
}

// Selected returns a copy of Styles in which the window-chrome text styles
// carry the cursor's register: the label takes the accent color and an
// underline, the error style an underline alone. The underline is the one
// channel that says "the cursor is here" on every row — the same fact for a
// terminal that cannot tell the accent from the color beside it, a monochrome
// theme or a remapped palette — and it covers exactly the cells the text does,
// because both are attributes of the one Style each field is drawn with.
//
// The error style keeps its color on purpose: a SYS ERROR row's label is red
// because the row is an error, which is a meaning rather than a type's name
// color, and focusing the row must not be what erases it — the underline says
// where the cursor is without overwriting what the row is. Everything else keeps
// its color too, so the highlight marks the window and never what it says (see
// Styles.Label for what that leaves out and why). The marker and the pinned
// row's ` | ` and count are structure and measurement, not text: they take the
// chrome register (chromeStyle), which this function does not swap, so they
// never take this register.
//
// The accent is ColorAccent — the theme's primary, the same color the prompt
// box and a focused rule carry — so the palette has a single highlight color
// rather than a second one spent on the window cursor alone. It is the counterpart of
// Dimmed() in the same spirit: a derived Styles rather than a flag threaded
// through every renderer, so "which window the cursor is on" reaches the labels through
// the one channel the renderers already take their colors from.
func (s *Styles) Selected() *Styles {
	if s == nil {
		return nil
	}
	c := *s
	mark := !s.dimmed
	c.Label = c.Label.Foreground(s.ColorAccent).Underline(mark)
	c.Error = c.Error.Underline(mark)
	return &c
}
