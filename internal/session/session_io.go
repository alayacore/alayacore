package session

// Session I/O: input pump, command handling, prompt processing.
//
// All command dispatching happens in the run() goroutine via
// handleInputMsg. Commands arrive as CI (command Input) frames — the
// input pump parses them into inputMsg but has no knowledge of command
// names and never touches session state. Results are written as CO
// (command Output) frames.
// This keeps the design simple: one goroutine owns everything,
// no split-path exceptions for :cancel / :tool-confirm / etc.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// ============================================================================
// Input pump — inputMsg, inputPump, handleInputFrame
//
// The input pump runs in its own goroutine, reading frames from the
// input stream and dispatching parsed messages (inputMsg) to the run()
// goroutine via inputMsgCh. It has no knowledge of command names and
// never touches session state — all command handling lives in run().
// ============================================================================

// inputMsg is one thing the input pump has to say to run().
//
// The five kinds are mutually exclusive, and saying so in the type is the point
// rather than a comment's: a struct of optionals let every combination compile,
// and handleInputMsg's if-cascade decided what a contradictory message meant by
// the order its checks happened to be written in. err and reject, for instance,
// are opposites — one is a frame that could not be read and has no id to answer
// to, the other a request that was read and has one — yet nothing stopped both
// from being set, and the cascade answered err and dropped the id.
//
// Which kind it is also decides which plane answers it. A command request gets a
// CO carrying its id, because the adapter can match that to what it sent. A frame
// that could not be read gets an SM error, because there is no id: a CI whose
// JSON cannot be read has precisely the part that could not be read.
type inputMsg interface {
	inputMsg()
}

// promptMsg is a user message: media parts plus an optional text part, combined
// by the pump as they arrive and flushed at UE or EOF.
type promptMsg struct {
	parts []chat.ContentPart
}

func (promptMsg) inputMsg() {}

// commandMsg is a command request, read in full and answerable: it carries the
// id the adapter will match the CO to.
type commandMsg struct {
	name      string // command name, no ':' prefix
	args      string // the command's argument string
	commandID string // adapter-generated, echoed in the CO result
}

func (commandMsg) inputMsg() {}

// rejectedMsg is a command request that was read but refused before dispatch
// (currently only a CI arriving with unsent content still staged). It has an id,
// so it is answered with a CO like any other command: the request exists even
// though the answer is no.
//
// It carries no name or argument text, because nothing reads them — the refusal
// is the whole answer. The struct this replaced did carry them, set at the one
// site that builds this case and read by nobody.
type rejectedMsg struct {
	commandID string
	why       *cmdErr
}

func (rejectedMsg) inputMsg() {}

// inputEndMsg is the CE frame: the adapter has no more input. It carries nothing
// else, and run() treats it exactly like the stream ending.
type inputEndMsg struct{}

func (inputEndMsg) inputMsg() {}

// frameErrorMsg is a frame-level failure: a malformed frame, a bad content frame,
// an unknown tag, or a CI whose JSON cannot be read. Reported as an SM error —
// the session plane — not as a CO, for the reason above.
type frameErrorMsg struct {
	err error
}

func (frameErrorMsg) inputMsg() {}

// inputPump runs in its own goroutine.  It reads frames from the input
// stream, builds inputMsg values, and sends them to inputMsgCh. It does NOT
// interpret commands or access session state — all of that lives in the run()
// goroutine.
//
// EOF is reported by closing inputMsgCh: a reader that ends (a pipe whose
// writer closed, a keyboard at Ctrl-D) is the adapter saying it has no more
// input, exactly like a CE frame, and run() treats the two identically.
//
// The reader is local to this goroutine, so it carries the bytes it has read
// ahead of the frame it returned without any synchronization.
//
// Nothing inside the session ends this goroutine. It returns when the stream
// ends, and the stream is closed by whoever holds the write end: Config.Input is
// an io.Reader, which has nothing to close. Every adapter releases its own once
// it has seen the session's terminal frame, so the pump leaves with them; a
// caller that drops the writer StartSession returns leaves this parked on a read
// for the life of the process. That is why run() does not wait for it — waiting
// would make the session's exit depend on a party it does not own.
func (s *Session) inputPump() {
	var staged []chat.ContentPart
	frames := wire.NewReader(s.Input)

	for {
		tag, value, err := frames.ReadFrame()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(staged) > 0 {
					s.inputMsgCh <- promptMsg{parts: staged}
				}
			} else {
				// A malformed frame: the bytes are not a frame and there is no
				// frame boundary to resynchronise on, so the message being staged
				// is not a message. Drop it and report — handleInputMsg writes an
				// SM error, so the adapter learns why the input stopped instead of
				// the session quietly going deaf. The stream is over at this
				// point, which is a session event, not a command result: there is
				// no CI to answer and no id to echo.
				s.inputMsgCh <- frameErrorMsg{err: fmt.Errorf("invalid frame: %w", err)}
			}
			close(s.inputMsgCh)
			return
		}
		staged = s.handleInputFrame(tag, value, staged)
	}
}

// handleInputFrame processes a single frame from the input stream.
// Returns the updated staged content (nil when staged content has been
// consumed by UE or discarded by an error). Content frames (UX, carrying
// text or media) are staged until UE or EOF. Command frames (CI)
// are sent immediately without staging. CE reports that the adapter has no
// more input — the same fact as EOF, on a stream that stays open — and
// flushes whatever is staged before it.
func (s *Session) handleInputFrame(tag, value string, staged []chat.ContentPart) []chat.ContentPart {
	switch tag {
	case wire.TagUserX:
		part, err := contentPartFromJSON(wire.TagUserX, []byte(value))
		if err != nil {
			s.inputMsgCh <- frameErrorMsg{err: fmt.Errorf("invalid content frame: %w", err)}
			return nil
		}
		if tp, ok := part.(*chat.TextPart); ok && tp.Text == "" {
			return staged // an empty text part contributes nothing
		}
		return append(staged, part)
	case wire.TagCommandIn:
		var cmd protocol.CmdMsg
		if err := json.Unmarshal([]byte(value), &cmd); err != nil {
			// The id is part of what could not be read, so there is nothing to
			// echo and no CO can be correlated: this is a frame-level failure and
			// goes out as an SM error (see frameErrorMsg).
			s.inputMsgCh <- frameErrorMsg{err: fmt.Errorf("invalid command frame: %w", err)}
			return staged
		}
		if cmd.CommandID == "" {
			// Readable but uncorrelatable. Running it would produce a side
			// effect the adapter could not match to anything it sent, and a CO
			// would carry the empty id this plane exists not to have — so the
			// frame is refused on the session plane instead.
			s.inputMsgCh <- frameErrorMsg{err: fmt.Errorf("command frame without command-id: %q", cmd.Name)}
			return staged
		}
		if len(staged) > 0 {
			// The request is readable, so it gets its answer: refusing it is
			// still a command result, and the adapter can correlate it.
			s.inputMsgCh <- rejectedMsg{
				commandID: cmd.CommandID,
				why:       &cmdErr{Code: protocol.ErrCodeRequestInvalidArgs, Message: "command can not be sent with staged content"},
			}
			return nil
		}
		s.inputMsgCh <- commandMsg{name: cmd.Name, args: cmd.Args, commandID: cmd.CommandID}
		return staged
	case wire.TagUserEnd:
		if len(staged) > 0 {
			s.inputMsgCh <- promptMsg{parts: staged}
		}
		return nil
	case wire.TagInputEnd:
		// The adapter has no more input. This is the same fact as EOF on the
		// stream, so it takes the same shape: whatever is staged is a complete
		// message first, and only then does the input end. The order cannot be
		// swapped — one goroutine sending on one channel is FIFO, so the prompt
		// is always dequeued before the end.
		if len(staged) > 0 {
			s.inputMsgCh <- promptMsg{parts: staged}
		}
		s.inputMsgCh <- inputEndMsg{}
		return nil
	default:
		s.inputMsgCh <- frameErrorMsg{err: fmt.Errorf("invalid input tag: %s", tag)}
		return nil
	}
}

// ============================================================================
// Registered command handlers — handleFork, handleToolConfirm/Decline
//
// These are registered in commandHandlers and dispatched by handleInputMsg.
// ============================================================================

// handleFork saves all content from the start of the session up to (and
// including) the content identified by history ID to a session file.
// The cut is then extended to keep every kept tool call's result with it, and a
// history whose pairing cannot be repaired is refused rather than written —
// see forkEndIndex.
func (s *Session) handleFork(values []string) (any, error) {
	// Two arguments: the history id, then the filename — and the filename is
	// everything after the id, because a path may contain spaces. The shape is
	// the definition's (commands.Defs: Token, Rest); the dispatcher has already
	// refused anything that does not match it and split the tail, so these are
	// the values it read — the path byte for byte, spaces and all.
	idStr, pathArg := values[0], values[1]

	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestInvalidArgs, Message: fmt.Sprintf("invalid history ID: %s", idStr)}
	}

	endIdx := forkEndIndex(s.Contents, id)
	if endIdx < 0 {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestNotFound, Message: fmt.Sprintf("no content found with history ID %d", id)}
	}

	// A call whose result exists nowhere cannot be completed by widening the
	// cut. When it trails the prefix (the shape a cancel leaves behind) the
	// existing cleaner removes it; when it sits mid-history the only honest
	// answer is to write nothing, because a file with an orphaned tool_use
	// loads fine and fails on the next prompt.
	prefix := cleanIncompleteToolInputs(s.Contents[:endIdx+1])
	if dangling := unpairedToolUse(prefix); dangling != "" {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestInvalidState,
			Message: fmt.Sprintf("cannot fork: tool call %q has no result in this session; fork at a point before it", dangling)}
	}

	path := config.ExpandPath(pathArg)
	if err := s.saveContentToFile(path, prefix); err != nil {
		return nil, &cmdErr{Code: protocol.ErrCodeIOWriteFailed, Message: fmt.Sprintf("failed to fork: %v", err)}
	}
	return map[string]any{"path": path, "count": len(prefix), "history-id": id}, nil
}

// unpairedToolUse returns the ID of the first tool call in parts that has no
// matching tool result, or "" when every call is paired.
func unpairedToolUse(parts []chat.ContentPart) string {
	calls, results := map[string]bool{}, map[string]bool{}
	var order []string
	for _, p := range parts {
		switch v := p.(type) {
		case *chat.ToolInputPart:
			if !calls[v.ID] {
				calls[v.ID] = true
				order = append(order, v.ID)
			}
		case *chat.ToolOutputPart:
			results[v.ID] = true
		}
	}
	for _, id := range order {
		if !results[id] {
			return id
		}
	}
	return ""
}

// forkEndIndex returns the index of the last content part that a fork at id
// must write, or -1 when no part carries that id.
//
// The requested entry is located by equality on the history ID and the prefix
// ends there, which can cut a tool call away from its result: a file ending in
// a tool_use with no tool_result loads without complaint and is rejected by the
// API on the *next* prompt — far from the action that caused it.
// cleanIncompleteToolInputs strips orphans from the tail only, so it cannot
// reach one that sits mid-history.
//
// So the cut is extended forward until every tool call inside the prefix also
// has its result inside it. This writes whole groups rather than halves of one:
// a step with two calls forked at the first yields both calls and both results,
// because the results of a message are emitted after all of its calls
// (call1, call2, result1, result2), so no earlier cut can pair the first call
// without reaching past the second. That is the "up to and including" promise
// kept rather than quietly narrowed — the named entry is always in the output.
func forkEndIndex(contents []chat.ContentPart, id uint64) int {
	end := -1
	for i, part := range contents {
		if part.GetHistoryID() == id {
			end = i
			break
		}
	}
	if end < 0 {
		return -1
	}

	for {
		calls, results := map[string]bool{}, map[string]bool{}
		for _, part := range contents[:end+1] {
			switch v := part.(type) {
			case *chat.ToolInputPart:
				calls[v.ID] = true
			case *chat.ToolOutputPart:
				results[v.ID] = true
			}
		}

		extended := false
		for i := end + 1; i < len(contents); i++ {
			if v, ok := contents[i].(*chat.ToolOutputPart); ok && calls[v.ID] && !results[v.ID] {
				end, extended = i, true
			}
		}
		if !extended {
			return end // every kept call has its kept result
		}
	}
}

// handleToolConfirmCmd processes a `:tool-confirm <id>` command.
// It looks up the per-tool confirmation channel and allows the tool.
func (s *Session) handleToolConfirmCmd(values []string) (any, error) {
	// The dispatcher has already refused anything but one argument (Defs:
	// Token("call-id")) and split it out, so this is the value it read.
	return s.resolveToolConfirm(values[0], true)
}

// handleToolDeclineCmd processes a `:tool-decline <id>` command.
// It looks up the per-tool confirmation channel and denies the tool.
func (s *Session) handleToolDeclineCmd(values []string) (any, error) {
	return s.resolveToolConfirm(values[0], false)
}

// resolveToolConfirm looks up the confirmation channel and sends the decision.
// toolCallID is the *tool* call's id (the value AF carries), not a command id:
// it arrives as this command's argument, and the CO result echoes it as
// "call-id" so the adapter can match the decision to the confirm prompt.
func (s *Session) resolveToolConfirm(toolCallID string, allowed bool) (any, error) {
	// run() owns the registry, so this is a plain read — no lock, because no other
	// goroutine touches the map. A tool call reaches it by asking.
	ch, ok := s.confirmChs[toolCallID]
	delete(s.confirmChs, toolCallID)

	if !ok {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestNotFound, Message: "No pending tool confirmation for " + toolCallID}
	}

	ch <- allowed
	return map[string]any{"call-id": toolCallID}, nil
}

// cleanupConfirmChannels removes any leftover tool-confirmation channels after
// a task finishes.
//
// It is a backstop, not the mechanism. Confirm selects on the task's
// context, so a wait nobody answers ends there and deletes its own entry — the
// ordinary path leaves nothing behind. What this still catches is the narrow
// case where a prompt was registered and its waiter never reached the select,
// which is why the sweep stays rather than goes: a leaked entry denies every
// later call under that id.
//
// Must be called from the run() goroutine after the task has completed.
// By then every confirmation goroutine has already sent its result (the
// loop's result-collection loop blocks until then), so no live goroutine
// can be waiting on a removed channel — entries are simply dropped, never
// signaled.
func (s *Session) cleanupConfirmChannels() {
	if len(s.confirmChs) == 0 {
		return
	}
	for id := range s.confirmChs {
		delete(s.confirmChs, id)
	}
}

// ============================================================================
// Command dispatch — handleInputMsg
//
// handleInputMsg is the central dispatcher for all incoming messages. It
// runs in the run() goroutine and routes each inputMsg to the appropriate
// handler based on whether it's a command or a regular prompt.
// ============================================================================

// The two refusal reasons callers must tell apart by value, via errors.Is: one
// is a reason to *hold* a prompt (the session is not ready yet, which passes),
// the other a reason to report it (there is nowhere to put it). beginTask has
// two further exits — quitting and loop-initialization failure — that need no
// such distinction.
var (
	// errMCPNotReady: MCP initialization has not settled, so the tool list is
	// incomplete. Transient — the prompt waits for readiness instead of being
	// refused. The code stays state-mcp-not-ready for wire compatibility.
	errMCPNotReady = &cmdErr{Code: protocol.ErrCodeStateMCPNotReady,
		Message: "MCP servers are still initializing or OAuth authorization is pending. " +
			"Please wait for initialization to complete."}

	// errTaskBusy: a task is already running. Accepting a second one would
	// need a queue, which this session does not have.
	errTaskBusy = &cmdErr{Code: protocol.ErrCodeStateBusy,
		Message: "A task is already running. Wait for it to complete or cancel it."}
)

// beginTask checks preconditions, reserves the task slot, and creates a
// cancellable context for a new task. Reserving the slot is also where the
// running state is announced to the adapter — see the comment at the
// sendSystemInfo call. commandID labels the task when it was started by an
// async command (:continue/:summarize); pass "" for a prompt. Returns an error
// (wrapped as cmdErr where meaningful) if the task cannot start; callers decide
// how to report it (CO for task commands, SM error for normal prompts).
func (s *Session) beginTask(commandID string) (context.Context, error) {
	// :quit has been accepted: the session is on its way out and must not
	// take on work it would drop.
	if s.quitting {
		return nil, &cmdErr{Code: protocol.ErrCodeStateShuttingDown, Message: "the session is shutting down"}
	}
	// Before the session is ready (MCP init pending), the tool list is
	// incomplete. Sending an LLM request would produce a response without
	// MCP tools, and the subsequent loop reset (when MCP init completes)
	// would invalidate the provider's cache. beginTask only runs after
	// run() has started, so the phase is Initializing or Ready here.
	if s.state != StateReady {
		return nil, errMCPNotReady
	}
	if s.activeTask != nil {
		return nil, errTaskBusy
	}
	if err := s.ensureLoopInitialized(); err != nil {
		return nil, err
	}
	// WithCancelCause, not WithCancel: the reason a task stopped travels with the
	// cancellation, so whoever unwinds it can say who stopped it. A bare
	// cancel says only "this ended", and the difference between a person
	// asking for the stop and a teardown is what decides the sentence a
	// cut call is answered with.
	taskCtx, taskCancel := context.WithCancelCause(s.sessionCtx)
	s.activeTask = &taskHandle{cancel: taskCancel, step: 0, commandID: commandID}
	// This task owns the steering queue afresh: a cancel that drained the
	// previous task's queue (cancelSteering) must not suppress this task's
	// deferred discard. See steeringSettled.
	s.steeringSettled = false
	// Clear the previous task's final speed: a new task has produced no step,
	// so neither the frame below nor any later one may carry the run that just
	// ended. Doing it here — rather than at step 1 — is what makes a summarize
	// (which never reaches a step) clear it too.
	s.lastStepTPS = 0
	s.lastTTFTMS = 0

	// Announce the running state, here rather than at the spawn sites: setting
	// activeTask is the one thing every task start must do (the BUSY gate,
	// cancellation and completion all read it), so a new entry point cannot
	// forget the broadcast by forgetting some second helper.
	//
	// The frame is required, not decorative. Task status otherwise reaches the
	// adapter only on step boundaries (stepStartEvent/contextTokensEvent →
	// sendSystemInfo). A summarize suppresses the boundary events that would
	// open a step (processPrompt runs as a summarizeCall), and its lone
	// contextTokensEvent arrives only once the round trip is over — so for
	// essentially the whole summarize the adapter would read the session as
	// idle, and the status bar's indicator would sit on the idle glyph instead
	// of spinning. (The task-start auto-summarize runs before the task's first
	// step event and has the same gap.)
	s.sendSystemInfo(systemInfoTask)
	return taskCtx, nil
}

// startTaskCommand starts an async task command (:continue/:summarize).
// It replies CO immediately — {"status":"started"} on acceptance, or an
// error if the task cannot start. Task completion is reported via the task
// message carrying the command ID (see sendTaskMsg).
//
// The CO is written after beginTask's running-state frame. Accepting the
// command and starting the task are one event; the two frames are its
// projections onto the control plane (CO) and the state plane (SM), and their
// interleaving is not part of the contract (adapter-guide → "Async task
// commands").
func (s *Session) startTaskCommand(commandID string, run func(context.Context)) {
	ctx, err := s.beginTask(commandID)
	if err != nil {
		s.writeCmdResult(commandID, nil, err)
		return
	}
	s.writeCmdResult(commandID, map[string]any{"status": "started"}, nil)
	go run(ctx)
}

// currentReasoningLevel asks run() for the level a task is about to send with.
//
// For callers on the task goroutine. run() answers from the field it owns, so
// this is a hand-off rather than a read: the level a request is built from is
// the level in force when the question is asked, which is the promise
// :reasoning-level-set makes.
//
// A session that has ended answers 0 rather than blocking. The caller is
// building a request for a task that is being torn down, so the request will not
// be sent, and a level that cannot be had is not worth waiting for one that
// cannot be given.
func (s *Session) currentReasoningLevel() int {
	req := reasoningLevelReq{reply: make(chan int, 1)}
	select {
	case s.askCh <- req:
		return <-req.reply
	case <-s.sessionCtx.Done():
		return 0
	}
}

// submitPrompt takes a user prompt and starts it, steers with it, or holds it.
//
// Three outcomes, and the difference between them is the point:
//
//   - The session is idle: the prompt starts a task.
//   - A task is in flight: the prompt is spliced into that task at its next
//     step boundary (steering — see session_steering.go) instead of being
//     refused. A plain BUSY here would cost the user a cancel plus a wasted
//     task for every correction.
//   - The session cannot start a task at all: refused. A *stage* it is passing
//     through — MCP initialization — is not a refusal but a hold: the adapter
//     has no way to know when that stage ends, and a client that submitted its
//     only prompt and then hit EOF has no way to retry.
//
// The holding place is a single slot, not a queue: while it is occupied there
// is nothing in flight, so a prompt that arrives on top of it can only mean a
// client that wants two tasks at once — refused, as it always was.
func (s *Session) submitPrompt(parts []chat.ContentPart) {
	ctx, err := s.beginTask("")
	switch {
	case err == nil:
		go s.runTaskNormal(ctx, parts)
	case errors.Is(err, errMCPNotReady) && s.pending == nil:
		s.pending = parts
		s.writeNotice("prompt deferred until MCP initialization completes")
	case errors.Is(err, errTaskBusy):
		// A task is running: steer it rather than refuse. Only a full steering
		// queue is refused, and the refusal carries its own reason — the generic
		// BUSY text ("a task is already running") names a condition that is not
		// why THIS prompt was refused.
		if !s.queueSteering(parts) {
			s.writeSteering(protocol.SteeringRefused, "",
				"Too many prompts are already queued for the running task; this one was not queued. Wait for it to continue, or cancel it.")
			return
		}
		// Accepted: say so. Nothing else tells the user their words were taken.
		// They reach the transcript at the task's next step boundary, where they
		// are spliced in and echoed — a whole tool call away, or not at all if
		// the task ends first.
		s.writeSteering(protocol.SteeringQueued, "",
			"steering queued — delivered into the running task, or as your next prompt")
	default:
		s.writeError(err.Error()) // MCP slot already taken, or a permanent failure
	}
}

// startDeferredPrompt starts the prompt that was held back until the session
// became ready.
//
// Invariant: pending != nil implies the phase is not StateReady, and
// syncState is the only place that transition happens — so this runs at most
// once, and only after the ready frame has been written.
func (s *Session) startDeferredPrompt() {
	if s.pending == nil {
		return
	}
	parts := s.pending
	s.pending = nil
	ctx, err := s.beginTask("")
	if err != nil {
		// Unreachable: the slot is only filled while the session is not ready,
		// and this runs on the transition out of that state.
		s.writeError(err.Error())
		return
	}
	go s.runTaskNormal(ctx, parts)
}

// handleInputMsg processes one message from the input pump. Called from the
// run() goroutine.
//
// Which kind arrives decides which plane answers it, and the switch is that
// decision in one place — the shape handleTaskEvent and answerAsk already have.
// The if-cascade this replaces reached the same answers by the sequence its
// checks happened to be written in, so a message setting two of them got the
// first answer and had the rest dropped without a word.
func (s *Session) handleInputMsg(msg inputMsg) {
	switch m := msg.(type) {
	case inputEndMsg:
		// The adapter is done sending prompts. Whatever it sent before this
		// was already handled (one goroutine, one channel, FIFO), so all that
		// is left is to stop accepting new work and let run() finish what it
		// already took on.
		s.inputEnded = true

	case frameErrorMsg:
		// Frame-level failures go to the session plane, not the command plane.
		// A CO answers exactly one command request, and none of these is one: a
		// malformed frame, a bad content frame, an unknown tag. A CI whose JSON
		// cannot be read lands here too — its id is precisely the part that
		// could not be read, so a CO would be a frame no adapter could match to
		// anything it sent.
		s.writeError(m.err.Error())

	case rejectedMsg:
		// A readable command request that was refused before dispatch still gets
		// its CO: the request exists, the id is there to echo, and the adapter
		// can match the refusal to what it sent.
		s.writeCmdResult(m.commandID, nil, m.why)

	case promptMsg:
		s.submitPrompt(m.parts)

	case commandMsg:
		s.dispatchCommand(m)
	}
}

// dispatchCommand runs one command request through the vocabulary, the argument
// declarations and the registry. Split out because the switch above is the list
// of what can arrive, and this is the length of what one of them costs.
func (s *Session) dispatchCommand(msg commandMsg) {
	// command dispatch. A CI frame carries the command name and its argument
	// text separately; a short form (:q) resolves to its canonical name here,
	// before anything looks a command up — which words name a command is the
	// vocabulary package's business, not the dispatcher's.
	name := commands.Canonical(msg.name)
	args := msg.args
	if name == "" {
		s.writeCmdResult(msg.commandID, nil, &cmdErr{Code: protocol.ErrCodeRequestInvalidArgs, Message: "empty command"})
		return
	}

	// A command accepts exactly the arguments its definition declares. Too few,
	// too many, or a word where the rest of the line was expected is a typo, and
	// silently reading it as something else hides the mistake. The shape lives
	// in commands.Defs, which is also where the usage line an adapter shows
	// comes from, so the check and the prose cannot drift apart.
	//
	// This is also the only place the tail is read: the values it produces are
	// what a handler receives, so no handler holds the argument text and no
	// second reading exists to disagree with the declaration.
	var values []string
	def, declared := commands.DefinitionOf(name)
	if declared {
		shaped := false
		if values, shaped = def.Split(args); !shaped {
			s.writeCmdResult(msg.commandID, nil, &cmdErr{Code: protocol.ErrCodeRequestInvalidArgs, Message: commands.UsageLine(def.Name)})
			return
		}
	}

	// Task commands — :continue and :summarize start a task goroutine.
	// CO replies immediately ({"status":"started"} or an error); task
	// completion is correlated via the task message's command-id. They are
	// dispatched here rather than through the registry because they write their
	// own CO: the ack must be on the wire before the goroutine that answers
	// asynchronously is started (see startTaskCommand).
	switch name {
	case commands.CommandNameContinue:
		s.startTaskCommand(msg.commandID, s.runTaskContinue)
		return
	case commands.CommandNameSummarize:
		s.startTaskCommand(msg.commandID, s.runTaskSummarize)
		return
	}

	handler, ok := commandHandlers[name]
	if !ok {
		s.writeCmdResult(msg.commandID, nil, &cmdErr{Code: protocol.ErrCodeRequestUnknownCommand, Message: fmt.Sprintf("unknown command: %s", msg.name)})
		return
	}
	// A handler whose command has no declaration would be handed no values at
	// all. The registry and commands.Defs are asserted to be the same set, so
	// this is a bug rather than a case; naming it beats indexing nil.
	if !declared {
		s.writeCmdResult(msg.commandID, nil, &cmdErr{Code: protocol.ErrCodeInternalUnclassified,
			Message: "command " + name + " has a handler but no entry in commands.Defs"})
		return
	}

	s.execCommand(msg.commandID, handler, values)
}

// execCommand runs a registered command handler and writes its CO result.
// The handler is synchronous (runs in the run() goroutine), so the command ID
// is passed directly and never needs to be stored on the Session.
func (s *Session) execCommand(commandID string, handler commandHandler, values []string) {
	result, err := handler(s, values)
	s.writeCmdResult(commandID, result, err)
}

// ============================================================================
// Model commands — handleModelSet, handleModelLoad
//
// These commands manage model configuration: switching the active model, and
// reloading it from the config file. The config file is the only writer's
// target — there is no command that takes a model list from the wire, so an
// adapter that edits models edits model.conf and sends :model-load.
// ============================================================================

// checkModelManager is a shared preamble for model handlers. Returns the
// model manager, or a cmdErr if it is not initialized.
func (s *Session) checkModelManager() (*modelManager, error) {
	mm := s.modelService.manager
	if mm == nil {
		return nil, &cmdErr{Code: protocol.ErrCodeInternalNotInitialized, Message: "model manager not initialized"}
	}
	return mm, nil
}

func (s *Session) handleModelSet(values []string) (any, error) {
	mm, err := s.checkModelManager()
	if err != nil {
		return nil, err
	}

	modelID, err := strconv.Atoi(values[0])
	if err != nil {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestInvalidArgs, Message: fmt.Sprintf("model-set: invalid model ID: %s", values[0])}
	}
	model := mm.getModel(modelID)
	if model == nil {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestModelUnknown, Message: fmt.Sprintf("model-set: model not found: %d", modelID)}
	}

	// Build and publish the provider and loop before touching the active
	// model or persisting the preference: a failed build must leave the
	// session exactly as it was. Doing it the other way round leaves a broken
	// model active on a failure — and saved for the next start, where it fails
	// the first prompt.
	if err := s.modelService.SwitchModel(model, s.BaseTools, s.SystemPrompt, s.ExtraSystemPrompt, s.MaxSteps); err != nil {
		return nil, &cmdErr{Code: protocol.ErrCodeConfigModelFailed, Message: "Failed to switch model: " + err.Error()}
	}

	if err := mm.setActive(modelID); err != nil {
		return nil, &cmdErr{Code: protocol.ErrCodeConfigModelFailed, Message: err.Error()}
	}

	// Persist the switch. Sessions with a file-specified model store the
	// preference in-memory (saved to the session file on :save), while
	// sessions without one write to the global runtime.conf.
	var persistErr error
	if s.SessionFile != "" {
		s.modelService.sessionMetaModel = model.Name
	} else if rm := s.modelService.runtimeMgr; rm != nil {
		persistErr = rm.setActiveModel(model.Name)
	}

	s.announceModelSwitch(model)
	if persistErr != nil {
		return nil, &cmdErr{Code: protocol.ErrCodeIOWriteFailed, Message: fmt.Sprintf("Failed to persist model switch: %v", persistErr)}
	}
	return map[string]any{"active-id": modelID, "active-name": model.Name}, nil
}

func (s *Session) handleModelLoad() (any, error) {
	mm, err := s.checkModelManager()
	if err != nil {
		return nil, err
	}

	path := mm.getFilePath()
	if path == "" {
		return nil, &cmdErr{Code: protocol.ErrCodeConfigMissing, Message: "no model file path configured"}
	}

	if err := mm.loadFromFile(path); err != nil {
		return nil, &cmdErr{Code: protocol.ErrCodeIOReadFailed, Message: fmt.Sprintf("model-load: failed to load models: %v", err)}
	}

	// The loaded models are applied before the rejection is reported: the user
	// needs the errors to fix the config.
	s.modelService.ResolveActiveModel()
	if model := mm.getActive(); model != nil {
		if err := s.SwitchModel(model); err != nil {
			return nil, &cmdErr{Code: protocol.ErrCodeConfigModelFailed, Message: "Failed to reinitialize model after reload: " + err.Error()}
		}
	}
	s.sendModelListMsg()

	if msgs := mm.getLoadErrors(); len(msgs) > 0 {
		return nil, &cmdErr{Code: protocol.ErrCodeConfigModelInvalid, Message: strings.Join(msgs, "; ")}
	}
	return map[string]any{"models": mm.getModels()}, nil
}

// ============================================================================
// Configuration commands — handleReasoningLevelSet, handleVideoConfig, handleThemeSet
//
// These commands let the user adjust session-level settings such as
// reasoning effort, video encoding parameters, and the active theme.
// ============================================================================

func (s *Session) handleReasoningLevelSet(values []string) (any, error) {
	level, err := strconv.Atoi(values[0])
	if err != nil || level < config.ReasoningLevelOff || level > config.ReasoningLevelMax {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestInvalidArgs, Message: commands.UsageLine(commands.CommandNameReasoningLevelSet)}
	}
	s.SetReasoningLevel(level)
	return map[string]any{"level": level}, nil
}

// handleVideoConfig sets the default video FPS and resolution applied to videos
// ingested from now on. The shape is the declaration's (commands.Defs: Token,
// Token); what the two values mean is not:
//
//	fps: frames per second (positive number, e.g. 2, or 0.5 for one frame every
//	     two seconds); the provider's limits are its own
//	res: 0=default, 1=max
func (s *Session) handleVideoConfig(values []string) (any, error) {
	// The dispatcher has already checked the shape and split it; what is left to
	// reject is a value that is not a number in range.
	usage := commands.UsageLine(commands.CommandNameVideoConfigSet)
	fps, err := strconv.ParseFloat(values[0], 64)
	if err != nil || !(fps > 0) || math.IsInf(fps, 0) {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestInvalidArgs, Message: usage}
	}
	res, err := strconv.Atoi(values[1])
	if err != nil || res < 0 || res > 1 {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestInvalidArgs, Message: usage}
	}
	s.modelService.SetVideoConfig(fps, res)
	return map[string]any{"fps": fps, "res": res}, nil
}

// handleThemeSet sets the active theme, persists it to runtime config,
// and sends updated system info so adapters receive the full theme data.
// Rejected with UNAVAILABLE when NoTheme is set (non-TUI modes).
func (s *Session) handleThemeSet(values []string) (any, error) {
	if s.NoTheme {
		return nil, &cmdErr{Code: protocol.ErrCodeConfigUnsupported, Message: "theme management is not available in this mode"}
	}
	// ":theme-set <name>" — the name is the whole tail: a theme is named by its
	// file (my theme.conf → "my theme"), so inner spaces are part of the name and
	// the surrounding whitespace the dispatcher trimmed is not.
	name := values[0]

	// Validate that the theme exists before persisting.
	if s.ThemesFolder != "" {
		themePath := filepath.Join(s.ThemesFolder, name+".conf")
		// Only a missing file is NOT_FOUND. Any other stat failure means the
		// theme cannot be checked — and applying it would leave the name active
		// in the runtime config while the UI kept its old colors, because the
		// adapter resolves a theme by looking it up in the list it was sent.
		if _, err := os.Stat(themePath); err != nil {
			if os.IsNotExist(err) {
				return nil, &cmdErr{Code: protocol.ErrCodeRequestNotFound, Message: fmt.Sprintf("Theme %q not found", name)}
			}
			return nil, &cmdErr{Code: protocol.ErrCodeIOReadFailed, Message: fmt.Sprintf("Cannot read theme %q: %v", name, err)}
		}
	}

	var persistErr error
	if s.modelService.runtimeMgr != nil {
		persistErr = s.modelService.runtimeMgr.setActiveTheme(name)
	}
	s.sendSystemInfo(systemInfoTheme)
	if persistErr != nil {
		return nil, &cmdErr{Code: protocol.ErrCodeIOWriteFailed, Message: fmt.Sprintf("Failed to persist theme switch: %v", persistErr)}
	}
	return map[string]any{"name": name}, nil
}

// ============================================================================
// MCP commands — handleMCPSkip, handleMCPAuthorize, handleMCPDecline
//
// These commands manage MCP server lifecycle: cancel initialization,
// confirm an OAuth authorization code, or decline an authorization request.
//
// None of the three needs a gate, and the reason outlived the gate: while a task
// runs the session is Ready, which is the same condition that makes "MCP
// initialization is not in progress" the answer, so there is never a pending
// authorization to act on. The initializer they hand the answer to is built for
// the crossing — SendAuthCodeResult posts to the goroutine waiting in
// runOAuthForServer — so a busy check here would only have replaced the accurate
// state-not-in-progress with "a task is running", which is not why.
// ============================================================================

// handleMCPSkip handles the :mcp-skip command.
// Called when the user presses Ctrl+G (init overlay or globally) or types
// the command directly. Cancels the entire MCP initialization.
func (s *Session) handleMCPSkip() (any, error) {
	if err := s.checkMCPReady(); err != nil {
		return nil, err
	}
	s.mcpService.Cancel()
	return nil, nil
}

// checkMCPReady is a shared preamble for MCP handlers that need to
// verify MCP is configured and initializing.
func (s *Session) checkMCPReady() error {
	if !s.mcpService.HasInit() {
		return &cmdErr{Code: protocol.ErrCodeConfigMissing, Message: "No MCP servers configured."}
	}
	if s.mcpService.IsReady() {
		return &cmdErr{Code: protocol.ErrCodeStateNotInProgress, Message: "MCP initialization is not in progress."}
	}
	return nil
}

// handleMCPAuthorize handles the :mcp-authorize command.
//
// The optional 4th argument is the RFC 9207 `iss` parameter from the
// authorization response. It is only available on the automatic callback
// path; the manual path (pasting a code from the browser) omits it,
// in which case issuer validation is skipped unless the authorization
// server advertises mandatory support.
func (s *Session) handleMCPAuthorize(values []string) (any, error) {
	// Three tokens, or four with the optional iss — the dispatcher refused every
	// other count (Defs) and split these out, the absent iss included.
	if err := s.checkMCPReady(); err != nil {
		return nil, err
	}

	server := values[0]
	code, redirectURI, iss := values[1], values[2], values[3]
	if !s.mcpService.SendAuthCodeResult(server, code, redirectURI, iss) {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestNotFound, Message: fmt.Sprintf("No pending authorization for MCP server %q.", server)}
	}
	return map[string]any{"server": server}, nil
}

// handleMCPDecline declines the pending authorization for one MCP server, the
// command's one argument (commands.Defs: Token("server"), which the dispatcher
// has already checked and split).
func (s *Session) handleMCPDecline(values []string) (any, error) {
	if err := s.checkMCPReady(); err != nil {
		return nil, err
	}

	server := values[0]
	if !s.mcpService.SendAuthCodeResult(server, "", "", "") {
		return nil, &cmdErr{Code: protocol.ErrCodeRequestNotFound, Message: fmt.Sprintf("No pending authorization for MCP server %q.", server)}
	}
	return map[string]any{"server": server}, nil
}

// ============================================================================
// Session management — saveSession, cancelTask
//
// saveSession persists the current conversation to a file.
// cancelTask aborts the currently running task (if any).
// ============================================================================

func (s *Session) saveSession(values []string) (any, error) {
	// ":save [filename]" — the filename is the whole tail, and the surrounding
	// whitespace the dispatcher trimmed is not part of it: "…alaya " names a file
	// the user can see, not one ending in a space.
	filename := values[0]

	var path string
	if filename == "" {
		if s.SessionFile == "" {
			return nil, &cmdErr{Code: protocol.ErrCodeConfigMissing, Message: "no session file set"}
		}
		path = s.SessionFile
	} else {
		path = config.ExpandPath(filename)
	}

	if err := s.saveContentToFile(path, s.Contents); err != nil {
		return nil, &cmdErr{Code: protocol.ErrCodeIOWriteFailed, Message: fmt.Sprintf("failed to save session: %v", err)}
	}
	return map[string]any{"path": path}, nil
}

// handleQuit handles the :quit command. It asks the session to end: the
// deferred prompt is dropped, no new work is accepted, and run() returns as
// soon as nothing is in flight — a task already running still finishes.
// Idempotent.
func (s *Session) handleQuit() (any, error) {
	s.quitting = true
	if s.pending != nil {
		// A prompt held for MCP readiness will not run: the session is leaving.
		// Its deferral was announced, so its loss is too — a drop is never
		// silent.
		s.pending = nil
		s.writeNotice("prompt dropped — the session is quitting")
	}
	return nil, nil
}

// cancelSteeringFate reads :cancel's one optional argument. The dispatcher has
// already checked the shape (commands.Defs: one optional token); what is left to
// reject is a word the command does not declare. The bare form is the dropped
// queue — the behavior :cancel has always had, and the one an adapter's
// keybinding and a SIGINT handler can express, since neither carries arguments.
func cancelSteeringFate(values []string) (steeringOnCancel, error) {
	switch values[0] {
	case "":
		return dropQueuedSteering, nil
	case commands.CancelArgKeepSteering:
		return keepQueuedSteering, nil
	}
	return dropQueuedSteering, &cmdErr{Code: protocol.ErrCodeRequestInvalidArgs,
		Message: commands.UsageLine(commands.CommandNameCancel)}
}

func (s *Session) cancelTask(fate steeringOnCancel) (any, error) {
	// A prompt accepted but not started: canceling it means dropping it, and
	// then there is nothing in flight for run() to wait for. The drop is
	// announced, like every other.
	//
	// No steering fate to settle here: nothing is ever queued while a prompt is
	// held (beginTask refuses on the not-ready state before it reaches the busy
	// check that queues words), so the queue is empty by construction.
	if s.pending != nil {
		s.pending = nil
		s.writeNotice("prompt dropped — it was canceled before it could start")
		return nil, nil
	}
	if s.activeTask != nil {
		if s.activeTask.cancel != nil {
			// Canceling means stop, so by default anything the user steered into
			// the task being canceled goes with it: leaving it queued would start
			// a new task on its own the instant this one unwinds, which is a
			// stop button that keeps going. The user is told, because the words
			// are theirs to retype.
			//
			// Unless the user said to keep them (:cancel keep-steering): then the
			// queue is left alone and deliverLeftoverSteering runs it as the next
			// prompt, reporting it "delivered". The task starts because the user
			// asked for the words, which is the whole difference between that and
			// the stop button.
			//
			// Either way only what is queued at this instant is settled. A prompt
			// that arrives after the cancel is a fresh intent — "cancel, then
			// type what I actually wanted" is an ordinary sequence, and swallowing
			// it would be the silent loss this rule exists to avoid.
			//
			// What the task goroutine has already spliced is not here to take,
			// and is not dropped: those words were sent to the model and echoed
			// to the adapter, so they are part of the conversation. A cancel
			// stops the task; it cannot unsend what the model was given (see
			// session_steering.go).
			//
			// The queue is settled *before* the task's context is canceled. The
			// cancel wakes the task goroutine, whose deferred discard settles the
			// queue when steeringSettled is not yet set — a kept batch would be
			// dropped there and a dropped one reported "failed" instead of
			// "canceled", and cancelSteering would arrive at an empty queue. The
			// two are one event, and this order makes the cancel's decision the
			// only one made.
			dropped := s.cancelSteering(fate)
			s.cancelRunningTask()
			if dropped {
				s.writeSteering(protocol.SteeringDropped, protocol.SteeringDroppedCanceled,
					"steering dropped — the task was canceled before it was delivered")
			}
			return nil, nil
		}
	}
	return nil, &cmdErr{Code: protocol.ErrCodeStateNothingToCancel, Message: "nothing to cancel"}
}

// CancelTask aborts the currently running task, if any. Safe to call from
// any goroutine: the request is one run() answers, like the other two it
// answers (see ask). Returns true if a task was running and was canceled,
// false if there was nothing to cancel or the session has already exited.
// Used by the plainio/terseio SIGINT handlers — the
// frame input pipe cannot carry a CI frame after the adapter closed it at
// EOF, so cancellation must not depend on the pipe.
//
// It drops the steering queue, always: a signal carries no arguments, and a
// keystroke that also commits the queued words to a new task is not a stop. The
// keep form is the command's (:cancel keep-steering) and stays there.
func (s *Session) CancelTask() bool {
	done := make(chan bool, 1)
	select {
	case s.askCh <- cancelReq{reply: done}:
	case <-s.sessionCtx.Done():
		return false
	}
	select {
	case ok := <-done:
		return ok
	case <-s.sessionCtx.Done():
		return false
	}
}
