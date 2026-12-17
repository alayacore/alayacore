package screen

import "image/color"

// CursorShape represents a terminal cursor shape.
type CursorShape int

// Cursor shapes (DECSCUSR parameter values).
const (
	CursorBlock CursorShape = iota
	CursorUnderline
	CursorBar
)

// Cursor represents a cursor on the terminal screen.
type Cursor struct {
	X, Y  int
	Color color.Color
	Shape CursorShape
	Blink bool
}

// NewCursor returns a new cursor with the default settings and the given
// position (block, blinking).
func NewCursor(x, y int) *Cursor {
	return &Cursor{X: x, Y: y, Shape: CursorBlock, Blink: true}
}
