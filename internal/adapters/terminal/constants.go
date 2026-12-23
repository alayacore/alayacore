package terminal

import (
	"time"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

// Separator is the visual divider between two blocks of content inside a
// window: tool arguments and tool result, one user text part and the next.
// Both jobs are the same job — a rule between rows that would otherwise read
// as one continuous run — and nothing else needs it: a user window's media
// block is header material (the terminal's default color, bold —
// Styles.Attachment; a label per kind and, for a video, the settings the part
// carries) under the window's own line, so the
// boundary above its text draws no rule (see userRenderer.BuildInner and
// PromptInput.View).
//
// It is three cells of the same box-drawing class the app's real rules are
// drawn from — Styles.RenderOpenBoxLines repeats this glyph across a floating
// surface's width — deliberately not the ASCII "---". "---" is a meaningful
// token everywhere else in this product — the session frontmatter, the
// model.conf and mcp.conf block delimiters, the SKILL.md frontmatter, a
// markdown horizontal rule, and the file header of a unified diff
// (`--- a/file`), which the edit window shows right above this very
// divider. A chrome line must not be spellable as content.
//
// The width cost is nil in the policy's terms: box drawing is waived as a
// class, because the surfaces that must span a row have nothing else to span
// it with (the glyph policy below), so three more cells of an already-waived
// class add no new exposure to the doubling this waiver accepts.
const Separator = "───"

// Timing constants for UI responsiveness.
const (
	// ThemePreviewDebounce is the delay before applying a theme preview
	// after a navigation key press. This keeps cursor movement responsive
	// while preventing flicker from rapid navigation.
	ThemePreviewDebounce = 150 * time.Millisecond
)

// Window tag constants for internal window types in the terminal adapter.
// These are NOT frame protocol tags (those are defined in internal/wire/wire.go).
const (
	TagWindowSE = "SE"
	TagWindowSN = "SN"
)

// The fold markers. A folded window is one line starting with "+" — there
// is more to it; an unfolded window's own line starts with "-" — its
// content follows. Both are ASCII, and that is the point: a marker that
// sits at column 0 of every window row must measure one cell in EVERY
// terminal and must not depend on the reader's font covering a symbol
// block. Non-ASCII can promise neither — the width tables say what the
// terminal *should* do, and nothing can tell us what the font *has*.
//
// The pair replaced the triangles ▸/▾ (U+25B8/U+25BE). Those were picked
// for width (East-Asian Neutral, outside Extended_Pictographic — the
// waiver discussion in the glyph policy below) and the reasoning held; but
// "a glyph that is probably one cell and probably in the font" is a worse
// foundation for a marker that appears on every row than "a byte that is
// defined to be one cell in every terminal that has ever existed".
//
// The markers belong to the terminal layout, not to the theme: the
// folded line is laid out as "marker + space + label column", so the
// glyph owns a cell of that geometry, and a palette switch must never
// change it.
const (
	foldArrow   = "+"
	unfoldArrow = "-"

	// arrowCellWidth is the display width of both markers. It is a
	// constant because the glyphs are (ASCII — the one class whose width
	// no table can disagree about); arrows_test.go asserts it.
	arrowCellWidth = 1

	// foldedPrefixWidth is what a folded line spends before the
	// label column: the marker plus one separating space. Content is
	// measured against the remaining width, and contentColumn tests pin
	// the label column to start at exactly this offset.
	foldedPrefixWidth = arrowCellWidth + 1
)

// timestampLayout is the wall clock a window's own line carries on the
// right, and timestampWidth is its exact cell width.
//
// The column is right-aligned to the window edge, so a format whose width
// drifted would move every timestamp on screen and misalign the whole
// transcript: the layout is pinned, and a test asserts that a formatted
// timestamp measures exactly timestampWidth cells — every zone, every month,
// every day. The shape is "09/14 18:30:07": seconds, and no zone suffix.
// No year either: the transcript is read top to bottom, so the order of the
// rows is the ordering, and a session that crosses New Year still reads in
// order (12/31 23:59, then 01/01 00:00). Nothing in the display looks a row
// up by its year, so the four digits and their slash spend five cells of
// every row on a fact no one reads — five cells back to the summary, and
// five cells off minTimedRowWidth, the narrowest pane that can still hold
// the label column and the timestamp.
//
// Local time, no zone: the reader's own clock is in the zone the display runs
// in, so an offset would repeat what the machine already knows and spend six
// cells on every window row. The instant each window carries
// (Window.CreatedAt, the protocol's message time — the "time" field of the
// frame that opened the window; the adapter has no clock of its own to offer)
// is an absolute time — session records carry it as RFC 3339 with whatever
// offset they were written in — and the header renders it with .Local(), so
// a session written in one zone reads on the clock of the machine opening it.
//
// Seconds, where the layout used to stop at the minute: a minute is shorter
// than the gaps this transcript is read for (a command that ran 40 seconds
// and the answer that follows it land in the same minute), while everything
// one delta flush delivers still shares one second — 400 windows are created,
// timestamped and rendered in about a millisecond — so the finer resolution
// separates what a reader is looking at without fragmenting what arrived
// together. It costs 3 cells of every row.
//
// The timestamp is drawn on every window row, in both fold states, at the
// right edge beside the fixed label column: the label column comes first, then
// the timestamp, and the summary gets only the cells left past both. There is
// one form only — month/day and time, timestampLayout — and no shorter
// fallback; it is never truncated or shortened to fit.
//
// A window line narrower than minTimedRowWidth cannot hold the label column and
// the timestamp together. There is no juggling at that size: a window that has
// a timestamp to show draws its label column and then the truncation marker at
// the right edge — the marker is the instruction to make the terminal wider,
// the same one every other truncated chrome row gives — and neither the
// timestamp nor a summary is drawn. (A window with no time known has nothing
// to prioritize and keeps its ordinary summary.)
const (
	timestampLayout = "01/02 15:04:05"
	timestampWidth  = 14
	// timestampGap is the separating cell kept between whatever the row shows
	// (label, summary, annotation) and the right-aligned timestamp.
	timestampGap = 1
)

// minTimedRowWidth is the narrowest a window's own line can be and still
// carry a timestamp beside the full label column: the fold marker and its
// space, the label column, the separating cell, and the timestamp. Below it a
// row with a timestamp degrades to its label column plus the truncation marker
// (Window.tooNarrowRow).
const minTimedRowWidth = foldedPrefixWidth + FoldedLabelWidth + timestampGap + timestampWidth

// statusIdleGlyph is the marker the status bar draws in its indicator column
// when no task runs, at the very first cell of a row that is truncated to
// exactly the terminal width. While a task runs the column holds one of the
// shared spinner frames instead (spinner.go), so the column is always one
// cell and the segments never shift when a task starts or ends.
//
// It is U+283F "braille pattern dots-123456": the full six-dot cell, drawn
// from the same braille block as the spinner — Neutral width, one cell, and
// the same font coverage the spinner already relies on, so idle and running
// cannot disagree about the column. Every spinner frame is a subset of these
// six dots (the rotation only uses dots 1-6), so idle → running reads as the
// ball breaking into motion: the state is told by the motion, not by a color,
// and the bar needs no accent and no bold.
//
// It is a glyph rather than a blank (which this briefly was) because a blank
// indicator cell read as an indent — asymmetric and empty beside the running
// spinner. A dot was the previous marker ("∙" U+2219, and the Ambiguous pair
// "·" U+00B7 / "•" U+2022 before it); this keeps the braille family instead so
// the column's width behaves identically in both states by construction.
const statusIdleGlyph = "⠿"

// ============================================================================
// Glyph policy
// ============================================================================
//
// Cell arithmetic has one home: cellwidth.go measures a string and cuts it from
// the same table (displaywidth's, its options constructed there — see the
// reasons in that file's header). What one table cannot know is what the
// terminal does with a character whose East_Asian_Width is "A" (Ambiguous):
// it is drawn one cell wide by default and TWO cells wide by a terminal
// configured for CJK (xterm -cjkwidth, mlterm's setting, some font
// configurations). That configuration is deliberate and rare — every
// mainstream terminal defaults to one cell — and nothing reveals it at
// runtime, so the only defense is the choice of codepoint.
//
//  1. A glyph the layout gives exactly one cell must be East-Asian Neutral
//     and outside Extended_Pictographic, or ASCII. This is what pins the
//     "⠋…⠏" spinner, the "✓"/"✗" tool indicators, and the ASCII "|"
//     this UI separates fields with — the help bars between key hints, the
//     status bar between segments, and a pinned window row between its
//     hidden-line count and the timestamp. A help bar is truncated and
//     padded to exactly the box width (renderHelpBar) and a window row is
//     right-aligned to the window edge, so one doubled cell in either
//     overflows the row.
//  2. Where a whole class is Ambiguous and no Neutral member carries the
//     meaning, rule 1 is waived for the class and recorded as a limitation
//     instead of being worked around glyph by glyph. Two classes need the
//     waiver, and glyphs_test.go keeps the list honest:
//      - Box drawing (U+2500-U+257F) is Ambiguous through and through —
//        measured, no exception. The rules ("─") and the markdown table
//        grid take the waiver: one rule spans the whole window width, so a
//        doubling breaks the frame whichever glyph is picked, and a
//        per-glyph hunt buys nothing. The alternative is an ASCII
//        ("+---") glyph set, which is a product decision, not a fix. The
//        in-content divider (Separator, "───") joins this family on
//        purpose — one job and one glyph for every line the app draws, and
//        a chrome line that must never be spellable as content ("---" is a
//        markdown rule, a unified-diff file header, and the frontmatter and
//        config-block delimiter of this product's own file formats).
//      - Typographic marks with no same-meaning Neutral equivalent: the
//        ellipsis "…" (U+2026 — "⋯" U+22EF is Neutral but mid-line, thin,
//        and poorly covered), "—" U+2014, "∞" U+221E. Each one
//        is a row that can shift by a cell; none is a frame that can
//        shatter.
//     Anything else Ambiguous is a bug — that is the test, not the prose,
//     that says so.
//  3. Program-owned symbols are single codepoints. A glyph followed by
//     U+FE0F asks for emoji presentation, which some terminals honor and
//     some draw one cell wide while our table answers two; a ZWJ family is
//     one cluster on one host and several on the next. A single codepoint
//     outside Extended_Pictographic has no second opinion to disagree with,
//     so it cannot move a layout by a cell.
//  4. Color and weight carry state before a glyph does. A marker that never
//     changes is decoration, not information.
//
// glyphs_test.go scans this package's own source, extracts every
// non-ASCII character it draws, and fails on an unclassified glyph, on a
// stale entry, and on a glyph whose measured width contradicts its class.

// FoldedLabelWidth is the width of the label column in a window's own line
// ("+ LABEL  content…  timestamp" folded, "- LABEL  timestamp" unfolded): the
// marker and its space take foldedPrefixWidth, and this column follows, so
// content starts at the same cell on every window row.
//
// The whole prefix is two tab stops — foldedPrefixWidth + FoldedLabelWidth ==
// 2 * TabWidth, 16 cells — so the text that follows a tag begins on the
// terminal's own tab grid, the one text.TabWidth and text.TabStop (and
// text.ExpandTabs, for tabs in content) already use. The widest label is "UNKNOWN ZZ" (10 columns),
// so the column is 14: the label is left-justified and the cells it does not
// use are gutter, which is what keeps every label clear of the text beside it
// and leaves room for a longer one without re-tuning.
const FoldedLabelWidth = 2*text.TabWidth - foldedPrefixWidth
