package terminal

import (
	"time"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

// Separator is the visual divider between two blocks of content inside a
// window: tool arguments and tool result, one user text part and the next.
//
// It is box drawing rather than ASCII "---" because "---" is a meaningful
// token everywhere else in this product — the session frontmatter, the
// model.conf and mcp.conf block delimiters, the SKILL.md frontmatter, a
// markdown horizontal rule, and the file header of a unified diff (`--- a/file`),
// which the edit window shows right above this very divider. A chrome line must
// not be spellable as content.
const Separator = "───"

// Timing constants for UI responsiveness.
const (
	ThemePreviewDebounce = 150 * time.Millisecond
)

// Window tag constants for internal window types in the terminal adapter.
// These are NOT frame protocol tags (those are defined in internal/wire/wire.go).
const (
	TagWindowSE = "SE"
	TagWindowSN = "SN"
)

// The fold markers. Both are ASCII because a marker that sits at column 0 of
// every window row must measure one cell in EVERY terminal and must not depend
// on the reader's font covering a symbol block. The width tables say what the
// terminal *should* do; nothing can tell us what the font *has*.
//
// They belong to the terminal layout, not to the theme: the folded line is
// laid out as "marker + space + label column", so the glyph owns a cell of that
// geometry, and a palette switch must never change it.
const (
	foldArrow   = "+"
	unfoldArrow = "-"

	// arrowCellWidth is the display width of both markers. It is a
	// constant because the glyphs are ASCII — the one class whose width no
	// table can disagree about; arrows_test.go asserts it.
	arrowCellWidth = 1

	// foldedPrefixWidth is what a folded line spends before the label
	// column: the marker plus one separating space.
	foldedPrefixWidth = arrowCellWidth + 1
)

// timestampLayout is the wall clock a window's own line carries on the right,
// and timestampWidth is its exact cell width.
//
// The column is right-aligned to the window edge, so a format whose width
// drifted would move every timestamp on screen and misalign the whole
// transcript: a test asserts that a formatted timestamp measures exactly
// timestampWidth cells — every zone, every month, every day.
//
// What the shape leaves out is deliberate. No zone: the reader's own clock is
// in the zone the display runs in, so an offset repeats what the machine knows
// and spends six cells on every row. No year: the transcript is read top to
// bottom, so a session that crosses New Year still reads in order (12/31
// 23:59, then 01/01 00:00), and four digits and their slash spend five cells of
// every row on a fact no one reads. Seconds: a minute is shorter than the gaps
// this transcript is read for, while everything one delta flush delivers still
// shares one second.
//
// Times are absolute (session records carry RFC 3339 with whatever offset they
// were written in) and the header renders them with .Local().
const (
	timestampLayout = "01/02 15:04:05"
	timestampWidth  = 14
	// timestampGap is the separating cell kept between whatever the row shows
	// (label, summary, annotation) and the right-aligned timestamp.
	timestampGap = 1
)

// minTimedRowWidth is the narrowest a window's own line can be and still carry
// a timestamp beside the full label column. Below it a row with a timestamp
// degrades to its label column plus the truncation marker (Window.tooNarrowRow).
const minTimedRowWidth = foldedPrefixWidth + FoldedLabelWidth + timestampGap + timestampWidth

// statusIdleGlyph is the marker the status bar draws in its indicator column
// when no task runs, at the very first cell of a row truncated to exactly the
// terminal width. While a task runs the column holds one of the shared spinner
// frames instead (spinner.go), so the column is always one cell and the
// segments never shift when a task starts or ends.
//
// U+283F is from the same Neutral braille block as the spinner, and every
// spinner frame is a subset of its six dots, so idle and running cannot
// disagree about the column and idle → running reads as the ball breaking into
// motion — the state is told by the motion, not by a color.
const statusIdleGlyph = "⠿"

// The glyph policy — the four rules, the two classes waived as limitations, and
// the measured host behavior behind them — is docs/tui.md → "Glyphs and
// Terminal Width". glyphs_test.go is what enforces it here: it scans this
// package's own source, extracts every non-ASCII character it draws, and fails
// on an unclassified glyph, on a stale entry, and on a glyph whose measured
// width contradicts its class.

// FoldedLabelWidth is the width of the label column in a window's own line, so
// content starts at the same cell on every window row.
//
// The whole prefix is two tab stops — foldedPrefixWidth + FoldedLabelWidth ==
// 2 * TabWidth, 16 cells — so the text that follows a tag begins on the
// terminal's own tab grid, the one text.TabWidth and text.TabStop already use.
// The widest label is "UNKNOWN ZZ" (10 columns), so the column is 14 and the
// cells a shorter label does not use are gutter.
const FoldedLabelWidth = 2*text.TabWidth - foldedPrefixWidth
