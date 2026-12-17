package terminal

// Key handling for the terminal UI.
// This file provides key bindings and the key handler.
// Key strings are as reported by bubbletea's KeyMsg.String().

import (
	"fmt"
	"time"

	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/platform"
	"github.com/alayacore/alayacore/internal/theme"
)

// mcpAuthTimeout bounds the Phase 3 wait for the OAuth callback, mirroring
// the plainio adapter. On expiry the flow stops the callback server and
// tells the user to continue manually with :mcp-authorize.
const mcpAuthTimeout = 5 * time.Minute

// ============================================================================
// Key Bindings
// ============================================================================

// ============================================================================
// Key Handler
// ============================================================================

// handleKeyMsg routes keyboard input down the input layer stack (see
// input_layers.go). The first layer that consumes the key wins; a layer that
// does not apply passes to the next. The order is the one inputLayers defines,
// so this function no longer carries a second copy of the priority.
func (m Terminal) handleKeyMsg(msg KeyMsg) (Terminal, Cmd) {
	// A count belongs to the display's next key, and nothing outside that pane
	// can spend it — so a keypress that lands anywhere else drops it. This is the
	// one place a count could otherwise leak between contexts: DisplayModel
	// spends its own on every key it reads (takeCount), but a key it never sees
	// would leave the digits armed for whatever came next. Re-asking before every
	// dispatch means a round trip through another pane — `12`, Tab, Tab, `j` —
	// cannot carry the count back: the first key after leaving clears it, because
	// the second Tab is dispatched while the prompt still owns the keyboard.
	//
	// The layers ABOVE the pane are covered here; the global layer, which sits
	// between it and the pane, is not: its keys are answered while the display
	// still owns the keyboard, so this guard sees targetDisplay and does nothing.
	// They are dropped where they are dispatched instead (dropCount, below).
	if m.keyboardTarget() != targetDisplay {
		m.display = m.display.ClearCount()
	}

	for _, layer := range m.inputLayers() {
		switch layer {
		case layerLoading:
			// The loading screen has no boxes; every key is dropped.
			return m, nil

		case layerUniversal:
			if msg.Chord() == keyCtrlZ {
				return m, Suspend
			}

		case layerModal:
			tm, cmd, _ := m.handlePriorityOverlayKeys(msg)
			return tm, cmd

		case layerOverlay:
			tm, cmd, _ := m.handleSelectorOverlayKeys(msg)
			return tm, cmd

		case layerGlobal:
			// Every key in this layer is one the display never reads, so none of
			// them is the motion the digits were typed for: Tab moves the keyboard
			// off the pane, and the shortcuts are commands. `12^L j` must be `j`,
			// not `12j` — and `^L` is why this cannot be left to the guard above,
			// which only sees a count when the keyboard has already moved: a
			// redraw does not move it, so nothing would ever spend or drop those
			// digits, and the echo would sit in the bar claiming a motion nobody
			// asked for.
			if msg.Chord() == keyTab {
				return m.dropCount().toggleFocus(), nil
			}
			if tm, cmd, handled := m.handleGlobalKeys(msg); handled {
				return tm.dropCount(), cmd
			}

		case layerPane:
			return m.handlePaneKeys(msg)
		}
	}
	return m, nil
}

// dropCount drops the display's pending count: this keypress was not the
// display's to read, so it cannot be the motion the digits were typed for. It is
// the global layer's half of the rule handleKeyMsg's guard states — one rule for
// the layers above the pane, one for the layer between it and the pane, and the
// pane itself spends its own (DisplayModel.takeCount).
func (m Terminal) dropCount() Terminal {
	m.display = m.display.ClearCount()
	return m
}

// handlePaneKeys handles keys when a pane (display or prompt) owns the keyboard.
func (m Terminal) handlePaneKeys(msg KeyMsg) (Terminal, Cmd) {
	switch m.focusedWindow {
	case focusDisplay:
		return m.handleDisplayKeys(msg)
	case focusPrompt:
		return m.handlePromptKeys(msg)
	}
	return m, nil
}

// handleThemeSelectorKeys handles input when theme selector is open.
func (m Terminal) handleThemeSelectorKeys(msg KeyMsg) (Terminal, Cmd) {
	wasOpen := m.themeSelector.IsOpen()

	ts, results := m.themeSelector.Update(msg)
	m.themeSelector = ts
	m, cmd := m.foldResults(results)

	// If closed — restore original theme on cancel, or apply selected theme.
	if wasOpen && !ts.IsOpen() {
		// Invalidate any pending preview debounce: a tick scheduled by the
		// last navigation may not have fired yet, and applying it after the
		// overlay closed would leave the wrong theme on screen (cancel
		// restores the original, then the stale tick re-applies the
		// preview). handleThemePreview only applies when the tick's ID
		// still matches, so bump the counter.
		m.themePreviewID++
		key := msg.Chord()
		if key == keyEsc {
			// Cancel: restore original theme if a different theme was previewed.
			lastApplied := m.previewAppliedTheme
			m.previewAppliedTheme = nil
			if lastApplied != nil && lastApplied != m.selectorOriginalTheme {
				originalThemeName := ts.GetOriginalThemeName()
				snap := m.out.SnapshotStatus()
				for _, t := range snap.CachedThemes {
					if t.Name == originalThemeName && t.Theme != nil {
						m = m.applyTheme(t.Theme)
						break
					}
				}
			}
			m.selectorOriginalTheme = nil
		}
		m = m.restoreFocus()
		return m, cmd
	}

	previewTheme := ts.GetPreviewTheme()
	if previewTheme != nil {
		m.themePreviewID++
		id := m.themePreviewID
		p := previewTheme
		return m, Batch(cmd, Tick(ThemePreviewDebounce, func(_ time.Time) Msg {
			return themePreviewMsg{theme: p, id: id}
		}))
	}

	return m, cmd
}

// themePreviewMsg is sent when a theme preview should be applied
type themePreviewMsg struct {
	theme *theme.Theme
	id    int // ID to check if this preview is still current
}

func (m Terminal) handleThemePreview(msg themePreviewMsg) Terminal {
	// Only apply if this preview is still the current one (debouncing)
	if msg.id == m.themePreviewID {
		m = m.applyTheme(msg.theme)
		m.previewAppliedTheme = msg.theme
	}
	return m
}

func (m Terminal) handleConfirmQuit(r *ConfirmResult, fromCmd bool) (Terminal, Cmd) {
	if r.Confirmed {
		// Ask the session to end rather than closing the pipes and returning
		// Quit: the session is what decides whether it is done, and it may
		// still be finishing a task. Exiting here would orphan the tool
		// processes that task spawned (they are in their own session and
		// receive no terminal signal) and skip the auto-save at its end. The
		// exit itself happens when the session's terminal frame arrives — see
		// handleTick.
		m.quitting = true
		return m, m.emitCommand(":" + commands.CommandNameQuit)
	}
	if fromCmd {
		m.promptBox = m.promptBox.WithValue("")
	}
	m = m.restoreFocusAfterConfirm()
	return m, nil
}

func (m Terminal) handleConfirmCancel(r *ConfirmResult, fromCmd bool) (Terminal, Cmd) {
	if fromCmd {
		m.promptBox = m.promptBox.WithValue("")
	}
	m = m.restoreFocusAfterConfirm()
	if !r.Confirmed {
		return m, nil
	}
	// A cancel with words still queued is two questions, not one. The second is
	// asked only when there is something to lose, so the common cancel costs no
	// extra keystroke, and each answer means one thing (see
	// ConfirmDialog.updateCancelSteering). Whether words are waiting is the only
	// thing the question needs: the session settles the queue whole, so how many
	// prompts it holds would not change either answer.
	if m.out.SnapshotStatus().SteeringQueued {
		// fromCmd rides along: the second step is the same cancel, so it would
		// be wrong to lose the fact that a typed :cancel was what started it.
		m.confirmFromCommand = fromCmd
		return m.openConfirmCancelSteering(), nil
	}
	return m.submitCommand(commands.CommandNameCancel, fromCmd)
}

// handleConfirmCancelSteering finishes a cancel whose task had steering queued:
// y drops the words with the task (a bare :cancel), n keeps them so they run as
// the next prompt (:cancel keep-steering). Esc sends nothing at all — nothing
// had been sent yet — which is what keeps "cancel" reversible up to the moment
// it is not. Focus comes back for all three, the withdrawn cancel included: the
// dialog was the only thing holding it.
func (m Terminal) handleConfirmCancelSteering(r *ConfirmResult, fromCmd bool) (Terminal, Cmd) {
	m = m.restoreFocusAfterConfirm()
	switch {
	case r.Confirmed:
		return m.submitCommand(commands.CommandNameCancel, fromCmd)
	case r.Canceled:
		return m.submitCommand(commands.CommandNameCancel+" "+commands.CancelArgKeepSteering, fromCmd)
	}
	return m, nil // Esc: the cancel is withdrawn, and nothing was sent
}

func (m Terminal) handleConfirmTool(r *ConfirmResult, fromCmd bool) (Terminal, Cmd) {
	if fromCmd {
		m.promptBox = m.promptBox.WithValue("")
	}

	var cmd Cmd
	if r.Confirmed {
		cmd = m.emitCommand(":" + commands.CommandNameToolConfirm + " " + r.ToolID)
	} else {
		cmd = m.emitCommand(":" + commands.CommandNameToolDecline + " " + r.ToolID)
	}

	m = m.restoreFocusAfterConfirm()
	if nextID, nextName, nextInput, ok := m.out.GetPendingToolConfirm(); ok {
		m = m.openConfirmTool(nextID, nextName, nextInput)
	}
	return m, Batch(cmd, scheduleTick())
}

func (m Terminal) handleConfirmMCPAuth(r *ConfirmResult, fromCmd bool) (Terminal, Cmd) {
	if fromCmd {
		m.promptBox = m.promptBox.WithValue("")
	}

	var cmd Cmd
	switch {
	case r.Confirmed:
		cmd = m.startMCPAuthFlow(r.ToolID, r.ToolInput)
	case r.CtrlGCanceled:
		m.out.ClearMCPAuths()
		cmd = m.emitCommand(":" + commands.CommandNameMCPSkip)
	default:
		cmd = m.emitCommand(":" + commands.CommandNameMCPDecline + " " + commands.EncodeServerToken(r.ToolID))
	}

	m = m.restoreFocusAfterConfirm()
	if nextServer, nextURL, ok := m.out.GetPendingMCPAuth(); ok {
		m = m.openConfirmMCPAuth(nextServer, nextURL)
	}
	return m, Batch(cmd, scheduleTick())
}

// startMCPAuthFlow starts the OAuth callback server, opens the browser,
// and returns a Cmd that waits for the authorization code.
// The callback server is started synchronously (needed before the Cmd);
// all user-facing I/O (notification, browser, frame writes) runs in the Cmd.
//
// Uses Sequence to split into phases so all display output (notice/error)
// flows through messages handled by Terminal.Update rather than direct calls
// to m.out from inside a goroutine.
//
// Phase 3 blocks on resultCh for up to mcpAuthTimeout. Because the
// sequence runs in its own goroutine (Program.execSequence is dispatched
// with `go ...`), the wait only stalls that goroutine — the main loop
// continues to drain p.msgs, so the input loop is unaffected.
func (m Terminal) startMCPAuthFlow(serverName, authURL string) Cmd {
	state := platform.RandomState()

	resultCh, redirectURI, cleanup := platform.StartCallbackServer("127.0.0.1:0", state, serverName)

	filledURL, err := platform.FillAuthURL(authURL, redirectURI, state)
	if err != nil {
		// A template this build cannot fill is a bug in the session: report it
		// and decline this server, keeping the rest of init intact.
		cleanup()
		_, _ = tuiCommands.Write(m.sessionPipe, fmt.Sprintf(":%s %s", commands.CommandNameMCPDecline, commands.EncodeServerToken(serverName)))
		return func() Msg { return displayErrorMsg{message: err.Error()} }
	}

	// Capture sessionPipe for frame writes in phase 2 (it's a pointer, safe to capture)
	sessionPipe := m.sessionPipe

	return Sequence(
		// Phase 1: Notify user and try to open browser
		func() Msg {
			return displayNoticeMsg{
				message: fmt.Sprintf("Authorizing %s. If your browser doesn't open, open this URL:\n%s",
					serverName, filledURL),
			}
		},
		// Phase 2: Open browser, report error if any
		func() Msg {
			if err := platform.OpenURL(filledURL); err != nil {
				return displayErrorMsg{
					message: fmt.Sprintf("Failed to open browser: %v", err),
				}
			}
			return nil
		},
		// Phase 3: Wait for OAuth callback
		func() Msg {
			select {
			case res := <-resultCh:
				cleanup()
				if res.Err != nil {
					// Decline only this server — keeps the rest of MCP
					// init (and any other servers' authorizations) intact,
					// mirroring the plainio adapter.
					_, _ = tuiCommands.Write(sessionPipe, fmt.Sprintf(":%s %s", commands.CommandNameMCPDecline, commands.EncodeServerToken(serverName)))
					return displayErrorMsg{
						message: fmt.Sprintf("MCP auth callback error: %v", res.Err),
					}
				}
				cmd := fmt.Sprintf(":%s %s %s %s", commands.CommandNameMCPAuthorize, commands.EncodeServerToken(serverName), res.Code, redirectURI)
				if res.Iss != "" {
					cmd += " " + res.Iss
				}
				_, _ = tuiCommands.Write(sessionPipe, cmd)
				return nil
			case <-time.After(mcpAuthTimeout):
				cleanup()
				return displayErrorMsg{
					message: fmt.Sprintf("MCP authorization for %q timed out — continue manually with :mcp-authorize %s <code> <redirect_uri>",
						serverName, commands.EncodeServerToken(serverName)),
				}
			}
		},
	)
}

// restoreFocusAfterConfirm restores input/display focus only if no overlay
// is still open. If another overlay (e.g. model selector) was active before
// the confirm appeared, it remains active — the overlay naturally catches
// keys in handleKeyMsg.
func (m Terminal) restoreFocusAfterConfirm() Terminal {
	if m.modelSelector.IsOpen() || m.themeSelector.IsOpen() ||
		m.helpOverlay.IsOpen() || m.mcpInitOverlay.IsOpen() {
		m.display = m.display.WithBlocked(m.isBlocked())
		m.display = m.display.updateContent()
		return m
	}
	m = m.restoreFocus()
	return m
}

// handleOverlayModelSelector handles keyboard input when the model selector is open.
func (m Terminal) handleOverlayModelSelector(msg KeyMsg) (Terminal, Cmd) {
	wasOpen := m.modelSelector.IsOpen()
	ms, results := m.modelSelector.Update(msg)
	m.modelSelector = ms
	m, cmd := m.foldResults(results)
	if wasOpen && !ms.IsOpen() {
		m = m.restoreFocus()
	}
	return m, cmd
}

// handleMCPInitKeys handles keyboard input when the MCP init overlay is open.
func (m Terminal) handleMCPInitKeys(msg KeyMsg) (Terminal, Cmd) {
	if msg.Chord() == keyCtrlG {
		return m, Batch(
			m.emitCommand(":"+commands.CommandNameMCPSkip),
			scheduleTick(),
		)
	}
	return m, nil
}

// handlePriorityOverlayKeys handles the highest-priority overlays that
// block all other interaction (confirm dialog, MCP init overlay).
func (m Terminal) handlePriorityOverlayKeys(msg KeyMsg) (Terminal, Cmd, bool) {
	if m.confirmOverlay.IsOpen() {
		tm, cmd := m.handleOverlayConfirm(msg)
		return tm, cmd, true
	}
	if m.mcpInitOverlay.IsOpen() {
		tm, cmd := m.handleMCPInitKeys(msg)
		return tm, cmd, true
	}
	return m, nil, false
}

// handleSelectorOverlayKeys handles selector-style overlays (theme, model,
// attachment, help) that are mutually exclusive.
func (m Terminal) handleSelectorOverlayKeys(msg KeyMsg) (Terminal, Cmd, bool) {
	if m.themeSelector.IsOpen() {
		tm, cmd := m.handleThemeSelectorKeys(msg)
		return tm, cmd, true
	}
	if m.modelSelector.IsOpen() {
		tm, cmd := m.handleOverlayModelSelector(msg)
		return tm, cmd, true
	}
	if m.attachmentOverlay.IsOpen() {
		aw := m.attachmentOverlay
		t := trackOverlay(aw)
		var results []Result
		aw, results = aw.Update(msg)
		m.attachmentOverlay = aw
		// Folding applies an AttachmentSelectedMsg — adding the file — before
		// the focus is restored, which is the order the result's meaning wants:
		// the selection lands, then the pane the user returns to is decided.
		var cmd Cmd
		m, cmd = m.foldResults(results)
		if t.JustClosed(aw) {
			m = m.restoreFocus()
		}
		return m, cmd, true
	}
	if m.helpOverlay.IsOpen() {
		hw := m.helpOverlay
		t := trackOverlay(hw)
		var results []Result
		hw, results = hw.Update(msg)
		m.helpOverlay = hw
		var cmd Cmd
		m, cmd = m.foldResults(results)
		if t.JustClosed(hw) {
			m = m.restoreFocus()
		}
		return m, cmd, true
	}
	return m, nil, false
}

// handleOverlayConfirm handles keyboard input when the confirm dialog is open.
func (m Terminal) handleOverlayConfirm(msg KeyMsg) (Terminal, Cmd) {
	cd, results := m.confirmOverlay.Update(msg)
	m.confirmOverlay = cd
	return m.foldResults(results)
}

// handleConfirmResult processes a ConfirmResult (triggered by ConfirmResultMsg).
func (m Terminal) handleConfirmResult(r *ConfirmResult) (Terminal, Cmd) {
	if r == nil {
		return m, nil
	}

	fromCmd := m.confirmFromCommand
	m.confirmFromCommand = false

	switch r.Kind {
	case ConfirmQuit:
		return m.handleConfirmQuit(r, fromCmd)
	case ConfirmCancel:
		return m.handleConfirmCancel(r, fromCmd)
	case ConfirmCancelSteering:
		return m.handleConfirmCancelSteering(r, fromCmd)
	case ConfirmTool:
		return m.handleConfirmTool(r, fromCmd)
	case ConfirmMCPAuth:
		return m.handleConfirmMCPAuth(r, fromCmd)
	case ConfirmQuitWaiting:
		return m.handleConfirmQuitWaiting(r)
	}
	return m, nil
}

// handleConfirmQuitWaiting handles the quit dialog's one action: canceling the
// task so the session can end now. The quit is already sent — there is nothing
// to confirm and nothing to undo — so this only stops the work, and the exit
// follows from the session's terminal frame like any other.
//
// The window comes back in its canceling phase, which takes no keys. Without
// that the next tick would reopen the same window and offer `c` again — for
// something that has already been sent.
func (m Terminal) handleConfirmQuitWaiting(r *ConfirmResult) (Terminal, Cmd) {
	if !r.Canceled {
		return m, nil
	}
	m.quitCancelSent = true
	return m, m.emitCommand(":" + commands.CommandNameCancel)
}

func (m Terminal) handleDisplayKeys(msg KeyMsg) (Terminal, Cmd) {
	var results []Result
	m.display, results = m.display.Update(msg)
	return m.foldResults(results)
}

// handleGlobalKeys handles global keyboard shortcuts.
func (m Terminal) handleGlobalKeys(msg KeyMsg) (Terminal, Cmd, bool) {
	switch msg.Chord() {
	case keyCtrlG:
		m = m.openConfirmCancel()
		m.confirmFromCommand = false
		return m, nil, true

	case keyCtrlS:
		tm, cmd := m.handleSaveKey()
		return tm, cmd, true

	case keyCtrlP:
		m = m.openModelSelector()
		return m, nil, true

	case keyCtrlT:
		m = m.openThemeSelector()
		return m, nil, true

	case keyCtrlL:
		// vi's own refresh key. ^R is vi's other spelling of the same command and
		// is deliberately not bound: one action, one key (see the count/alias rule
		// in docs/tui.md), and ^L is the one every vi-like editor has taught.
		tm, cmd := m.handleRedraw()
		return tm, cmd, true

	case keyF1:
		// F1 only. ^H is the terminal's own Delete-backwards (`Ctrl+Backspace`
		// arrives as it on hosts that send no modified arrow — see the attachment
		// picker's note) and vi's insert-mode backspace, so the help window is
		// reached with F1 or `:help` rather than with a key the prompt needs.
		m = m.openHelpOverlay()
		return m, nil, true
	}

	return m, nil, false
}

// handleSaveKey handles the Ctrl+S save shortcut.
// If no session file is bound, it focuses the input and inserts ":save "
// so the user can type a filename (same pattern as Ctrl+X for :fork).
// If a session file is bound, it submits the save command directly.
func (m Terminal) handleSaveKey() (Terminal, Cmd) {
	if m.appConfig.Cfg.Session == "" {
		m = m.focusPrompt()
		m.promptBox = m.promptBox.WithValue(":" + commands.CommandNameSave + " ")
		m.promptBox = m.promptBox.CaretEnd()
		m.display = m.display.updateContent()
		return m, nil
	}
	return m.submitCommand(commands.CommandNameSave, false)
}

// handleRedraw handles the Ctrl+L force-redraw shortcut.
//
// Returns a Cmd that delivers a forceRepaintMsg: when the event loop
// processes it, the Program clears both Program.lastView and the Screen
// frame caches, then re-renders the current view synchronously. This
// guarantees a full clear+repaint on the next terminal write — even
// when the view content is byte-identical to the previous frame (e.g.
// garbage on screen, terminal out of sync, emulator quirk).
//
// Replaces the previous two-layer approach:
//   - the old `\x1b[0m` content-suffix trick made the view bytes differ
//     to defeat the same-content check, which forced two diff renders
//     per Ctrl-L (one for adding the suffix, one for removing it on
//     the next toggle); and
//   - the synthetic ScreenSizeMsg trick relied on Screen.Resize clearing
//     lastContent, which worked but coupled redraw to resize handling.
//
// The single-message approach clears caches directly and produces
// exactly one full repaint per Ctrl-L.
func (m Terminal) handleRedraw() (Terminal, Cmd) {
	m.display = m.display.ForceContentDirty()
	m.display = m.display.updateContent()
	return m, ForceRepaintCmd()
}

// handlePromptKeys handles keys when the input field is focused.
// It processes submit, editor open, attachment, newline, and clear commands,
// then delegates unrecognized keys to PromptInput.
func (m Terminal) handlePromptKeys(msg KeyMsg) (Terminal, Cmd) {
	switch msg.Chord() {
	case keyEnter:
		return m.handleSubmit()
	case keyCtrlJ:
		// Ctrl+J inserts a line break instead of submitting. It is the
		// terminal-independent way to compose multi-line prompt text: on a
		// host without bracketed paste, the newlines of pasted text arrive as
		// this same byte (LF is Ctrl+J), so they land here as content rather
		// than as submissions. Enter keeps submitting — it is the byte the
		// Enter key produces, and nothing a user pastes can be confused with
		// it. See docs/tui.md → "Paste and terminal capability".
		m.promptBox = m.promptBox.InsertNewline()
		return m, nil
	case keyCtrlA:
		m = m.openAttachmentOverlay()
		return m, nil
	case keyCtrlC:
		m.promptBox = m.promptBox.WithValue("")
		m = m.clearAttachments()
		return m, nil
	}

	var results []Result
	m.promptBox, results = m.promptBox.Update(msg)
	return m.foldResults(results)
}

// ============================================================================
// Command Handling
// ============================================================================

// handleSubmit sends the current input as the prompt. It is what Enter does,
// and Shift+Enter does not reach here as a different key on most hosts: the
// line-break binding is Ctrl+J (see handlePromptKeys and docs/tui.md → "Paste and
// terminal capability"), which is the only byte that distinguishes the two
// intentions without asking the terminal for a capability it may not have.
func (m Terminal) handleSubmit() (Terminal, Cmd) {
	// The line's grammar decides what it is: a command never travels as prompt
	// text and prompt text never reaches the command path.
	sub := parseSubmission(m.promptBox.Value())
	if command, ok := sub.(CommandSubmission); ok {
		return m.handleCommand(command)
	}
	prompt, ok := sub.(PromptSubmission)
	if !ok {
		// parseSubmission returns exactly the two types above; defensive.
		return m, nil
	}

	// No refusal for a running task here: the prompt is sent anyway. The
	// session splices a prompt that arrives mid-task into that task at its
	// next step boundary (steering) and acknowledges it with a notice — or
	// refuses it with an SM error when its steering queue is full. Refusing
	// here, as this used to on m.inProgress, would keep steering out of the
	// TUI entirely: nothing would ever reach the session for it to steer with.
	// The cost is that a refused prompt leaves the input box with only that
	// error to show for it — see docs/tui.md ("Paste and terminal
	// capability") for how not to get there.

	// An empty box is a no-op: Enter there is a slip and nothing is what the user
	// meant. A draft that is only whitespace is not that — it was typed and pressed
	// on, and silence reads as a key that did not work, so it is refused out loud
	// and cleared, there being nothing in it to keep.
	if prompt.Text == "" && len(m.pendingAttachments) == 0 {
		if m.promptBox.Value() == "" {
			return m, nil
		}
		m.promptBox = m.promptBox.WithValue("")
		return m, func() Msg {
			return displayErrorMsg{message: "Nothing to send: the prompt is only whitespace."}
		}
	}

	// Capture resources, clear state, return Cmd for I/O
	attachments := m.pendingAttachments
	writer := m.sessionPipe
	m.promptBox = m.promptBox.WithValue("")
	m = m.clearAttachments()

	// Sending is a request to watch the answer, so the view goes back to the
	// live edge and follows. The view only: a send names no window, so the
	// window cursor stays where the reader put it (FollowView — `G` is the
	// gesture that also names one). Placed after the empty-prompt return above,
	// so Enter on an empty box moves nothing, and after the command branch, so
	// ":save" and friends leave the reader where they are. Before the Cmd runs,
	// too: a send that fails still puts its error where the reader can see it.
	m.display = m.display.FollowView()

	return m, Batch(
		submitCmd(writer, attachments, prompt.Text),
		scheduleTick(),
	)
}

// localCommand is one command the TUI answers itself.
//
// What a local command does not inherit is a rule about arguments: whether it
// takes them, and who reads them, is that command's own business, and run's
// third return says so — false means "not mine after all, the session answers
// this one". Two of the four below wrap a session command and defer when given
// arguments, because the session owns that shape and the usage line that
// refuses it; the other two have no session command behind them at all, so they
// answer for their own arguments (nobody else can) and can grow some the day
// they need them without this rule changing.
type localCommand struct {
	name string
	// help is the row the help list shows for this command, and it is set
	// exactly when the session has no command of that name: a wrapper's row is
	// the session's own, with the shape the session enforces, and a second one
	// would say the same thing twice. TestLocalCommandsCarryHelpTextExactlyWhen
	// TheSessionDoesNot keeps the two in step.
	help string
	run  func(m Terminal, sub CommandSubmission) (Terminal, Cmd, bool)
}

// localCommands is every command the TUI answers itself, in the order the help
// list shows them: a slice for the order, with localHandlers built from it for
// the lookup — the same shape as the session's own table (see
// internal/agent/command_registry.go), because it is the same kind of thing.
var localCommands = []localCommand{
	// Wrappers around a session command: they add the dialog and leave the
	// arguments to the session.
	{name: cmdQuit, run: localQuit},
	{name: cmdCancel, run: localCancel},
	// Controls the session has never heard of, so this table is also the only
	// place their help rows can come from.
	{name: cmdSuspend, help: "Suspend process", run: localSuspend},
	{name: cmdHelp, help: "Open help window", run: localHelp},
}

// localHandlers is localCommands indexed by name, built once. The two cannot
// disagree: the map is derived from the slice.
var localHandlers = func() map[string]localCommand {
	handlers := make(map[string]localCommand, len(localCommands))
	for _, lc := range localCommands {
		handlers[lc.name] = lc
	}
	return handlers
}()

// localQuit opens the quit confirmation. An argument makes the request the
// session's: ":quit foo" is a typo, and the session answers it with the usage
// line instead of this taking the session down.
func localQuit(m Terminal, sub CommandSubmission) (Terminal, Cmd, bool) {
	if sub.Args != "" {
		return m, nil, false
	}
	m = m.openConfirmQuit()
	m.confirmFromCommand = true
	return m, nil, true
}

// localCancel opens the cancel confirmation, on the same rule: typed with an
// argument (":cancel keep-steering") it is the user's own answer about the
// queued steering, and that shape is the session's to check.
func localCancel(m Terminal, sub CommandSubmission) (Terminal, Cmd, bool) {
	if sub.Args != "" {
		return m, nil, false
	}
	m = m.openConfirmCancel()
	m.confirmFromCommand = true
	return m, nil, true
}

// localSuspend releases the terminal to the shell. It has no session command
// behind it, so it answers for its own arguments: suspending on a word the user
// did not mean is worse than saying the command takes none.
func localSuspend(m Terminal, sub CommandSubmission) (Terminal, Cmd, bool) {
	m.promptBox = m.promptBox.WithValue("")
	if sub.Args != "" {
		return m, localRefusal(cmdSuspend), true
	}
	return m, Suspend, true
}

// localHelp opens the help window, on the same rule as localSuspend.
func localHelp(m Terminal, sub CommandSubmission) (Terminal, Cmd, bool) {
	m.promptBox = m.promptBox.WithValue("")
	if sub.Args != "" {
		return m, localRefusal(cmdHelp), true
	}
	m = m.openHelpOverlay()
	return m, nil, true
}

// localRefusal answers an adapter-local command given arguments it does not take.
// It is said here rather than by the session because these commands have no
// session command behind them — the vocabulary would refuse them as unknown, and
// "unknown command: help" is a lie about a command the user just used. The line
// is consumed like any other command's: a refusal that left it in the box would
// be the only one that did.
func localRefusal(name string) Cmd {
	return func() Msg { return displayErrorMsg{message: ":" + name + " takes no arguments"} }
}

// handleCommand processes a command line (the ":"-form, already parsed).
//
// The name is resolved through the short-form table first (commands.Canonical):
// this is the input boundary, the one place a typed word becomes a frame, so a
// nickname is resolved here and nowhere else. What the session sees — local
// handler or CI frame alike — is the canonical name.
//
// The TUI's own commands are looked up by name and nothing else, so a local
// command that takes arguments is a change inside its own run function. One that
// reports it did not handle the request — a wrapper given arguments — falls
// through to the session, which owns that shape.
func (m Terminal) handleCommand(sub CommandSubmission) (Terminal, Cmd) {
	name := commands.Canonical(sub.Name)

	if lc, ok := localHandlers[name]; ok {
		if next, cmd, mine := lc.run(m, sub); mine {
			return next, cmd
		}
	}

	// Everything else is the session's command, under its canonical name. The
	// raw line is kept as typed unless the name changed, so inner spacing in the
	// arguments survives.
	raw := sub.Raw
	if name != sub.Name {
		raw = name
		if sub.Args != "" {
			raw += " " + sub.Args
		}
	}
	return m.submitCommand(raw, true)
}

// submitCommand sends a command to the session and optionally clears input.
func (m Terminal) submitCommand(command string, clearInput bool) (Terminal, Cmd) {
	cmd := m.emitCommand(":" + command)
	if clearInput {
		m.promptBox = m.promptBox.WithValue("")
	}
	return m, Batch(cmd, scheduleTick())
}

// scheduleTick schedules one early refresh after a submit, so the user sees
// the result of submitting without waiting for the next beat of the periodic
// chain (up to TickInterval away).
//
// It must NOT deliver tickMsg: handleTick answers a tickMsg by arming the next
// beat, so a submit that did would leave a second, permanent 250ms chain
// behind — one per submit, for the life of the process. Measured before the
// split: one extra tickMsg doubled the rate (4.0/s → 8.0/s), four made it
// 20.0/s. submitTickMsg runs the same work and schedules nothing.
func scheduleTick() Cmd {
	return Tick(SubmitTickDelay, func(_ time.Time) Msg {
		return submitTickMsg{}
	})
}
