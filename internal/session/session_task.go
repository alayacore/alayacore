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
	"slices"
	"strings"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// ============================================================================
// Core: processPrompt
// ============================================================================

// promptKind says which of the two jobs processPrompt was asked to do. They
// share the loop, the stream and the event handling, but not the consequences:
//
//   - userPrompt is the task behind the user's own words. Its progress belongs
//     on the adapter's status bar, its history is the conversation's, and it is
//     the only kind that may take the user's steering.
//   - summarizeCall drives the same loop (it can even call tools), but its
//     result never becomes the conversation — it replaces the history or is
//     thrown away. So nothing about it is published, and it must keep its hands
//     off the user's words.
type promptKind int

const (
	userPrompt promptKind = iota
	summarizeCall
)

// processPrompt walks the conversation through the loop, handling the events it
// reports: what to draw, what to publish, and what a finished step contributes.
//
// Everything a kind is given follows from promptKind. A userPrompt publishes its
// step progress and may rewrite the history it is about to send — that is where
// a mid-task compaction and the user's steering are spliced in. A summarizeCall
// gets neither: its internals must not transiently pollute Contents, and it must
// not compact again or take steering into a history that will be discarded.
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
		rt: s.currentRuntime(),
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
		// (spliceForStep covers which history that is and why it is neither
		// what the steps produced nor the caller's).
		if ev.owedHistory != nil {
			ev.full = ev.owedHistory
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

// finalizeUserParts is finalizeUserPart for a set of them, and the one entry
// point every user part goes through on its way into a conversation — a prompt,
// a "Continue", or steering at a step boundary. One door is the point: the two
// that arrive mid-task are the same thing to everything downstream, and keeping
// them in one place is what stops the treatments from diverging.
//
// The shrink comes first because it changes the part: a fitted image is the one
// that gets numbered and echoed, so shrinking afterwards would leave the adapter,
// the stored session and the model looking at three different parts. This is the
// ingest form — it never substitutes a note, so an attachment this client cannot
// decode stays in the session as itself (internal/chat/media_fit.go).
//
// The role is set here and not left to the caller: each provider groups the
// history by role and writes that role onto its wire messages, so a part whose
// role is still unset goes out as an empty-role message and the API rejects the
// whole request.
func (s *Session) finalizeUserParts(parts []chat.ContentPart) []chat.ContentPart {
	parts = chat.ShrinkImages(parts)
	for _, part := range parts {
		s.finalizeUserPart(part)
	}
	return parts
}

// finalizeUserPart is the single place a user part is finished and echoed.
// Doing all of it here is what keeps the echoed shape and the stored shape from
// drifting apart; the time it takes is the time the echo frame carries, so a
// client and a reloaded session agree on when the part arrived.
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

// deltaWriter turns a delta into its frame. It writes through the session rather
// than to a writer of its own, because the queue and its single writer are what
// keep two frames from interleaving — see sharedState.outFrameCh and writeLoop,
// the goroutine that owns Output. Delta frames are ephemeral and are never
// persisted.
type deltaWriter struct {
	s *Session
}

// handleContentDelta writes an Ax frame. The content kind (text vs reasoning)
// travels in the JSON, since the tag no longer names it.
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

// Confirm asks about one tool call and waits for the answer. It is the session's
// half of chat.Confirmer.
//
// The wait ends three ways and only one of them is the user answering: the answer
// arrives, the task's context ends (a cancel and a teardown both do), or the
// output broke. Selecting on ctx is what makes that last one work — a bare
// channel would park a task that ended with an answer outstanding until the
// session swept it up behind it.
//
// A second request for an id already waiting is denied rather than queued: the
// one command the plane has cannot tell two calls sharing an id apart, so
// answering the shown one must not release the other, and overwriting its channel
// would park that goroutine forever.
func (s *Session) Confirm(ctx context.Context, req chat.ToolConfirmRequest) (bool, error) {
	// Saves registering a question nobody is left to answer.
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
// It waits for run() to have removed it, so a caller never sees the entry linger.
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

// writeToolResult renders one tool call's answer as its UF frame, and is where
// a video nested in a result takes the session's default: this is the moment the
// result exists, and the frame it writes must carry the same settings the record
// will. The time on each part is already the moment its tool ended.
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

// renderBlock decides which frame a block's open, fragment or close becomes.
//
// A delta and an authoritative frame fail differently on purpose: a delta is
// ephemeral, so failing to write one travels back as this function's error and
// ends the step, while a failure on an authoritative frame marks the output
// broken and cancels the session.
func (s *Session) renderBlock(dw *deltaWriter, ev chat.Event) error {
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
// Worth saying because the alternative is silence about a possible change to
// their files: a tool call that cannot be interrupted may still be finishing,
// and may still write.
//
// It does not say who stopped the task. The step reports this whenever its context
// ended without a wait — a cancel, a teardown, a failed write to the adapter — and
// only the first is the user's, so the notice states the count and leaves the
// cause to whoever knows it.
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
	// The response is the conversation's suffix past what it was sent on. The
	// slice is safe because a summarize's output ends the conversation on its own
	// assistant text, and cleanIncompleteToolInputs only ever removes from the
	// trailing assistant run — so it returns this conversation unchanged. Change
	// what a summarize appends and this becomes a slice-bounds panic, with no
	// recover between here and the process.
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

	// The user message is structural, not decoration: the summary is an assistant
	// message, so without a task in front of it the compacted history would open on
	// one. It cannot move to the user side instead — the next user part would then
	// group into the same task as the summary and bury the instruction inside it.
	//
	// Its text is the request the model actually answered. "Continue" would name an
	// instruction nobody gave, and collide with the resume task, which is the only
	// other thing that word means here.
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
		s.sendEvent(contextTokensEvent{Tokens: outputTokens})
	}
	// The compacted parts are new records like any other, and they never went
	// through a frame (the summarize request was not echoed, and its streamed
	// text is discarded): their time is taken here, at the moment they are
	// built, from the session's clock — before they are handed to run() in the
	// goroutine that owns them. Without it a reloaded summary would carry no
	// time.
	//
	// Nothing to finish here: both parts are TextPart, and a video's settings
	// are the only ones any part carries.
	s.writeNotice("Summarized conversation")
	return result, nil
}

// summaryText returns the summary a summarize response carries, if any.
//
// It reads the response's *final step* — the parts after the last tool result.
// Text before that belongs to an earlier step, where it was a preamble to a tool
// call and not the answer; promoting it would replace the conversation with a
// sentence about the work instead of the work.
//
// Within that step every non-empty assistant text part is kept, in order, and
// need not be last: a provider that declares no block layout leaves the record in
// arrival order, so an answer can precede the reasoning that produced it.
// Whitespace-only text does not count — accepting it would replace the
// conversation with nothing, and the pre-summarize backup would be the only way
// back.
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
// contextTokens and the reasoning level arrive as arguments rather than being
// read off the session: every caller is on the task goroutine, and run() owns
// both fields while a task runs.
//
// The timestamp carries sub-second precision because a single task can summarize
// more than once; seconds-only would make the second backup overwrite the first.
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
// On success the conversation has been replaced by the summary. On failure the
// uncompressed history is returned unchanged and stays the session's, so nothing
// is lost — and the caller ends the task rather than send the request whose size
// this threshold exists to prevent.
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

	s.sendEvent(contentsEvent{Contents: slices.Clone(result)})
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

// compactForContinuation summarizes the conversation between two loop steps and
// returns the compacted history to continue from.
//
// The history it is given ends with a tool result the model asked for and has
// not yet acted on, and the summarize prompt goes after it — so the model reads
// that result, and the whole task, and folds them into the summary. That is why
// no tool result is discarded: the model that saw it summarized it.
func (s *Session) compactForContinuation(ctx context.Context, contents []chat.ContentPart, contextTokens int64) ([]chat.ContentPart, error) {
	s.writeNotice("Context limit reached. Summarizing to continue...")
	s.summarizeBackup(contents, contextTokens)

	result, err := s.summarizeContents(ctx, contents)
	if err != nil {
		return nil, err
	}
	// The replacement is [summary request (user), summary (assistant)], and it ends
	// on the assistant. The trailing user message that fixes that is the caller's
	// to add — see stepUserParts, the one place that knows whether the user's own
	// words are arriving to end the request instead.
	s.sendEvent(contentsEvent{Contents: slices.Clone(result)})
	return result, nil
}

// ============================================================================
// Task goroutines — runTaskNormal, runTaskContinue, runTaskSummarize
//
// Started right after a successful beginTask: handleInputMsg for a prompt and
// for :continue/:summarize, syncState for the prompt held for MCP readiness.
// Each blocks on the LLM, so each runs in its own goroutine.
//
// A canceled task simply ends with whatever completed — the salvaged
// [tool_use, tool_result] pairs, or the previous history if no step finished.
// No "Canceled" marker is inserted: the tail shape (user / assistant / tool) is
// already exactly what :continue expects, and a fake assistant utterance would
// pollute the history and the UI.
//
// doAutoSummarize and compactForContinuation both run synchronously inside the
// task that needs the space — one before a new prompt is processed, the other
// between two of its steps — because each must free token space before the next
// request is sent, and a task ends rather than send that request anyway.
// runTaskSummarize is the exception: :summarize is an explicit command, not a
// precondition for another operation, so it is a task of its own.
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

	parts = s.finalizeUserParts(parts)
	contents = append(contents, parts...)
	s.sendEvent(contentsEvent{Contents: slices.Clone(contents)})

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
		contents = append(contents, s.finalizeUserParts(
			[]chat.ContentPart{&chat.TextPart{Text: "Continue"}})...)
		s.sendEvent(contentsEvent{Contents: slices.Clone(contents)})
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
// task has produced. stepFinished and beforeSend share it because they write and
// read the same state.
//
// What it publishes follows from kind (see promptKind): a summarize's steps are
// not announced, its speed is not shown, and only a userPrompt's parts reach
// Contents.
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

	// owedHistory is the conversation to report if the step in flight never
	// lands: the history its boundary spliced a batch onto, with that batch.
	// Nil is the ordinary case — nothing spliced, or the step landed and the
	// batch went out with it. Set by spliceForStep, cleared by stepFinished.
	owedHistory []chat.ContentPart
}

// stepFinished is what one step's end contributes: the conversation as the step
// left it, the context count, and the two events that carry them to run().
func (t *taskEvents) stepFinished(contents []chat.ContentPart, usage chat.Usage) {
	t.full = cleanIncompleteToolInputs(contents)
	t.owedHistory = nil

	if n := contextTokens(usage); n > 0 {
		t.contextTokens = n
	}

	if t.kind == userPrompt {
		// Before the count below, so the broadcast the count triggers reports
		// against a conversation that already includes this step.
		//
		// Nothing is finished here: every part that can carry settings was
		// finished where it was built. A sweep over the whole history would
		// rewrite parts already published — a video snapshots the default it was
		// ingested under (modelService.SetVideoConfig) — on objects the other
		// goroutine may be reading.
		t.s.sendEvent(contentsEvent{Contents: slices.Clone(t.full)})
	}

	t.s.sendEvent(contextTokensEvent{Tokens: contextTokens(usage)})
	t.tokens += usage.OutputTokens
}

// spliceForStep appends a batch of user parts to the history a step is about to
// be sent on, and returns the history to send plus the conversation to report if
// that step never lands.
//
// The second exists because a boundary appends the user's steering and sends the
// request carrying it. If the step then dies, the history the task reports back
// is still the last LANDED step's — it predates the batch, and predates a
// compaction at this same boundary. Handing that back drops words the user
// watched leave the input box, along with the IDs the adapter was shown for them.
//
// The reported one is a copy: the one returned becomes the history the walk owns
// and appends to, and a stored alias would make the reported conversation depend
// on how the walk happens to grow its array.
func spliceForStep(contents, parts []chat.ContentPart) (send, owed []chat.ContentPart) {
	if len(parts) == 0 {
		return contents, nil
	}
	next := make([]chat.ContentPart, len(contents), len(contents)+len(parts))
	copy(next, contents)
	next = append(next, parts...)
	return next, slices.Clone(next)
}

// beforeSend runs at the top of every step of a userPrompt, before its request is
// sent. It compacts the history when the context has grown past the
// --auto-summarize threshold, and it is where the user's steering is spliced in:
// both are rewrites of the history the next request is built from.
//
// It adds no retries of its own. Whatever arrives here has already been re-sent
// by sendWithRetry, cannot be resumed without a boundary this walk does not have
// (Loop.resumable), and has already spent the one retry a textless reply gets
// inside summarizeContents — so what is left is permanent or an exhausted budget.
//
// Which steps get a boundary, the order of the two rewrites, and what happens
// when the first fails are argued in docs/context-tracking.md →
// "Mid-task compaction and tool results" and → "Limits".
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
		// The count described the history just thrown away. Left standing it reads
		// over the threshold again and compacts the summary — and a provider that
		// stops reporting usage is exactly the case where nothing else would lower
		// it. Zero means unknown, and unknown waits for a real number.
		t.contextTokens = 0
		contents = compacted
	}

	// They go last: after the tool results the model just asked for, and after a
	// compaction replacement, so they are the freshest thing the model reads. The
	// rule for what they are is stepUserParts'.
	parts, steering := t.s.stepUserParts(contents)
	if steering {
		// The batch left the queue here. Report it delivered before the echo
		// frames below, so a client tracking the queue sees it settle before
		// the words appear as content.
		t.s.writeSteering(protocol.SteeringDelivered, "", "")
	}
	// Finished and echoed here rather than at the step's finish, because the
	// adapter renders windows in the order their frames arrive: an echo deferred
	// to StepDone would land after the very answer the words steered. And the
	// parts are in the request from this moment, so a step that then fails cannot
	// take back what the model was already sent.
	parts = t.s.finalizeUserParts(parts)

	// After the compaction above, so a boundary that both compacted and appended
	// owes the batch onto the compacted form — the history it was really sent with.
	contents, t.owedHistory = spliceForStep(contents, parts)

	if len(parts) > 0 {
		// After the splice, so what is published is the conversation the request
		// carries.
		t.s.sendEvent(contentsEvent{Contents: slices.Clone(contents)})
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
