package terminal

// InputField is a text input component. Its display is always one line — the
// line the caret is on — and its *capacity* is one line or many: a multi-line
// field's value may contain line breaks (Up/Down navigate them, a pasted block
// keeps them) while a single-line field's value may not, and every door that
// could introduce one removes it. Capacity is set once at construction
// (NewInputField vs NewMultilineInputField) and is the field's own invariant,
// not a routing decision: which box receives text is the owner's question
// (Terminal.keyboardTarget), but a single-line box cannot hold a line break any
// more than a fixed-width one can hold more cells than it has.

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alayacore/alayacore/internal/cellwidth"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

// InputField is the Elm-style model for a text input with multi-line support
// but single-line display. Caret up/down navigates between lines.
//
// Horizontal scrolling is modeled with a rune-index visible start
// (visStart), never a raw cell offset: a rune index is inherently a rune
// boundary, so a wide (CJK) character can never be split by the left edge of
// the viewport — no alignment/rounding helpers are needed. visLine tracks
// which line visStart belongs to so that a line change resets the view.
type InputField struct {
	value       []rune
	pos         int // caret position in value
	goalCol     int // remembered column position for up/down navigation (-1 = none)
	visLine     int // line start index of the current visible start
	visStart    int // visible start: rune index within the current line
	width       int // visible width (cells)
	Prompt      string
	Placeholder string
	// active is which register the box paints in: the live one pads its value
	// to the full width and renders with the focused styles. It is a rendering
	// fact and nothing else — whether text arrives here is decided by whoever
	// owns the keyboard (Terminal.keyboardTarget), never by the box. A box used
	// to answer that question for itself, which is how a window losing OS focus
	// (a state that decides only painting) could delete a paste.
	active bool

	// multiline reports whether the value may contain line breaks; see the
	// type doc. It is fixed at construction and is what decides whether a
	// break from a paste, an editor buffer, or a WithValue call is kept or
	// stripped — the one place the distinction lives.
	multiline bool

	styleFocused inputFieldStyle
	styleBlurred inputFieldStyle
}

type inputFieldStyle struct {
	Prompt      Style
	Text        Style
	Placeholder Style
}

// NewInputField creates a single-line field: its value may hold no line break,
// and one that a pasted or edited block carries is stripped rather than stored
// (see stripLineBreaks). Single line is the default because a box that cannot
// represent a break must not silently keep one — a filter holding a stranded
// newline matches nothing, and the attachment box uses its value as a path, so
// the corruption would be invisible, whereas a field that wanted breaks and did
// not get them fails visibly.
func NewInputField() InputField {
	return InputField{
		width:   20,
		Prompt:  "> ",
		active:  true,
		goalCol: -1,
	}
}

// NewMultilineInputField creates a field whose value may hold line breaks:
// Up/Down move between the lines and a pasted block keeps its breaks. The
// prompt is the one such field — the one box whose Enter submits a whole draft
// and whose Ctrl+J (PromptInput.InsertNewline) asks for a break.
func NewMultilineInputField() InputField {
	m := NewInputField()
	m.multiline = true
	return m
}

// Init implements Model.
func (m InputField) Init() elm.Cmd { return nil }

// Update implements Model. It accepts what it is handed: an InputField is a
// buffer, not a gate, and deciding whether this box is the user's target is the
// owner's job (see Terminal.keyboardTarget). The owners reach it only for their
// own target — PromptInput.Update from the input's dispatch, FilteredListCore
// from a filter that the same dispatch already chose — so a message that should
// not land here is never sent here in the first place, rather than dropped here.
//
// It returns results, not a Cmd: a text buffer has no I/O to start, and a
// component that reports what happened as a value is what keeps the parent from
// having to unwrap an opaque func() to learn it.
func (m InputField) Update(msg elm.Msg) (InputField, []Result) {
	switch msg := msg.(type) {
	case elm.KeyMsg:
		return m.handleKeyMsg(msg)
	case elm.PasteMsg:
		return m.handlePaste(msg), nil
	}
	return m, nil
}

func (m InputField) handleKeyMsg(msg elm.KeyMsg) (InputField, []Result) {
	key := msg.Chord()

	var handled bool
	m, handled = m.handleMovement(key)
	if handled {
		return m, nil
	}
	m, handled = m.handleDeletion(key)
	if handled {
		return m, nil
	}
	m, handled = m.handleInsertion(key)
	if handled {
		return m, nil
	}

	return m, nil
}

// handleMovement returns true if the key was a caret movement.
func (m InputField) handleMovement(key keys.Chord) (InputField, bool) {
	switch key {
	case keyLeft:
		m = m.moveLeft()
	case keyRight:
		m = m.moveRight()
	case keyUp:
		var ok bool
		m, ok = m.moveLineUp()
		if !ok {
			return m, true
		}
	case keyDown:
		var ok bool
		m, ok = m.moveLineDown()
		if !ok {
			return m, true
		}
	case keyHome:
		m.pos = m.lineStart(m.pos)
		m.visStart = 0
		m.goalCol = -1
		return m.ensureCaretVisible(), true
	case keyEnd:
		m.pos = m.lineEnd(m.pos)
		m.goalCol = -1
		return m.ensureCaretVisible(), true
	default:
		return m, false
	}
	return m.ensureCaretVisible(), true
}

// handleDeletion returns true if the key was a deletion action.
//
// Backspace and ^H are one action: a terminal sends 0x7f for the key labeled
// Backspace and 0x08 for Ctrl+H, and vi's insert mode reads ^H as backspace too —
// which is why ^H is not the help window's key (keybinds.go). ^W and ^U are the
// line editor's word and line kills, the same two vi's insert mode has.
func (m InputField) handleDeletion(key keys.Chord) (InputField, bool) {
	switch key {
	case keyBackspace, keyCtrlH:
		m = m.deleteBackward()
	case keyDelete:
		m = m.deleteForward()
	case keyCtrlW:
		m = m.deleteWordBackward()
	case keyCtrlU:
		m = m.deleteToLineStart()
	default:
		return m, false
	}
	return m.ensureCaretVisible(), true
}

// deleteWordBackward removes the word before the caret: the blanks immediately
// behind it and then the run of non-blanks. Blanks are space and tab — a hard
// newline (Ctrl+J) is a line boundary, so ^W cannot silently swallow the line
// above, which is the one place this is narrower than readline's
// unix-word-rubout. At the start of a line it does nothing.
func (m InputField) deleteWordBackward() InputField {
	start, _ := m.currentLine(m.pos)
	from := m.pos
	for from > start && wordBlank(m.value[from-1]) {
		from--
	}
	for from > start && !wordBlank(m.value[from-1]) {
		from--
	}
	if from == m.pos {
		return m
	}
	m.value = slices.Delete(m.value, from, m.pos)
	m.pos = from
	m.goalCol = -1
	return m
}

// deleteToLineStart removes everything from the caret back to the start of its
// line: vi's insert-mode ^U and readline's unix-line-discard. "The line" is the
// draft's line, so in a multi-line prompt (Ctrl+J) it cannot swallow the
// paragraph above; at the start of a line it does nothing.
func (m InputField) deleteToLineStart() InputField {
	start, _ := m.currentLine(m.pos)
	if start == m.pos {
		return m
	}
	m.value = slices.Delete(m.value, start, m.pos)
	m.pos = start
	m.goalCol = -1
	return m
}

// wordBlank reports whether r separates words for ^W.
func wordBlank(r rune) bool { return r == ' ' || r == '\t' }

// handleInsertion returns true if the key inserted a character. A printable
// character is inserted as itself; space is nothing special — it is the rune
// 0x20, and isPrintableRune accepts it like any other. The filtering policy is
// the same as handlePaste: isPrintableRune is the one rule for what text may
// enter the buffer.
//
// The character comes from the chord's Code, not from re-parsing the rendered
// string: a chord already carries the rune, and going back through String() to
// recover it was a round trip that could only lose information.
func (m InputField) handleInsertion(key keys.Chord) (InputField, bool) {
	if key.Mod != 0 || key.Code >= keys.KeyExtended || !isPrintableRune(key.Code) {
		return m, false
	}
	m.value = slices.Insert(m.value, m.pos, key.Code)
	m.pos++
	m.goalCol = -1
	return m.ensureCaretVisible(), true
}

// insertNewline inserts a single line break at the caret. It is the prompt's
// Ctrl+J action (see keybinds.go → handlePromptKeys).
//
// This is deliberately a separate primitive rather than
// handlePaste(PasteMsg{Content: "\n"}): handlePaste trims trailing newlines
// (terminals append one to pasted text, so a paste must not leave the caret on
// an empty line), and a lone "\n" is therefore trimmed down to the empty
// string, which its len(filtered) == 0 guard returns unchanged. Inserting a
// line break on request wants the opposite policy — keep the newline — so it
// cannot reuse that path.
//
// goalCol is reset for the same reason the character-insertion path resets it:
// the remembered goal column of up/down navigation belongs to the line the
// caret was on, and a new line starts at column 0.
//
// On a single-line field there is no line to break to, so it is a no-op — the
// same disposition a pasted break gets (stripLineBreaks). Only the prompt, the
// one multi-line field, is bound to this action, but the field enforces its own
// capacity rather than trusting the caller to have checked.
func (m InputField) insertNewline() InputField {
	if !m.multiline {
		return m
	}
	m.value = slices.Insert(m.value, m.pos, '\n')
	m.pos++
	m.goalCol = -1
	return m.ensureCaretVisible()
}

// blockText is the one rule for text that arrives as a *block* rather than as
// keystrokes: the content between bracketed-paste markers, and the finished
// buffer of an external editor. Line endings are normalized to LF, control
// characters other than the newlines and the tab are dropped, and trailing
// newlines are trimmed.
//
// The tab is the one control character kept, because a block is usually code
// and indentation is content. What a tab *draws* is the input field's question,
// not this rule's: the value holds the character the user pasted, and
// walkLineClusters unfolds it to the next TabWidth stop when the line is
// measured or painted — the same split the rest of the tree makes, since the
// width table bills a tab as zero cells (cellwidth.go) and every cutter here unfolds
// before measuring (text.ExpandTabs).
//
// Each part of that is load-bearing on a Windows host, where the two sources
// disagree with every other terminal about line endings: the clipboard ends lines
// with CRLF, and an editor writing a fresh temp file (notepad always, and any
// editor configured for DOS line endings) hands back CRLF too. A bare CR inside the value is not merely
// untidy — it reaches the frame verbatim, and on screen it moves the caret to
// column 0, painting the rest of the line over the beginning of another.
//
// Trailing newlines go because both sources add one: a terminal appends it to a
// paste, and an editor appends it to the file. A buffer that held only a newline
// therefore filters to nothing, which is the empty prompt the user left behind.
//
// The precedent for treating this as a boundary concern is already in the tree:
// config.ParseKeyValueBlocks normalizes CRLF for the same reason, because the
// model file is edited in the same editors.
func blockText(content string) []rune {
	runes := []rune(content)
	normalized := make([]rune, 0, len(runes))
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '\r':
			if i+1 < len(runes) && runes[i+1] == '\n' {
				i++ // skip \r in \r\n
			}
			normalized = append(normalized, '\n')
		case '\n':
			normalized = append(normalized, '\n')
		default:
			normalized = append(normalized, runes[i])
		}
	}

	filtered := make([]rune, 0, len(normalized))
	for _, r := range normalized {
		if r == '\n' || r == '\t' || isPrintableRune(r) {
			filtered = append(filtered, r)
		}
	}
	for len(filtered) > 0 && filtered[len(filtered)-1] == '\n' {
		filtered = filtered[:len(filtered)-1]
	}
	return filtered
}

// handlePaste inserts pasted text at the caret position, filtered by the block
// rule (blockText) that an editor's buffer goes through as well, and then
// stripped of line breaks when the field is single-line. Both rules apply here
// and in WithBlockValue — the two doors a block enters by — so the field's
// capacity holds no matter which one a paste comes through.
func (m InputField) handlePaste(msg elm.PasteMsg) InputField {
	filtered := blockText(msg.Content)
	if !m.multiline {
		filtered = stripLineBreaks(filtered)
	}
	if len(filtered) == 0 {
		return m
	}
	m.value = slices.Insert(m.value, m.pos, filtered...)
	m.pos += len(filtered)
	m.goalCol = -1
	return m.ensureCaretVisible()
}

// stripLineBreaks returns runes with every line break removed. It is the whole
// of single-line behavior: applied wherever text can enter a single-line
// field, it makes "the value holds no break" true by construction instead of by
// each caller remembering. The break is removed rather than replaced with a
// space — that keeps every other character the block carried, matches the rule
// blockText already applies to characters a buffer cannot represent (NULs and
// escape bytes are dropped, not substituted), matches the keystroke path where LF
// arrives as Ctrl+J and is not inserted, and matches the HTML rule that a
// single-line <input> strips newlines from its value.
func stripLineBreaks(runes []rune) []rune {
	if !slices.Contains(runes, '\n') {
		return runes
	}
	out := make([]rune, 0, len(runes))
	for _, r := range runes {
		if r != '\n' {
			out = append(out, r)
		}
	}
	return out
}

// ensureCaretVisible scrolls the field's viewport so the caret — and the
// whole of the grapheme cluster it sits in — is inside the visible text, and
// the caret block has a cell of its own inside the field's width: a line that
// fills the field exactly scrolls too, because the caret after its last
// character would land at cell width, past the field, where the screen cursor
// is clamped onto that character (docs/tui.md → Input Cursor & IME).
//
// Everything it decides with is a prefix sum over the same line's clusters:
// where the stored visible start anchors now that inserts have shifted the
// boundaries, the cells before it, the cells before the caret, the width of
// the cluster under the caret, and whether the line and the caret block fit at
// all. probeLine takes them in one pass. Asked separately they were five to
// eight walks per keystroke, and a walk encodes the line as a string before it
// can segment it — which is what made typing into a 4000-cell line cost half a
// millisecond and 57 KB of re-encoding per character
// (BenchmarkInputFieldInsertLongLine).
func (m InputField) ensureCaretVisible() InputField {
	if m.width <= 0 {
		return m
	}
	lineStart, lineEnd := m.currentLine(m.pos)
	line := m.value[lineStart:lineEnd]

	// A new line resets the visible start: display from the beginning.
	// Predictable, and no stale state can be carried across lines.
	if lineStart != m.visLine {
		m.visLine = lineStart
		m.visStart = 0
	}
	// The value is mutable: inserts/deletes can shrink the current line, so
	// a previously valid visStart may now point past its end. Clamp it; the
	// scroll logic below then pulls the view back to the caret.
	if m.visStart > len(line) {
		m.visStart = len(line)
	}

	p := probeLine(line, m.pos-lineStart, m.visStart, m.width)
	// Inserts/deletes can also shift grapheme cluster boundaries within the
	// line (e.g. inserting a character before "a" + combining acute), so a
	// previously valid visStart may no longer be a cluster boundary. The pass
	// re-anchors it to the containing cluster to keep the invariant
	// "visStart is always a cluster boundary".
	m.visStart = p.anchored
	if p.fits {
		m.visStart = 0
		return m
	}

	switch {
	case p.caretCell < p.startCell:
		// Caret left of the window: show the cluster containing the caret
		// at the left edge. Anchor at the cluster start so visStart stays a
		// cluster boundary even when the caret sits inside a cluster (e.g.
		// between an emoji and its variation selector).
		m.visStart = p.clusterAt
	case p.caretCell+p.need > p.startCell+m.width:
		// Scroll so the cluster at the caret is fully visible: the visible
		// start must be a cluster boundary with
		// startCell >= caretCell + need - width. Rounding that target up
		// to a cluster boundary (firstRuneStartAtLeast) yields rel <=
		// width-need, so the cluster is never clipped by the right edge —
		// and for 1-cell clusters the caret can sit at rel = width-1
		// instead of being pushed further left than necessary.
		start, startCells := firstRuneStartAtLeast(line, p.caretCell+p.need-m.width)
		m.visStart = start
		// Physical limit: when the viewport cannot fit the cluster at the
		// caret (need > width), keep at least the caret block visible. The
		// walk that found start counted the cells before it on the way.
		if startCells > p.caretCell {
			m.visStart = p.clusterAt
		}
	}
	return m
}

// lineProbe is what one pass over a line's clusters tells ensureCaretVisible.
type lineProbe struct {
	fits      bool // the line AND the caret block draw within the field's width
	anchored  int  // vis, moved to the start of the cluster it falls inside
	startCell int  // cells drawn before anchored
	caretCell int  // cells drawn before caret
	need      int  // cells the caret block needs: its cluster's width, never under 1
	clusterAt int  // where that cluster starts (caret itself at end-of-line)
}

// probeLine walks line's clusters once and answers every prefix question the
// caller has about two positions in it.
//
// caret and vis are rune indices into line, each in [0, len(line)]. A position
// AT len(line) belongs to no cluster and is reported as end-of-line — which is
// what a caret after the last character and a visible start clamped to the end
// both are, and why need degrades to 1 there: no cluster has to fit, but the
// caret block still needs a cell.
//
// The pass stops as soon as no answer can still change: the line is known not to
// fit and both positions have been passed. "fits" is only ever asked as a
// yes/no, so the exact width of a long line is nobody's business — a caret near
// the left edge of a 4000-cell line costs the caret's neighborhood, not the
// line.
func probeLine(line []rune, caret, vis, width int) lineProbe {
	p := lineProbe{fits: true, anchored: vis, clusterAt: caret, need: 1}
	cells := 0
	seenCursor, seenVis := false, false
	walkLineClusters(line, func(start, end, w int) bool {
		if !seenVis && vis >= start && vis < end {
			p.anchored = start
			p.startCell = cells
			seenVis = true
		}
		if !seenCursor && caret >= start && caret < end {
			p.clusterAt = start
			// Never under the caret's own cell: a zero-width cluster (a
			// pasted U+200B) still leaves the block a cell.
			p.need = max(w, 1)
			seenCursor = true
			// The caret can sit INSIDE a cluster — between an emoji and its
			// variation selector, or after the "e" of an "e" + combining acute.
			// The cells before it are then the cells before the cluster plus
			// whatever the part of the cluster left of the caret draws on its
			// own, which is what runesWidth(line[:caret]) has always reported
			// and what positions the caret block. start is a cluster boundary,
			// so segmenting from it again gives the same clusters: the two
			// measures add.
			p.caretCell = cells + runesWidth(line[start:caret])
		}
		cells += w
		if cells > width {
			p.fits = false
		}
		return !(seenCursor && seenVis && !p.fits)
	})
	// A position no cluster contained sits at the end of the line, so the cells
	// before it are the cells of the whole line. That is exact even though the
	// pass can stop early: it stops only once BOTH positions have been seen, so
	// neither branch below can read a partial count.
	if !seenVis {
		p.anchored = len(line)
		p.startCell = cells
	}
	if !seenCursor {
		p.clusterAt = caret
		p.caretCell = cells
	}
	// The caret block needs a cell of its own, so a line that fills the field
	// does not fit (lineProbe.fits).
	if p.caretCell+p.need > width {
		p.fits = false
	}
	return p
}

// firstRuneStartAtLeast returns the index of the first grapheme cluster whose
// start cell is >= target, rounding up to a cluster boundary so a wide
// character (e.g. an emoji) is never split at the left edge of the viewport,
// together with the cells drawn before that index — the walk has counted them
// on the way, and the caller would otherwise walk the line again to ask.
// Returns (0, 0) for target <= 0, and (len(line), the line's width) when target
// is past the end of the line.
func firstRuneStartAtLeast(line []rune, target int) (idx, cells int) {
	if target <= 0 {
		return 0, 0
	}
	idx = len(line)
	walkLineClusters(line, func(start, _, width int) bool {
		if cells >= target {
			idx = start
			return false
		}
		cells += width
		return true
	})
	return idx, cells
}

// View implements Model.
func (m InputField) View() string {
	// Clamp pos to valid range as a safety measure.
	if m.pos < 0 {
		m.pos = 0
	} else if m.pos > len(m.value) {
		m.pos = len(m.value)
	}

	if len(m.value) == 0 && m.Placeholder != "" {
		return m.placeholderView()
	}

	styles := m.activeStyle()
	styleText := styles.Text.Inline(true).Render

	visible := m.buildVisibleText()

	var v string
	v += styleText(string(visible))

	if !m.active {
		return m.promptRender() + v
	}

	// The live box pads to fill the input width.
	// Width comes from the same source as the truncation/caret math
	// (runesWidth), so padding never disagrees with the rendered text.
	valWidth := runesWidth(visible)
	if m.width <= 0 || valWidth >= m.width {
		return m.promptRender() + v
	}
	padding := m.width - valWidth
	if padding < 0 {
		padding = 0
	}
	v += styleText(strings.Repeat(" ", padding))

	return m.promptRender() + v
}

// promptRender renders the prompt string.
func (m InputField) promptRender() string {
	styles := m.activeStyle()
	return styles.Prompt.Inline(true).Render(m.Prompt)
}

// buildVisibleText returns the visible portion of the current line as runes,
// starting at the visible start (visStart) and extending up to the field
// width. Grapheme clusters are never split: a cluster that would exceed the
// width is excluded entirely.
func (m InputField) buildVisibleText() []rune {
	if len(m.value) == 0 {
		return nil
	}
	lineStart, lineEnd := m.currentLine(m.pos)
	line := m.value[lineStart:lineEnd]

	from := min(m.visStart, len(line))
	var vis []rune
	cells := 0
	walkLineClusters(line, func(start, end, width int) bool {
		if end <= from {
			return true // cluster fully before the visible start
		}
		if cells+width > m.width {
			return false // do not split a cluster at the right edge
		}
		if end-start == 1 && line[start] == '\t' {
			// The value keeps the tab; the row carries the cells it draws. A
			// tab written out would stop at the *screen* column — the box's
			// border and prompt are to its left — so the width the walk just
			// computed is spent as spaces instead.
			vis = append(vis, []rune(strings.Repeat(" ", width))...)
		} else {
			vis = append(vis, line[start:end]...)
		}
		cells += width
		return true
	})
	return vis
}

func (m InputField) placeholderView() string {
	styles := m.activeStyle()
	v := " "
	placeholder := m.Placeholder
	// Width from the same source as truncatePlaceholder (runesWidth).
	if m.width > 0 && runesWidth([]rune(placeholder)) > m.width-1 {
		placeholder = truncatePlaceholder(placeholder, m.width-1)
	}
	v += styles.Placeholder.Inline(true).Render(placeholder)
	if !m.active {
		return m.promptRender() + v
	}
	// v contains styled (ANSI) text; measure the plain pieces instead:
	// the leading space plus the (already truncated) placeholder.
	valWidth := 1 + runesWidth([]rune(placeholder))
	if m.width <= 0 || valWidth >= m.width {
		return m.promptRender() + v
	}
	v += strings.Repeat(" ", m.width-valWidth)
	return m.promptRender() + v
}

func (m InputField) activeStyle() inputFieldStyle {
	if m.active {
		return m.styleFocused
	}
	return m.styleBlurred
}

// WithActive says whether this box is the live one, for painting. See the field.
func (m InputField) WithActive(active bool) InputField {
	m.active = active
	return m
}

// IsActive reports the painting state WithActive set.
func (m InputField) IsActive() bool { return m.active }

func (m InputField) Value() string { return string(m.value) }

// CaretPos returns the caret position (in runes) within the current value.
func (m InputField) CaretPos() int { return m.pos }

// CaretCell returns the caret's cell offset within the currently displayed
// line after horizontal scrolling (0 = leftmost visible cell of the line).
// The input field renders only the current line, so the screen y of the
// caret never depends on the value's line index. The cell offset is where
// the caret block should be rendered — i.e. the first cell of the character
// under the caret (or the cell after the last character at end-of-line).
func (m InputField) CaretCell() int {
	if len(m.value) == 0 {
		return 0
	}
	lineStart, lineEnd := m.currentLine(m.pos)
	line := m.value[lineStart:lineEnd]
	relPos := m.pos - lineStart // caret position within the line
	start := min(m.visStart, len(line))
	cell := runesWidth(line[:relPos]) - runesWidth(line[:start])
	if cell < 0 {
		cell = 0
	}
	return cell
}

// currentLine returns the start and end indices (exclusive) of the line
// containing the given position. An empty line (just \n) has start == end.
func (m InputField) currentLine(pos int) (start, end int) {
	if len(m.value) == 0 {
		return 0, 0
	}
	// Clamp pos to valid range.
	if pos < 0 {
		pos = 0
	} else if pos > len(m.value) {
		pos = len(m.value)
	}
	// Scan backwards to find line start.
	start = pos
	for start > 0 && m.value[start-1] != '\n' {
		start--
	}
	// Scan forwards to find line end.
	end = pos
	for end < len(m.value) && m.value[end] != '\n' {
		end++
	}
	return start, end
}

// LineCount returns the number of lines in the value.
func (m InputField) LineCount() int {
	if len(m.value) == 0 {
		return 1 // one empty line
	}
	count := 1
	for _, r := range m.value {
		if r == '\n' {
			count++
		}
	}
	return count
}

// lineStart returns the start index of the line containing pos.
func (m InputField) lineStart(pos int) int {
	s, _ := m.currentLine(pos)
	return s
}

// lineEnd returns the end index (exclusive) of the line containing pos.
func (m InputField) lineEnd(pos int) int {
	_, e := m.currentLine(pos)
	return e
}

// ensureGoalColumn sets goalCol from the current caret column if not set.
func (m InputField) ensureGoalColumn() InputField {
	if m.goalCol >= 0 {
		return m
	}
	ls := m.lineStart(m.pos)
	m.goalCol = runesWidth(m.value[ls:m.pos])
	return m
}

// moveLeft moves the caret one position left.
// Stops at the start of a line (no wrapping to previous line).
func (m InputField) moveLeft() InputField {
	if m.pos <= 0 {
		return m
	}
	if m.pos <= m.lineStart(m.pos) {
		return m // at start of line, don't wrap
	}
	m.pos--
	m.goalCol = -1
	return m
}

// moveRight moves the caret one position right.
// Stops at the end of a line (no wrapping to next line).
func (m InputField) moveRight() InputField {
	if m.pos >= len(m.value) {
		return m
	}
	if m.pos >= m.lineEnd(m.pos) {
		return m // at end of line, don't wrap
	}
	m.pos++
	m.goalCol = -1
	return m
}

// moveLineUp moves the caret up one line, maintaining the column position.
// Returns false if already on the first line.
func (m InputField) moveLineUp() (InputField, bool) {
	ls := m.lineStart(m.pos)
	if ls == 0 {
		return m, false
	}
	m = m.ensureGoalColumn()
	prevEnd := ls - 1 // position of the \n at end of previous line
	prevStart := m.lineStart(prevEnd)
	prevLen := runesWidth(m.value[prevStart:prevEnd])
	target := min(m.goalCol, prevLen)
	m.pos = prevStart + runeIndexAtWidth(m.value[prevStart:prevEnd], target)
	return m, true
}

// moveLineDown moves the caret down one line, maintaining the column position.
// Returns false if already on the last line.
func (m InputField) moveLineDown() (InputField, bool) {
	le := m.lineEnd(m.pos)
	if le >= len(m.value) {
		return m, false
	}
	m = m.ensureGoalColumn()
	nextStart := le + 1
	nextEnd := m.lineEnd(nextStart)
	nextLen := runesWidth(m.value[nextStart:nextEnd])
	target := min(m.goalCol, nextLen)
	m.pos = nextStart + runeIndexAtWidth(m.value[nextStart:nextEnd], target)
	return m, true
}

// deleteBackward deletes the character before the caret (backspace).
// At the start of a line, it joins with the previous line by removing the \n.
func (m InputField) deleteBackward() InputField {
	if m.pos <= 0 {
		return m
	}
	if m.value[m.pos-1] == '\n' {
		ls := m.lineStart(m.pos)
		m.value = slices.Delete(m.value, m.pos-1, m.pos) // delete the \n
		// The following line shifts left by one rune, so the caret (which
		// stays at the start of the joined line) moves back one position.
		// Without this, pos could end up past the end of the value when the
		// joined line is empty.
		m.pos = ls - 1
	} else {
		m.value = slices.Delete(m.value, m.pos-1, m.pos)
		m.pos--
	}
	m.goalCol = -1
	return m
}

// deleteForward deletes the character at the caret (delete key).
// At the end of a line, it joins with the next line by removing the \n.
func (m InputField) deleteForward() InputField {
	if m.pos >= len(m.value) {
		return m
	}
	m.value = slices.Delete(m.value, m.pos, m.pos+1)
	m.goalCol = -1
	return m
}

func (m InputField) CaretEnd() InputField {
	m.pos = len(m.value)
	m.goalCol = -1
	return m.ensureCaretVisible()
}

// WithValue replaces the whole value and puts the caret at the end. A
// single-line field strips any line break the value carries, the same rule
// handlePaste applies, so a caller cannot leave such a field holding a
// character it cannot represent.
func (m InputField) WithValue(s string) InputField {
	m.value = []rune(s)
	if !m.multiline {
		m.value = stripLineBreaks(m.value)
	}
	m.pos = len(m.value)
	m.goalCol = -1
	// Explicitly invalidate the visible start: the new value's lineStart can
	// coincidentally equal the old visLine (e.g. both single-line values
	// start at 0), which the line-change detection alone cannot distinguish.
	m.visLine = -1
	m.visStart = 0
	return m.ensureCaretVisible()
}

// WithBlockValue replaces the value with a block of text that arrived whole —
// an external editor's buffer — caret at the end. Routing it through the field
// rather than letting the caller run blockText itself keeps the block rule in
// one place and makes the field's line capacity hold for the editor exactly as
// it does for a paste: this and handlePaste are the two doors a block enters by.
func (m InputField) WithBlockValue(s string) InputField {
	return m.WithValue(string(blockText(s)))
}

// WithCaretPos sets the caret position to pos (in runes) within the value.
// Clamps to valid range [0, len(value)].
func (m InputField) WithCaretPos(pos int) InputField {
	if pos < 0 {
		pos = 0
	}
	if pos > len(m.value) {
		pos = len(m.value)
	}
	m.pos = pos
	m.goalCol = -1
	return m.ensureCaretVisible()
}

func (m InputField) WithWidth(w int) InputField {
	m.width = max(0, w)
	return m.ensureCaretVisible()
}

func (m InputField) WithStyles(focused, blurred inputFieldStyle) InputField {
	m.styleFocused = focused
	m.styleBlurred = blurred
	return m
}

// ============================================================================
// Helpers
// ============================================================================

// walkLineClusters calls fn for each grapheme cluster of line, in order, with
// the cluster's rune range within line and its width in cells. fn returns
// false to stop the walk, and every caller does: the questions the input chain
// asks — how wide is this line, how wide is the part before the caret, which
// cluster is the caret in, which cluster starts at or past this cell, which
// clusters fit the viewport — are all answered partway through one line.
//
// A tab is reported at the cells it draws, not the zero the width table prices
// it at: its width is the distance to the next TabWidth stop from the column the
// walk has reached, which is the only place that column is known. Every caller
// measures a prefix of one line from its start (or a suffix of a walk that began
// there), so one rule — the tab's cells depend on the columns before it, and the
// walk is in column order — keeps the sum, the caret and the painted row in
// agreement. The character itself stays in the value; only its width is spent
// here (see blockText).
//
// Segmentation and widths come from cellwidth.go's one table (cellwidth.Walk), so the
// caret, the cutters and the renderer cannot disagree about where a cluster
// starts or how wide it is. The line is encoded to a string once per walk,
// because the table segments strings and the field holds runes: one allocation
// the size of the line, where materializing a []clusterInfo was ~120 B per
// cluster and made a keystroke at the end of a long line cost megabytes
// (docs/internal/virtual-rendering-performance.md).
//
// cluster_structural_test.go holds the materializing oracle this is checked
// against, over 20,000 random lines of the clusters width libraries disagree
// about.
func walkLineClusters(line []rune, fn func(start, end, width int) bool) {
	if len(line) == 0 {
		return
	}
	runeStart := 0
	col := 0
	cellwidth.Walk(string(line), func(cluster string, cells int) bool {
		n := utf8.RuneCountInString(cluster)
		if cluster == "\t" {
			cells = text.TabStop(col)
		}
		if !fn(runeStart, runeStart+n, cells) {
			return false
		}
		runeStart += n
		col += cells
		return true
	})
}

func runesWidth(runes []rune) int {
	total := 0
	walkLineClusters(runes, func(_, _, width int) bool {
		total += width
		return true
	})
	return total
}

// runeIndexAtWidth returns the rune index into runes where the accumulated
// cluster width first meets or exceeds targetWidth, stopping at a grapheme
// cluster boundary (a cluster is never split). If targetWidth exceeds the
// total width, returns len(runes).
func runeIndexAtWidth(runes []rune, targetWidth int) int {
	idx := len(runes)
	cells := 0
	walkLineClusters(runes, func(start, _, width int) bool {
		if cells+width > targetWidth {
			idx = start
			return false
		}
		cells += width
		return true
	})
	return idx
}

func isPrintableRune(r rune) bool {
	return !unicode.IsControl(r) && r != 0x7f
}

// truncatePlaceholder cuts a placeholder to maxWidth cells without splitting a
// cluster. It is cellwidth.Take — the one prefix cut in the adapter — under the name
// this call site reads by; the rule and the table live in cellwidth.go.
func truncatePlaceholder(s string, maxWidth int) string {
	return cellwidth.Take(s, maxWidth)
}
