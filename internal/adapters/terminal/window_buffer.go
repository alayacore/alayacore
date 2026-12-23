package terminal

// WindowBuffer manages multiple Windows with virtual rendering support.
// It coordinates line height tracking for cursor navigation and provides
// virtual rendering (only visible windows are rendered) for performance.

import (
	"strconv"
	"strings"
	"sync"
	"time"

	ansi "github.com/charmbracelet/x/ansi"

	"github.com/alayacore/alayacore/internal/adapters/terminal/screen"
	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// ============================================================================
// WindowBuffer - Manages Multiple Windows with Virtual Rendering
// ============================================================================

// WindowBuffer holds a sequence of windows with virtual rendering support.
// WindowBuffer.mu only protects window data and is never nested inside
// outputWriter.mu — SnapshotStatus et al. use atomic fields to avoid
// lock ordering inversions. See output.go for details.
type WindowBuffer struct {
	mu      sync.Mutex
	windows []*Window
	idIndex map[string]int
	width   int
	styles  *Styles

	// markdownDefault is the initial markdown rendering state for new
	// assistant text windows (AT/AR). Defaults to on (markdown rendered);
	// --no-markdown sets it false. Per-window toggling with 'r' is
	// unaffected.
	markdownDefault bool

	// Line height tracking (for cursor navigation)
	lineHeights []int
	totalLines  int
	dirty       bool // true if lineHeights needs rebuild
	dirtyIndex  int  // index of single dirty window, -1 = clean, -2 = full rebuild

	// Virtual rendering state
	viewportYOffset int
	viewportHeight  int
}

// Sentinel values for dirtyIndex
const (
	dirtyClean       = -1 // no dirty windows
	dirtyFullRebuild = -2 // multiple windows dirty, need full rebuild
)

// NewWindowBuffer creates a new window buffer with given width and styles.
func NewWindowBuffer(width int, styles *Styles) *WindowBuffer {
	return &WindowBuffer{
		windows:         []*Window{},
		idIndex:         make(map[string]int),
		width:           width,
		styles:          styles,
		lineHeights:     []int{},
		dirtyIndex:      dirtyClean,
		markdownDefault: true, // markdown rendering on by default
	}
}

// SetMarkdownDefault sets the initial markdown rendering state for new
// assistant text windows (AT/AR). Existing windows are unaffected.
func (wb *WindowBuffer) SetMarkdownDefault(on bool) {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	wb.markdownDefault = on
}

// SetWidth updates the window width (called on terminal resize).
func (wb *WindowBuffer) WithWidth(width int) {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	if wb.width != width {
		wb.width = width
		// Invalidate all windows
		for _, w := range wb.windows {
			w.Invalidate()
		}
		wb.dirty = true
		wb.dirtyIndex = dirtyFullRebuild // all windows affected
	}
}

// IsDirty returns true when the window buffer has unrendered changes
// (new content appended, windows invalidated by resize/theme) and the
// caller should re-run ensureLineHeights / GetAll before reading line
// counts or rendered content. Does NOT reset the flag — callers that
// want a "consume" semantics should use DrainDirty.
//
// Used by DisplayModel.updateContent to short-circuit the render path
// when the tick handler fires but no buffer-level changes occurred:
// the tick runs 4×/sec, but windows typically change a handful of
// times per task.
func (wb *WindowBuffer) IsDirty() bool {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	return wb.dirty
}

// DrainDirty returns true if the buffer is dirty and resets the flag.
// Distinct from IsDirty so the renderer can keep a stable view of
// dirty-ness while the rest of the system updates.
func (wb *WindowBuffer) DrainDirty() bool {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	dirty := wb.dirty
	wb.dirty = false
	wb.dirtyIndex = dirtyClean
	return dirty
}

func (wb *WindowBuffer) Width() int {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	return wb.width
}

// SetStyles updates the styles for the window buffer.
func (wb *WindowBuffer) WithStyles(styles *Styles) {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	wb.styles = styles
	// Invalidate all windows to pick up new styles
	for _, w := range wb.windows {
		w.styles = styles // Update window's styles reference
		w.Invalidate()
	}
	wb.dirty = true
	wb.dirtyIndex = dirtyFullRebuild
}

// AppendOrUpdate adds content to an existing window or creates a new one.
// Used for text content (UT, SE, SN) and for the frames that open a content
// window (see ApplyAnswerText). Tool windows use handleToolCall and
// HandleToolOutput instead.
// Returns the index of the window in the buffer.
func (wb *WindowBuffer) AppendOrUpdate(tag string, id string, content string) int {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	return wb.appendOrUpdateLocked(tag, id, content)
}

// appendOrUpdateLocked is AppendOrUpdate's body, for callers already holding
// the buffer's lock.
func (wb *WindowBuffer) appendOrUpdateLocked(tag string, id string, content string) int {
	if idx, ok := wb.idIndex[id]; ok {
		w := wb.windows[idx]
		w.AppendContent(content)
		w.EnsureVisibleContent(content)
		wb.markDirty(idx)
		return idx
	}

	// Create new window. The conversation windows a reader wants to see —
	// assistant answers (AT) and the user's own tasks (UT) — start
	// unfolded; the machinery around them — tools (AF/UF), reasoning (AR),
	// system messages (SN/SE) — starts folded, so a step's scaffolding
	// does not push the conversation off the screen. (A user prompt is the
	// one message the reader is certain to want in full: it is the request
	// the answer below it is answering, and it is short by nature.)
	folded := tag != tagAssistantText && tag != tagUserText
	historyID := parseHistoryID(id)
	w := NewWindow(id, tag, wb.styles)
	w.HistoryID = historyID
	w.Folded = folded
	w.Visible = hasVisibleContent(content)
	w.SetMarkdownDefault(wb.markdownDefault) // AT/AR: default rendering mode
	w.AppendContent(content)                 // set initial content via renderer

	wb.windows = append(wb.windows, w)
	idx := len(wb.windows) - 1
	wb.idIndex[id] = idx
	wb.markDirty(idx)
	return idx
}

// ApplyAnswerText applies an AX content frame's text to its block's window.
// The frame is the block's authoritative frame, and its shape says what it
// does:
//
//   - no window yet: the frame opens it — the block's start frame (empty
//     text; the window stays invisible until content arrives), or the single
//     frame that carries the content (replay, or a stream whose start frame
//     was lost);
//   - empty text, window present: the block's terminator — nothing to draw,
//     the fragments already filled the window;
//   - non-empty text, window opened empty by the start frame: --no-delta's
//     completion carries the block's content — it fills the window.
//
// A window that already holds content keeps it: in a conforming stream the
// fragments and the authoritative text are mutually exclusive ("content
// present ⟺ fragments absent"), so text arriving at a non-empty window is a
// malformed duplicate, and what the reader watched stream in stays on screen.
//
// The frame's time is applied separately (outputWriter.applyWireTime), from
// the same frame: the opening and closing AX of one block carry one time.
func (wb *WindowBuffer) ApplyAnswerText(tag, id, text string) {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	idx, ok := wb.idIndex[id]
	if !ok {
		wb.appendOrUpdateLocked(tag, id, text)
		return
	}
	if text == "" {
		return
	}
	w := wb.windows[idx]
	if !w.BodyEmpty() {
		return
	}
	w.AppendContent(text)
	w.EnsureVisibleContent(text)
	wb.markDirty(idx)
}

// AppendDelta appends a text delta (Ax) to an existing window. A delta for a
// window no frame has opened is dropped: a block's window is created by its
// opening AX — the start frame, which carries the protocol time — so a fragment
// never creates one. That is the same rule HandleToolInputDelta applies to an
// Af whose opening AF never came.
func (wb *WindowBuffer) AppendDelta(id, content string) {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	idx, ok := wb.idIndex[id]
	if !ok {
		return
	}
	w := wb.windows[idx]
	w.AppendContent(content)
	w.EnsureVisibleContent(content)
	wb.markDirty(idx)
}

// HandleToolInputEvent applies one tool call's display block, with no
// annotation — the direct entry for a call whose input arrives as a formatted
// block string. The AF path in output.go uses handleToolCall, which carries
// the handler's annotation too.
func (wb *WindowBuffer) HandleToolInputEvent(data protocol.ToolInputData, historyID uint64) {
	wb.handleToolCall(data.CallID, data.Name, ToolCallDisplay{Block: string(data.Input)}, historyID)
}

// handleToolCall applies one formatted tool call to the buffer: the name, the
// display (argument block and annotation) and the history id. It is the entry
// output.go uses for an AF frame.
func (wb *WindowBuffer) handleToolCall(callID, name string, display ToolCallDisplay, historyID uint64) {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	if idx, ok := wb.idIndex[callID]; ok {
		w := wb.windows[idx]
		w.HandleToolInput(name, display, historyID)
		wb.markDirty(idx)
		return
	}

	w := NewWindow(callID, wire.TagAssistantF, wb.styles)
	w.HistoryID = historyID
	w.Folded = true
	w.Visible = true
	w.SetRendererForTool(name, display)
	if w.renderer != nil {
		if tr, ok := w.renderer.(*toolRenderer); ok && tr.status == ToolStatusNone {
			tr.status = ToolStatusPending
		}
	}

	wb.windows = append(wb.windows, w)
	wb.idIndex[callID] = len(wb.windows) - 1
	wb.markDirty(len(wb.windows) - 1)
}

// HandleToolInputDelta processes a TagAssistantFDelta (Af) frame.
// Carries a partial JSON chunk of tool arguments during streaming.
// For display, we show a truncated one-line preview alongside the tool name.
// A delta has no window to attach to without the AF frame that opened the
// call; it is dropped, and the complete AF frame carries the whole input.
func (wb *WindowBuffer) HandleToolInputDelta(id, delta string, historyID uint64) {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	idx, ok := wb.idIndex[id]
	if !ok {
		// No call window: the stream is malformed — the AF frame that opens
		// the call never arrived. The complete AF frame is authoritative and
		// carries the same input.
		return
	}

	w := wb.windows[idx]
	if tr, ok := w.renderer.(*toolRenderer); ok {
		tr.AppendDelta(delta)
	}
	if historyID > w.HistoryID {
		w.HistoryID = historyID
	}
	w.Invalidate()
	wb.markDirty(idx)
}

// HandleToolOutputDelta processes a TagUserFDelta (Uf) frame.
// Updates the tool result preview with an ephemeral snapshot. The
// authoritative result arrives later via HandleToolOutput (UF), which
// overwrites the preview — Uf frames are display-only and may be dropped.
func (wb *WindowBuffer) HandleToolOutputDelta(id, text string, historyID uint64) {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	idx, ok := wb.idIndex[id]
	if !ok {
		// A preview is ephemeral and may be dropped; without its call there is
		// nothing to preview. The authoritative UF reports the missing call.
		return
	}

	w := wb.windows[idx]
	if tr, ok := w.renderer.(*toolRenderer); ok {
		tr.setOutput(text)
		if tr.status == ToolStatusNone {
			tr.status = ToolStatusPending
		}
	}
	if historyID > w.HistoryID {
		w.HistoryID = historyID
	}
	w.Invalidate()
	wb.markDirty(idx)
}

// HandleToolOutput processes a TagUserF (UF) frame. A result with no prior
// AF window is a malformed stream; it becomes a SYS ERROR window and its
// output is not shown.
func (wb *WindowBuffer) HandleToolOutput(id, output string, isError bool, historyID uint64) {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	if idx, ok := wb.idIndex[id]; ok {
		w := wb.windows[idx]
		w.HandleToolOutput(output, isError, historyID)
		wb.markDirty(idx)
		return
	}

	// No prior AF window: the result answers no call. The agent writes the
	// call before running the tool, a session file with an unpaired result is
	// rejected on load (invalidToolPair), and docs/providers.md pins the call
	// before its result as a hard order constraint — so the stream is
	// malformed or truncated. Report it as an error instead of inventing a
	// tool window whose status would claim a call that never arrived.
	msg := "tool result " + strconv.Quote(id) + " answers no tool call"
	w := NewWindow(id, TagWindowSE, wb.styles)
	w.HistoryID = historyID
	w.Folded = true
	w.Visible = true
	w.AppendContent(msg)
	wb.windows = append(wb.windows, w)
	wb.idIndex[id] = len(wb.windows) - 1
	wb.markDirty(len(wb.windows) - 1)
}

// markDirty marks that line heights need rebuilding.
// Uses sentinel values to track single vs multiple dirty windows:
//   - dirtyClean (-1): no dirty windows
//   - dirtyFullRebuild (-2): multiple windows dirty, need full rebuild
//   - >= 0: index of the single dirty window
//
// This enables incremental updates during streaming (same window repeatedly)
// while correctly triggering full rebuild for session loading (multiple windows rapidly).
func (wb *WindowBuffer) markDirty(idx int) {
	if wb.dirtyIndex == dirtyFullRebuild {
		// Already marked for full rebuild, keep it
		return
	}
	if wb.dirtyIndex >= 0 && wb.dirtyIndex != idx {
		// Different window already dirty - need full rebuild
		wb.dirtyIndex = dirtyFullRebuild
	} else {
		// Either clean or same window - mark just this one
		wb.dirtyIndex = idx
	}
	wb.dirty = true
}

// InvalidateRunningToolSpinners marks every executing tool window (status
// ToolStatusPending) for re-render so its header rebuilds with the current
// wall-clock spinner frame on the next GetAll. The tick handler calls this
// when the display is otherwise idle: the spinner glyph is baked into the
// window's render cache at the last render, so a long-running silent tool
// (no Uf/Af frames → no delta-driven invalidation) would freeze the
// spinner without it.
//
// Returns true when at least one window was invalidated, so callers can
// skip the render path entirely when no tool is executing (idle tick
// stays zero-cost).
//
// The invalidation sets wb.dirty (consumed by DisplayModel.updateContent
// via IsDirty), NOT the outputWriter's drain flag — a DrainDirty() ==
// false result does not reflect this invalidation, so the caller must
// merge the return value into its own render decision.
//
// Lock discipline: takes wb.mu alone, never nested with outputWriter.mu
// (see the ordering documented in output.go). Tool status lives on the
// renderer inside each window, so the model exposes this invalidation
// rather than handing windows out for the presentation layer to mutate
// under the buffer lock.
func (wb *WindowBuffer) InvalidateRunningToolSpinners() bool {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	refreshed := false
	for i, w := range wb.windows {
		tr, ok := w.renderer.(*toolRenderer)
		if !ok || tr.status != ToolStatusPending {
			continue
		}
		w.Invalidate() // render cache stale → rebuilt with current frame
		wb.markDirty(i)
		refreshed = true
	}
	return refreshed
}

// SettleUnfinishedTools marks tool windows that never received a result
// frame (UF) as errors. Called when the task completion frame arrives:
// on normal paths every tool settles via its UF frame before the task
// frame (toolWg.Wait precedes handleTaskDone), so any window still
// pending/none here was left behind by an abnormal path — a malformed
// frame, a dropped or never-written UF — and would otherwise spin forever
// (see docs/internal/tool-spinner-refresh.md).
//
// It is the coarse half of the settlement, and the only half this package
// owns: a step settles the calls it leaves unanswered itself
// (llm.settleUnansweredToolCalls), so what is left for the task edge is the
// frame that never arrived at all.
//
// The window's status becomes ToolStatusError (✗) and, when it has no
// output yet, toolCallIncompleteNote is shown so the user knows the tool
// never ran to completion rather than failed with real output. Returns
// the number of windows settled.
func (wb *WindowBuffer) SettleUnfinishedTools() int {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	settled := 0
	for i, w := range wb.windows {
		tr, ok := w.renderer.(*toolRenderer)
		if !ok {
			continue
		}
		if tr.status != ToolStatusNone && tr.status != ToolStatusPending {
			continue
		}
		tr.status = ToolStatusError
		if tr.output == "" {
			tr.setOutput(toolCallIncompleteNote)
		}
		w.Invalidate()
		wb.markDirty(i)
		settled++
	}
	return settled
}

// toolCallIncompleteNote is what a window settled at the task edge says, and it
// is deliberately the sentence a step writes for the calls it leaves unanswered
// (llm.settleUnansweredToolCalls): to a reader those are one event — a window
// that stopped without a result — so one name, not two.
//
// A second copy for a reason of layering, not taste: an adapter may not call
// agent code (docs/architecture.md), so this package cannot reach the llm
// constant, and protocol — the vocabulary both sides already speak — is not
// where the model layer may look for a display sentence. Each copy is spelled
// out in its own package's test, which is how this tree pins a user-facing
// sentence; this comment is what a change to either has to see.
const toolCallIncompleteNote = "tool call did not complete"

// Clear removes all windows.
// AppendUserContent appends a user content frame to the window identified by id.
// The window must already exist (created by a prior AppendOrUpdate call).
// This is safe for concurrent access (holds WindowBuffer.mu).
func (wb *WindowBuffer) AppendUserContent(id, tag, value string) {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	if idx, ok := wb.idIndex[id]; ok {
		wb.windows[idx].AppendFromFrame(tag, value)
		wb.markDirty(idx)
	}
}

// SetWindowVisible marks the window with the given ID as visible.
// No-op if the window doesn't exist.
func (wb *WindowBuffer) SetWindowVisible(id string) {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	if idx, ok := wb.idIndex[id]; ok {
		wb.windows[idx].Visible = true
	}
}

func (wb *WindowBuffer) WindowCount() int {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	return len(wb.windows)
}

// Returns nil if out of bounds.
func (wb *WindowBuffer) WindowAt(index int) *Window {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	if index < 0 || index >= len(wb.windows) {
		return nil
	}
	return wb.windows[index]
}

// LookupID returns the window index by ID, or false if not found.
func (wb *WindowBuffer) LookupID(id string) (int, bool) {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	idx, ok := wb.idIndex[id]
	return idx, ok
}

// SetHistoryID sets the HistoryID of the window with the given ID.
// No-op if the ID is not registered.
func (wb *WindowBuffer) SetHistoryID(id string, historyID uint64) {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	if idx, ok := wb.idIndex[id]; ok {
		wb.windows[idx].HistoryID = historyID
	}
}

// SetCreatedAt timestamps a window's CreatedAt from a frame's "time" field — but
// only on a window that has no time yet. A window's timestamp is fixed by the
// frame that opened it: the AX that starts a content block, the AF that starts
// a tool call, the UX echo. Later frames of the same window never move it —
// the block's closing AX carries the same time anyway, and a tool result
// carries its own, later time (the moment the tool ended), which belongs to
// the result part in the record, not to the call's row on screen. A zero time
// (a frame without one, an older file) leaves CreatedAt as it was.
func (wb *WindowBuffer) SetCreatedAt(id string, t time.Time) {
	if t.IsZero() {
		return
	}
	wb.mu.Lock()
	defer wb.mu.Unlock()
	idx, ok := wb.idIndex[id]
	if !ok {
		return
	}
	if !wb.windows[idx].CreatedAt.IsZero() {
		return
	}
	wb.windows[idx].CreatedAt = t
	wb.markDirty(idx)
}

// AllWindows returns the windows slice, copied under the buffer's lock so a
// caller can iterate it without holding the lock. The copy is shallow: the
// elements are the same *Window pointers, carrying whatever state the last
// writer left on them.
func (wb *WindowBuffer) AllWindows() []*Window {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	result := make([]*Window, len(wb.windows))
	copy(result, wb.windows)
	return result
}

func (wb *WindowBuffer) ToggleFold(windowIndex int) bool {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	if windowIndex < 0 || windowIndex >= len(wb.windows) {
		return false
	}
	wb.windows[windowIndex].Folded = !wb.windows[windowIndex].Folded
	wb.markDirty(windowIndex)
	return true
}

// ToggleMarkdownMode toggles markdown rendering for the window at
// the given index. No-op for windows that don't render markdown
// (user prompts, tools, system messages). Returns true when toggled.
func (wb *WindowBuffer) ToggleMarkdownMode(windowIndex int) bool {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	if windowIndex < 0 || windowIndex >= len(wb.windows) {
		return false
	}
	if !wb.windows[windowIndex].ToggleMarkdownMode() {
		return false
	}
	wb.markDirty(windowIndex)
	return true
}

// FunctionInfo holds details about a tool call window.
type FunctionInfo struct {
	ID    string // tool call ID
	Name  string // tool name (e.g. "read")
	Input string // tool call input/arguments (formatted for display)
}

// Returns nil if no window with that ID exists or if it's not a tool window.

// HasWindow returns true if a window with the given ID exists.
func (wb *WindowBuffer) HasWindow(id string) bool {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	_, ok := wb.idIndex[id]
	return ok
}

func (wb *WindowBuffer) GetFunctionInfo(id string) *FunctionInfo {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	if idx, ok := wb.idIndex[id]; ok {
		w := wb.windows[idx]
		if ti := w.ToolInfo(); ti != nil {
			return &FunctionInfo{
				ID:    w.ID,
				Name:  ti.Name,
				Input: ti.Input,
			}
		}
	}
	return nil
}

// For tool windows, returns tool input + tool output combined.
// Returns empty string if index is out of bounds.
func (wb *WindowBuffer) GetWindowContent(windowIndex int) string {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	if windowIndex < 0 || windowIndex >= len(wb.windows) {
		return ""
	}

	w := wb.windows[windowIndex]
	if ti := w.ToolInfo(); ti != nil {
		if tr, ok := w.renderer.(*toolRenderer); ok && tr.output != "" {
			return ti.Input + "\n" + tr.output
		}
		return ti.Input
	}
	// For non-tool windows, return raw accumulated text
	return w.RawContent()
}

// ============================================================================
// Line Height Tracking
// ============================================================================

// ensureLineHeights rebuilds line heights if dirty.
// Supports incremental update when only one window changed.
// blocked is passed through to Window.buildLines for cache coherency (line
// counts are unaffected by dimming, but the cache entry must match what
// renderVirtual will request).
//
// During incremental updates, UpdateLineCountFast is tried first (fast path using
// len(wrappedLines) from TryLineCount). If the cache is stale, the window's rows
// are built instead — and only its rows. This counts lines and renderVirtual
// clips rows; neither reads the joined string Window.Render returns, so asking
// buildLines for the rows keeps a full rebuild from joining every window's
// whole text to throw it away. What it builds lands in Window.cache, where
// renderVirtual picks it up, so no work is repeated.
func (wb *WindowBuffer) ensureLineHeights(blocked bool) {
	if !wb.dirty && len(wb.lineHeights) == len(wb.windows) {
		return
	}

	// Extend lineHeights slice if needed
	for len(wb.lineHeights) < len(wb.windows) {
		wb.lineHeights = append(wb.lineHeights, 0)
	}

	// Incremental update: only re-render the dirty window
	if wb.dirtyIndex >= 0 && wb.dirtyIndex < len(wb.windows) {
		w := wb.windows[wb.dirtyIndex]
		// Only render and count lines for visible windows
		if w.Visible {
			// Fast path: ask the renderer for a count from the lines it
			// already wrapped. A text renderer answers in nanoseconds when
			// nothing changed and in about a microsecond right after an
			// append, because AppendFromFrame wrapped the delta into
			// wrappedLines on the way in (appendDeltaToVisualLines) — so
			// streaming takes this path too, not just cache hits. Anything
			// that cannot answer from wrapped lines (a tool or user window,
			// a width change, a first render or theme switch) falls through
			// to the full buildLines below, which re-wraps the window's whole
			// content; BenchmarkWindowBufferResize pays that for 50 windows
			// at a time.
			if lc, ok := w.UpdateLineCountFast(wb.width); ok {
				oldHeight := wb.lineHeights[wb.dirtyIndex]
				wb.lineHeights[wb.dirtyIndex] = lc
				wb.totalLines += lc - oldHeight
			} else {
				w.buildLines(wb.width, wb.styles, blocked)
				oldHeight := wb.lineHeights[wb.dirtyIndex]
				newHeight := w.LineCount()
				wb.lineHeights[wb.dirtyIndex] = newHeight
				wb.totalLines += newHeight - oldHeight
			}
		} else {
			// Non-visible windows contribute 0 lines
			oldHeight := wb.lineHeights[wb.dirtyIndex]
			wb.lineHeights[wb.dirtyIndex] = 0
			wb.totalLines -= oldHeight
		}
	} else {
		// Full rebuild (dirtyIndex == dirtyFullRebuild or first init)
		wb.totalLines = 0
		for i, w := range wb.windows {
			// Only render and count lines for visible windows
			if w.Visible {
				if w.Folded {
					// Folded windows are always a single line; no rendering
					// needed for line tracking (renderVirtual renders the
					// folded line on demand for viewport windows).
					wb.lineHeights[i] = 1
					wb.totalLines++
					continue
				}
				w.buildLines(wb.width, wb.styles, blocked)
				wb.lineHeights[i] = w.LineCount()
				wb.totalLines += wb.lineHeights[i]
			} else {
				// Non-visible windows contribute 0 lines
				wb.lineHeights[i] = 0
			}
		}
	}
	wb.dirty = false
	wb.dirtyIndex = dirtyClean
}

// Returns (0, 0) if windowIndex is out of bounds.
// IMPORTANT: This calls ensureLineHeights to guarantee accurate positions,
// since line heights may be stale after content updates.
func (wb *WindowBuffer) GetWindowLineRange(windowIndex int) (start, end int) {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	// Ensure line heights are current before calculating
	wb.ensureLineHeights(false)

	if windowIndex < 0 || windowIndex >= len(wb.lineHeights) {
		return 0, 0
	}

	for i := range windowIndex {
		start += wb.lineHeights[i]
	}
	return start, start + wb.lineHeights[windowIndex]
}

func (wb *WindowBuffer) GetTotalLines() int {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	wb.ensureLineHeights(false)
	return wb.totalLines
}

// ForEachVisible iterates forward over visible windows starting from the
// given index (inclusive), calling fn with the window index and pointer.
// If fn returns false, iteration stops. Returns true if all visible windows
// were visited (fn never returned false).
//
// This is one of three core iteration methods:
//   - ForEachVisible(index, fn(i, w))        — forward from index
//   - ForEachVisibleBackward(index, fn(i, w)) — backward from index
//   - ForEachVisibleRanged(fn(i, start, end)) — forward from 0 with line ranges
//
// Use the non-ranged variants for property-based searches (j, k, f, b).
// Use the ranged one for position-based searches (H, L, M, center helpers):
// they all read the same "which windows does the viewport show" sequence.
func (wb *WindowBuffer) ForEachVisible(start int, fn func(i int, w *Window) bool) bool {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	wb.ensureLineHeights(false)

	// Walk from start, not from 0 with an `i >= start` filter: the filter only
	// ever decided which windows NOT to visit, so the two are the same function,
	// and a search begins at the cursor (`j`/`k`, and `f`/`b` on every step of a
	// counted motion) — the windows above it were a prefix scan nobody asked for.
	// The backward sibling reads the same way, which is the second reason.
	//
	// start out of range is the ordinary clamp: below zero visits everything, at
	// or past the end visits nothing and reports all visited.
	if start >= len(wb.windows) {
		return true
	}
	for i := max(0, start); i < len(wb.windows); i++ {
		if w := wb.windows[i]; w.Visible && !fn(i, w) {
			return false
		}
	}
	return true
}

// ForEachVisibleBackward iterates backward over visible windows starting
// from the given index (inclusive). See ForEachVisible for callback semantics.
func (wb *WindowBuffer) ForEachVisibleBackward(start int, fn func(i int, w *Window) bool) bool {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	wb.ensureLineHeights(false)

	if start >= len(wb.windows) {
		start = len(wb.windows) - 1
	}
	if start < 0 {
		return true
	}

	for i := start; i >= 0; i-- {
		if wb.windows[i].Visible && !fn(i, wb.windows[i]) {
			return false
		}
	}
	return true
}

// ForEachVisibleRanged iterates forward over all visible windows, calling fn
// with the window index and its line range [start, end). If fn returns false,
// iteration stops. Returns true if all visible windows were visited.
//
// Use this variant for viewport-aware positioning (H, M, L, center helpers).
// For property-based searches, use ForEachVisible instead.
func (wb *WindowBuffer) ForEachVisibleRanged(fn func(i int, startLine, endLine int) bool) bool {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	wb.ensureLineHeights(false)

	pos := 0
	for i, w := range wb.windows {
		end := pos + wb.lineHeights[i]
		if w.Visible && !fn(i, pos, end) {
			return false
		}
		pos = end
	}
	return true
}

// Returns -1 if none are visible.
func (wb *WindowBuffer) FirstVisibleIndex() int {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	for i, w := range wb.windows {
		if w.Visible {
			return i
		}
	}
	return -1
}

// Returns -1 if none are visible.
func (wb *WindowBuffer) LastVisibleIndex() int {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	for i := len(wb.windows) - 1; i >= 0; i-- {
		if wb.windows[i].Visible {
			return i
		}
	}
	return -1
}

// NearestVisibleIndex returns the index of a visible window nearest to the
// given index, searching forward first then backward, or -1 if no visible
// windows exist.
func (wb *WindowBuffer) NearestVisibleIndex(index int) int {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	n := len(wb.windows)
	if n == 0 {
		return -1
	}
	// Clamp index to bounds
	if index < 0 {
		index = 0
	}
	if index >= n {
		index = n - 1
	}
	// Search forward first, then backward
	for i := index; i < n; i++ {
		if wb.windows[i].Visible {
			return i
		}
	}
	for i := index - 1; i >= 0; i-- {
		if wb.windows[i].Visible {
			return i
		}
	}
	return -1
}

// ============================================================================
// Virtual Rendering
// ============================================================================

// SetViewportPosition updates viewport state for virtual rendering.
func (wb *WindowBuffer) SetViewportPosition(yOffset, height int) {
	wb.mu.Lock()
	defer wb.mu.Unlock()
	wb.viewportYOffset = yOffset
	wb.viewportHeight = height
}

// GetAll returns rendered windows, using virtual rendering if viewport is set.
func (wb *WindowBuffer) GetAll(windowCursorIndex int, blocked bool) string {
	wb.mu.Lock()
	defer wb.mu.Unlock()

	if len(wb.windows) == 0 {
		return ""
	}

	// Ensure line heights are current (pass blocked for cache coherency)
	wb.ensureLineHeights(blocked)

	// Use virtual rendering if viewport is set
	if wb.viewportHeight > 0 {
		return wb.renderVirtual(windowCursorIndex, blocked)
	}

	// Full render
	return wb.renderAll(windowCursorIndex, blocked)
}

// renderVirtual renders only the windows overlapping the viewport
// [viewportYOffset, viewportYOffset+viewportHeight), clipped to VISUAL
// lines, and returns the soft-wrap fragment output:
//
//   - within a window, the visual lines are joined WITHOUT '\n'
//     (continuous text the terminal soft-wraps — copying a selection
//     keeps the original line structure, no fake newlines);
//   - between windows a single '\n' separates (prevents windows from
//     merging into one soft-wrap run);
//   - every visual line except the last of a window's fragment is padded
//     with trailing spaces to the full window width, so the terminal's
//     soft-wrap falls exactly at the simulated breakpoints (docs/internal/virtual-rendering-performance.md).
//
// The viewport is the final clip — no buffer windows or blank
// placeholders are emitted; ScrollView pads to the viewport height.
//
//nolint:gocyclo // fragment assembly branches
func (wb *WindowBuffer) renderVirtual(windowCursorIndex int, blocked bool) string {
	if len(wb.windows) == 0 {
		return ""
	}

	startLine := wb.viewportYOffset
	endLine := wb.viewportYOffset + wb.viewportHeight

	startWindow := wb.findWindowAtLine(startLine)
	endWindow := wb.findWindowAtLine(max(0, endLine-1))

	var sb strings.Builder
	firstWritten := false
	emittedRows := 0
	pos := 0 // running line position across windows
	for i := range wb.windows {
		winStart := pos
		winEnd := pos + wb.lineHeights[i]
		pos = winEnd

		if i < startWindow || i > endWindow {
			continue
		}
		w := wb.windows[i]
		if !w.Visible {
			continue
		}

		// Clip the window's visual lines to the visible range.
		from := max(startLine, winStart) - winStart
		to := min(endLine, winEnd) - winStart

		// Sticky window line: the window at the viewport's top edge keeps
		// its own line pinned to screen row 0 while body rows of it are
		// still visible below — scrolling through a long message keeps
		// showing whose message it is. The pinned row DISPLACES the body
		// row that would have been at screen row 0, so the frame still
		// spends exactly viewportHeight rows.
		//
		// This is a screen-space composite and nothing else: lineHeights,
		// totalLines, every cache keyed on them and ScrollView are
		// untouched. (A viewport-dependent line height would put the
		// document geometry in a feedback loop with the scroll position —
		// clamping and cursor visibility would depend on themselves.)
		//
		// The rule is the whole of it: the viewport top is strictly inside an
		// unfolded window. A window with ONE body row left at the top edge
		// qualifies like any other, and the pin then displaces that last row
		// and is the whole of the window on screen (onlyPin below). The
		// alternative — letting the lone body row stand — leaves the frame's
		// top row as the one row no window can be read into, and it is also
		// the one scroll position where the cursor's register has nowhere to
		// appear at all: windowFragment recolors row 0, and row 0 is exactly
		// the row the viewport top scrolled past.
		pinned := i == startWindow && !w.Folded && winStart < startLine
		if pinned {
			from++
		}
		// A fragment with no rows left is a window outside the viewport's line
		// range, with one exception: a pinned window whose pin displaced its
		// LAST body row. That window still spends a row (its own), so it is not
		// skipped — skipping it here would drop a row from the frame and let the
		// pad loop put a blank one at the bottom of a transcript that has
		// content there.
		if from > to || (!pinned && from == to) {
			continue
		}
		onlyPin := from == to

		lines := wb.windowFragment(w, from, to, windowCursorIndex == i && !pinned, blocked)
		emittedRows += len(lines)

		if firstWritten {
			sb.WriteString("\n")
		}
		if pinned {
			// Read AFTER windowFragment: that call is what renders (and
			// refreshes) the window's cache, and the pinned window is one
			// the viewport covers, so this is a memoized row build — the
			// window's own line plus this message's hidden-line count —
			// reused across every frame that does not move the viewport
			// (the pinned row ends an original line and is never padded, so
			// no width is measured for it). Under the cursor it is the
			// same row in the selection register.
			//
			// linesAbove is the count of this window's body rows the pin did
			// not draw: the fragment starts at winStart+from, and the pin
			// spent one more row on the window's own line, so the rows
			// between the own line and the fragment's first row are
			// exactly startLine-winStart. Always ≥ 1 here (the pin needs
			// winStart < startLine), which is also the count the row shows.
			// When the pin is the whole of the window (onlyPin) the count is
			// every body row the window has: the pin does not draw the window's
			// last row either, so "N lines hidden" covers every body row and is
			// still exactly true.
			row, cells := w.pinnedLine0(startLine-winStart, windowCursorIndex == i)
			sb.WriteString(row)
			sb.WriteString(screen.EraseTailAfterCells(cells, wb.width))
			emittedRows++
		}
		// The pin ends its own row, so the newline under it separates it from
		// the window's first body row. When the pin is the whole of the window
		// there is no body row to separate from: the next window's own separator
		// is the one newline this row gets, and writing both would spend a row
		// the frame does not have.
		if onlyPin {
			firstWritten = true
			continue
		}
		if pinned {
			sb.WriteString("\n")
		}
		// Join the fragment according to continuation marks: rows of the
		// SAME original line (Cont) join without '\n' — the terminal
		// soft-wraps them, so an over-long single line stays one logical
		// line (copy restores it). Rows starting a NEW original line are
		// separated by a hard '\n' — multi-line content copies back as
		// multi-line. Rows followed by a continuation are padded to the
		// full width so the soft-wrap break lands exactly at the visual
		// row boundary; rows ending an original line are NOT padded (no
		// trailing spaces in selections).
		for j, vl := range lines {
			if j > 0 && !vl.Cont {
				sb.WriteString("\n")
			}
			sb.WriteString(vl.Text)
			if j < len(lines)-1 && lines[j+1].Cont {
				// Row followed by a continuation: pad to the full width so
				// the soft-wrap break lands exactly at the visual boundary.
				// The count arrives with the row — the walk that broke it
				// charged cells to find the break, so the padding is worked out
				// once per row built rather than measured once per row drawn per
				// frame, and a redraw that rebuilds nothing measures nothing.
				if pad := wb.width - int(vl.Cells); pad > 0 {
					sb.WriteString(strings.Repeat(" ", pad))
				}
			} else if j < len(lines)-1 {
				// Row ending an original line: not padded (copy stays free
				// of trailing spaces), but erase the row tail — a shorter
				// row overwriting a longer one from the previous frame
				// would otherwise leave residue. A row that already reaches
				// the last column has no tail, and an EL there would erase
				// the cell this row just drew (screen.FillsLastColumn).
				sb.WriteString(screen.EraseTailAfterCells(int(vl.Cells), wb.width))
			}
		}
		// Clear the fragment's last row to the end of the line: it is not
		// padded (copy fidelity — no trailing spaces in selections), so
		// without this erase the overlay renderer would leave the previous
		// frame's characters on that row's tail (e.g. a short folded line
		// overwriting a longer row from the frame before). A last row that
		// fills the width has no tail, and the EL would land on the cell it
		// just drew — the folded summary and the window's own line both end
		// up exactly the width (screen.FillsLastColumn).
		if n := len(lines); n > 0 {
			sb.WriteString(screen.EraseTailAfterCells(int(lines[n-1].Cells), wb.width))
		} else {
			sb.WriteString(ansi.EraseLine(0))
		}
		firstWritten = true
	}

	// Pad to the viewport height with blank rows. This must happen here —
	// ScrollView cannot count terminal rows (a fragment soft-wraps to
	// several rows), so the padding needs the visual row count. Each blank
	// row is entered with '\n' and then ERASED (EL clears the row we just
	// moved to — an EL before the '\n' would clear the PREVIOUS row and
	// leave the blank row carrying old frame content).
	if pad := wb.viewportHeight - emittedRows; pad > 0 {
		if emittedRows == 0 {
			sb.WriteString(ansi.EraseLine(0))
			sb.WriteString(strings.Repeat("\n"+ansi.EraseLine(0), max(0, pad-1)))
		} else {
			sb.WriteString(strings.Repeat("\n"+ansi.EraseLine(0), pad))
		}
	}
	return sb.String()
}

// windowFragment renders window w if needed and returns its clipped visual
// lines [from,to).
//
// Row 0 is the window's own line — marker, label, content/summary and the
// timestamp — and it is entirely built by Window.buildLines, so when the
// fragment starts at the window's first line the cursor's register is a
// single row swap (Window.cursorLine0). Nothing is prefixed or appended
// here: the marker is part of the cached row, and the row is the same
// width in both registers.
//
// Padding comes back with the rows, as text.VisualLine.Cells. renderVirtual needs it
// only where it pads a row for a soft wrap, and it reads it there, so nothing in a
// frame measures a row. There used to be a per-window cache of widths instead,
// filled for EVERY row on the first fragment after a rebuild — and during streaming
// every delta rebuilds, so a frame measured all ~2,600 rows of a 128 KB message in
// order to draw 40 of them (57μs and 23 KB per frame). The cache is still gone: it
// needed an invalidation rule to stay honest about it, and a padding count that
// travels with the row it belongs to cannot go stale behind one.
//
// Getting there took two steps and the first one cost something. Measuring the
// padded rows in the frame — where padding is the only use a frame has for a width
// — bounds the cost by the viewport instead of by the message, but a buffer that
// redraws WITHOUT rebuilding then re-measures them every frame, and a dimmed row is
// measured through ansi.Strip, which copies it: BenchmarkGetAllDimmed/dimmed
// (20 windows, viewport 30) went 2.4μs → 5.8μs and 13,104 B → 15,824 B. Summing
// the row's clusters with cellwidth.Walk avoids the copy and is not the fix either:
// breakerModel's escape-aware iterator is slower than the table's ASCII run, 6.8μs
// against 5.8μs. What wins is not measuring at all. cellwidth.Hardwrap charges cells per
// cluster in order to find the breaks, so what a row needs after it is known at the
// moment the row is made and expensive at every point after; and an int32 fits in
// the padding Cont's bool already leaves in the struct, so carrying it costs no
// memory.
func (wb *WindowBuffer) windowFragment(w *Window, from, to int, isWindowCursor, blocked bool) []text.VisualLine {
	// Ensure the window's rows are built (lineHeights alone don't render
	// folded windows — the fast path skips rendering). buildLines, not
	// Render: this clips rows, so the joined string Render returns would be
	// built here and discarded — for a long window, every frame.
	w.buildLines(wb.width, wb.styles, blocked)
	lines := w.cache.lines[from:to]

	// The first row is REPLACED (not mutated in place): lines aliases
	// w.cache.lines, so mutating it would double the effects on the next
	// render. from != 0 means row 0 (and its highlight) is off-screen.
	if from == 0 && isWindowCursor {
		first := lines[0]
		lines = append([]text.VisualLine{{Text: w.cursorLine0(), Cells: first.Cells, Cont: first.Cont}}, lines[1:]...)
	}
	return lines
}

// renderAll renders all visible windows
func (wb *WindowBuffer) renderAll(windowCursorIndex int, blocked bool) string {
	var sb strings.Builder
	firstWritten := false
	for i, w := range wb.windows {
		if !w.Visible {
			continue
		}

		if firstWritten {
			sb.WriteString("\n")
		}
		sb.WriteString(w.Render(wb.width, windowCursorIndex == i, wb.styles, blocked))
		firstWritten = true
	}
	return sb.String()
}

// findWindowAtLine returns the window index containing the given line.
func (wb *WindowBuffer) findWindowAtLine(line int) int {
	current := 0
	for i, h := range wb.lineHeights {
		if current+h > line {
			return i
		}
		current += h
	}
	return len(wb.windows) - 1
}

// parseHistoryID parses a history ID string (from the wire format) to uint64.
// Returns 0 if the string is not a valid number.
func parseHistoryID(id string) uint64 {
	if id == "" {
		return 0
	}
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return 0
	}
	return n
}
