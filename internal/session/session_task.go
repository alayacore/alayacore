package session

// Session task execution: processing prompts through the loop,
// auto-summarization, and cleaning incomplete tool calls.
//
// The main event loop lives in session_loop.go.
// I/O (input pump, command dispatch) lives in session_io.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// ============================================================================
// Core: processPrompt
//
// The central function that walks a conversation through the loop. All task
// goroutines (runTaskNormal, runTaskContinue, runTaskSummarize) ultimately call
// this function.
//
// The deltaWriter, the event handlers (renderBlock, writeToolResult, Confirm,
// etc.), and cleanIncompleteToolInputs below are its direct dependencies.
// ============================================================================

// promptKind says which of the two things processPrompt has been asked to do.
// They share this function because they share almost everything — the same
// stream, the same multi-step tool loop, the same event handling — but they are
// different jobs, and the difference is not a detail this code may forget:
//
//   - userPrompt is the task behind the user's own words. Its progress belongs
//     on the adapter's status bar, its history is the conversation's, and it is
//     the only kind that may take the user's steering.
//   - summarizeCall is a summarize — :summarize, the auto-summarize at the
//     start of a task, or the one a full context triggers between steps. It
//     drives the same loop (it can even call tools), but its result never
//     becomes the conversation: it replaces the history or is thrown away. So
//     nothing about it is published, and it must keep its hands off the user's
//     words.
//
// Both are tasks (both cross `in-progress`), which is why "task" has no
// second word: what distinguishes them is the kind, and every sentence that
// needs to say which says kind.
//
// Named rather than a bare bool because the value is read at the call site,
// where "false" says only "do not publish steps" — one of the three things it
// actually means.
type promptKind int

const (
	userPrompt promptKind = iota
	summarizeCall
)

// processPrompt walks the conversation through the loop, handling the events
// it reports: what to draw, what to publish, and what a finished step
// contributes. Returns the full response contents and total output token usage.
//
// kind decides what the call is given, and everything it is given follows from
// that one answer (see promptKind): a userPrompt publishes its step progress
// (stepStartEvent/stepStatsEvent for the status bar, and a stepFinishEvent
// delta per step so :save/:fork see in-progress task content) and may rewrite
// the history it is about to send — that is where a mid-task compaction and the
// user's steering are spliced in. A summarizeCall gets none of that: publishing
// its steps would move the displayed step and blank the speed mid-task, its
// internals (prompt, response, and any tool calls of its own) must not
// transiently pollute Contents, and it must not compact again or take steering
// into a history that will be discarded.
func (s *Session) processPrompt(ctx context.Context, history []chat.ContentPart, kind promptKind) ([]chat.ContentPart, int64, error) {
	// Everything the walk reports and everything the task has produced lives on
	// one value (see taskEvents). This function is the shape of the call: which
	// kind it is, what boundary it gets, and what comes back.
	ev := &taskEvents{
		s:    s,
		dw:   &deltaWriter{s: s},
		kind: kind,
		// The model this task runs on, taken once. The loop lives inside this
		// one loop, so a switch published mid-task cannot change the model under a
		// step: the task finishes on the model it started with, and the window its
		// threshold checks compare against is that same model's — which is why the
		// snapshot carries both (see modelRuntime).
		rt:  s.currentRuntime(),
		rec: newStepRecord(history),
	}

	// A userPrompt gets a step boundary; a summarize does not. The boundary is
	// what rewrites the history between steps (compact, splice in steering) and
	// what lets a cut step be resumed — see chat.Prepare for why one implies the
	// other, and for why a summarize that discarded its history would spend a
	// continuation on words nobody would ever read.
	var prepare chat.Prepare
	if kind == userPrompt {
		prepare = ev.beforeSend
	}

	if _, err := ev.rt.loop.Run(ctx, history, ev.handle, prepare); err != nil {
		// The parts appended to the step that failed were sent and echoed at the
		// append, so they are already part of the adapter's conversation. Put
		// them in the returned Contents too, on the history they were sent with;
		// without this the adapter holds a window whose ID nothing resolves
		// (stepRecord.salvaged covers which history that is and why it is
		// neither what the steps produced nor the caller's).
		if salvaged := ev.rec.salvaged(); salvaged != nil {
			ev.full = salvaged
		}
		return ev.full, ev.tokens, err
	}

	return ev.full, ev.tokens, nil
}

// ============================================================================
// processPrompt Dependencies: deltaWriter, frame helpers, event handlers
// ============================================================================

// stepUserParts returns the user parts a step's request must be sent with: the
// user's steering if any is waiting, and otherwise the synthetic "Continue" a
// compaction's replacement needs. The second return says which — true only for
// the user's steering, the case a boundary reports as a delivered batch.
// It is empty when the boundary needs neither, which is the ordinary case.
//
// The rule behind the second case is that a request must not end on an
// assistant message: Anthropic rejects one — that shape is prefill, and its
// current models answer a 400 — and on a model that still accepts one it means
// "keep writing this message", where the model may keep writing the summary
// instead of resuming the work. A compaction's replacement ends on the assistant
// summary, so it needs the trailing user message; a boundary that did not
// compact ends on the tool results the model just asked for, and needs nothing.
func (s *Session) stepUserParts(contents []chat.ContentPart) (parts []chat.ContentPart, steering bool) {
	if p := s.askSteering(); len(p) > 0 {
		return p, true
	}
	if len(contents) > 0 && contents[len(contents)-1].GetRole() == chat.RoleAssistant {
		return []chat.ContentPart{&chat.TextPart{Text: "Continue"}}, false
	}
	return nil, false
}

// spliceUserParts prepares the user parts being appended to the step about to
// be sent, and returns them for the caller to append to the request: it fits
// oversized attachments, gives each part the user role, numbers it, and echoes
// it to the adapter. It is the whole of their admission, and it is the same
// treatment a fresh prompt gets in runTaskNormal — fit, role, number, echo — at
// the same point in the life of the parts: before the request that carries them
// is built.
//
// Two things arrive through it: a batch of the user's steering, and the
// synthetic "Continue" a compaction's replacement needs so the request does not
// end on an assistant message (see taskEvents.beforeSend). They are the same kind of
// thing to everything downstream — a user part appended at a boundary — and
// living in one place is what keeps them from diverging.
//
// It runs at the boundary and not at the step's finish, for two reasons. The
// adapter renders windows in the order their frames arrive
// (WindowBuffer.AppendOrUpdate appends), so an echo deferred to the step's
// StepDone would land after the very answer the words steered — the prompt shown under
// the reasoning it caused. And the parts are in the request from this moment, so
// they are in the conversation from this moment: a step that then fails cannot
// take back what the model was already sent.
//
// The role is set here and not left to the caller: each provider groups the
// history by role and attaches that role to its wire messages, so a part whose
// role is still unset goes out as an empty-role message and the API rejects the
// whole request.
func (s *Session) spliceUserParts(parts []chat.ContentPart) []chat.ContentPart {
	parts = chat.ShrinkImages(parts)
	for _, part := range parts {
		s.finalizeUserPart(part)
	}
	return parts
}

// finalizeUserPart is the single place a user part is finished and echoed: it
// assigns the role, takes its time from the session's clock (the echo frame
// carries the same value), resolves the video default (so the part carries its
// own fps/res and serialization never consults global state), numbers it, and
// writes the echo frame. Doing all of it here is what keeps the echoed shape
// and the stored shape from drifting apart.
func (s *Session) finalizeUserPart(part chat.ContentPart) {
	part.SetRole(chat.RoleUser)
	part.SetTime(s.now())
	s.applyVideoDefault(part)
	id := s.histIncAndGet()
	part.SetHistoryID(id)
	if tag, body, err := contentPartJSON(part, wireID(id)); err == nil && tag != "" {
		s.writeFrame(tag, body)
	}
}

// applyVideoDefault fills a video that carries no settings of its own with the
// session default pair, so the part's serialization is a pure function of the
// part. "No settings" is the zero pair — fps and res both unset. A video that
// carries either field keeps both exactly as given: res without fps is a video
// at whatever sampling rate the provider defaults to and the resolution it
// named, not a preset that forgot to say fps, so the default must not overwrite
// it. Tool results nest their content, so it recurses.
func (s *Session) applyVideoDefault(part chat.ContentPart) {
	switch v := part.(type) {
	case *chat.VideoPart:
		if v.FPS == 0 && v.Res == 0 && s.modelService != nil {
			// One load for the pair: :video-config-set can land while a task runs,
			// so the task goroutine can be filling in a video while run() swaps the
			// default, and two reads could pair the new fps with the old res.
			d := s.modelService.VideoConfig()
			v.FPS, v.Res = d.FPS, d.Res
		}
	case *chat.ToolOutputPart:
		for _, sub := range v.Output {
			s.applyVideoDefault(sub)
		}
	}
}

// applyVideoDefaults finishes a freshly assembled set of parts before they are
// handed to run(): each video that carries no settings of its own takes the
// session's current default (see applyVideoDefault).
//
// Times are not set here: every part already carries its own — a streamed
// block's from the assembler at its first appearance, a tool result's from
// newToolOutput at the moment the tool ended, a user part's from
// finalizeUserPart, the summary's rebuilt parts from summarizeContents — and
// each is the same value that part's frames carried, so what an adapter was
// shown live is what the record holds.
//
// It must run in the goroutine that OWNS the parts, before they are handed to
// run() — that is taskEvents.stepFinished, in the task goroutine. Writing after the
// handoff would race the other goroutine reading the part back, and every
// reader below serialization must see a part that is already complete: a later
// serialization reads only the part and never consults live state.
func (s *Session) applyVideoDefaults(parts []chat.ContentPart) {
	for _, p := range parts {
		s.applyVideoDefault(p)
	}
}

// deltaWriter turns a delta into its frame. It writes through the session rather
// than to a writer of its own, because the queue and its single writer are what
// keep two frames from interleaving — see sharedState.outFrameCh and writeLoop,
// the goroutine that owns Output. Delta frames are ephemeral and are never
// persisted.
type deltaWriter struct {
	s *Session
}

// handleContentDelta writes an Ax (assistant content delta) frame. The content
// kind (text vs reasoning) travels in the JSON, since the tag no longer names it.
func (dw *deltaWriter) handleContentDelta(kind, text string, historyID uint64) error {
	body, err := marshalContentBody(protocol.ContentMeta{ID: wireID(historyID)}, protocol.ContentItem{Type: kind, Text: text})
	if err != nil {
		return err
	}
	return dw.s.wireFrame(wire.TagAssistantXDelta, body)
}

func (dw *deltaWriter) handleToolInputDelta(toolCallID, delta string, historyID uint64) error {
	data, err := json.Marshal(protocol.ToolInputDeltaData{
		CallID:      toolCallID,
		Delta:       delta,
		ContentMeta: protocol.ContentMeta{ID: wireID(historyID)},
	})
	if err != nil {
		return fmt.Errorf("failed to marshal tool input delta: %w", err)
	}
	return dw.s.wireFrame(wire.TagAssistantFDelta, string(data))
}

// handleToolOutputDelta writes a TagUserFDelta (Uf) frame carrying an
// ephemeral tool result preview snapshot. Display-only: frames may be
// dropped or coalesced; the authoritative result arrives via UF.
func (dw *deltaWriter) handleToolOutputDelta(toolCallID, text string, historyID uint64) error {
	data, err := json.Marshal(protocol.ToolOutputDeltaData{
		CallID:      toolCallID,
		Text:        text,
		ContentMeta: protocol.ContentMeta{ID: wireID(historyID)},
	})
	if err != nil {
		return fmt.Errorf("failed to marshal tool output delta: %w", err)
	}
	return dw.s.wireFrame(wire.TagUserFDelta, string(data))
}

// Confirm asks about one tool call and waits for the answer.
//
// It is the session's half of chat.Confirmer. The wait ends three ways and only
// one of them is the user answering:
//
//   - the answer arrives, through :tool-confirm or :tool-decline
//   - the task's context ends, which is what a cancel and a teardown both do
//   - the output broke, or a second call is already waiting under this id
//
// The context is what makes a wait endable. A bare channel would leave a task
// that ended with an answer outstanding parked until the session noticed and
// swept the pending answers up behind it. Selecting on ctx makes cancellation
// the mechanism and the sweep a backstop.
//
// A second request for an id already waiting is denied here rather than queued:
// the one command the plane has, :tool-confirm <call-id>, cannot tell two calls
// sharing an id apart, so answering the shown one must not release the other —
// and overwriting its channel would park that goroutine forever.
func (s *Session) Confirm(ctx context.Context, req chat.ToolConfirmRequest) (bool, error) {
	// Ask nothing once this call's context is done: the session is ending, so
	// nobody is left to answer, and the frame asking would go to a reader that
	// is not there. The wait below already ends on the same context — checking
	// here only saves registering a question that can never be answered.
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	default:
	}

	ch := make(chan bool, 1)
	accepted := make(chan bool, 1)
	select {
	case s.askCh <- confirmReq{callID: req.ID, waiting: ch, reply: accepted}:
		if !<-accepted {
			return false, nil
		}
	case <-s.runDoneCh:
		return false, nil
	}

	if err := s.wireSystemMsg(protocol.ToolConfirmMsg{CallID: req.ID}); err != nil {
		s.abandonOutput()
		// Nobody is waiting on this any more, so the registry does not need the
		// entry either — and whether resolveToolConfirm got there first does not
		// change the answer: this call is returning false either way.
		s.forgetConfirm(req.ID)
		return false, nil
	}

	select {
	case allowed := <-ch:
		return allowed, nil
	case <-ctx.Done():
		// Nobody will answer this now. Drop it so a later call under the same
		// id is not denied by a prompt that is no longer on any screen.
		s.forgetConfirm(req.ID)
		return false, ctx.Err()
	}
}

// forgetConfirm removes a call's entry from the registry, which run() owns.
//
// It waits for run() to have removed it, which is what the mutex used to give
// for free by making the removal atomic with the check.
func (s *Session) forgetConfirm(callID string) {
	done := make(chan struct{})
	select {
	case s.askCh <- confirmReq{callID: callID, done: done}:
		<-done
	case <-s.runDoneCh:
	}
}

// NeedsConfirm reports whether a tool was named in --tool-confirm.
func (s *Session) NeedsConfirm(name string) bool {
	if s.toolConfirmSet == nil {
		return false
	}
	_, ok := s.toolConfirmSet[name]
	return ok
}

// writeToolResult renders one tool call's answer as its UF frame.
//
// The parts are already finalized — video defaults were applied where the part
// was built, and the time on it is the moment the tool ended. So this only
// serializes and writes; nothing here decides what the result says.
func (s *Session) writeToolResult(e chat.ToolResult) error {
	for _, part := range e.Parts {
		s.applyVideoDefault(part)
	}
	data, err := marshalToolOutputBody(s.wireMeta(e.ID, e.At), e.CallID, e.Parts, e.IsError)
	if err != nil {
		return fmt.Errorf("failed to marshal tool output: %w", err)
	}
	s.writeFrame(wire.TagUserF, data)
	return nil
}

// renderBlock turns one block event into the frames an adapter needs.
//
// It is one switch where there were six handlers, and the switch is the whole
// of the decision: which frame a block's open, fragment or close becomes. The
// loop reports what happened and this decides what to show, which is the
// division the frame protocol already assumes (the session owns the wire, the
// loop owns the stream).
//
// Deltas go through dw and the authoritative frames through writeFrame, and
// the two are deliberately different: a delta is ephemeral, so a failure to
// write one travels back as this function's error and ends the step, while a
// failure on an authoritative frame marks the output broken and cancels the
// session. Whether a delta is sent at all is decided here, so --no-delta is one
// condition in one place.
func (s *Session) renderBlock(dw *deltaWriter, ev chat.Event) error {
	{
		switch e := ev.(type) {
		case chat.BlockOpen:
			switch e.Kind {
			case chat.BlockText:
				return s.writeContentFrame(protocol.TypeText, "", e.ID, e.At)
			case chat.BlockReasoning:
				return s.writeContentFrame(protocol.TypeReasoning, "", e.ID, e.At)
			case chat.BlockToolInput:
				return s.writeToolInputFrame(e.CallID, e.Name, nil, e.ID, e.At)
			}

		case chat.BlockDelta:
			if s.NoDelta {
				return nil
			}
			switch e.Kind {
			case chat.BlockText:
				return dw.handleContentDelta(protocol.TypeText, e.Text, e.ID)
			case chat.BlockReasoning:
				return dw.handleContentDelta(protocol.TypeReasoning, e.Text, e.ID)
			case chat.BlockToolInput:
				return dw.handleToolInputDelta(e.CallID, e.Text, e.ID)
			}

		case chat.BlockClose:
			switch e.Kind {
			case chat.BlockText:
				return s.writeContentFrame(protocol.TypeText, s.closeText(e.Text), e.ID, e.At)
			case chat.BlockReasoning:
				return s.writeContentFrame(protocol.TypeReasoning, s.closeText(e.Text), e.ID, e.At)
			case chat.BlockToolInput:
				return s.writeToolInputFrame(e.CallID, "", e.Input, e.ID, e.At)
			}
		}
	}
	return nil
}

// closeText is the body a text or reasoning block's closing frame carries: the
// whole of it when deltas never delivered it, empty when they did — the close
// is then a terminator, and the content is one a client already has.
func (s *Session) closeText(text string) string {
	if s.NoDelta {
		return text
	}
	return ""
}

// writeContentFrame writes an AX content frame: a block's opening frame (no
// text), its authoritative completion (text when there were no fragments), or,
// with deltas on, both in their empty form. at is the block's time.
func (s *Session) writeContentFrame(kind, text string, historyID uint64, at time.Time) error {
	body, err := marshalContentBody(s.wireMeta(historyID, at), protocol.ContentItem{Type: kind, Text: text})
	if err != nil {
		return err
	}
	s.writeFrame(wire.TagAssistantX, body)
	return nil
}

// writeToolInputFrame writes an AF frame for a tool call: the call's opening
// (its name, no arguments yet) or its completion (its arguments, no name). One
// call, one time — at is the moment the call's block opened, and both frames
// carry it, so a window and the part that answers it cannot disagree.
func (s *Session) writeToolInputFrame(callID, name string, input json.RawMessage, historyID uint64, at time.Time) error {
	data, err := marshalToolInputBody(s.wireMeta(historyID, at), callID, name, input)
	if err != nil {
		return fmt.Errorf("failed to marshal tool input frame: %w", err)
	}
	s.writeFrame(wire.TagAssistantF, data)
	return nil
}

// handleRetry tells the adapter that a transient provider failure is being
// handled — a rate limit, an overload, a gateway blip, a dropped connection, or a
// stream that was cut and is about to be continued — so it is visible while it
// happens instead of looking like a hang. It is deliberately a notice, not an
// error: the task has not failed. Only when every attempt is exhausted does the
// ordinary error path (writeError / the final failed step) report a failure.
func (s *Session) handleRetry(n chat.RetryNotice) error {
	s.writeNoticef("%s — retrying in %s (retry %d/%d)",
		n.Reason, n.Wait.Round(time.Second), n.Retry, n.MaxRetries)
	return nil
}

// handleUnfinishedToolCalls tells the user what a stopped task left unanswered.
//
// It is worth saying because the alternative is silence about a possible change
// to their files: the step ended without waiting for its calls, and a tool call
// that cannot be interrupted may still be finishing — and may still write. The
// count is what they would otherwise have to go and check.
//
// It does not say who stopped the task. The step reports this whenever its
// context ended without a wait — a person's cancel, a session teardown, a failed
// write to the adapter — and only the first is theirs, so the notice states the
// count and leaves the cause to whoever knows it.
//
// The wording follows the count: "left without a result", not "were still
// running" — chat.Unfinished says what the count covers.
func (s *Session) handleUnfinishedToolCalls(count int) error {
	word, verb := "call", "was"
	if count != 1 {
		word, verb = "calls", "were"
	}
	s.writeNoticef("%d tool %s %s left without a result; any still running may "+
		"still complete and write", count, word, verb)
	return nil
}

// cleanIncompleteToolInputs removes orphaned tool calls from the end of
// the content slice: the model announced calls and the step ended before the
// loop ran them. A cancel is the common way to get there, not the only one —
// a stream cut mid-answer leaves the same shape. Only the most recent
// assistant content parts can have orphaned calls; earlier steps are already
// complete.
func cleanIncompleteToolInputs(contents []chat.ContentPart) []chat.ContentPart {
	if len(contents) == 0 {
		return contents
	}

	lastIdx := len(contents) - 1
	for lastIdx >= 0 && contents[lastIdx].GetRole() != chat.RoleAssistant {
		lastIdx--
	}
	if lastIdx < 0 {
		return contents
	}

	// If there are ToolOutputParts after the last assistant segment,
	// the tools were actually executed — keep everything.
	for _, part := range contents[lastIdx+1:] {
		if _, ok := part.(*chat.ToolOutputPart); ok {
			return contents
		}
	}

	startIdx := lastIdx
	for startIdx > 0 && contents[startIdx-1].GetRole() == chat.RoleAssistant {
		startIdx--
	}

	hasToolCalls := false
	for _, part := range contents[startIdx : lastIdx+1] {
		if _, ok := part.(*chat.ToolInputPart); ok {
			hasToolCalls = true
			break
		}
	}
	if !hasToolCalls {
		return contents
	}

	filtered := make([]chat.ContentPart, 0, len(contents))
	filtered = append(filtered, contents[:startIdx]...)
	for _, part := range contents[startIdx : lastIdx+1] {
		if _, ok := part.(*chat.ToolInputPart); !ok {
			filtered = append(filtered, part)
		}
	}
	filtered = append(filtered, contents[lastIdx+1:]...)

	return filtered
}

// ============================================================================
// Summarization (built on processPrompt)
// ============================================================================

// summarizeRetryPrompt is the user part appended to the summarize request when
// the model answered with no summary text. It names what was missing and what
// the retry must produce; the summarize prompt is still in front of it.
//
// The retry is the original request, not the failed attempt's history: that
// history would make the retry larger than the request that just fit, and a
// summarize must not become the oversized request the --auto-summarize
// threshold exists to prevent (docs/context-tracking.md → "Limits").
const summarizeRetryPrompt = "Your previous reply contained no summary text. Write the summary now: the sections requested above, in full, as text. Do not call tools."

// summarizeAnswer sends one summarize request and reports what came back: its
// text, whether it carried any, and the tokens the step reported. A reply with no
// text and a reply with no answer at all (chat.ErrNoAnswer) are the same answer to
// this question, and the caller's corrective retry is what both of them get.
// Any other failure is returned.
func (s *Session) summarizeAnswer(ctx context.Context, history []chat.ContentPart) (string, int64, bool, error) {
	full, tokens, err := s.processPrompt(ctx, history, summarizeCall)
	if errors.Is(err, chat.ErrNoAnswer) {
		return "", tokens, false, nil
	}
	if err != nil {
		return "", tokens, false, err
	}
	text, ok := summaryText(full[len(history):])
	return text, tokens, ok, nil
}

// summarizeContents appends the summarize prompt, calls processPrompt,
// and formats the response as a summary request + the assistant's summary.
// On any failure, returns the original contents (without the prompt).
func (s *Session) summarizeContents(ctx context.Context, contents []chat.ContentPart) ([]chat.ContentPart, error) {
	// Build and append the summarize prompt. It is an instruction to the model,
	// not words the user wrote, so it is never echoed as a user tag: it is not
	// part of Contents (the callers discard it on failure and the summary
	// replaces it on success), and an ID advertised to the adapter that no
	// record holds is one :fork cannot resolve. The notice frames around the
	// summarize already say it is happening. It still takes a history ID, like
	// every finalized part.
	promptPart := &chat.TextPart{Text: summarizePrompt}
	promptPart.SetHistoryID(s.histIncAndGet())
	promptPart.SetRole(chat.RoleUser)

	// Send the conversation (with the prompt) to the LLM. The prompt is
	// appended to a copy: `contents` belongs to the caller (for a mid-task
	// summarize it is the loop's working history), and append into its
	// spare capacity would write past the caller's length into a backing array
	// the loop keeps appending to.
	promptContents := make([]chat.ContentPart, len(contents), len(contents)+1)
	copy(promptContents, contents)
	promptContents = append(promptContents, promptPart)
	text, outputTokens, ok, err := s.summarizeAnswer(ctx, promptContents)
	if err != nil {
		return contents, err
	}
	if !ok {
		// The summarize is answered by the same model that drives the task, so it
		// can end without text. One corrective retry, not a loop, and the failed
		// attempt's response is not carried — see docs/context-tracking.md →
		// "When the model writes no summary text".
		s.writeNotice("Summarization produced no text; retrying once")
		retryPart := &chat.TextPart{Text: summarizeRetryPrompt}
		retryPart.SetHistoryID(s.histIncAndGet())
		retryPart.SetRole(chat.RoleUser)
		retryContents := make([]chat.ContentPart, len(promptContents), len(promptContents)+1)
		copy(retryContents, promptContents)
		retryContents = append(retryContents, retryPart)
		text, outputTokens, ok, err = s.summarizeAnswer(ctx, retryContents)
		if err != nil {
			return contents, err
		}
	}
	if !ok {
		return contents, fmt.Errorf("summarization produced no text")
	}

	// Build the summarized conversation: the request the summary answers, as a
	// user message, followed by the summary itself.
	//
	// The user message is structural, not decoration. The summary is an assistant
	// message, so without a task in front of it the compacted history would
	// open on an assistant message — and the summary cannot move to the user
	// side instead, because the next user part (the resuming prompt, or the
	// trailing resume task) would then group into the same task as the summary
	// and bury the instruction inside it.
	//
	// Its text is the request the model actually answered: calling it "Continue"
	// would name an instruction nobody gave — the summary answers "summarize the
	// conversation", not "continue" — and collide with the resume task, which is
	// the only other thing that word means here.
	result := make([]chat.ContentPart, 0, 2)
	now := s.now()
	requestID := s.histIncAndGet()
	result = append(result, &chat.TextPart{
		Text: "Summarize the conversation so far.",
		ContentPartMeta: chat.ContentPartMeta{
			HistoryID: requestID,
			Role:      chat.RoleUser,
			Time:      now,
		},
	})
	summaryID := s.histIncAndGet()
	result = append(result, &chat.TextPart{
		Text: text,
		ContentPartMeta: chat.ContentPartMeta{
			HistoryID: summaryID,
			Role:      chat.RoleAssistant,
			Time:      now,
		},
	})
	if outputTokens > 0 {
		s.sendEvent(setContextTokensEvent{Tokens: outputTokens})
	}
	// The compacted parts are new records like any other, and they never went
	// through a frame (the summarize request was not echoed, and its streamed
	// text is discarded): their time is taken here, at the moment they are
	// built, from the session's clock — before they are handed to run() in the
	// goroutine that owns them. Without it a reloaded summary would carry no
	// time.
	s.applyVideoDefaults(result)
	s.writeNotice("Summarized conversation")
	return result, nil
}

// summaryText returns the summary a summarize response carries, if any.
//
// It reads the response's *final step*: the parts after the last tool result.
// A tool result ends the step that asked for it, so text before it belongs to
// an earlier step, where it was a preamble to that step's tool call and not the
// answer. Promoting such a preamble to the summary would replace the
// conversation with a sentence about the work instead of the work.
//
// Within that step the text need not be the last part: block layout is the
// provider's to declare, and a provider that declares none leaves the record in
// arrival order, so an answer can precede the reasoning that produced it —
// requiring the last part to be text would discard that answer as "no text".
//
// Every non-empty text part of the final step is kept, in order: a step that
// wrote the answer in pieces (or resumed after an interleaved reasoning block)
// said all of it, and dropping the earlier pieces would silently shorten the
// summary. Whitespace-only text does not count as text — accepting it would
// replace the conversation with nothing, and the pre-summarize backup would be
// the only way back.
func summaryText(parts []chat.ContentPart) (string, bool) {
	start := 0
	for i, p := range parts {
		if _, ok := p.(*chat.ToolOutputPart); ok {
			start = i + 1
		}
	}
	texts := make([]string, 0, len(parts))
	for _, p := range parts[start:] {
		tp, ok := p.(*chat.TextPart)
		if !ok || tp.Role != chat.RoleAssistant || strings.TrimSpace(tp.Text) == "" {
			continue
		}
		texts = append(texts, tp.Text)
	}
	if len(texts) == 0 {
		return "", false
	}
	return strings.Join(texts, "\n"), true
}

// shouldAutoSummarize returns true when auto-summarization is enabled and
// the current context tokens exceed s.AutoSummarize of the configured limit.
func (s *Session) shouldAutoSummarize() bool {
	return s.exceedsAutoSummarizeThreshold(s.contextLimit(), s.ContextTokens)
}

// exceedsAutoSummarizeThreshold reports whether tokens is at or above the
// configured --auto-summarize percentage of the context limit. It is the one
// predicate behind both trigger points: the start of a task (shouldAutoSummarize)
// and each step of a running one (taskEvents.beforeSend). 0 disables it.
func (s *Session) exceedsAutoSummarizeThreshold(limit, tokens int64) bool {
	return s.AutoSummarize > 0 && limit > 0 && tokens > 0 &&
		tokens >= limit*int64(s.AutoSummarize)/100
}

// summarizeBackup saves a timestamped backup of the current session contents
// before summarization. Silently skips if no session file is configured.
// Failures are reported as system errors — without the backup the original
// conversation is unrecoverable after summarization.
//
// contextTokens is the size to record in the backup's metadata. It is passed in
// rather than read from s.ContextTokens: a mid-task caller runs on the task
// goroutine, which does not own that field (run() writes it concurrently). The
// task-start callers pass their own snapshot.
//
// The reasoning level is asked for rather than read, for the same reason and by
// the same route the providers use — every caller of this is on the task
// goroutine, and run() owns the field.
//
// The timestamp carries sub-second precision because a single task can now
// summarize more than once; a seconds-only timestamp would make the second backup
// silently overwrite the first.
func (s *Session) summarizeBackup(contents []chat.ContentPart, contextTokens int64) {
	if s.SessionFile == "" {
		return
	}
	ext := filepath.Ext(s.SessionFile)
	base := strings.TrimSuffix(s.SessionFile, ext)
	backupPath := fmt.Sprintf("%s-%s%s", base, time.Now().Format("20060102150405.000000000"), ext)
	if err := s.saveContentToFileWithContext(backupPath, contents, contextTokens, s.currentReasoningLevel()); err != nil {
		s.writeErrorf("Failed to create pre-summarize backup: %v", err)
	} else {
		s.writeNoticef("Pre-summarize backup saved to %s", backupPath)
	}
}

// doAutoSummarize logs progress notifications and triggers summarization.
// Called synchronously from runTaskNormal and runTaskContinue when the context
// is near the token limit — it must complete before the user's task is
// processed, and the task does not proceed if it fails.
//
// On success the conversation has been replaced by the summary. On failure it
// returns the error and the caller ends the task rather than sending a request
// the --auto-summarize threshold exists to prevent (see taskEvents.beforeSend for the
// same rule mid-task). The uncompressed history is returned unchanged and stays
// the session's, so nothing is lost.
func (s *Session) doAutoSummarize(ctx context.Context, contents []chat.ContentPart) ([]chat.ContentPart, error) {
	limit := s.contextLimit()
	usage := float64(s.ContextTokens) * 100 / float64(limit)
	s.writeNoticef("Context usage at %d/%d tokens (%.0f%%). Auto-summarizing...",
		s.ContextTokens, limit, usage)

	// Task-start: no step of this task has run, so s.ContextTokens is ours to
	// read (run() wrote it before this goroutine started, and will not write it
	// again until this task sends its first event).
	s.summarizeBackup(contents, s.ContextTokens)
	s.writeNotice("Summarizing conversation...")

	result, err := s.summarizeContents(ctx, contents)
	if err != nil {
		return contents, err
	}

	// Success: the conversation was replaced by the summary. Publish the
	// replacement so :save during the task sees the compressed form. The
	// clone transfers ownership: run() keeps this slice, while the task
	// goroutine keeps appending to its own copy below.
	s.sendEvent(contentsReplacedEvent{Contents: cloneParts(result)})
	return result, nil
}

// autoSummarizationError is a failed mid-task compaction as an error value: its
// Error text follows Go's error-string convention (lowercase, no display
// prefix, ST1005), while writeTaskError adds the sentence the adapter shows.
// Unwrap keeps the underlying failure reachable for errors.Is/errors.As.
type autoSummarizationError struct {
	err error
}

func (e *autoSummarizationError) Error() string {
	return "auto-summarization failed: " + e.err.Error()
}

func (e *autoSummarizationError) Unwrap() error { return e.err }

// autoSummarizationFailed is the user-facing sentence for every
// auto-summarization failure — the two task-start paths and the mid-task one.
func autoSummarizationFailed(err error) string {
	return "Auto-summarization failed: " + err.Error()
}

// compactForContinuation summarizes the conversation between two loop steps
// and returns the compacted history to continue from.
//
// It is the mid-task counterpart of doAutoSummarize. The history it is given
// ends with a tool result the model asked for and has not yet acted on; the
// summarize prompt is appended after it, so the model reads that result — and
// the whole task — and folds them into the summary. The compacted history
// replaces the conversation and the loop continues from it, which is why no
// tool result is discarded: it was folded into the summary by the model that
// saw it.
//
// contextTokens is the caller's own view of the context size (the task-local
// count processPrompt keeps). It is passed, not read from s.ContextTokens,
// because this runs on the task goroutine while run() is writing that field.
//
// On failure it returns the error, which ends the task: the caller must not
// continue on the uncompressed history (see taskEvents.beforeSend for why).
func (s *Session) compactForContinuation(ctx context.Context, contents []chat.ContentPart, contextTokens int64) ([]chat.ContentPart, error) {
	s.writeNotice("Context limit reached. Summarizing to continue...")
	s.summarizeBackup(contents, contextTokens)

	result, err := s.summarizeContents(ctx, contents)
	if err != nil {
		return nil, err
	}
	// The replacement is [summary request (user), summary (assistant)], and it
	// ends on the assistant. The trailing user message that fixes that is added by
	// the caller — see stepUserParts, which is where the rule lives because that
	// is the one place that knows whether the user's own words are arriving to
	// end the request instead.
	//
	// Publish the replacement so :save during the task saves the compacted form.
	s.sendEvent(contentsReplacedEvent{Contents: cloneParts(result)})
	return result, nil
}

// ============================================================================
// Task goroutines — runTaskNormal, runTaskContinue, runTaskSummarize
//
// These three functions are the entry points for task goroutines. Each is
// started right after a successful beginTask: handleInputMsg for a prompt and
// for :continue/:summarize, syncState for the prompt held for MCP readiness.
// They all call processPrompt (which blocks on the LLM) and therefore run in
// their own goroutine to keep the main event loop responsive.
//
// Relationships:
//
//   runTaskNormal     — normal prompt. Appends user parts to history, calls
//                       processPrompt. If the context was near the token limit,
//                       it synchronously runs doAutoSummarize first to free
//                       space; a task that grows past the limit mid-flight is
//                       compacted between steps by the walk's prepare step.
//
//   runTaskContinue   — retry last prompt. First runs the same task-start
//                       auto-summarize as runTaskNormal, then: if the last
//                       response was assistant (canceled mid-stream), appends
//                       "Continue" and resends; otherwise (user/tool message),
//                       resends the history as-is.
//
// Cancellation: a canceled task simply ends with whatever completed — the
// salvaged [tool_use, tool_result] pairs, or the previous history if no
// step finished. No "Canceled" marker is inserted: the tail shape (user /
// assistant / tool) is already exactly what :continue expects, and a fake
// assistant utterance would pollute the history and the UI.
//
//   runTaskSummarize  — :summarize command. Calls summarizeContents which appends
//                       the summarize prompt, calls processPrompt, then replaces
//                       the conversation with a summary.
//
// The key difference: doAutoSummarize (from runTaskNormal) and
// compactForContinuation (from the walk's prepare step) both run
// synchronously inside the task that needs the space — the first before a new
// prompt is processed, the second between two of its steps — because each must
// free token space before the next request is sent. When one fails the task
// ends rather than sending that request anyway. runTaskSummarize runs as an
// independent task goroutine because :summarize is an explicit user command,
// not a precondition for another operation.
// ============================================================================

// runTaskNormal executes a normal prompt in its own goroutine.
func (s *Session) runTaskNormal(ctx context.Context, parts []chat.ContentPart) {
	contents := make([]chat.ContentPart, len(s.Contents))
	copy(contents, s.Contents)

	// Why the work did not produce its answer, nil when it did. The task reports
	// the fact; what follows from it is run()'s to decide — see taskResultEvent.
	var walkErr error
	defer func() {
		s.sendEvent(taskResultEvent{contents: contents, err: walkErr})
	}()

	if s.shouldAutoSummarize() {
		compacted, err := s.doAutoSummarize(ctx, contents)
		if err != nil {
			s.writeError(autoSummarizationFailed(err))
			// The task never started, so nothing was spliced: whatever the user
			// steered in while this ran is still queued, and goes with the task.
			walkErr = err
			return
		}
		contents = compacted
	}

	// Shrink oversized images before they are numbered and echoed: the adapter,
	// the stored session and the model must all see the same part, and the
	// shrink should be paid here once rather than on every send. This is the
	// ingest form — it never substitutes a note, so an attachment this client
	// cannot decode stays in the session as itself. See internal/chat/media_fit.go.
	parts = chat.ShrinkImages(parts)

	// Finalize (role / id / time / video default), echo, then keep in contents.
	for _, part := range parts {
		s.finalizeUserPart(part)
		contents = append(contents, part)
	}
	// Parts are finalized (IDs/roles assigned) — publish them so :save
	// during the task includes the just-submitted prompt.
	s.sendEvent(promptPartsEvent{Parts: parts})

	fullContents, _, err := s.processPrompt(ctx, contents, userPrompt)
	if err != nil {
		// run() reports it, after it has settled the queue — see handleTaskDone.
		walkErr = err
	}
	if len(fullContents) > 0 {
		contents = fullContents
	}
}

// runTaskContinue constructs a "Continue" user prompt and processes it as
// a normal user message.  If the last message was from the assistant,
// a "Continue" text is appended; otherwise the last prompt is resent.
func (s *Session) runTaskContinue(ctx context.Context) {
	contents := make([]chat.ContentPart, len(s.Contents))
	copy(contents, s.Contents)

	var walkErr error
	defer func() {
		s.sendEvent(taskResultEvent{contents: contents, err: walkErr})
	}()

	if len(contents) == 0 {
		s.writeError("No messages to resend")
		return
	}

	// Same task-start check as runTaskNormal: a retried task is still a task,
	// and its history can be over the threshold. Done before "Continue" is
	// appended, so the summarize prompt lands on the completed conversation
	// rather than after a fresh user part.
	if s.shouldAutoSummarize() {
		compacted, err := s.doAutoSummarize(ctx, contents)
		if err != nil {
			s.writeError(autoSummarizationFailed(err))
			// The task never started, so nothing was spliced — see runTaskNormal.
			walkErr = err
			return
		}
		contents = compacted
	}

	lastPart := contents[len(contents)-1]
	if lastPart.GetRole() == chat.RoleAssistant {
		// Assistant message — LLM was interrupted mid-response.
		part := &chat.TextPart{Text: "Continue"}
		s.finalizeUserPart(part)
		contents = append(contents, part)
		// Finalized — publish so :save during the task sees it.
		s.sendEvent(promptPartsEvent{Parts: []chat.ContentPart{part}})
	}

	fullContents, _, err := s.processPrompt(ctx, contents, userPrompt)
	if err != nil {
		// run() reports it, after it has settled the queue — see handleTaskDone.
		walkErr = err
	}
	if len(fullContents) > 0 {
		contents = fullContents
	}
}

// runTaskSummarize constructs a summarization prompt and processes it.
// After the LLM responds, the conversation is replaced with a summary.
func (s *Session) runTaskSummarize(ctx context.Context) {
	contents := make([]chat.ContentPart, len(s.Contents))
	copy(contents, s.Contents)

	var walkErr error
	defer func() {
		s.sendEvent(taskResultEvent{contents: contents, err: walkErr})
	}()

	// Task-start: as in doAutoSummarize, s.ContextTokens is ours to read here.
	s.summarizeBackup(contents, s.ContextTokens)
	s.writeNotice("Summarizing conversation...")

	contents, err := s.summarizeContents(ctx, contents)
	if err != nil {
		walkErr = err
		return
	}
}

// taskEvents routes everything the loop reports for one task, and owns what the
// task has produced.
//
// It is a type rather than a closure inside processPrompt because what it needs
// is a fixed set of things — the session, the delta writer, which kind of call
// this is, the runtime snapshot, and the state the two callbacks below share —
// and naming that set is what keeps processPrompt from growing a switch and a
// handful of captured locals.
//
// The state belongs here rather than in processPrompt's locals because
// stepFinished writes it and beforeSend reads it — two callbacks over one value,
// and stepRecord is the argument for keeping that in one place rather than
// spreading it across the two.
//
// What it publishes follows from kind (see promptKind): a summarize's steps are
// not announced, its speed is not shown, and only a userPrompt's parts reach
// Contents. Every event arrives here and the switch decides, so the rule is one
// place a reader can find.
type taskEvents struct {
	s    *Session
	dw   *deltaWriter
	kind promptKind

	// rt is the model this task runs on, and the window its auto-summarize
	// threshold is measured against. Both come from one snapshot so a switch
	// published mid-task cannot pair a new window with the old threshold.
	rt *modelRuntime

	// full is what the task has produced so far, which is what processPrompt
	// returns; tokens is its output total.
	full   []chat.ContentPart
	tokens int64

	// contextTokens is this task's view of the context size, taken from the
	// provider's authoritative usage after each step, and the number the
	// mid-task check reads. Unlike s.ContextTokens (owned by run() and updated
	// asynchronously from task events), it is written and read on the task
	// goroutine only, so the check needs no synchronization.
	//
	// It measures the step that just finished, which is one tool result short
	// of what the next step will send — the exact count is only known once
	// that request returns. The --auto-summarize headroom is what absorbs the
	// difference, the same approximation the task-start check has always used.
	contextTokens int64

	// rec holds the facts a step boundary shares — what run() has been told
	// about, the history the current step was sent on, and the batch appended
	// at this boundary. It is where their invariants are stated (see
	// stepRecord).
	rec *stepRecord
}

// stepFinished is what one step's end contributes: the record so far, the
// context count, and the published delta.
func (t *taskEvents) stepFinished(contents []chat.ContentPart, usage chat.Usage) {
	t.full = cleanIncompleteToolInputs(contents)

	if n := usage.InputTokens + usage.OutputTokens + usage.CacheReadTokens + usage.CacheCreationTokens; n > 0 {
		t.contextTokens = n
	}
	out := stepFinishEvent{
		InputTokens:         usage.InputTokens,
		OutputTokens:        usage.OutputTokens,
		CacheReadTokens:     usage.CacheReadTokens,
		CacheCreationTokens: usage.CacheCreationTokens,
	}
	// The step's own output, and the baseline moved past it. Both happen for
	// a summarizeCall too — its steps are not published, but the baseline is
	// the same baseline, and leaving it behind is how a later suffix could
	// describe parts nobody was told about.
	newParts := t.rec.finished(t.full)
	if t.kind == userPrompt {
		// NewParts is a view into the loop's accumulation; run() copies the
		// pointers out immediately and never retains the view (see
		// stepFinishEvent docs).
		//
		// Finish the parts HERE, in the task goroutine, before they are
		// handed over: a video takes the session's current default, if the
		// part carries none. Their times are already on them — each block's
		// time was set where the block opened, the same value its frames
		// carried — so nothing here reads a clock.
		//
		// After the handoff both goroutines hold these parts: run() echoes
		// them and appends them to Contents, while this goroutine reads them
		// back for the next step's request and for a mid-task session save. A
		// write from either side after that point is a data race on the part
		// (a summarize that saves the history while run() finishes it, for
		// one). Finishing once, on the near side, is what keeps the part
		// immutable to everyone else.
		out.NewParts = newParts
		t.s.applyVideoDefaults(newParts)
	}
	t.s.sendEvent(out)
	t.tokens += usage.OutputTokens
}

// beforeSend runs at the top of every step of a userPrompt, before its request
// is sent. If the context has grown past the --auto-summarize threshold
// mid-task, it summarizes the conversation and hands the compacted history back
// for the rest of the task; and it is where the user's steering is spliced in.
// Both are rewrites of the history the next request is built from, which is why
// the boundary is installed for a userPrompt alone: a summarizeCall never gets
// one, so it can neither re-trigger compaction nor swallow words meant for the
// user.
//
// A failed compaction ends the task rather than continuing on the uncompressed
// history: --auto-summarize is a constraint the user declared, and the request
// that would follow is the one it exists to prevent. The room that is left may
// carry the task to its end anyway — that is what this rule costs — but the
// constraint would otherwise be broken in silence, and where the provider
// enforces prompt + max_tokens it answers that request a step later with an
// error naming neither the summarize nor the threshold
// (docs/context-tracking.md).
//
// Nothing is retried here: the summarize request is an ordinary request, so
// sendWithRetry has already re-sent whatever could be re-sent (IsRetryable,
// streamBreakError) before its error arrives. A stream cut mid-answer is not
// resumed either — a resume needs a step boundary that can build the ending the
// next request has to end on, and a summarize walk has no prepare step to do it
// (Loop.resumable). And the one semantic retry a textless reply gets has already
// happened inside summarizeContents. What arrives is permanent or exhausted,
// and the next step's context would only be larger.
func (t *taskEvents) beforeSend(ctx context.Context, contents []chat.ContentPart) ([]chat.ContentPart, error) {
	// Compaction first, steering second — never the other way round. A
	// compaction replaces the history wholesale, so a steering part
	// appended before it would vanish from Contents while the adapter kept
	// the ID it was shown.
	if t.s.exceedsAutoSummarizeThreshold(t.rt.contextLimit, t.contextTokens) {
		compacted, err := t.s.compactForContinuation(ctx, contents, t.contextTokens)
		if err != nil {
			return nil, &autoSummarizationError{err: err}
		}
		// The replacement is the published baseline now: the next step's
		// delta is measured from its end, not from the old history's.
		t.rec.replaced(compacted)
		// The count describes the history that was just thrown away, so it
		// no longer describes anything. Left standing it reads over the
		// threshold again at the next boundary and compacts the summary —
		// a provider that stops reporting usage is exactly the case where
		// nothing would lower it. Zero means unknown, and unknown waits for
		// a real number rather than compacting twice.
		t.contextTokens = 0
		contents = compacted
	}

	// Append the user parts this step must be sent with — the user's
	// steering, or the synthetic "Continue" a compaction's replacement needs
	// (the rule is stepUserParts'). They go last: after the tool results the
	// model just asked for, and after a compaction replacement, so they are
	// the freshest thing the model reads.
	//
	// The record takes the base here, after the compaction, so a boundary that
	// both compacted and appended keeps the compacted form — a step that never
	// finishes publishes nothing, and the failure path needs the base the
	// parts were appended to.
	t.rec.sentOn(contents)
	if parts, steering := t.s.stepUserParts(contents); len(parts) > 0 {
		if steering {
			// The batch left the queue here. Report it delivered before the
			// echo frames below, so a client tracking the queue sees it
			// settle before the words appear as content.
			t.s.writeSteering(protocol.SteeringDelivered, "", "")
		}
		// The whole of their admission: fit, role, number, echo, publish —
		// at the moment they enter a request, and not at the step's finish
		// (spliceUserParts covers why, and why the two must not be split).
		parts = t.s.spliceUserParts(parts)
		// Publish them to Contents in the same breath as that echo — the
		// same event runTaskNormal publishes a fresh prompt's parts with —
		// so a :save or :fork during this step sees what the transcript
		// already shows (see stepRecord.spliced for the baseline that move
		// makes).
		t.s.sendEvent(promptPartsEvent{Parts: parts})
		contents = t.rec.spliced(contents, parts)
	}
	return contents, nil
}

func (t *taskEvents) handle(ev chat.Event) error {
	switch e := ev.(type) {
	case chat.StepOpen:
		if t.kind == userPrompt {
			t.s.sendEvent(stepStartEvent{Step: e.Index})
		}
		return nil

	case chat.StepDone:
		// Speed rides the step's end, so it is stored here rather than arriving as
		// an event of its own ahead of this one.
		if t.kind == userPrompt {
			t.s.sendEvent(stepStatsEvent{
				TokensPerSec:     e.Stats.TokensPerSec,
				TimeToFirstToken: e.Stats.TimeToFirstToken,
			})
		}
		t.stepFinished(e.Parts, e.Usage)
		return nil

	case chat.Retrying:
		return t.s.handleRetry(e.Notice)

	case chat.Unfinished:
		return t.s.handleUnfinishedToolCalls(e.Count)

	case chat.ToolPreview:
		// Ephemeral: shown while the tool runs, never persisted. Whether
		// previews are shown at all is the consumer's call, exactly as it is
		// for a text delta.
		if t.s.NoDelta {
			return nil
		}
		return t.dw.handleToolOutputDelta(e.CallID, e.Text, e.ID)

	case chat.ToolResult:
		return t.s.writeToolResult(e)

	default:
		return t.s.renderBlock(t.dw, ev)
	}
}
