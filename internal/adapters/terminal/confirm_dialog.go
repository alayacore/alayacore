package terminal

import (
	"fmt"
	"strings"

	"github.com/alayacore/alayacore/internal/cellwidth"
	ansi "github.com/charmbracelet/x/ansi"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

// ConfirmContentRows defines the fixed number of content lines inside
// the confirm dialog border. Matches SelectorListRows (8) used by
// ModelSelector, ModelSelector, ThemeSelector, and HelpOverlay.
// If content exceeds this, it gets truncated with a "…" indicator —
// same pattern used by ModelSelector for items.
const ConfirmContentRows = 8

// ConfirmKind represents the type of active confirmation dialog.
type ConfirmKind int

const (
	ConfirmNone           ConfirmKind = iota // No dialog active
	ConfirmQuit                              // Asks "Exit AlayaCore?"
	ConfirmCancel                            // Asks "Cancel current task?"
	ConfirmCancelSteering                    // Asks "Discard the queued steering?"
	ConfirmTool                              // Asks "Allow <tool> to run?"
	ConfirmMCPAuth                           // Asks "Authorize MCP server <name>?"

	// The three below are progress windows rather than questions: no key
	// answers them, and the code that opened one is what closes it.
	ConfirmMCPInit       // Shows "Initializing MCP servers…"
	ConfirmQuitWaiting   // Shows "Waiting for the task to finish…"
	ConfirmQuitCanceling // Shows "Canceling the task…"
)

// ConfirmDialog renders a centered floating overlay for confirmation dialogs:
// the five questions above — quit, cancel, cancel's steering fate, tool
// execution, and one MCP server's authorization — and the three progress
// windows.
//
// A cancel with queued steering is two dialogs, not one: ConfirmCancel asks
// whether to stop the task, and ConfirmCancelSteering — opened only when the
// status snapshot reports queued words — asks what happens to them. Each is a
// real binary question; a single dialog would have to offer three outcomes with
// two keys.
//
// Rendering follows the shared overlay pattern (see ModelSelector):
//   - SetSize stores the terminal dimensions
//   - View renders with RenderOpenBox
//   - RenderOverlay CUP-anchors the box rows over the base content, joining
//     a long single-line description preview into one soft-wrap run when the
//     box spans the full terminal width (see RenderOverlay)
//
// Key handling: y/Y = confirm, n/N/esc = cancel, e (tool confirms with
// input) = open the full tool input in $EDITOR (view-only). The cancel-steering
// step reads them differently, because its question is different: y = drop the
// queued words, n = keep them, esc = withdraw the cancel (nothing has been sent
// yet, so there is nothing to undo).
//
// Field groups:
//
//	Elm UI state  — value types / primitives (copied on every WithXxx).
//	Dependencies  — pointers to shared data (Styles).
type ConfirmDialog struct {
	// ── Elm UI state (value types, copied on every WithXxx) ─
	state  FilteredListState
	kind   ConfirmKind
	Width  int
	Height int

	Description string

	// Tool confirm fields (only used for ConfirmTool kind)
	toolID    string
	toolName  string
	toolInput string

	// Result flags — consumed by Terminal after key handling.
	confirmed     bool
	canceled      bool
	ctrlGCanceled bool // true when canceled via Ctrl+G (MCP auth → cancel all)

	// ── Dependencies (pointer to shared data) ─
	styles *Styles
}

// NewConfirmDialog creates a new confirm dialog.
func NewConfirmDialog(styles *Styles) ConfirmDialog {
	return ConfirmDialog{styles: styles}
}

// WithStyles updates the styles used for rendering.
func (cd ConfirmDialog) WithStyles(styles *Styles) ConfirmDialog {
	cd.styles = styles
	return cd
}

// SetHasFocus sets the focus state for styling.

// Kind returns the type of confirmation dialog currently active.
func (cd ConfirmDialog) Kind() ConfirmKind { return cd.kind }

// ToolInput returns the tool input for tool confirmations.
func (cd ConfirmDialog) ToolInput() string { return cd.toolInput }

// SetSize updates the terminal dimensions for responsive sizing.
func (cd ConfirmDialog) WithSize(width, height int) ConfirmDialog {
	if width > 0 {
		cd.Width = width
	}
	cd.Height = height
	return cd
}

// IsOpen returns true if the dialog is currently shown.
func (cd ConfirmDialog) IsOpen() bool {
	return cd.state != FilteredListClosed
}

// ---- Open / Close ----

func (cd ConfirmDialog) open(kind ConfirmKind) ConfirmDialog {
	cd.state = FilteredListOpen
	cd.kind = kind
	cd.confirmed = false
	cd.canceled = false
	cd.ctrlGCanceled = false
	return cd
}

// OpenQuit opens the dialog for confirming application exit.
func (cd ConfirmDialog) OpenQuit() ConfirmDialog {
	cd = cd.open(ConfirmQuit)
	cd.Description = "All unsaved progress will be lost."
	return cd
}

// OpenCancel opens the dialog for confirming task cancellation.
func (cd ConfirmDialog) OpenCancel() ConfirmDialog {
	cd = cd.open(ConfirmCancel)
	cd.Description = "The current request will be stopped."
	return cd
}

// OpenCancelSteering opens the second step of a cancel: the cancel is already
// confirmed, and the only question left is what happens to the words still
// queued. It is a second dialog rather than a third key on the first because
// every answer here means exactly one thing — y drops the words, n keeps them,
// Esc abandons the cancel — and a dialog cannot offer three outcomes with two
// keys.
//
// It names no number, because there is no number that would change an answer:
// the session takes the queue whole and either sends it as the next prompt or
// drops it, so "some words are waiting" is the entire question.
func (cd ConfirmDialog) OpenCancelSteering() ConfirmDialog {
	cd = cd.open(ConfirmCancelSteering)
	cd.Description = "Messages you sent are still queued."
	return cd
}

// OpenMCPAuth opens the dialog that asks whether to authorize one MCP server,
// showing the URL the browser would be sent to.
func (cd ConfirmDialog) OpenMCPAuth(serverName, serverURL string) ConfirmDialog {
	cd = cd.open(ConfirmMCPAuth)
	cd.toolID = serverName
	cd.toolName = serverName
	cd.toolInput = serverURL
	cd.Description = serverURL
	return cd
}

// OpenMCPInit opens the dialog to show that MCP servers are initializing.
func (cd ConfirmDialog) OpenMCPInit() ConfirmDialog {
	cd = cd.open(ConfirmMCPInit)
	cd.Description = "Connecting to MCP servers and discovering tools."
	return cd
}

// UpdateMCPInitProgress updates the description with the current server list.
func (cd ConfirmDialog) UpdateMCPInitProgress(servers []string) ConfirmDialog {
	if cd.kind != ConfirmMCPInit {
		return cd
	}
	if len(servers) > 0 {
		cd.Description = strings.Join(servers, ", ")
	} else {
		cd.Description = "Discovering tools..."
	}
	return cd
}

// OpenQuitWaiting opens the dialog shown after :quit was confirmed while a task
// was running. Like ConfirmMCPInit it is persistent and keeps taking keys: it
// stays until the session's terminal frame arrives, and 'c' cancels the task so
// the session can end at once. It is not a confirmation — the quit has already
// been sent and cannot be taken back.
func (cd ConfirmDialog) OpenQuitWaiting() ConfirmDialog {
	cd = cd.open(ConfirmQuitWaiting)
	cd.Description = spinnerFrame() + " Task in progress"
	return cd
}

// OpenQuitCanceling reopens the wait window once its 'c' has been sent. The quit
// is still pending — the session ends when the task actually stops — but there
// is nothing left to decide, so this phase takes no keys: offering 'c' again
// would offer something already done, and Esc would offer to undo what cannot be
// undone.
func (cd ConfirmDialog) OpenQuitCanceling() ConfirmDialog {
	cd = cd.open(ConfirmQuitCanceling)
	cd.Description = spinnerFrame() + " Task in progress"
	return cd
}

// UpdateQuitWaiting refreshes the body from the session's status snapshot — the
// same one the status bar reads, so this is not a second progress channel: the
// step the task is on, and the spinner, which is what says the task is still
// moving rather than stuck. The canceling phase shows the same step, since it is
// what has to finish moving for the exit to happen.
func (cd ConfirmDialog) UpdateQuitWaiting(snap StatusSnapshot) ConfirmDialog {
	if cd.kind != ConfirmQuitWaiting && cd.kind != ConfirmQuitCanceling {
		return cd
	}
	step := "Task in progress"
	switch {
	case snap.CurrentStep > 0 && snap.MaxSteps > 0:
		step = fmt.Sprintf("Step %d/%d", snap.CurrentStep, snap.MaxSteps)
	case snap.CurrentStep > 0:
		step = fmt.Sprintf("Step %d", snap.CurrentStep)
	}
	cd.Description = spinnerFrame() + " " + step
	return cd
}

// OpenTool opens the dialog for confirming a tool call.
func (cd ConfirmDialog) OpenTool(toolID, toolName, toolInput string) ConfirmDialog {
	cd = cd.open(ConfirmTool)
	cd.toolID = toolID
	cd.toolName = toolName
	cd.toolInput = toolInput
	parts := strings.SplitN(toolInput, "\n", 2)
	desc := strings.Join(parts, "\n")
	if toolName != "" && strings.HasPrefix(desc, toolName+": ") {
		desc = desc[len(toolName)+2:]
	}
	desc = strings.TrimRight(desc, "\n")
	cd.Description = desc
	return cd
}

// Close closes the dialog without committing any action.
func (cd ConfirmDialog) Close() ConfirmDialog {
	cd.state = FilteredListClosed
	cd.kind = ConfirmNone
	cd.Description = ""
	cd.toolID = ""
	cd.toolName = ""
	cd.toolInput = ""
	cd.confirmed = false
	cd.canceled = false
	cd.ctrlGCanceled = false
	return cd
}

// ---- Key Handling ----

// Update handles a key press on a dialog that takes keys, and returns a result
// describing what happened.
//
// Only the confirm overlay is driven this way. The MCP-init overlay is
// display-only (its one key is handled by the Terminal, which sends
// :mcp-skip — see handleMCPInitKeys), so there is no branch for it here, and
// adding one would be unreachable.
func (cd ConfirmDialog) Update(msg elm.Msg) (ConfirmDialog, []Result) {
	if !cd.IsOpen() {
		return cd, nil
	}

	keyMsg, ok := msg.(elm.KeyMsg)
	if !ok {
		return cd, nil
	}
	key := keyMsg.Chord()

	if cd.isQuitWait() {
		return cd.updateQuitWaiting(key)
	}

	if cd.kind == ConfirmCancelSteering {
		return cd.updateCancelSteering(key)
	}

	switch key {
	case keyY, keyYCapital:
		cd.confirmed = true
		return cd.closeWithResult()

	case keyN, keyNCapital, keyEsc:
		cd.canceled = true
		return cd.closeWithResult()

	case keyCtrlG:
		if cd.kind == ConfirmMCPAuth {
			cd.ctrlGCanceled = true
			cd.canceled = true
			return cd.closeWithResult()
		}
		return cd, nil // handled but no result

	// `^O` is the one chord that opens $EDITOR, here as in both panes: the same
	// key, the same act, whatever surface has the keyboard.
	case keyCtrlO:
		if cd.kind == ConfirmTool && cd.toolInput != "" {
			content := cd.toolInput
			if cd.toolName != "" && strings.HasPrefix(content, cd.toolName+": ") {
				content = content[len(cd.toolName)+2:]
			}
			return cd, []Result{openEditorForDisplayMsg{content: content}}
		}
		return cd, nil
	}

	return cd, nil
}

// updateCancelSteering handles the second step of a cancel, once the cancel
// itself is settled: the question is only what happens to the queued words.
//
//   - y — drop them with the task. The destructive answer, and the one that has
//     to be spelled out: it is why this step exists as its own question.
//   - n — keep them; the session runs them as the next prompt.
//   - Esc — abandon the cancel. Nothing has been sent yet (the command leaves
//     only when this dialog closes), so abandoning costs nothing, and it is the
//     only way back once the first step has been answered. It reports a result
//     with neither flag set — "no decision" is a decision here, and it is how the
//     owner knows to put the focus back without sending anything.
func (cd ConfirmDialog) updateCancelSteering(key keys.Chord) (ConfirmDialog, []Result) {
	switch key {
	case keyY, keyYCapital:
		cd.confirmed = true
		return cd.closeWithResult()
	case keyN, keyNCapital:
		cd.canceled = true
		return cd.closeWithResult()
	case keyEsc:
		return cd.closeWithResult()
	}
	return cd, nil
}

// isQuitWait reports whether the dialog is a phase of waiting for a task to
// finish so the session can end: first with 'c' offered, then with the cancel
// already sent.
func (cd ConfirmDialog) isQuitWait() bool {
	return cd.kind == ConfirmQuitWaiting || cd.kind == ConfirmQuitCanceling
}

// updateQuitWaiting handles a key while the wait window is up. The only decision
// left is whether to keep waiting: the quit has been sent and cannot be taken
// back, so nothing — not Esc, not n — undoes it, and the escape hatch is
// canceling the task, which lets the session end now. In the canceling phase
// there is not even that: no key does anything.
func (cd ConfirmDialog) updateQuitWaiting(key keys.Chord) (ConfirmDialog, []Result) {
	if cd.kind == ConfirmQuitCanceling {
		return cd, nil
	}
	switch key {
	case keyC, keyCCapital, keyCtrlG:
		cd.canceled = true
		return cd.closeWithResult()
	}
	return cd, nil
}

// buildResult creates a ConfirmResult from the current state without resetting.
func (cd ConfirmDialog) buildResult() (ConfirmDialog, *ConfirmResult) {
	r := &ConfirmResult{
		Kind:          cd.kind,
		Confirmed:     cd.confirmed,
		Canceled:      cd.canceled,
		ToolID:        cd.toolID,
		ToolInput:     cd.toolInput,
		CtrlGCanceled: cd.ctrlGCanceled,
	}
	return cd, r
}

// closeWithResult closes the dialog and returns a ConfirmResult as a value. The
// caller should set flags (confirmed, canceled, etc.) on cd before calling this.
// A result, not a Cmd: the owner folds it in the same Update, so the dialog's
// outcome is acted on without a frame's delay or an opaque cmd() call.
func (cd ConfirmDialog) closeWithResult() (ConfirmDialog, []Result) {
	cd.state = FilteredListClosed
	_, r := cd.buildResult()
	return cd, []Result{ConfirmResultMsg{Result: r}}
}

// ConfirmResult captures the complete result of a confirm dialog interaction.
type ConfirmResult struct {
	Kind          ConfirmKind
	Confirmed     bool
	Canceled      bool
	ToolID        string
	ToolInput     string
	CtrlGCanceled bool
}

// ---- Rendering ----

// View returns the rendered dialog.
//
// It is a pure function of the dialog's state, which is what lets
// Program.render discard a frame whose bytes did not change. (An earlier
// revision kept a cache here, keyed on kind/toolName/Description/Width —
// it could never hit: View has a value receiver and Terminal.View copies
// the Terminal, so the key was written into a copy that was discarded on
// return. Sharing state across copies needs a pointer, the way
// Terminal.renderedStatusBarCache shares its map; this dialog does not
// warrant that, and no other overlay caches its rendering.)
func (cd ConfirmDialog) View() elm.View {
	if !cd.IsOpen() {
		return elm.NewView("")
	}

	msgLines := cd.buildContentLines()
	for len(msgLines) < ConfirmContentRows {
		msgLines = append(msgLines, "")
	}
	content := strings.Join(msgLines, "\n")
	box := cd.styles.RenderOpenBox(content, cd.Width, cd.styles.ColorWarning, ConfirmContentRows)
	return elm.NewView(box)
}

// buildContentLines returns the display lines for the dialog content.
//
// The rows above the kind-specific lines are fixed: blank, title, blank,
// the two description rows (renderDescriptionRows always returns exactly
// two), blank — six rows, i.e. ConfirmContentRows-2. The kind-specific
// lines below (y/n plus an optional 'e' hint, or the two MCP-init hints)
// bring the content to ConfirmContentRows; View() pads the remainder.
func (cd ConfirmDialog) buildContentLines() []string {
	innerWidth := max(0, cd.Width)

	titleText := cd.buildTitleText()
	if titleText == "" {
		return nil
	}

	titleLine := cd.renderTitleLine(titleText, innerWidth)
	descRows := cd.renderDescriptionRows(innerWidth)

	lines := []string{"", titleLine, "", descRows[0], descRows[1], ""}
	switch cd.kind {
	case ConfirmMCPInit:
		lines = append(lines, cd.wrapAndCenter("Press Ctrl+G to cancel MCP initialization.", cd.styles.System, innerWidth)[0])
		lines = append(lines, cd.wrapAndCenter("(this window will close automatically)", cd.styles.System, innerWidth)[0])
	case ConfirmQuitWaiting:
		lines = append(lines, cd.wrapAndCenter("Press c to cancel the task and exit now.", cd.styles.System, innerWidth)[0])
		lines = append(lines, cd.wrapAndCenter("(this window closes when the session ends)", cd.styles.System, innerWidth)[0])
	case ConfirmQuitCanceling:
		lines = append(lines, cd.wrapAndCenter("The task is being stopped.", cd.styles.System, innerWidth)[0])
		lines = append(lines, cd.wrapAndCenter("(this window closes when the session ends)", cd.styles.System, innerWidth)[0])
	case ConfirmCancelSteering:
		// The two answers name their own outcomes: "y / n" alone would make the
		// reader guess which one drops their words.
		lines = append(lines, cd.wrapAndCenter("y / n", cd.styles.Confirm, innerWidth)[0])
		lines = append(lines, cd.wrapAndCenter("y drops them, n runs them as the next prompt", cd.styles.System, innerWidth)[0])
	default:
		lines = append(lines, cd.wrapAndCenter("y / n", cd.styles.Confirm, innerWidth)[0])
		// The tool-confirm dialog announces ^O on its own centered hint
		// row (same pattern as the MCP-init hints above): the title stays
		// clean so a long tool name only ever truncates the title, never
		// the affordance, and the hint is a full sentence rather than a
		// cryptic "(^O: ...)" tag.
		if cd.kind == ConfirmTool && cd.toolInput != "" {
			lines = append(lines, cd.wrapAndCenter("Press Ctrl+O to view the full input.", cd.styles.System, innerWidth)[0])
		} else {
			lines = append(lines, "")
		}
	}

	return lines
}

func (cd ConfirmDialog) buildTitleText() string {
	switch cd.kind {
	case ConfirmQuit:
		return "Exit AlayaCore?"
	case ConfirmCancel:
		return "Cancel current task?"
	case ConfirmCancelSteering:
		return "Discard the queued steering?"
	case ConfirmTool:
		msg := "Allow "
		if cd.toolName != "" {
			msg += fmt.Sprintf("%q", cd.toolName)
		} else {
			msg += "this tool"
		}
		msg += " to run?"
		return msg
	case ConfirmMCPAuth:
		msg := "Authorize MCP server "
		if cd.toolName != "" {
			msg += fmt.Sprintf("%q", cd.toolName)
		} else {
			msg += "?"
		}
		return msg + "?"
	case ConfirmMCPInit:
		return "Initializing MCP servers…"
	case ConfirmQuitWaiting:
		return "Waiting for the task to finish…"
	case ConfirmQuitCanceling:
		return "Canceling the task…"
	default:
		return ""
	}
}

func (cd ConfirmDialog) renderTitleLine(titleText string, innerWidth int) string {
	// A dialog with no inner width has no title row: there is no cell to put a
	// glyph in, and every row of the box is written cell-for-cell against this
	// width. Without this the title still renders — cellwidth.Hardwrap has no width
	// to cut to and returns the text as it is — so the row is at least one
	// cell in a zero-cell box and the trailing padding goes negative, which
	// takes the whole program down with "strings: negative Repeat count".
	// Inner width 0 is reachable without a user doing anything: it is the
	// width of a terminal that reported no usable size (a winsize never set,
	// e.g. a bare serial console), and the dialogs are opened by the session,
	// not by the user.
	if innerWidth <= 0 {
		return ""
	}
	// Truncate the plain title first, then render it with the Confirm style and the
	// marker it cut with in the dim register, like every other truncation marker
	// (renderCut).
	plainWrapped := cellwidth.Hardwrap(titleText, innerWidth)
	lines := strings.Split(plainWrapped, "\n")
	line := lines[0]
	cut := false
	if len(lines) > 1 {
		// The title wrapped onto further rows (a long tool name): keep
		// the first row and mark the cut with the marker — a
		// text.TruncateWithSuffix call on an exactly-full row is a no-op, and
		// the overflow would otherwise be dropped silently.
		line = cellwidth.Take(line, max(0, innerWidth-1)) + text.CutMarker
		cut = true
	}
	w := Width(line)
	pad := max(0, (innerWidth-w)/2)
	line = renderCut(line, cut, cd.styles.Confirm, cd.styles)
	// w ≤ innerWidth by construction (the wrap and the cut above both measure
	// with this package's table); the clamp is the same defensive form every
	// other Repeat in this file takes, so a measurement that disagrees costs a
	// long row rather than a panic.
	return strings.Repeat(" ", pad) + line + strings.Repeat(" ", max(0, innerWidth-w-pad))
}

// renderDescriptionRows returns the 2-row preview of the description.
//
// The rows use the same character-boundary breaks as a message window's
// soft-wrap rows: a continuation runs exactly to the inner width and only
// a final row may be shorter. When the two rows continue the SAME
// original line (the usual single-line command), RenderOverlay emits them
// as one continuous soft-wrap run — no hard '\n' inside the command — and
// the Screen row diff tracks the run's wrapped span. When the description
// does not fit in the two rows, the last visible row ends with "…" (in
// its final cell, so the marker never overflows) — a silent drop of the
// remainder would make a cut look like the real end of the input.
func (cd ConfirmDialog) renderDescriptionRows(innerWidth int) []string {
	// The description of a tool confirmation is the call's own input, and this box
	// draws cell-for-cell: a tab reaching it would move the cursor and leave the
	// cells it crossed holding what the frame had drawn there (a tab paints
	// nothing — see text.ExpandTabs), so it is spent before the cut.
	rawWrapped := cellwidth.Hardwrap(text.ExpandTabs(cd.Description), innerWidth)
	rawLines := strings.Split(rawWrapped, "\n")
	// A trailing '\n' produces an empty final row that is not content —
	// drop it so it neither fills a preview row nor triggers a false
	// "…" marker.
	for len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	rawDesc := rawLines
	cut := false
	if len(rawDesc) > 2 {
		// The preview cannot show everything: keep the first two rows
		// and reserve the last cell of the second for the marker.
		rawDesc = rawDesc[:2]
		rawDesc[1] = cellwidth.Take(rawDesc[1], max(0, innerWidth-1)) + text.CutMarker
		cut = true
	}
	for len(rawDesc) < 2 {
		rawDesc = append(rawDesc, "")
	}
	styled := make([]string, 2)
	for i, line := range rawDesc {
		styled[i] = renderCut(line, cut && i == len(rawDesc)-1, cd.styles.System, cd.styles)
	}
	maxW := 0
	for _, line := range styled {
		if w := Width(line); w > maxW {
			maxW = w
		}
	}
	pad := max(0, (innerWidth-maxW)/2)
	rows := make([]string, 2)
	for i, line := range styled {
		w := Width(line)
		rows[i] = strings.Repeat(" ", pad) + line + strings.Repeat(" ", maxW-w)
	}
	return rows
}

func (cd ConfirmDialog) wrapAndCenter(content string, style Style, width int) []string {
	styled := style.Render(content)
	wrapped := text.WrapContent(styled, width)
	rawLines := strings.Split(wrapped, "\n")
	maxLineWidth := 0
	for _, line := range rawLines {
		w := Width(line)
		if w > maxLineWidth {
			maxLineWidth = w
		}
	}
	blockPadding := max(0, (width-maxLineWidth)/2)
	lines := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		w := Width(line)
		rightPad := maxLineWidth - w
		lines = append(lines, strings.Repeat(" ", blockPadding)+line+strings.Repeat(" ", rightPad))
	}
	return lines
}

// descriptionRowsFormSoftRun reports whether the second description
// row shown by the box continues the FIRST original line of the
// description — a soft-wrap continuation in the message-window sense
// (same original line, broken only at the display width). It mirrors
// renderDescriptionRows' geometry (same width, same character-boundary
// wrap), so the flag matches the two rows the box actually displays.
// Multi-line descriptions whose second shown row starts a new original
// line return false: those rows are legitimately hard-separated, exactly
// as message windows separate original lines.
func (cd ConfirmDialog) descriptionRowsFormSoftRun() bool {
	if cd.Description == "" {
		return false
	}
	vlines := text.WrapVisualLines(cd.Description, max(1, cd.Width))
	return len(vlines) > 1 && vlines[1].Cont
}

// RenderOverlay renders the dialog as a centered overlay on top of base content.
//
// When the box spans the full terminal width, the two description rows of
// the SAME original line are emitted as ONE continuous soft-wrap run — no
// '\n', no CUP between them. Every box row ends exactly at the terminal
// width, so the terminal's own soft wrap moves the second row to the next
// terminal row and a selection copies the long command without fake
// newlines — the same byte semantics as a message window's soft-wrap
// fragment. The Screen row diff tracks the run's wrapped span (see
// PositionedRows in screen/screen.go), so repaints and the dialog close clear
// both rows. When the box is narrower than the terminal (centered — a
// stale width before the next resize message), the run cannot cross rows;
// fall back to the per-row absolute-position emission.
func (cd ConfirmDialog) RenderOverlay(baseContent string, screenWidth, screenHeight int) string {
	if !cd.IsOpen() {
		return baseContent
	}
	box := cd.View().Content
	x, y := overlayOrigin(box, screenWidth, screenHeight)
	// Shift up by 1 line to compensate for confirm's compact content
	// (no filter bar or list, unlike other overlays).
	y = max(0, y-1)

	boxWidth := Width(box)
	if x != 0 || boxWidth != screenWidth {
		return renderOverlay(baseContent, box, screenWidth, screenHeight, -1)
	}

	// Box row layout (always 10 rows): rule, blank, title, blank,
	// description ×2, blank, then kind-dependent rows — "y / n" plus
	// either a blank (quit/cancel/MCP auth) or the tool-confirm hint
	// "Press Ctrl+O to view the full input." (tool with input), the two hint
	// lines of a persistent progress window (MCP init, quit wait), or the
	// outcome-naming pair of the cancel-steering step. The description
	// always occupies rows 4 and 5, which is what the soft-run logic below
	// keys on.
	rows := strings.Split(box, "\n")
	descRun := cd.descriptionRowsFormSoftRun()

	var sb strings.Builder
	sb.Grow(len(baseContent) + len(box) + len(rows)*12)
	sb.WriteString(baseContent)
	for i, row := range rows {
		rowY := y + i
		if rowY >= screenHeight {
			break
		}
		if descRun && i == 5 {
			// Continuation of the description run: written straight after
			// its full-width predecessor (the terminal soft-wraps it to
			// the next terminal row). Not padded — a run tail carries no
			// trailing spaces in a selection — but a short tail must
			// erase the rest of the row so no dimmed base content shows
			// through beside it.
			sb.WriteString(row)
			if w := cellwidth.Width(row); w < boxWidth {
				sb.WriteString(ansi.EraseLine(0))
			}
			continue
		}
		// Pad to the box width so the row fully covers the base content.
		if w := cellwidth.Width(row); w < boxWidth {
			row += strings.Repeat(" ", boxWidth-w)
		}
		// Absolute cursor position (1-based rows/cols). The run's first
		// row (i == 4) is padded to the full width here — the terminal
		// then wraps exactly at the row boundary into the continuation.
		fmt.Fprintf(&sb, "\x1b[%d;%dH", rowY+1, x+1)
		sb.WriteString(row)
	}
	return sb.String()
}
