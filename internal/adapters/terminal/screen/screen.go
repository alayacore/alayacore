package screen

// Terminal screen management: alt screen, cursor, and the raw passthrough
// renderer. This is module 4 of the self-built TUI stack (see
// docs/tui-architecture.md).
//
// Render writes the view content VERBATIM and positions with absolute CUP. It
// is the same raw passthrough logic Bubble Tea's renderer used in its Raw
// branch: the terminal soft-wraps the content natively, so window fragments
// (continuous text padded to the terminal width) land exactly on the intended
// visual rows and selections copy without fake newlines. Which frames clear,
// and what a steady frame rewrites instead, is Render's own doc.

import (
	"fmt"
	"image/color"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

// Screen manages the terminal: alt screen mode, cursor, paste/focus
// reporting, and raw rendering.
type Screen struct {
	out      io.Writer
	sizeFile *os.File // used for term.GetSize; nil when no real TTY

	mu               sync.Mutex // serializes writes
	width            int
	height           int
	started          bool
	lastContent      string
	lastScreenCursor *Cursor

	// Frame-state tracking for the overlay-free render path:
	// lastFullScreen records the previous frame's fill mode (a change must
	// re-render); lastHadOverlay records whether the previous frame drew
	// CUP-positioned overlay rows, so a frame that no longer draws them can
	// clear any residue (e.g. overlay rows overlapping the short status bar).
	lastFullScreen bool
	lastHadOverlay bool
}

// New creates a Screen writing to out. A real *os.File is also where Size asks
// the terminal how large it is; any other writer (a test's buffer) leaves Size
// answering with what Resize recorded.
func New(out io.Writer) *Screen {
	s := &Screen{out: out}
	if f, ok := out.(*os.File); ok {
		s.sizeFile = f
	}
	return s
}

// writeAll writes buf to the terminal in full. A writer that accepts only part
// of a buffer and reports no error would leave a truncated frame on the terminal
// while Render moved its state on to the frame it believes it wrote — a
// divergence no later frame notices and only a full repaint repairs. A tty takes
// a write in full or blocks, so this guards a silent failure rather than a
// reachable one.
func (s *Screen) writeAll(buf []byte) error {
	n, err := s.out.Write(buf)
	if err != nil {
		return err
	}
	if n < len(buf) {
		return fmt.Errorf("%w: %d of %d bytes", io.ErrShortWrite, n, len(buf))
	}
	return nil
}

// MouseReportingOff turns off every mouse-tracking encoding a host might be
// using. This UI has no mouse handling at all — console_events.go drops a mouse
// event, and key_parser.go consumes a report's bytes in both encodings — so it
// must also make sure the terminal is not *reporting* the mouse, rather than only
// ignore reports it receives.
//
// The modes are a session's state, not this process's, and nothing here enables
// them. That is exactly why they have to be cleared: a program that ran earlier
// in the same terminal — an editor, a pager, `git log`, a TUI the agent ran
// through a tool, or a previous session of this program — can leave one of them
// set, and a terminal keeps reporting until someone turns it off. The reported
// symptom belonged here rather than in the parser: a report whose `ESC [` is
// consumed *before* this program sees it leaves its `Cb;Cx;CyM` parameters to be
// typed, and a report with no introducer at all is indistinguishable from
// typing, so the only place the mode can be answered is at the terminal. (The
// report that minimized-then-restored Windows Terminal produced, and the
// reader's own share of it, are in docs/internal/windows-console.md.)
//
// Clearing them also gives the user back the terminal's own click-and-drag
// selection, which a set mouse mode takes away (the host keeps it for
// Shift+drag only). Every mode is reset, not just the one that was observed:
// the point is to stop being told about the mouse in any encoding, and a
// terminal that never had the mode set ignores the reset.
const MouseReportingOff = ansi.ResetModeMouseX10 +
	ansi.ResetModeMouseNormal +
	ansi.ResetModeMouseHighlight +
	ansi.ResetModeMouseButtonEvent +
	ansi.ResetModeMouseAnyEvent +
	ansi.ResetModeMouseExtUtf8 +
	ansi.ResetModeMouseExtSgr +
	ansi.ResetModeMouseExtUrxvt +
	ansi.ResetModeMouseExtSgrPixel

// Start enters the alt screen, enables bracketed paste and focus reporting, and
// tasks mouse reporting off. The cursor is hidden until the first render.
//
// It is re-run after every child that owned the terminal (ExecProcess: the
// external editor, Ctrl-Z), so the resets here are re-asserted rather than
// negotiated once — which is what makes them reach a mode a child left behind:
// the mouse encodings, and the synchronized update a child killed mid-frame
// left open (docs/tui.md → Line Wrapping).
func (s *Screen) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil
	}
	var buf []byte
	// An explicit save of the cursor position, in addition to the one
	// ?1049h performs. Stop restores it, rather than trusting the switch back
	// to put the caret where the shell left it (see the note there).
	buf = append(buf, ansi.SaveCurrentCursorPosition...)
	buf = append(buf, ansi.SetModeAltScreenSaveCursor...)
	buf = append(buf, ansi.SetModeBracketedPaste...)
	buf = append(buf, ansi.SetModeFocusEvent...)
	buf = append(buf, MouseReportingOff...)
	buf = append(buf, ansi.ResetModeSynchronizedOutput...)
	buf = append(buf, ansi.ResetModeTextCursorEnable...)
	if err := s.writeAll(buf); err != nil {
		return fmt.Errorf("terminal: enter alt screen: %w", err)
	}
	s.started = true
	return nil
}

// Stop leaves the alt screen and restores the terminal to what the shell
// expects to find: its own buffer, the cursor where it parked it, and the
// text cursor visible. It is safe to call multiple times (idempotent) — always
// defer it.
//
// The order is not cosmetic. Everything here is written while the alternate
// buffer is still current, which is what makes it safe to move and erase. The
// buffer carries the synchronized-update reset, because that mode is the one
// whose leftover state would swallow every byte below it (docs/tui.md → Line
// Wrapping). Its position in the buffer is not load-bearing — the mode defers
// painting, not parsing, so the teardown's own bytes are applied by the time the
// reset releases them — which is why it is pinned by presence and not by order.
// The cursor is re-shown here for the same reason: a kill mid-frame must not
// leave the terminal in a state this program set.
//
//  1. Home the cursor to column 1 of the last row. A frame ends with the caret
//     in the middle of the screen (the prompt row), and a host that ignores
//     ?1049h — so that the "alternate" screen *is* the shell's — would leave it
//     there, in the middle of whatever the shell redraws next.
//  2. Erase that screen. Same reason: on such a host this is what removes the
//     program's output instead of leaving it under the prompt; on a host that
//     does switch back, the buffer being discarded makes it a no-op.
//  3. Leave the alt screen, then restore the saved cursor position explicitly.
//
// The last step is the reason the position is saved in Start rather than
// relying on ?1049h/?1049l to carry it: the switch is the only place in this
// program that depends on state it did not itself save.
//
// This is the sequence Bubble Tea used for these hosts (move, flush, erase,
// switch, restore). It was written while chasing the
// delayed-prompt report on Windows, and it was not that report's fix: the prompt
// was waiting on an abandoned console read, not on these bytes
// (docs/internal/windows-console.md → "What the two reports were"). What this
// ordering does, unconditionally, is hand back a screen whose caret position and
// contents are set by this program rather than inferred by the host from a buffer
// switch — which is the part a renderer can be responsible for.
//
// Nothing is written after the restore: the next byte on this stream belongs
// to the shell.
func (s *Screen) Stop() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started {
		return nil
	}
	var buf []byte
	// A stuck update would swallow the teardown; the order note above says why
	// it does not matter where this sits.
	buf = append(buf, ansi.ResetModeSynchronizedOutput...)
	if s.height > 0 {
		buf = append(buf, ansi.CursorPosition(1, s.height)...)
	}
	buf = append(buf, ansi.EraseDisplay(2)...)
	buf = append(buf, ansi.ResetModeBracketedPaste...)
	buf = append(buf, ansi.ResetModeFocusEvent...)
	// Mouse reporting goes back off here as well as in Start: a child that
	// turned it on and exited without clearing it would otherwise hand the
	// shell a terminal that keeps reporting the mouse, and the shell's own
	// line editor would be the next thing to receive `35;60;10M` as typing.
	buf = append(buf, MouseReportingOff...)
	buf = append(buf, ansi.SetModeTextCursorEnable...)
	buf = append(buf, ansi.ResetModeAltScreenSaveCursor...)
	buf = append(buf, ansi.RestoreCurrentCursorPosition...)
	if err := s.writeAll(buf); err != nil {
		return fmt.Errorf("terminal: exit alt screen: %w", err)
	}
	s.started = false
	return nil
}

// Render writes the frame to the terminal. It is a no-op when the content
// and cursor are unchanged since the last render.
//
// Two output paths:
//
//   - Full-screen frames (fullScreen=true): the content soft-wraps to
//     exactly the screen height and every row is padded to the full width,
//     so a steady frame can overwrite the previous one in place, rewriting
//     only the rows that changed. This eliminates the clear-then-redraw
//     flicker of ED2 during streaming. If the previous frame drew overlay
//     rows (CUP sequences at arbitrary rows — e.g. an overlay row
//     overlapping the short status bar that the new frame cannot cover), the
//     residue is cleared with a one-frame ED2 fallback.
//
//   - Non-full-screen frames (loading, errors): keep `ED2` + home + content,
//     clearing whatever the previous frame left below.
//
// The content's '\n' characters are emitted as "\r\n": the program runs the
// terminal in raw mode (x/term MakeRaw clears OPOST/ONLCR), so a bare '\n'
// would only move the cursor down WITHOUT returning it to column 0 — every
// line after the first would start at the column where the previous line
// ended, spiraling the frame. The conversion is output-only; the view
// content itself keeps plain '\n' (copy fidelity is unaffected — terminal
// selection copies the rendered screen, not the emitted bytes).
//
//nolint:gocyclo // clear-mode decision + cursor encoding branches
func (s *Screen) Render(content string, cur *Cursor, fullScreen bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	sameContent := content == s.lastContent
	sameScreenCursor := SameCursor(s.lastScreenCursor, cur)
	if sameContent && sameScreenCursor && s.lastFullScreen == fullScreen {
		return nil
	}

	hadOverlay := containsCUP(content)
	// Clear before writing when: the frame does not fill the screen
	// (loading/errors), the previous frame drew overlay rows that this one
	// no longer draws (residue beyond full-width rows), or the fill mode
	// changed (e.g. loading -> normal) — a fresh clear guarantees no
	// residue from the previous mode even if the new frame's row count is
	// temporarily short (viewport sizing edge cases).
	clearFirst := !fullScreen || (s.lastHadOverlay && !hadOverlay) || s.lastFullScreen != fullScreen

	// The frame is one synchronized update (DECSET 2026): both markers ride in
	// this buffer, so a host can never receive one without the other. Why the
	// diff needs the mode, and what a host without it does with the markers, is
	// docs/tui.md → Line Wrapping.
	buf := []byte(ansi.SetModeSynchronizedOutput)
	switch {
	case clearFirst:
		buf = append(buf, ansi.EraseDisplay(2)...)
		buf = append(buf, ansi.CursorHomePosition...)
		// Hide the real cursor BEFORE painting: with the cursor visible,
		// an incrementally-painting terminal would show it traveling with
		// the frame's text (down the base rows, around the overlay rows)
		// before the final position/show — a visible flicker on every
		// changed frame. The cursor is re-shown at its final position
		// below.
		buf = append(buf, ansi.ResetModeTextCursorEnable...)
		if strings.ContainsRune(content, '\n') {
			buf = append(buf, strings.ReplaceAll(content, "\n", "\r\n")...)
		} else {
			buf = append(buf, content...)
		}
		// Overlay frames draw CUP rows over the base content; those rows are
		// padded to the box width but may be shorter than the screen width.
		// For non-overlay full-screen frames, clear from the end of the
		// content (the status bar is the last, short row) to the bottom of the
		// screen — the status row's tail and any row below the frame (when a
		// transition temporarily leaves fewer rows) get wiped, so no residue
		// from a previous frame survives. The cursor is positioned AFTER this
		// erase (absolute CUP below).
		if fullScreen && !hadOverlay {
			buf = append(buf, ansi.EraseDisplay(0)...)
		}
	case s.lastContent != "":
		// Steady frame: repaint only the rows that actually changed (row
		// diff). A full-frame rewrite on every small change (a Tab focus
		// toggle, a border color, a status segment) makes incrementally
		// painting terminals visibly repaint the whole screen — the base
		// repaints without the overlay rows, then the overlay pops back
		// in. With the cursor hidden first and only changed rows written,
		// small changes repaint a few rows in place.
		buf = append(buf, ansi.ResetModeTextCursorEnable...)
		buf = append(buf, DiffFrameRows(s.lastContent, content, s.width)...)
		// Non-overlay frames: the last base row is where the frame ends, so
		// whatever the previous frame left to the right of it — or below it,
		// when the frame shrank — has to go. tailErase says where that starts;
		// the one thing it guarantees is that the cell it names exists.
		if !hadOverlay {
			if lr, ok := lastBaseTerminalRow(content, s.width); ok {
				if needTailErase(s.lastContent, content, s.width) {
					buf = append(buf, tailErase(lr, s.width, s.height)...)
				}
			}
		}
	default:
		// First frame without a clear: hide the cursor, paint from home.
		buf = append(buf, ansi.ResetModeTextCursorEnable...)
		buf = append(buf, ansi.CursorHomePosition...)
		if strings.ContainsRune(content, '\n') {
			buf = append(buf, strings.ReplaceAll(content, "\n", "\r\n")...)
		} else {
			buf = append(buf, content...)
		}
	}
	if cur != nil {
		// Absolute CUP: the terminal soft-wraps the content, so absolute
		// positioning is the only reliable way to land on a cell. The
		// soft-wrapped grid matches the visual rows (fragments are padded
		// to the full terminal width), so the position is exact.
		buf = append(buf, ansi.CursorPosition(cur.X+1, cur.Y+1)...)
		buf = append(buf, ansi.SetModeTextCursorEnable...)
		if cur.Color != nil {
			if hex, ok := ColorHex(cur.Color); ok {
				buf = append(buf, ansi.SetCursorColor(hex)...)
			}
		}
		if style := encodeCursorStyle(cur.Shape, cur.Blink); style != 0 && style != 1 {
			buf = append(buf, ansi.SetCursorStyle(style)...)
		}
	}
	// cur == nil: the cursor stays hidden (already hidden at frame start).

	buf = append(buf, ansi.ResetModeSynchronizedOutput...)
	if err := s.writeAll(buf); err != nil {
		return fmt.Errorf("terminal: render: %w", err)
	}

	s.lastContent = content
	s.lastFullScreen = fullScreen
	s.lastHadOverlay = hadOverlay
	if cur != nil {
		cc := *cur
		s.lastScreenCursor = &cc
	} else {
		s.lastScreenCursor = nil
	}
	return nil
}

// FrameRow is one row of a rendered frame at an absolute screen position:
// the base rows are sequential from (0,0) (base=true); overlay rows carry
// explicit CUP coordinates (base=false). text is the row content verbatim
// (SGR and EL codes intact).
type FrameRow struct {
	Row, Col int
	Base     bool // true = sequential base row, false = CUP-positioned overlay row
	Text     string
}

// parseFrameRows splits raw frame content into positioned rows. Base rows
// are the '\n'-separated lines drawn sequentially; CUP sequences
// (ESC [ row ; col H) start a new row at an absolute position (overlay).
// All other escape sequences (SGR, EL, …) are part of the row text.
//
//nolint:gocyclo // byte-level CSI scanner (position jumps + text flushing)
func parseFrameRows(content string) []FrameRow {
	var rows []FrameRow
	row, col := 0, 0
	base := true
	sawCUP := false
	start := 0
	flush := func(end int) {
		if end > start {
			rows = append(rows, FrameRow{Row: row, Col: col, Base: base, Text: content[start:end]})
		}
	}
	i := 0
	for i < len(content) {
		switch content[i] {
		case '\n':
			flush(i)
			start = i + 1
			row++
			col = 0
			if sawCUP {
				base = false
			}
			i++
		case '\r':
			col = 0
			i++
		case 0x1b:
			if i+1 < len(content) && content[i+1] == '[' {
				j := i + 2
				for j < len(content) && (content[j] == ';' ||
					(content[j] >= '0' && content[j] <= '9')) {
					j++
				}
				if j < len(content) && content[j] == 'H' {
					if r, c, ok := ParseCUP(content[i+1 : j+1]); ok {
						// CUP (or home): flush the current row, jump.
						flush(i)
						start = j + 1
						row, col = r, c
						sawCUP = true
						base = false
						i = j + 1
						continue
					}
				}
			}
			i++
		default:
			i++
		}
	}
	flush(i)
	return rows
}

// ParseCUP parses a CSI absolute-cursor-positioning sequence of the form
// "[" inner "H" (e.g. "[5;10H") and returns 0-indexed (row, col).
// The bare "[H" form returns (0, 0, true) (home position). A single
// argument ("[5H") defaults col to 1 (xterm convention), so it returns
// (row-1, 0, true). Anything else returns (0, 0, false).
func ParseCUP(seq string) (row, col int, ok bool) {
	if len(seq) < 2 || seq[0] != '[' || seq[len(seq)-1] != 'H' {
		return 0, 0, false
	}
	inner := seq[1 : len(seq)-1]
	if inner == "" {
		return 0, 0, true
	}
	parts := strings.SplitN(inner, ";", 2)
	if parts[0] != "" {
		r, err := strconv.Atoi(parts[0])
		if err != nil {
			return 0, 0, false
		}
		row = r - 1
	}
	col = 0 // default column
	if len(parts) == 2 && parts[1] != "" {
		c, err2 := strconv.Atoi(parts[1])
		if err2 != nil {
			return 0, 0, false
		}
		col = c - 1
	}
	return row, col, true
}

// PositionedRow is a parsed frame row with its terminal position. Base
// rows are positioned at their soft-wrapped terminal row (the accumulated
// wrap count from (0,0)); overlay rows keep their absolute CUP
// coordinates. terminalRows is the soft-wrap count of a base row: 1 for
// rows that fit the terminal width, >1 for over-long rows the terminal
// soft-wraps to several terminal rows.
type PositionedRow struct {
	FrameRow
	TerminalRows int

	// cells is the row's display width, measured by the same call that decided
	// terminalRows. It is kept rather than recomputed because the question the
	// row diff asks of it — does an EL after this write land on a cell the frame
	// just drew (FillsLastColumn) — would otherwise cost a second measure of the
	// same text, and for a soft-wrapped logical line that is the whole message.
	Cells int
}

// PositionedRows parses a frame and assigns every base row its TERMINAL
// row — the row where the terminal actually renders it after soft-wrap.
// Base rows flow sequentially from (0,0), and a logical row whose display
// width exceeds the terminal width occupies several terminal rows, so the
// position is the accumulated wrap count, not the newline index.
// Overlay rows (CUP-positioned — live edge, input box, status bar, overlay
// boxes) keep their absolute coordinates: they are anchored with absolute
// CUP by design, so their position does not depend on how many terminal rows
// the base content wrapped to. An overlay row may itself be a soft-wrap run:
// its text is emitted as one continuous CUP-anchored write wider than the
// terminal, the terminal wraps it onto the rows below, and the diff tracks
// the span (terminalRows) exactly like a soft-wrapped base line — otherwise
// the wrapped continuation would survive the overlay's close. Ordinary
// overlay rows are capped to the terminal width and span exactly one row:
// the box rules span the width by construction (`strings.Repeat`), and the
// short rows are capped to it — the status bar truncates (renderStatusBar),
// the live edge caps its ASCII marker to the width (renderLiveEdge), and
// renderOverlay bounds every box row to the columns the box has on screen, so
// in practice only the deliberate run above ever spans more than one row.
func PositionedRows(content string, width int) []PositionedRow {
	rows := parseFrameRows(content)
	out := make([]PositionedRow, 0, len(rows))
	term := 0
	for _, r := range rows {
		pr := PositionedRow{FrameRow: r, TerminalRows: 1}
		if r.Base {
			pr.FrameRow.Row = term
			pr.Cells = cellwidth.Width(r.Text)
			pr.TerminalRows = rowsForCells(pr.Cells, width)
			term += pr.TerminalRows
		} else {
			pr.Cells = cellwidth.Width(r.Text)
			pr.TerminalRows = rowsForCells(pr.Cells, width)
		}
		out = append(out, pr)
	}
	return out
}

// rowsForCells returns the number of terminal rows a logical row `cells` cells
// wide occupies at the given width (its soft-wrap count). A blank row still
// occupies one row; a row wider than the width wraps to ceil(cells/width) rows.
// With an unknown width (0) every row counts as one — the pre-soft-wrap behavior
// (rows that fit are 1:1).
//
// It takes the count rather than the text because its one caller measures it
// anyway, to answer the other question about the same row (FillsLastColumn).
func rowsForCells(cells, width int) int {
	if width <= 0 || cells <= 0 {
		return 1
	}
	return (cells + width - 1) / width
}

// lastBaseTerminalRow returns the last sequential base row positioned at
// its LAST terminal row (soft-wrap aware — a logical row may wrap to
// several terminal rows, so the tail erase must start at the row it
// actually ends on, not the newline index or the wrap start).
func lastBaseTerminalRow(content string, width int) (FrameRow, bool) {
	rows := PositionedRows(content, width)
	var last FrameRow
	found := false
	for _, r := range rows {
		if r.Base {
			last = r.FrameRow
			last.Row = r.FrameRow.Row + r.TerminalRows - 1
			found = true
		}
	}
	return last, found
}

// DiffFrameRows emits CUP + row for every row whose text changed or is
// new, and clears (EL) overlay rows that disappeared. Base rows that
// disappeared are handled by the caller's tail erase.
//
// Positions are TERMINAL rows: base rows are keyed and positioned by
// their soft-wrapped position (PositionedRows), so a logical row that
// wraps to several terminal rows does not shift the CUP coordinates of
// the rows below it — the starting position is the accumulated wrap
// count, not the newline index. Without this, any frame containing a row
// wider than the terminal (soft-wrapped assistant content, tool output)
// would paint every changed row below it at the wrong screen row,
// overwriting content and misaligning the display.
//
// Overlap rule: overlay boxes may span only PART of a terminal row
// (they are centered — the column depends on the box width), so a row
// can carry several layers: the base fragment plus multiple CUP-anchored
// overlay rows at different columns (live edge, input box, status bar,
// centered boxes). A single layer can never be repainted independently — an EL
// would wipe the other layers on the row, and a shrunk layer would leave
// its old tail behind. Changed rows are therefore repainted as a
// COMPOSITE: restore the base segment (or clear the row), then draw
// every overlay row of that row in frame order.
//
// A full-width overlay row may itself be a soft-wrap RUN spanning
// several terminal rows (a dialog's long-line preview): its span is
// tracked like a soft-wrapped base line's (PositionedRows/terminalRows),
// and a changed run is repainted WHOLE from its start row as one
// continuous write — per-row segments would split the run and leave
// stale text on its wrapped continuation when the run shrinks or the
// overlay closes.
//
//nolint:gocyclo // changed-row collection + composite repaint branches
func DiffFrameRows(oldContent, newContent string, width int) []byte {
	oldRows := PositionedRows(oldContent, width)
	newRows := PositionedRows(newContent, width)

	key := func(r FrameRow) [3]int { return [3]int{r.Row, r.Col, boolInt(r.Base)} }
	oldMap := make(map[[3]int]string, len(oldRows))
	for _, r := range oldRows {
		oldMap[key(r.FrameRow)] = r.FrameRow.Text
	}
	newMap := make(map[[3]int]bool, len(newRows))
	for _, r := range newRows {
		newMap[key(r.FrameRow)] = true
	}

	var buf []byte
	// Composite repaint of every terminal row whose screen content must
	// change:
	//   - an overlay row vanished (the old frame drew it, the new one
	//     does not) — erase it and restore what it covered;
	//   - a layer changed (a base row whose text differs, or an overlay
	//     row that is new or whose text differs).
	//
	// A terminal row may carry several layers: the base fragment plus
	// multiple CUP-anchored overlay rows at different columns (the input
	// box, the status bar, and centered overlay boxes — the column
	// depends on the box width). A single layer can never be repainted
	// independently: an EL would wipe the other layers on the row, and a
	// shrunk layer would leave its old tail behind. Every changed row is
	// therefore repainted as a COMPOSITE — restore the base segment (or
	// clear the row), then draw all of the row's overlay layers in frame
	// order (later ones on top). This also covers the vanished-overlay
	// case: real TUI frames always contain CUP rows (input box, status
	// bar), so the caller's "overlay disappeared → full repaint" fallback
	// never fires — without the composite the erased row stays blank (a
	// "black block") until a manual full redraw.
	changed := make(map[int]bool)
	for _, r := range oldRows {
		if !r.Base && !newMap[key(r.FrameRow)] {
			// A vanished overlay row may have soft-wrapped to several
			// terminal rows — every one of them must be repainted, or
			// the wrapped continuation stays on screen after the overlay
			// closes.
			for row := r.FrameRow.Row; row < r.FrameRow.Row+r.TerminalRows; row++ {
				changed[row] = true
			}
		}
	}
	// Start rows of wrapped overlay rows whose text changed or is new:
	// repainted as one continuous run (see below), not per-row segments.
	wrappedChanged := make(map[int]bool)
	// Which rows the write set came from: a BASE row, or an overlay row. The
	// successor closure needs that distinction and cannot ask baseRowAt for it
	// (see below).
	changedBase := make(map[int]bool)
	changedOverlay := make(map[int]bool)
	for _, r := range newRows {
		if oldText, ok := oldMap[key(r.FrameRow)]; !ok || oldText != r.FrameRow.Text {
			if r.Base {
				// A changed base row may soft-wrap to several terminal
				// rows — every one of them must be repainted, not just
				// the row the logical line starts on (the continuation
				// rows would keep the old frame's text).
				changedBase[r.FrameRow.Row] = true
				for row := r.FrameRow.Row; row < r.FrameRow.Row+r.TerminalRows; row++ {
					changed[row] = true
				}
			} else {
				for row := r.FrameRow.Row; row < r.FrameRow.Row+r.TerminalRows; row++ {
					changed[row] = true
					changedOverlay[row] = true
				}
				if r.TerminalRows > 1 {
					wrappedChanged[r.FrameRow.Row] = true
				}
			}
		}
	}

	// Close the write set downwards. A WRITE'S FOOTPRINT CAN REACH THE ROW
	// BELOW IT: the terminal wraps a row whose text is wider in its own width
	// table than in ours, so the cell that does not fit — and the EL that ends
	// the write — land on the next terminal row. Every row this function
	// leaves out of the write set is a row that keeps whatever landed on it,
	// and the row whose text did not change is exactly the row that is never
	// written again (the live edge marker is constant while output streams),
	// which is how a stray cell came to stay on screen until a full repaint.
	//
	// So two closures, both properties of the write it just planned rather
	// than guesses about the host's table:
	//
	//   - the SUCCESSOR: the terminal row after the one written — after its
	//     whole span, for a logical line that soft-wraps. This re-establishes
	//     the row a write's tail landed on.
	//   - the OVERLAY rows below a written BASE row: the chrome the frame owns
	//     from column 0 (live edge, input box, status bar) and any dialog
	//     layered over the transcript. They are painted at absolute rows, so a
	//     transcript write cannot move them — but it can spill onto them, and a
	//     row the frame owns must never keep what the row above flowed onto it.
	//
	// What this repairs, and what it does not: a row the host bills wider by N
	// cells pushes into the N cells below it. Every disagreement measured
	// over-bills a cluster by one cell (misc/probe-tmux-widths.sh: the spacing
	// marks of the Indic and South-East Asian scripts, the soft hyphen, the
	// Arabic number sign). The marks that ride a base character cost this table
	// at least a cell, so a row of them over-bills by at most its own width —
	// one row, which the successor covers. The two format characters cost
	// nothing on their own, so a row made of them (or a ZWJ sequence a host does
	// not cluster) can over-bill further: that is why the overlay rows below are
	// re-established even where one successor would do, and why a spill larger
	// than that is repaired by a redraw — Ctrl-R, a resize, a fill-mode switch —
	// rather than never. It stays in the transcript region either way.
	present := make(map[int]bool, len(newRows))
	for _, r := range newRows {
		for row := r.FrameRow.Row; row < r.FrameRow.Row+r.TerminalRows; row++ {
			present[row] = true
		}
	}
	// The SUCCESSOR half of that plan, per kind of write. It cannot ask
	// baseRowAt which kind a row is: a dialog and the chrome are drawn OVER the
	// transcript, so every one of their terminal rows is covered by a base row,
	// and "covered" was read as "this base row was written". That promoted a
	// keystroke in a dialog to a transcript write, and the closure below then
	// re-established every overlay row under the transcript's first line — the
	// whole dialog and the five rows of chrome beneath it, on every key. Which
	// kind of row was written is recorded while the write set is built, so the
	// successors below are the ones the write actually implies.
	for row := range changedBase {
		if base, ok := baseRowAt(newRows, row); ok {
			if next := base.FrameRow.Row + base.TerminalRows; present[next] {
				changed[next] = true
			}
		}
	}
	for row := range changedOverlay {
		if present[row+1] {
			changed[row+1] = true
		}
	}
	firstWrittenBase := -1
	for row := range changedBase {
		if firstWrittenBase < 0 || row < firstWrittenBase {
			firstWrittenBase = row
		}
	}
	if firstWrittenBase >= 0 {
		for _, r := range newRows {
			if r.Base || r.FrameRow.Row <= firstWrittenBase {
				continue
			}
			// A wrapped overlay run is repainted whole from its start row (see
			// below); mark that row so it takes that path rather than having a
			// segment of it written out of context.
			changed[r.FrameRow.Row] = true
			if r.TerminalRows > 1 {
				wrappedChanged[r.FrameRow.Row] = true
			}
		}
	}
	overlaysByRow := make(map[int][]PositionedRow)
	overlayStarts := make(map[int]bool, len(newRows))
	for _, r := range newRows {
		if r.Base {
			continue
		}
		overlayStarts[r.FrameRow.Row] = true
		for row := r.FrameRow.Row; row < r.FrameRow.Row+r.TerminalRows; row++ {
			overlaysByRow[row] = append(overlaysByRow[row], r)
		}
	}
	rows := make([]int, 0, len(changed))
	for row := range changed {
		rows = append(rows, row)
	}
	sort.Ints(rows)
	for i := 0; i < len(rows); i++ {
		row := rows[i]
		if base, ok := baseRowAt(newRows, row); ok && base.TerminalRows > 1 {
			// A changed row of a SOFT-WRAPPED base line: repaint the WHOLE
			// logical line at its start row as one continuous write. The
			// terminal auto-wraps it, so it stays ONE logical line — a
			// per-terminal-row CUP rewrite would split it, and copying the
			// wrapped line would then yield hard newlines at the row
			// boundaries (mid-word, since the wrapping is character-based).
			// The line's own text already carries the continuation
			// padding, so the terminal wraps at exactly the visual row
			// boundaries, like the full-render path does.
			buf = append(buf, ansi.CursorPosition(1, base.FrameRow.Row+1)...)
			buf = append(buf, base.FrameRow.Text...)
			// The run's last row is the one an EL would land on; a run whose
			// rows are all full has no tail to clear (FillsLastColumn).
			if !FillsLastColumn(base.Cells, width) {
				buf = append(buf, ansi.EraseLine(0)...)
			}
			// Draw the line's overlay layers (frame order, later on top).
			for r := base.FrameRow.Row; r < base.FrameRow.Row+base.TerminalRows; r++ {
				for _, ov := range overlaysByRow[r] {
					buf = append(buf, ansi.CursorPosition(ov.FrameRow.Col+1, r+1)...)
					buf = append(buf, overlayTextAt(ov, width, r)...)
				}
			}
			end := base.FrameRow.Row + base.TerminalRows
			for i < len(rows) && rows[i] < end {
				i++
			}
			i--
			continue
		}
		if wrappedChanged[row] {
			// A changed full-width soft-wrap overlay run (e.g. a dialog's
			// long-line preview): repaint the WHOLE run from its start row
			// as one continuous write, mirroring the soft-wrapped base
			// line case — the terminal wraps it onto the rows below, so it
			// stays one logical line and closing/repainting never leaves
			// the wrapped continuation behind. The run is full-width, so
			// the base beneath it is not visible and needs no restore.
			ov, ok := wrappedOverlayAt(newRows, row)
			if ok && ov.FrameRow.Col == 0 {
				buf = append(buf, ansi.CursorPosition(1, ov.FrameRow.Row+1)...)
				buf = append(buf, ov.FrameRow.Text...)
				if !FillsLastColumn(ov.Cells, width) {
					buf = append(buf, ansi.EraseLine(0)...)
				}
				// Skip the run's own terminal rows — but not one where a
				// DIFFERENT overlay row starts. Consecutive box rows of an
				// overlay that does not fit the terminal each wrap onto the
				// row below, so their spans overlap: the run painted here
				// covers the cells of the rows it spans, but it is not the
				// row that starts on them, and skipping those rows is what
				// left whole overlay rows undrawn (a blank rule inside the
				// box, the previous frame's tail surviving a shorter row)
				// until a full redraw. Painting them in ascending order
				// reproduces the frame's own layering.
				end := ov.FrameRow.Row + ov.TerminalRows
				i++ // this row is the run's own start; it is the one just painted
				for i < len(rows) && rows[i] < end && !overlayStarts[rows[i]] {
					i++
				}
				i--
				continue
			}
		}
		// Restore the base segment (or clear the row when no base covers
		// it) — this also erases any shrunk layer's old tail.
		buf = append(buf, ansi.CursorPosition(1, row+1)...)
		cells := 0
		if text, ok := baseRowTextAt(newRows, width, row); ok {
			buf = append(buf, text...)
			// Every soft-wrapped base was handled above and its rows skipped,
			// so a base covering this row is one visual row: its own count is
			// the count of what was just written.
			if base, ok := baseRowAt(newRows, row); ok {
				cells = base.Cells
			}
		}
		if !FillsLastColumn(cells, width) {
			buf = append(buf, ansi.EraseLine(0)...)
		}
		// Draw the row's overlay layers in frame order (later on top).
		for _, r := range overlaysByRow[row] {
			buf = append(buf, ansi.CursorPosition(r.FrameRow.Col+1, row+1)...)
			buf = append(buf, overlayTextAt(r, width, row)...)
		}
	}
	return buf
}

// baseRowAt returns the base PositionedRow whose terminal-row span covers
// termRow (the soft-wrapped logical line rendered there). ok is false when
// no base row covers the terminal row (a pure overlay/blank row).
func baseRowAt(rows []PositionedRow, termRow int) (PositionedRow, bool) {
	for _, r := range rows {
		if !r.Base {
			continue
		}
		if termRow < r.FrameRow.Row || termRow >= r.FrameRow.Row+r.TerminalRows {
			continue
		}
		return r, true
	}
	return PositionedRow{}, false
}

// wrappedOverlayAt returns the overlay PositionedRow whose soft-wrap span
// STARTS at the given terminal row (a CUP-anchored row wider than the
// terminal, e.g. a dialog's long-line preview). ok is false when no
// wrapped overlay row starts there.
func wrappedOverlayAt(rows []PositionedRow, termRow int) (PositionedRow, bool) {
	for _, r := range rows {
		if r.Base || r.TerminalRows <= 1 || r.FrameRow.Row != termRow {
			continue
		}
		return r, true
	}
	return PositionedRow{}, false
}

// overlayTextAt returns the text of overlay row ov to draw on the given
// terminal row of its span: the whole text for a single-row overlay, or
// the row's segment for a soft-wrapped overlay run (ANSI preserved).
func overlayTextAt(ov PositionedRow, width, termRow int) string {
	if ov.TerminalRows <= 1 {
		return ov.FrameRow.Text
	}
	start := (termRow - ov.FrameRow.Row) * width
	return cellwidth.Cut(ov.FrameRow.Text, start, start+width)
}

// baseRowTextAt returns the text that renders on the given terminal row
// from the frame's base rows — the covering base row's segment at that
// soft-wrapped row (ANSI preserved). ok is false when no base row covers
// the terminal row (the vanished overlay row is simply erased).
func baseRowTextAt(rows []PositionedRow, width, termRow int) (string, bool) {
	r, ok := baseRowAt(rows, termRow)
	if !ok {
		return "", false
	}
	if r.TerminalRows <= 1 {
		return r.FrameRow.Text, true
	}
	start := (termRow - r.FrameRow.Row) * width
	return cellwidth.Cut(r.FrameRow.Text, start, start+width), true
}

// boolInt converts a bool to an int (0/1) for use in map keys.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// needTailErase reports whether a steady non-overlay frame needs the
// trailing ED0: the new frame is shorter than the old one (rows below
// would survive), or the last base row changed (its tail — the status bar
// may be shorter than the screen width when no model is shown, and is
// only padded when the right-aligned model fills the row — must be
// wiped). Positions are TERMINAL rows (soft-wrap aware), not newline
// indices. Where the wipe starts is tailErase's business.
func needTailErase(oldContent, newContent string, width int) bool {
	oldLast, oldOK := lastBaseTerminalRow(oldContent, width)
	newLast, newOK := lastBaseTerminalRow(newContent, width)
	if !oldOK || !newOK {
		return newOK
	}
	if newLast.Row < oldLast.Row {
		return true
	}
	if newLast.Row == oldLast.Row && newLast.Text != oldLast.Text {
		return true
	}
	return false
}

// tailErase returns the sequence that clears what the frame's last base row no
// longer covers: the rest of that row when it is shorter than the width, and
// every row below it when the frame shrank.
//
// The cell it names always exists, and that is the whole point. A CUP one column
// past the last one is not harmless: a host that CLAMPS an out-of-range CUP —
// conhost, and tmux 3.7c as measured in screen_tmux_tail_erase_test.go — puts the
// cursor ON the last column, and the ED that follows then erases that cell
// instead of starting after it. On a row that fills the width, that cell is the
// row's last CHARACTER. That is how the status bar's trailing "R1" came to read
// "R" on a Windows console, while the same bytes erased nothing on the hosts that
// ignore an out-of-range CUP instead of clamping it (xterm, VTE) — which is why
// the row was laid out right, checked out right on Unix, and was still short one
// character on Windows. The status row is the one that made this visible: its
// right-hand group is right-aligned flush to the edge (tui_status.go →
// assembleStatusLeft), so the row is exactly `width` cells wide.
//
// A row that fills the width therefore has no tail to erase, and the rows below
// are cleared from the first column of the next row — but only when there IS a
// next row, because a CUP past the screen's last row is clamped to that row by
// the same hosts, and the ED would then erase it whole. An unknown height (0,
// which only a Screen built by hand in a test has) clears nothing below rather
// than guessing: leaving residue is repaired by the next full redraw, erasing a
// row that is still in use is not.
func tailErase(lr FrameRow, width, height int) string {
	if col := cellwidth.Width(lr.Text) + 1; col <= width {
		return ansi.CursorPosition(col, lr.Row+1) + ansi.EraseDisplay(0)
	}
	if height > 0 && lr.Row+2 <= height {
		return ansi.CursorPosition(1, lr.Row+2) + ansi.EraseDisplay(0)
	}
	return ""
}

// FillsLastColumn reports whether `cells` cells written from a row's first column
// end on its last one.
//
// It is the test every EL that follows a written row has to pass, and the reason
// is the same one tailErase gives: an EL erases from the CURSOR, and after a write
// that fills the row the cursor is not "after the text" — it sits ON the last cell,
// held there by the deferred wrap. A host that keeps it there (conhost) erases the
// character the frame just drew; a host that moves it past the end (xterm, VTE,
// tmux) erases nothing. The frame must not depend on which, so a row with nothing
// left to erase gets no EL — confirm_dialog.go's description run has been written
// that way all along, and this is the same rule named once for the rest.
//
// cells == 0 is not a full row: an empty row is cleared FROM its first column, so
// the EL erases it, which is what a row with no base text wants. A width of 0 (a
// Screen a test built by hand) keeps the EL: there is no boundary to be past.
func FillsLastColumn(cells, width int) bool {
	return width > 0 && cells > 0 && cells%width == 0
}

// EraseTailAfter returns the EL that clears what a written block does not cover —
// or nothing, when its last row already reaches the last column (see
// FillsLastColumn). block is the text just written, escapes included; a block of
// several rows is measured by its LAST row, which is the one the EL would land on.
//
// The measurement is one strip of at most a screen width, and it is for the rows a
// frame anchors itself with — a live edge, a box rule, a status bar — which are
// built once and written once. A row that comes with its cell count
// (wrap.go → visualLine.Cells) goes to EraseTailAfterCells instead, because
// measuring such a row per frame is what made this the most expensive thing a
// frame did (a styled row costs 380ns to measure and allocates three times).
func EraseTailAfter(block string, width int) string {
	if i := strings.LastIndexByte(block, '\n'); i >= 0 {
		block = block[i+1:]
	}
	return EraseTailAfterCells(cellwidth.Width(block), width)
}

// EraseTailAfterCells is EraseTailAfter for a row whose width is already known.
func EraseTailAfterCells(cells, width int) string {
	if FillsLastColumn(cells, width) {
		return ""
	}
	return ansi.EraseLine(0)
}

// containsCUP reports whether content draws rows with absolute cursor
// positioning (`ESC [ <digits> ; <digits> H`) — the overlay row idiom.
func containsCUP(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] != 0x1b || s[i+1] != '[' {
			continue
		}
		j := i + 2
		for j < len(s) && (s[j] == ';' || (s[j] >= '0' && s[j] <= '9')) {
			j++
		}
		if j < len(s) && s[j] == 'H' {
			if _, _, ok := ParseCUP(s[i+1 : j+1]); ok {
				return true
			}
			i = j
		}
	}
	return false
}

// Reset clears the frame caches so the next Render is a full repaint even
// when the content is unchanged since the last frame (used after a terminal
// suspend/resume, where the screen was handed to another process).
func (s *Screen) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastContent = ""
	s.lastScreenCursor = nil
	s.lastFullScreen = false
	s.lastHadOverlay = false
}

// Resize records a new terminal size. Rendering does not depend on the
// size (the terminal soft-wraps), but the program tracks it for layout.
func (s *Screen) Resize(width, height int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.width, s.height = width, height
	// Content may be stale at the new size — force a full redraw. Reset
	// the fill-mode flags too: the terminal still shows the pre-resize
	// frame (rows reflowed/cut at the new size), so the next render must
	// clear (ED2) rather than repaint over it without clearing — leaving
	// the old bottom rows / row tails behind.
	s.lastContent = ""
	s.lastFullScreen = false
	s.lastHadOverlay = false
}

// Size returns the terminal size in cells.
func (s *Screen) Size() (int, int) {
	if s.sizeFile == nil {
		return s.width, s.height
	}
	w, h, err := term.GetSize(int(s.sizeFile.Fd()))
	if err != nil {
		return s.width, s.height
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.width, s.height = w, h
	return w, h
}

// SameCursor reports whether two cursors render identically.
func SameCursor(a, b *Cursor) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.X == b.X && a.Y == b.Y && a.Shape == b.Shape && a.Blink == b.Blink
}

// ColorHex converts an image/color.Color to "#rrggbb".
func ColorHex(c color.Color) (string, bool) {
	if c == nil {
		return "", false
	}
	r, g, b, _ := c.RGBA()
	// RGBA() returns 16-bit values; the upper 8 bits are the color.
	return fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8), true
}

// encodeCursorStyle returns the DECSCUSR parameter for the given cursor
// shape and blink state (same mapping as bubbletea's renderer).
func encodeCursorStyle(shape CursorShape, blink bool) int {
	// DECSCUSR parameter: (shape*2)+1, +1 more when steady (non-blink).
	style := (int(shape) * 2) + 1
	if !blink {
		style++
	}
	return style
}
