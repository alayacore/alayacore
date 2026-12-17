package terminal

// Style layer (module 6, S3): replaces lipgloss with a minimal self-built
// implementation. The SGR output is byte-compatible with lipgloss v2 — both
// build on github.com/charmbracelet/x/ansi, and the canonical attribute
// order (bold, italic, underline, strikethrough, then fg/bg) matches
// lipgloss's Render and the pen-style String() in wrap.go.
//
// The Styles struct in styles.go keeps its exact field set; only the
// underlying type changed from Style to this Style.

import (
	"image/color"
	"strconv"
	"strings"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/charmbracelet/x/ansi"
)

// Color parses a color spec into an image/color.Color (nil = no color):
// "#RRGGBB"/"#RGB" hex, or a decimal ANSI value (0-15 basic colors,
// 16-255 extended colors, >255 packed RGB). Mirrors lipgloss.Color.
func Color(s string) color.Color {
	if len(s) == 7 || len(s) == 4 {
		if strings.HasPrefix(s, "#") {
			return parseHexColor(s)
		}
	}
	// Numeric ANSI color or invalid input: fall through.
	i, err := strconv.Atoi(s)
	if err != nil {
		return nil
	}
	if i < 0 {
		i = -i // only positive numbers
	}
	switch {
	case i < 16:
		return ansi.BasicColor(i) //nolint:gosec // G115: value bounded by switch
	case i < 256:
		return ansi.IndexedColor(i) //nolint:gosec // G115: value bounded by switch
	default:
		return color.RGBA{
			R: uint8(i >> 16), //nolint:gosec // G115: intentional packing
			G: uint8(i >> 8),  //nolint:gosec // G115: intentional packing
			B: uint8(i),       //nolint:gosec // G115: intentional packing
			A: 0xff,
		}
	}
}

// parseHexColor parses "#RRGGBB" or "#RGB" into a color.RGBA. Returns the
// zero value (with A=0xff) for malformed input.
//
//nolint:gocyclo // hex nibble dispatch
func parseHexColor(s string) color.RGBA {
	var c color.RGBA
	c.A = 0xff

	if len(s) == 0 || s[0] != '#' {
		return c
	}

	hexToByte := func(b byte) (byte, bool) {
		switch {
		case b >= '0' && b <= '9':
			return b - '0', true
		case b >= 'a' && b <= 'f':
			return b - 'a' + 10, true
		case b >= 'A' && b <= 'F':
			return b - 'A' + 10, true
		}
		return 0, false
	}

	switch len(s) {
	case 4: // #RGB
		for i := 1; i < 4; i++ {
			v, ok := hexToByte(s[i])
			if !ok {
				return c
			}
			v |= v << 4 // unfold 4-bit to 8-bit
			switch i {
			case 1:
				c.R = v
			case 2:
				c.G = v
			case 3:
				c.B = v
			}
		}
	case 7: // #RRGGBB
		for i := 1; i < 7; i += 2 {
			hi, ok1 := hexToByte(s[i])
			lo, ok2 := hexToByte(s[i+1])
			if !ok1 || !ok2 {
				return c
			}
			v := hi<<4 | lo
			switch i {
			case 1:
				c.R = v
			case 3:
				c.G = v
			case 5:
				c.B = v
			}
		}
	default:
		return c
	}
	return c
}

// Style is an immutable, chainable text style. It renders ANSI SGR
// sequences byte-compatible with lipgloss v2.
type Style struct {
	fg, bg        color.Color
	bold          bool
	italic        bool
	underline     bool
	strikethrough bool
	inline        bool
}

// Style has no block width, and so no word wrap and no per-line pad. lipgloss
// carried all three; this layer inherited them, and nothing ever set the width
// (Style.Width had no caller outside its own test), so both branches were dead
// — and the wrapper they reached was the last line break in the adapter not
// measured with cellwidth.go's table. Deleting them is what makes that table the
// only opinion about where a line ends. A row that has to be padded to a width
// is padded where the width is known (renderOverlay, padLabel, renderHelpBar),
// not inside the pen.

// NewStyle returns an empty style.
func NewStyle() Style { return Style{} }

// Foreground sets the foreground color (nil clears it).
func (s Style) Foreground(c color.Color) Style { s.fg = c; return s }

// Background sets the background color (nil clears it).
func (s Style) Background(c color.Color) Style { s.bg = c; return s }

// GetForeground returns the foreground color (nil when unset).
func (s Style) GetForeground() color.Color { return s.fg }

// GetBackground returns the background color (nil when unset). A style that draws
// over a surface rather than plain paper needs it to paint a second color on the
// same surface.
func (s Style) GetBackground() color.Color { return s.bg }

// Bold sets the bold attribute.
func (s Style) Bold(b bool) Style { s.bold = b; return s }

// Italic sets the italic attribute.
func (s Style) Italic(b bool) Style { s.italic = b; return s }

// Underline sets the underline attribute.
func (s Style) Underline(b bool) Style { s.underline = b; return s }

// Strikethrough sets the strikethrough attribute.
func (s Style) Strikethrough(b bool) Style { s.strikethrough = b; return s }

// Inline renders the string as a single line: newlines are stripped so the
// whole content is wrapped in one SGR pair (no per-line resets).
func (s Style) Inline(b bool) Style { s.inline = b; return s }

// Render applies the style to the given strings (joined with spaces) and
// returns the styled result. Multi-line strings are styled per line — each
// line is self-contained (SGR prefix + reset), which is what the soft-wrap
// fragment pipeline relies on.
//
// mirrors lipgloss Render's branch order
func (s Style) Render(strs ...string) string {
	str := strings.Join(strs, " ")

	// Single-line mode: strip newlines (the per-line styling below would
	// otherwise emit stray resets between the concatenated lines).
	if s.inline {
		str = strings.ReplaceAll(str, "\n", "")
	}

	// Build the SGR style in lipgloss's canonical order: bold/italic first,
	// underline early AND late (lipgloss appends Underline(true) before the
	// colors and UnderlineStyle after them), colors, then strikethrough.
	var te ansi.Style
	if s.bold {
		te = te.Bold()
	}
	if s.italic {
		te = te.Italic(true)
	}
	if s.underline {
		te = te.Underline(true)
	}
	if s.fg != nil {
		te = te.ForegroundColor(s.fg)
	}
	if s.bg != nil {
		te = te.BackgroundColor(s.bg)
	}
	if s.underline {
		te = te.UnderlineStyle(ansi.UnderlineSingle)
	}
	if s.strikethrough {
		te = te.Strikethrough(true)
	}

	// Style each line separately: every row is self-contained. Each line gains
	// an SGR prefix and reset, so the unstyled string is a lower bound on the
	// result: sizing the builder from it is one allocation, where styling a
	// many-line block through the doubling is several.
	var b strings.Builder
	b.Grow(len(str))
	isFirst := true
	for line := range strings.SplitSeq(str, "\n") {
		if isFirst {
			isFirst = false
		} else {
			b.WriteByte('\n')
		}
		b.WriteString(te.Styled(line))
	}
	str = b.String()

	return str
}

// Width returns the cell width of the widest line in str. ANSI sequences
// are ignored; wide characters (CJK, emoji) count as their terminal width.
func Width(str string) int {
	width := 0
	for l := range strings.SplitSeq(str, "\n") {
		if w := cellwidth.Width(l); w > width {
			width = w
		}
	}
	return width
}

// Height returns the number of lines in str (count of '\n' + 1).
func Height(str string) int {
	return strings.Count(str, "\n") + 1
}
