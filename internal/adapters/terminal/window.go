package terminal

// Window is a single display unit: the row that names it and the content
// under it.
//
// Architecture
//
// Window holds fields accessed by WindowBuffer in hot paths (.Visible,
// .Folded, .ID, .HistoryID) and delegates type-specific rendering to
// a WindowRendering interface. This keeps ForEachVisible iteration
// fast (direct field access) while allowing each window type to have
// its own rendering and content management.
//
// Renderers, one file each (see window_renderer.go for the map):
//   - textRenderer:  assistant text (AT) and reasoning (AR) — the wire tag for
//     both is Ax, split by the item's "type" — sys msg (SN), sys err (SE)
//   - userRenderer:  user messages with optional media attachments (UT)
//   - toolRenderer:  tool calls and results (AF, Af, UF)
//
// Related files:
//   - window_renderer.go — the renderer map, and the one helper two of them share
//   - window_buffer.go   — WindowBuffer, line tracking, virtual rendering
//   - wrap.go            — text.WrapContent, text.WrapVisualLines, appendDeltaToVisualLines

import (
	"strings"
	"time"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/wire"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

// ToolInfo holds the identifying details of a tool call window.
type ToolInfo struct {
	ID    string
	Name  string
	Input string
}

// frameValue is what one content frame contributes to a window: the text of a
// text item, or the badge a media item draws. Which of the two it is comes from
// the value itself — the (tag, value string) pair this replaces could not say
// that, and had to explain it in a comment at both ends of the pipe instead.
type frameValue struct {
	text  string
	badge *mediaBadge
}

// frameText is the value a text item contributes.
func frameText(s string) frameValue { return frameValue{text: s} }

// frameBadge is the value a media item contributes: the badge its content item
// draws, settings and all.
func frameBadge(badge mediaBadge) frameValue { return frameValue{badge: &badge} }

// WindowRendering handles type-specific rendering and content management.
// Each Window has one renderer; implementations are not shared across windows.
type WindowRendering interface {
	// Tag returns the frame tag for cursor navigation.
	Tag() string

	// ToolInfo returns tool call details, or nil if not a tool window.
	ToolInfo() *ToolInfo

	// AppendFromFrame adds one frame's content to the window.
	AppendFromFrame(value frameValue)

	// BuildInner returns the styled inner content lines and line count.
	// width is the full window width (content wraps at the full width —
	// windows have no side borders or padding).
	// The folded parameter is legacy (folded windows now render via
	// BuildFolded); it is always false.
	//
	// The returned lines are the VISUAL content lines (each element is one
	// terminal row, no '\n' inside) with continuation marks (text.VisualLine
	// Cont): rows of the same original line join without '\n' (terminal
	// soft-wrap), rows starting a new original line are separated by hard
	// '\n' — the soft-wrap breakpoints that the viewport clips against
	// (see docs/internal/virtual-rendering-performance.md). lineCount is
	// the window's unfolded height (len(lines) + 1): the content rows plus
	// the window's own line above them.
	BuildInner(width int, folded bool, styles *Styles) (lines []text.VisualLine, lineCount int)

	// BuildFolded returns the single-line folded representation of
	// the window (label + content summary, truncated to fit width), WITHOUT
	// the leading fold marker — Window.Render composes row 0 (marker +
	// this) — and its display width, so the row that composes it carries a
	// cell count no frame has to measure (wrap.go → text.VisualLine.Cells).
	// Text windows — a notice or an error as well as the assistant's own text,
	// they share textRenderer — summarize the escaped HEAD + "…" + TAIL of the
	// content (see foldedSummary / headAndTailParts). A tool window summarizes
	// its input — the argument block's first line, or a shell command flattened
	// to one line — and the arguments of a tool call still streaming arrive as
	// that line's TAIL with a leading "…" (see tailParts). Truncation markers
	// are rendered dim.
	BuildFolded(width int, styles *Styles) (inner string, cells int)

	// Invalidate clears any cached rendering state.
	Invalidate()
}

// renderCache is a window's render cache: the rows it last rendered (row 0,
// the line that names it, then the content), the display widths measured for
// them, the joined string the viewport consumes, and the row variants derived
// on request (the cursor register, the pinned row's annotation).
// This is separate from any internal cache inside the renderer
// (e.g. textRenderer.wrappedLines for streaming optimization); this one is
// keyed on the window's own display inputs — width, fold state, blocked state
// and the message time row 0 prints.
//
// rendered is inner: row 0 is the whole of a window's chrome (marker, label,
// timestamp) and every state of it is built here, so nothing is prefixed to
// the cached output later and the two fold states differ only in what row 0
// says. See renderCursor / cursorLine0.
//
// The cursor highlight covers row 0 and nothing else, so a cursor render is
// the cached rows with that one row swapped for its highlighted form
// (line0Cursor).
//
// lines is the window's content as a VISUAL line array (one element per
// terminal row, no '\n' inside; text.VisualLine.Cont marks rows that continue
// the same original line — soft-wrap — while rows starting a new original
// line are separated by hard '\n'). It is the structure the viewport clips
// against for soft-wrap fragment output (docs/internal/virtual-rendering-performance.md);
// joined is its '\n'-joined projection, for the line-based output path.
//
// Display widths are NOT cached here: the only width a frame needs is the one
// it pads a soft-wrapped row with, and renderVirtual measures that row where it
// pads it.
type renderCache struct {
	valid     bool
	width     int
	folded    bool
	blocked   bool              // cached blocked state (different → cache miss)
	createdAt time.Time         // cached Window.CreatedAt (row 0 prints it)
	lines     []text.VisualLine // visual rows, line 0 = the window's own line (marker included)
	lineCount int

	// joined is `lines` as one string: the form Render returns, and the one
	// renderCursor swaps row 0 in. Built on first request, not by buildLines
	// — the viewport path slices `lines` and never reads the string, so
	// joining there would allocate the window's whole rendered text on every
	// frame to throw it away (for a long unfolded window that is the single
	// largest allocation in the frame).
	// joinedDone tells "not built yet" from "built and empty".
	joined     string
	joinedDone bool

	// line0Cursor is row 0 rendered in the cursor's register — see
	// cursorLine0 for what the register covers. ScreenCursor rendering swaps
	// row 0 for it; the row is the same width as the cached one, so the rest
	// of the window (and all width accounting) is reused as-is.
	//
	// Built on first request, not by Render: the folded variant costs a
	// second BuildFolded, which for a text window is a pass over the whole
	// content to derive its head + "…" + tail — the frame that contains one is
	// what BenchmarkFoldedTextStreamingDelta prices, and docs/internal/
	// virtual-rendering-performance.md quotes it. Render runs for every window
	// on every content change, and exactly one window at a time is under the
	// cursor.
	// line0CursorDone tells "not built yet" from "built and empty".
	line0Cursor     string
	line0CursorDone bool

	// pinnedRow is row 0 with the pinned annotation — "<n> lines hidden",
	// the count of THIS window's lines hidden above the viewport. It is the
	// one part of the row that depends on where the viewport is, so it
	// cannot live in `lines[0]` (keyed on content, width, theme and the
	// message time) and is memoized here instead, the way line0Cursor is
	// memoized on the register: pinnedDone tells "not built yet" from
	// "built", and pinnedAbove/pinnedCursor are the inputs it was built for.
	// Render clears it with the rest of the cache, so a rebuilt row is never
	// annotated with a stale count.
	//
	// The pin is drawn for one window at a time, and the count changes only
	// when the viewport crosses one of that window's rows — so a frame that
	// does not move the viewport (streaming, a status flip, a keystroke
	// elsewhere) re-reads this and pays nothing: see Window.pinnedLine0.
	pinnedRow    string
	pinnedCells  int
	pinnedAbove  int
	pinnedCursor bool
	pinnedDone   bool

	// frameStyles is what the cursor row is composed from: the styles the
	// window was rendered with — already dimmed when an overlay is up, so
	// the highlighted row dims with everything else. The styles are stored
	// as they were and the Selected() register is derived on first request,
	// in cursorLine0, so that Render does not pay for a window that is not
	// under the cursor.
	frameStyles *Styles
}

// Window represents a single display window.
//
// Hot-path fields (.Visible, .Folded, .ID, .HistoryID) are struct fields
// for direct access by WindowBuffer. Type-specific behavior is delegated
// to the renderer.
type Window struct {
	ID        string
	HistoryID uint64
	Visible   bool
	Folded    bool
	styles    *Styles

	// CreatedAt is the time this window's message carries: the protocol's
	// block time — the "time" field of the frame that created the window
	// (the AX that opens a block, the AF start of a tool call, the UX echo).
	// The adapter never reads its own clock for it: a window's time is the
	// block's time or it is unknown. Zero means unknown → no timestamp is
	// rendered, which is what a window created by a frame that carries no time
	// (an older session file, a system notice) gets, and what a Window built
	// outside the adapter (tests) gets unless it sets one.
	//
	// Set once, by the frame that opened the window, and never changed
	// afterwards (WindowBuffer.SetCreatedAt ignores a window that already has
	// one): a block's closing frame carries the same time, while a tool result
	// carries the later time the tool ended, which belongs to the result part,
	// not to the call's row.
	CreatedAt time.Time

	renderer WindowRendering

	// cache holds this window's rendered rows: row 0 (the one that names
	// it), the visual content lines, and the row variants that are derived
	// on request (the cursor register, the pinned row's annotation).
	cache renderCache
}

// NewWindow creates a window with the appropriate renderer for the given tag.
// Its CreatedAt stays zero until a frame timestamps it with the protocol's message time
// (applyWireTime): the adapter has no clock of its own to offer.
func NewWindow(id string, tag string, styles *Styles) *Window {
	w := &Window{
		ID:     id,
		styles: styles,
	}
	w.setRenderer(tag)
	return w
}

// setRenderer sets the renderer based on the frame tag.
func (w *Window) setRenderer(tag string) {
	switch tag {
	case tagUserText:
		w.renderer = &userRenderer{}
	case wire.TagAssistantF:
		w.renderer = &toolRenderer{}
	default:
		w.renderer = &textRenderer{tag: tag}
	}
}

// ToolInfo returns tool call details, or nil if not a tool window.
func (w *Window) ToolInfo() *ToolInfo {
	if w.renderer == nil {
		return nil
	}
	return w.renderer.ToolInfo()
}

// Tag returns the frame tag for cursor navigation.
func (w *Window) Tag() string {
	if w.renderer == nil {
		return ""
	}
	return w.renderer.Tag()
}

// AppendFromFrame processes one incoming frame.
func (w *Window) AppendFromFrame(value frameValue) {
	if w.renderer == nil {
		return
	}
	w.renderer.AppendFromFrame(value)
	w.cache.valid = false
}

// AppendContent adds content from a non-frame source (e.g. directly from output.go).
// Used for system messages (SE, SN) that don't go through frame dispatch.
func (w *Window) AppendContent(content string) {
	if w.renderer == nil {
		return
	}
	w.renderer.AppendFromFrame(frameText(content))
	w.cache.valid = false
}

// EnsureVisibleContent marks the window visible if it has non-whitespace content.
func (w *Window) EnsureVisibleContent(content string) {
	if !w.Visible && hasVisibleContent(content) {
		w.Visible = true
	}
}

// Invalidate marks the cache as stale.
func (w *Window) Invalidate() {
	w.cache.valid = false
	if w.renderer != nil {
		w.renderer.Invalidate()
	}
}

// SetRendererForTool switches the renderer to toolRenderer (for AF/UF frames).
func (w *Window) SetRendererForTool(name string, display ToolCallDisplay) {
	tr := &toolRenderer{status: ToolStatusPending}
	tr.setName(name)
	tr.setDisplay(display)
	w.renderer = tr
	w.cache.valid = false
}

// HandleToolInput updates the tool call data on an existing tool window
// or creates a tool renderer if none exists. display carries the block and
// the annotation together, so an update replaces both.
func (w *Window) HandleToolInput(name string, display ToolCallDisplay, historyID uint64) {
	if w.renderer == nil || w.renderer.Tag() != wire.TagAssistantF {
		w.renderer = &toolRenderer{}
	}
	if tr, ok := w.renderer.(*toolRenderer); ok {
		if name != "" && display.Block == "" {
			tr.setName(name)
			if tr.display.Block == "" {
				tr.setDisplay(display)
			}
		} else {
			if name != "" {
				tr.setName(name)
			} else if tr.name == "" {
				// AF frame arrived with empty name. Give the row a name token
				// so it does not read as a bare "TOOL CALL" line.
				tr.setName("_")
			}
			tr.setDisplay(display)
			tr.deltaBuffer = ""
		}
		if tr.status == ToolStatusNone {
			tr.status = ToolStatusPending
		}
	}
	if historyID > w.HistoryID {
		w.HistoryID = historyID
	}
	w.cache.valid = false
}

// HandleToolOutput sets the output and status on a tool window.
func (w *Window) HandleToolOutput(output []toolOutputRow, isError bool, historyID uint64) {
	if tr, ok := w.renderer.(*toolRenderer); ok {
		tr.setOutput(output)
		if isError {
			tr.status = ToolStatusError
		} else {
			tr.status = ToolStatusSuccess
		}
	}
	if historyID > w.HistoryID {
		w.HistoryID = historyID
	}
	w.cache.valid = false
}

// SetHistoryID sets the history ID if the given value is larger.
func (w *Window) SetHistoryID(hid uint64) {
	if hid > w.HistoryID {
		w.HistoryID = hid
	}
}

// RawContent returns the accumulated text content for testing.
func (w *Window) RawContent() string {
	if w.renderer == nil {
		return ""
	}
	switch r := w.renderer.(type) {
	case *textRenderer:
		return r.rawContent()
	case *userRenderer:
		return strings.Join(r.textParts, "\n")
	case *toolRenderer:
		return r.display.full()
	}
	return ""
}

// BodyEmpty reports whether the window's body carries no content yet — true
// for the content window an AX start frame opens, before its first fragment
// (or, with --no-delta, its completion frame) arrives.
func (w *Window) BodyEmpty() bool {
	if tr, ok := w.renderer.(*textRenderer); ok {
		return tr.contentLen == 0
	}
	return w.RawContent() == ""
}

// ToggleMarkdownMode toggles markdown rendering for plain-text
// windows (assistant text AT / reasoning AR). Returns false for windows
// that never render markdown (user prompts, tools, system messages).
func (w *Window) ToggleMarkdownMode() bool {
	tr, ok := w.renderer.(*textRenderer)
	if !ok || !tr.plainContent() {
		return false
	}
	tr.ToggleMarkdownMode()
	w.cache.valid = false
	return true
}

// MarkdownMode reports whether the window renders markdown.
func (w *Window) MarkdownMode() bool {
	tr, ok := w.renderer.(*textRenderer)
	if !ok || !tr.plainContent() {
		return false
	}
	return tr.mdMode
}

// SetMarkdownDefault sets the initial markdown rendering state for
// plain-text windows (assistant text AT / reasoning AR). No-op for other
// window types. Existing state is overwritten (used at window creation).
func (w *Window) SetMarkdownDefault(on bool) {
	tr, ok := w.renderer.(*textRenderer)
	if !ok || !tr.plainContent() {
		return
	}
	tr.mdMode = on
	w.cache.valid = false
}

// Render returns the window, using cache if valid.
// When blocked is true, the content is rendered with dimmed colors.
//
// Two visual states, one shape: both are a single "window line" that starts
// with the fold marker and the label column, and what follows the label is
// what tells them apart.
//   - Folded: marker "+", label, content summary, and — when the label leaves
//     room for it — the timestamp right-aligned; one line, no content.
//   - Unfolded: marker "-", label, the timestamp right-aligned — then the
//     content, one row per wrapped line. No rule above or below: a window is
//     opened by this line and closed by the next window's own (the prompt box
//     closes the last one).
//
// The cursor highlight covers row 0's text — the label and, when shown, the
// timestamp — and leaves its glyphs, a tool window's name and, when the window
// is folded, its summary alone — Window.cursorLine0 owns the list. The
// markers are layout constants, not theme values (constants.go).
//
// The rows and their join are separate work, and not every caller wants
// both — so they are separate calls: buildLines fills the rows, joined
// projects them into the one string this returns. A window with no renderer
// draws nothing; the guard has to be here rather than in buildLines because
// renderCursor dereferences frameStyles and renderer, which only a render
// fills.
func (w *Window) Render(width int, isWindowCursor bool, styles *Styles, blocked bool) string {
	if w.renderer == nil {
		return ""
	}
	w.buildLines(width, styles, blocked)
	if isWindowCursor {
		return w.renderCursor()
	}
	return w.joined()
}

// buildLines fills cache.lines — and the row count — for (width, styles,
// blocked), or returns at once when the cache already holds them. It is
// Render minus the join, and it is what the callers that want rows call:
// WindowBuffer.windowFragment clips cache.lines to the viewport and
// WindowBuffer.ensureLineHeights reads only LineCount. Neither ever looks at
// the joined string, and for a long unfolded window that string is the
// frame's largest single allocation.
//
// It carries its own no-renderer guard because it is called directly, where
// Render's cannot cover it.
func (w *Window) buildLines(width int, styles *Styles, blocked bool) {
	if w.renderer == nil {
		return
	}

	// Validate cache. createdAt is part of the key: row 0 prints it, and a
	// window whose message time is set after its first render (tests set a time
	// on a window they did not build through the adapter) must not keep a stale
	// header. Equal rather than == — time.Time carries a monotonic
	// reading and a location pointer, and only the instant matters here.
	if w.cache.valid && w.cache.width == width && w.cache.folded == w.Folded &&
		w.cache.blocked == blocked && w.cache.createdAt.Equal(w.CreatedAt) {
		return
	}

	// Invalidate renderer cache when blocked state changes, so BuildInner
	// does a full re-styled render with the new (dimmed or normal) styles.
	if w.cache.valid && w.cache.blocked != blocked && w.renderer != nil {
		w.renderer.Invalidate()
	}

	// Use dimmed styles when blocked (Dimmed() maps every color the window
	// line draws with — including the prompt and error colors — to the dim
	// color, so the line dims with the rest of the chrome).
	if blocked {
		styles = styles.Dimmed()
	}

	// Every memo derived from the rows is cleared with them: the rows are
	// about to be replaced, so a row swap, a pin annotation or a join built
	// from the old ones would be stale. Clearing joined (not just its flag)
	// also hands the old string to the collector.
	w.cache.line0Cursor = ""
	w.cache.line0CursorDone = false
	w.cache.pinnedRow = ""
	w.cache.pinnedDone = false
	w.cache.joined = ""
	w.cache.joinedDone = false
	w.cache.frameStyles = styles
	if w.Folded {
		// Folded: one line — marker + label + content summary, and the
		// timestamp right-aligned when the label leaves room for it. The
		// marker is part of the row (not prefixed later by the viewport
		// layer): both states' first rows are built here, so the cursor
		// render has exactly one row to swap and every width is accounted
		// for in one place.
		//
		// BuildFolded does no wrapping. For a tool window it reads only
		// the input (never the output), so its cost does not depend on the
		// output. For a text window the summary is head + "…" + tail of the
		// whole content, so deriving it costs a pass over that content:
		// O(content) in time, O(cut) in memory, because the cutters walk
		// clusters rather than build a list of them (cellwidth.go). They used to
		// build it, twice per frame, at ~430 B per byte of message —
		// BenchmarkFoldedTextStreamingDelta is the benchmark that prices it.
		row, rowCells := w.buildFoldedHeader(width, styles)
		// Row 0 carries no padding, and nothing here has to work out that it
		// carries none: it is never followed by a continuation
		// (TestWindowRow0IsNeverSoftWrapped), so no frame pads it. Measuring it
		// anyway, to fill a field nothing reads, cost a Strip of a styled row per
		// window per rebuild — some 30μs across the 50 windows
		// BenchmarkWindowBufferResize rebuilds.
		w.cache.lines = []text.VisualLine{{
			Text:  row,
			Cells: int32(rowCells), //nolint:gosec // G115: bounded by width
		}}
		w.cache.lineCount = 1
	} else {
		// Unfolded: the window's own line — marker + label, the timestamp
		// on the right — then the content. There is no rule and no closing
		// line: a window is opened by its marker row, and the next window
		// opens with its own. BuildInner returns the visual content lines
		// (soft-wrap breakpoints); the whole window is one flat visual line
		// array, which joined() projects into the string Render returns.
		contentLines, _ := w.renderer.BuildInner(width, false, styles)
		lines := make([]text.VisualLine, 0, len(contentLines)+1)
		// The header is row 0 and carries no padding, for the reason the folded
		// branch gives.
		header, headerCells := w.buildUnfoldedHeader(width, styles, "")
		lines = append(lines, text.VisualLine{Text: header, Cells: int32(headerCells)}) //nolint:gosec // G115: bounded by width
		lines = append(lines, contentLines...)
		w.cache.lines = lines
		w.cache.lineCount = len(lines)
	}

	w.cache.width = width
	w.cache.folded = w.Folded
	w.cache.blocked = blocked
	w.cache.createdAt = w.CreatedAt
	w.cache.valid = true
}

// joined returns cache.lines as one string, building it on first use: the
// rows draw in sequence, a continuation row following its predecessor with
// no separator and every other row starting after a '\n' (joinVisualLines).
//
// It cannot serve a stale join. buildLines clears joinedDone whenever it
// replaces the rows, the rows are never mutated in place (windowFragment
// REPLACES its first row in a fresh slice precisely because it aliases
// cache.lines), and joined is only reached through Render — after buildLines
// has run, so the cache is valid and the rows are the current ones.
func (w *Window) joined() string {
	if !w.cache.joinedDone {
		w.cache.joined = text.JoinVisualLines(w.cache.lines)
		w.cache.joinedDone = true
	}
	return w.cache.joined
}

// markerChar returns the window's fold marker glyph: "+" while folded
// (there is more), "-" while unfolded (its content follows). Both states
// draw one, at column 0, so the label column never moves when a window
// folds — and the marker is the row's only structural glyph, which is why
// it is ASCII (constants.go).
func (w *Window) markerChar() string {
	if w.Folded {
		return foldArrow
	}
	return unfoldArrow
}

// lineStyle returns the row's resting text style for the given register — see
// lineStyleForTag, which owns the per-type colors.
func (w *Window) lineStyle(styles *Styles) Style {
	return lineStyleForTag(w.Tag(), styles)
}

// chromeStyle returns the style every structural mark on a window's own line is
// drawn in — the fold marker, the tool status indicator, the pinned row's
// " | " bar and its "N lines hidden" count: the dim color in bold. It is fixed
// by the mark, not by the row, so lineStyleForTag's color never reaches column
// 0, and Styles.Selected() touches Label and the underline, never Status, so
// the cursor's register never does either (docs/tui.md → Cursor highlight says
// why). The truncation marker "…" is the other case — a mark inside text, which
// takes neither the weight nor the color around it (renderCut).
func chromeStyle(styles *Styles) Style {
	if styles == nil {
		return NewStyle().Bold(true)
	}
	return styles.Status.Bold(true)
}

// cursorLine0 returns row 0 in the cursor's register — the label and, when it
// is shown, the timestamp recolored, underlined and bold, in both fold states —
// building it on first request and caching it in the render cache. Everything
// else keeps its own style: the marker, the pinned row's bar and its count
// chromeStyle, a folded line's content summary its muted color.
//
// It is not built by Render on purpose: the folded variant costs a
// second BuildFolded, which for a text window is a pass over the whole
// content to derive its head + "…" + tail
// (BenchmarkFoldedTextStreamingDelta prices the frame that contains one),
// while Render runs for every window on every content change and exactly one
// window at a time is under the cursor.
// Memoized, the cost is paid once per cache generation by that one window.
//
// The register comes from Styles.Selected() rather than from a flag pushed
// through the renderers: the label color is part of the styles a renderer
// already paints from, so recoloring it is a styles swap and nothing else.
func (w *Window) cursorLine0() string {
	if w.cache.line0CursorDone {
		return w.cache.line0Cursor
	}
	w.cache.line0CursorDone = true
	// Selected() recolors the label to the accent color and underlines the two
	// name styles; lineStyleForTag adds the line's bold weight, so the row's
	// text — label, timestamp — comes out underlined and bold, highlighted as
	// one unit; an error row keeps its error color and is underlined alone. A
	// tool window's name is content and keeps toolNameStyle, so it is not part
	// of that unit; the marker and the bar take chromeStyle.
	styles := w.cache.frameStyles.Selected()
	if w.Folded {
		// The summary is content and keeps its muted color; the marker takes
		// chromeStyle, so the accent marks the label column and the timestamp
		// — the two fields that name the window — alone.
		w.cache.line0Cursor, _ = w.buildFoldedHeader(w.cache.width, styles)
		return w.cache.line0Cursor
	}
	w.cache.line0Cursor, _ = w.buildUnfoldedHeader(w.cache.width, styles, "")
	return w.cache.line0Cursor
}

// buildFoldedHeader returns a folded window's row 0 and its display width:
// the marker, the renderer's label and content summary, and the timestamp
// right-aligned to the window edge —
//
//   - REASONING     the head of the message…its tail            09/14 16:32:07
//
// The arithmetic is the window "narrowed by the timestamp": when a time is
// known (Window.CreatedAt), BuildFolded is handed the row minus the separating
// cell and the timestamp column, so the label column and the summary are cut
// to what remains and the timestamp is right-aligned in the difference. The
// renderers themselves know nothing about timestamps.
//
// A window line narrower than minTimedRowWidth cannot hold the label column
// and the timestamp together; it degrades to the label column plus the
// truncation marker (tooNarrowRow) — the instruction to widen the terminal.
// A window with no time known keeps its ordinary full-width summary.
func (w *Window) buildFoldedHeader(width int, styles *Styles) (string, int) {
	if width <= 0 {
		return "", 0
	}
	marker := chromeStyle(styles).Render(w.markerChar())
	if width <= foldedPrefixWidth {
		// Not even room for the marker's separating space: the marker alone.
		return cellwidth.Take(marker, width), min(1, width)
	}
	if !w.CreatedAt.IsZero() && width < minTimedRowWidth {
		return w.tooNarrowRow(width, styles)
	}
	innerWidth := width
	showTimestamp := !w.CreatedAt.IsZero()
	if showTimestamp {
		innerWidth = width - timestampGap - timestampWidth
	}
	inner, cells := w.renderer.BuildFolded(innerWidth, styles)
	row := marker + " " + inner
	total := foldedPrefixWidth + cells
	if showTimestamp {
		gap := width - total - timestampWidth
		row += strings.Repeat(" ", gap) + w.lineStyle(styles).Render(w.timestamp())
		total = width
	}
	return row, total
}

// labelColumn returns a window's fixed label column — the label padded to
// FoldedLabelWidth, with a tool window's status indicator inside it — as the
// plain text (for width accounting) and the styled runs (label style on the
// text, chrome on the indicator, padding plain).
func (w *Window) labelColumn(styles *Styles) (plain, styled string) {
	labelStyle := lineStyleForTag(w.Tag(), styles)
	if tr, ok := w.renderer.(*toolRenderer); ok {
		dot, dotStyle := tr.status.statusDot(chromeStyle(styles))
		text := toolLabelWithIndicator(dot)
		padded := padLabel(text)
		var sb strings.Builder
		sb.WriteString(labelStyle.Render(toolHeaderLabel))
		sb.WriteString(text[len(toolHeaderLabel) : len(toolHeaderLabel)+len(toolLabelSep)])
		sb.WriteString(dotStyle.Render(dot))
		sb.WriteString(padded[len(toolHeaderLabel)+len(toolLabelSep)+len(dot):])
		return padded, sb.String()
	}
	label := w.windowLabel()
	padded := padLabel(label)
	styled = labelStyle.Render(label)
	if pad := cellwidth.Width(padded) - cellwidth.Width(label); pad > 0 {
		styled += strings.Repeat(" ", pad)
	}
	return padded, styled
}

// tooNarrowRow returns the degraded window row for a pane narrower than
// minTimedRowWidth when the window has a timestamp to show: its label column
// and, at the right edge, the dim truncation marker — the instruction every
// truncated chrome row gives to make the terminal wider. Neither the timestamp
// nor a summary is drawn.
func (w *Window) tooNarrowRow(width int, styles *Styles) (string, int) {
	if width <= 0 {
		return "", 0
	}
	marker := chromeStyle(styles).Render(w.markerChar())
	if width <= foldedPrefixWidth {
		return cellwidth.Take(marker, width), min(1, width)
	}
	budget := width - foldedPrefixWidth
	labelPlain, labelStyled := w.labelColumn(styles)
	labelCells := cellwidth.Width(labelPlain)
	cut := text.CutMarker
	if styles != nil {
		cut = styles.Status.Render(text.CutMarker)
	}
	if labelCells+1 <= budget {
		gap := budget - labelCells - 1
		return marker + " " + labelStyled + strings.Repeat(" ", gap) + cut, width
	}
	plain := cellwidth.Take(labelPlain, max(0, budget-1)) + text.CutMarker
	styled := plain
	if styles != nil {
		styled = renderCut(plain, true, lineStyleForTag(w.Tag(), styles), styles)
	}
	return marker + " " + styled, foldedPrefixWidth + cellwidth.Width(plain)
}

// pinnedLine0 returns row 0 for the pinned case: the row above, with
// "<linesAbove> lines hidden" added left of the timestamp — how much of THIS
// window is not on screen.
//
// linesAbove is winStart-relative and counts exactly the rows of this window
// that the frame does not draw: the body rows between the window's own line
// (which the pin draws in its place) and the fragment's first row, including
// the row the pin displaced at the top edge. The word is "hidden", not
// "above", because of that last row — it is off screen but not above the
// screen, and it is also why the message's own row is not in the count: it is
// on screen, at row 0.
//
// The count is the window's own, never the transcript's: the pin says whose
// message this is, this says how much of it you cannot see.
//
// Memoized on (linesAbove, register) in the render cache, and cleared by
// Render with the rest of it. The annotation is viewport-dependent, which is
// exactly why it is not part of `lines[0]`: that row is cached across
// scrolls, and a count baked into it would be stale the moment the viewport
// moved. Here the one window under the pin rebuilds its row when the count
// changes (a scroll step that crosses one of its rows) and the frame reuses
// it otherwise (streaming, a keystroke elsewhere), where the cost is one
// comparison — no render, no measure, no allocation.
func (w *Window) pinnedLine0(linesAbove int, isWindowCursor bool) (string, int) {
	if w.cache.pinnedDone && w.cache.pinnedAbove == linesAbove && w.cache.pinnedCursor == isWindowCursor {
		return w.cache.pinnedRow, w.cache.pinnedCells
	}
	styles := w.cache.frameStyles
	if isWindowCursor {
		styles = styles.Selected()
	}
	w.cache.pinnedRow, w.cache.pinnedCells = w.buildUnfoldedHeader(w.cache.width, styles, text.LineCountText(linesAbove))
	w.cache.pinnedAbove = linesAbove
	w.cache.pinnedCursor = isWindowCursor
	w.cache.pinnedDone = true
	return w.cache.pinnedRow, w.cache.pinnedCells
}

// renderCursor renders the cached window with the cursor's highlight. Row 0
// is the whole of it, in both fold states, and the row is the same width
// either way — so no width or line-count accounting changes and the rest of
// the cached output is reused as-is.
//
// The highlighted row is memoized by cursorLine0; the cache is valid only for
// the blocked state it was filled with (Render's cache key includes it), so the
// overlay case needs no flag here.
func (w *Window) renderCursor() string {
	return replaceFirstLine(w.joined(), w.cursorLine0())
}

// replaceFirstLine returns s with its first line replaced by first. Used
// to swap the cursor's highlighted row into a cached window render.
func replaceFirstLine(s, first string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return first + s[i:]
	}
	return first
}

// windowLabel returns the header label for a window type that is not a tool
// window: "REASONING", "ASSISTANT", "USER PROMPT", "SYS NOTICE", "SYS ERROR",
// or "UNKNOWN <tag>". A tool window's label column ("TOOL CALL" with its status
// indicator) is built by labelColumn; its name lives in the body's first line.
func (w *Window) windowLabel() string {
	return labelForTag(w.Tag())
}

// labelForTag returns the header label for every window row that is not a tool
// window — the text and user renderers read it for their folded label, and
// Window.windowLabel reads it for every non-tool row, so the folded and
// unfolded forms cannot disagree. Each label names what the row is, in the
// vocabulary's own nouns (a prompt, an answer, a notice; reasoning; an error),
// with no source prefix and no wire verb: USER PROMPT, REASONING, ASSISTANT,
// TOOL CALL, SYS NOTICE, SYS ERROR. An unrecognized frame tag is named
// "UNKNOWN <tag>": the row still says what it is, and the tag is the two ASCII
// letters the frame carried, so the label fits the fixed column.
func labelForTag(tag string) string {
	switch tag {
	case tagAssistantReasoning:
		return "REASONING"
	case tagAssistantText:
		return "ASSISTANT"
	case tagUserText:
		return "USER PROMPT"
	case TagWindowSN:
		return "SYS NOTICE"
	case TagWindowSE:
		return "SYS ERROR"
	}
	if tag == "" {
		return "UNKNOWN"
	}
	return "UNKNOWN " + tag
}

// buildUnfoldedHeader returns the unfolded window's first row: the marker,
// the label column, and the timestamp right-aligned to the window edge;
// while the row is pinned, the count of the window's own hidden lines sits
// left of the timestamp.
//
//   - REASONING                                   09/14 16:32:07
//
// Every unfolded window row has this same shape — a tool window's name lives
// in its body's first line (toolRenderer.BuildInner), not here. The label
// column comes first, then the timestamp, and the annotation is the last field
// to fit. The timestamp has one form and is never truncated or shortened.
//
// A pane narrower than minTimedRowWidth degrades to the label column plus the
// truncation marker (tooNarrowRow) when a time is known; a window with no time
// known keeps its ordinary label, cut to the pane. The label and the timestamp
// are drawn in styles (lineStyleForTag: bold label color, or the error color
// for SYS ERROR); styles is the resting set unless the cursor is on this
// window, when the caller hands in Styles.Selected() and those fields are
// highlighted (Window.cursorLine0). The marker, the field bar and the
// annotation take chromeStyle in every register; a tool window's status
// indicator takes chromeStyle inside the label column (labelColumn).
//
// annotation is the pinned row's "<n> lines hidden" (see pinnedLine0) or ""
// for every other row; an empty annotation changes nothing. The returned
// count is the row's display width, which the row keeps
// (text.VisualLine.Cells) so a frame never measures a styled row to learn it.
func (w *Window) buildUnfoldedHeader(width int, styles *Styles, annotation string) (string, int) {
	if width <= 0 {
		return "", 0
	}
	marker := chromeStyle(styles).Render(w.markerChar())
	if width <= foldedPrefixWidth {
		return cellwidth.Take(marker, width), min(1, width)
	}
	if !w.CreatedAt.IsZero() && width < minTimedRowWidth {
		return w.tooNarrowRow(width, styles)
	}
	lineStyle := w.lineStyle(styles)
	chrome := chromeStyle(styles)
	budget := width - foldedPrefixWidth // cells left for title + gaps + timestamp

	// The annotation is a separate field from the timestamp, and this UI
	// separates fields on a chrome row with " | " — the status bar
	// (renderStatusSegments) and the help bars do exactly that, and the
	// glyph policy lists that ASCII "|" with them. So the block costs its
	// own cells plus the bar and the two spaces around it: 3, not 1.
	//
	// The bar takes chromeStyle, like the marker and the count beside it, so the
	// label and the timestamp are the only fields that carry a window's color —
	// and the only ones the cursor's register reaches. " | " separates the two
	// fields by its two spaces, not by a color.
	annBlock := ""
	if annotation != "" {
		annBlock = annotation + " | "
	}
	annCells := cellwidth.Width(annBlock)

	if !w.CreatedAt.IsZero() {
		// The annotation is the lowest field: it is drawn only when the full
		// title and the timestamp fit beside it, and otherwise drops out
		// without taking the timestamp with it.
		if annotation != "" {
			fullPlain, fullStyled := w.unfoldedFullTitle(styles)
			if cellwidth.Width(fullPlain)+annCells <= budget-timestampGap-timestampWidth {
				gap := budget - cellwidth.Width(fullPlain) - annCells - timestampWidth
				return marker + " " + fullStyled + strings.Repeat(" ", gap) +
					chrome.Render(annotation) + " " + chrome.Render("|") + " " +
					lineStyle.Render(w.timestamp()), width
			}
		}
		// The label column and the timestamp — the platform every unfolded
		// window row shares; a tool window's name lives in its body now.
		labelPlain, labelStyled := w.labelColumn(styles)
		gap := budget - cellwidth.Width(labelPlain) - timestampWidth
		return marker + " " + labelStyled + strings.Repeat(" ", gap) + lineStyle.Render(w.timestamp()), width
	}
	// No time known: the ordinary label, cut to the pane.
	fullPlain, fullStyled := w.unfoldedFullTitle(styles)
	if cellwidth.Width(fullPlain) > budget {
		fullPlain = cellwidth.Take(fullPlain, budget-1) + text.CutMarker
		fullStyled = renderCut(fullPlain, true, lineStyle, styles)
	}
	return marker + " " + fullStyled, foldedPrefixWidth + cellwidth.Width(fullPlain)
}

// unfoldedFullTitle returns the unfolded window's label in plain and styled
// forms: the fixed label column ("TOOL CALL" with its status indicator for a
// tool window, padded to FoldedLabelWidth) for a tool window, the plain label
// text otherwise. The tool name is not part of it — it is the body's first
// line (toolRenderer.BuildInner).
func (w *Window) unfoldedFullTitle(styles *Styles) (plain, styled string) {
	if _, ok := w.renderer.(*toolRenderer); ok {
		return w.labelColumn(styles)
	}
	label := w.windowLabel()
	return label, lineStyleForTag(w.Tag(), styles).Render(label)
}

// timestamp returns the message time this window carries, formatted for the
// header's fixed-width column. See timestampLayout (constants.go) for the
// format, the width, and why it is rendered in the reader's local zone with
// no zone suffix and no year.
func (w *Window) timestamp() string {
	return w.CreatedAt.Local().Format(timestampLayout)
}

// lineStyleForTag returns the style the text of a window's own line is drawn
// in — the label and the timestamp, the two fields that name the window. They
// take one style, so what names a window reads as a single unit instead of two
// differently-weighted pieces. Bold throughout — a line that names a window is
// chrome and is meant to be scannable.
//
// The fold marker is not one of those fields: it takes chromeStyle, so this
// function never reaches column 0.
//
// It is the resting register: under the cursor the label and the timestamp
// take Styles.Selected(), and nothing else on the row follows them there.
//
// The color is the label color for EVERY window type except the system
// errors: no window type earns an accent, because no user's task, reasoning
// step, answer or tool call is more urgent than another (the resting accent is
// the prompt box's — docs/tui.md, "Fold Mode"). ERROR keeps the error
// color, because an error has to be recognizable at a glance and from the far
// end of the transcript.
//
// A tool window's name is the exception, and it is not this function's
// business: on the folded row it takes toolNameStyle (see toolNameStyle), and
// when the window is unfolded it leaves the header for the body's first muted
// line.
//
// The renderers call this for their label segment in both fold states, so the
// two cannot disagree. The cursor's register is simply Styles.Selected(), so
// "who is the cursor" needs no parameter here.
func lineStyleForTag(tag string, styles *Styles) Style {
	if styles == nil {
		return NewStyle().Bold(true)
	}
	if tag == TagWindowSE {
		return styles.Error.Bold(true)
	}
	return styles.Label.Bold(true)
}

// toolNameStyle is the style a tool window's name is drawn in on the folded
// row. When the window is unfolded the name moves to the body's first line,
// which is muted (System) with its parameters; the folded row keeps this
// stronger weight so the name holds its own against the muted arguments that
// follow it.
//
// The name is payload, not chrome, so it is deliberately NOT
// lineStyleForTag's style: the cursor highlight leaves it (and the arguments)
// alone. The status indicator beside it is a mark and takes chromeStyle
// instead (statusDot).
func toolNameStyle(styles *Styles) Style {
	if styles == nil {
		return NewStyle().Bold(true)
	}
	return styles.ToolContent.Bold(true)
}

// LineCount returns the cached line count (valid after Render).
func (w *Window) LineCount() int {
	return w.cache.lineCount
}

// UpdateLineCountFast attempts to compute the line count without a full render.
// Returns (lineCount, ok). If ok is false, the caller must build the window's
// rows itself (Window.buildLines).
//
// Folded windows are always a single line, so this returns immediately
// without touching the renderer — during streaming, deltas to folded
// windows no longer trigger any wrapping or rendering for line TRACKING.
// That is the main performance win of the folded-line design, and it is
// the whole of it: drawing the folded row is not free, because a folded text
// window's summary is head + "…" + tail of its entire content. That cost
// lands in buildLines, not here, and it grows with the message —
// BenchmarkFoldedTextStreamingDelta measures it against the same content
// unfolded.
func (w *Window) UpdateLineCountFast(width int) (int, bool) {
	if w.renderer == nil {
		return 0, false
	}
	if w.Folded {
		return 1, true
	}
	// Unfolded: ask the renderer for a count from the lines it already
	// wrapped. Only textRenderer can answer — it is the one that keeps
	// wrappedLines — and both of its answers are cheap: a cached count when
	// nothing changed (nanoseconds), or len(wrappedLines)+1 right after an
	// append, because AppendFromFrame wrapped the delta incrementally as it
	// arrived (about a microsecond). Everything else answers false and
	// ensureLineHeights falls through to a full Window.buildLines — the rows
	// without Render's join — for: a tool or user window, a text renderer
	// whose width changed (resize), and one whose lines were dropped (first
	// render, theme switch, Invalidate).
	// TestIncrementalPathIsUsed holds the streaming case; the earlier claim
	// that streaming always fell through here was wrong, and it was the
	// reason the fall-through looked hot.
	return w.renderLineCountFromCache(width)
}

// renderLineCountFromCache tries to get line count from the renderer's cache.
func (w *Window) renderLineCountFromCache(width int) (int, bool) {
	type lineCounter interface {
		TryLineCount(width int) (int, bool)
	}
	if lc, ok := w.renderer.(lineCounter); ok {
		return lc.TryLineCount(width)
	}
	return 0, false
}

// hasVisibleContent returns true if content has at least one non-whitespace character.
func hasVisibleContent(content string) bool {
	for _, r := range content {
		if !isWhitespace(r) {
			return true
		}
	}
	return false
}

// isWhitespace returns true if the character is whitespace.
func isWhitespace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r'
}
