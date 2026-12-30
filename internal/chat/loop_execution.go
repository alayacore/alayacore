package chat

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"
)

// This file is the whole of "run a tool call": the driver that decides when a
// call starts, the lifecycle every call goes through, and the leaves that execute
// a tool and turn its output into a history part. Nothing here assembles a step
// or reads a stream — that is loop.go, and the seam between the two files is
// parallelToolRunner and the two methods streamEvents calls on it.
//
// The division of work is the seam, and it holds whatever drives the calls:
// streamEvents owns the stream and decides when a call may start; this file owns
// what a call does once it has started. streamEvents never asks how the calls are
// run — it hands each completed call to add while the stream runs, and calls
// finish once the stream has ended.
//
// One goroutine runs per call the moment its arguments complete, so calls overlap
// each other — and, where a provider closes a tool block mid-stream, the calls
// still streaming behind it. Results are gathered in whatever order they happen
// to arrive.
//
// The step's history order does not depend on that arrival order:
// attachToolResults re-pairs every result with its call by ID, in the sequence the
// model used.
//
// It is a concrete type, not an interface with a seam for another driver. There
// is one way to run a step's calls, one implementation, and streamEvents is its
// only caller; an interface there bought a second name for the same thing and a
// contract nobody else signed. What the split between this file and loop.go is
// still worth saying, so it is said as a comment: streamEvents owns the stream and
// decides when a call may start, and everything about what a call does lives here.
//
// The stream's context is passed to both methods rather than held: revive's
// context-as-argument rule is on, and this package holds no context in any
// struct — the runner borrows the stream's lifetime, it does not own it. The
// one obligation that comes with borrowing is that add and finish get the same
// context, since work launched under one and waited for under the other splits
// its cancellation. streamEvents passes one local variable to both.
type parallelToolRunner struct {
	loop     *Loop
	emitter  *toolEmitter
	resultCh chan ContentPart
	wg       *sync.WaitGroup

	// collected holds every result taken out of resultCh. The runner is the only
	// owner of a result once it is delivered: nothing else reaches into the
	// channel, so a result is collected once however the step got at it.
	collected []ContentPart

	// failures carries a call that panicked. One slot, because the first program
	// failure ends the step and a second must not block the goroutine that would
	// report it: a blocked sender would keep toolWg from settling, and the step
	// would hang instead of failing.
	failures chan error
}

// newParallelToolRunner returns the driver for one step's tool calls.
//
// The result channel and WaitGroup are passed in rather than owned: their
// deferred cancellation and wait are what keep a tool from outliving the stream
// on every way out of it but a cancel — a cancel ends the step without the wait,
// on purpose (see streamEvents).
//
// The channel is bidirectional, not send-only, because the driver both sends
// results into it and drains it in finish. sendToolResult still takes a
// send-only view, so the send half keeps its direction check.
func (l *Loop) newParallelToolRunner(emitter *toolEmitter, resultCh chan ContentPart, wg *sync.WaitGroup) *parallelToolRunner {
	return &parallelToolRunner{
		loop:     l,
		emitter:  emitter,
		resultCh: resultCh,
		wg:       wg,
		failures: make(chan error, 1),
	}
}

// add launches one call whose arguments have completed, with the history ID
// already minted for the result it will produce. The ID is minted by the caller
// rather than here because numbering follows arrival, and arrival has stopped by
// the time finish runs.
func (r *parallelToolRunner) add(ctx context.Context, tc *ToolInputPart, historyID uint64) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		result, ran, err := r.loop.callTool(ctx, tc, historyID, r.emitter)
		if err != nil {
			r.fail(err)
			return
		}
		if ran {
			sendToolResult(ctx, r.resultCh, result)
		}
	}()
}

// fail records a program failure for finish. Non-blocking by design: see the
// field's comment.
func (r *parallelToolRunner) fail(err error) {
	select {
	case r.failures <- err:
	default:
	}
}

// collect records one delivered result. It does not report: the call raised its
// own result from newToolOutput, before the part reached this channel, so
// raising it again here would be a second frame for one call.
func (r *parallelToolRunner) collect(result ContentPart) {
	r.collected = append(r.collected, result)
}

// drain takes everything delivered so far, without waiting. finish uses it
// before each wait and after each way out of one: a call whose result found no
// reader would otherwise sit in a send forever, and the wait would never end.
func (r *parallelToolRunner) drain() {
	for {
		select {
		case result := <-r.resultCh:
			r.collect(result)
		default:
			return
		}
	}
}

func (r *parallelToolRunner) finish(ctx context.Context) ([]ContentPart, error) {
	// Draining while waiting is not a detail: a call whose result found no reader
	// would sit in a send forever, and the wait would never end. The buffer takes
	// the common case; this is what makes the slow case finish.
	settled := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(settled)
	}()
	for {
		// Take everything already delivered before waiting: a result that is in
		// the buffer needs no wait, and taking it here is what makes the wait
		// below about the calls that have not finished rather than about the
		// channel.
		r.drain()
		select {
		case result := <-r.resultCh:
			r.collect(result)
		case err := <-r.failures:
			<-settled
			r.drain()
			return r.collected, err
		case <-settled:
			// Every call has finished, so every send it made has completed —
			// including ones already sitting in the buffer. Draining here is what
			// keeps a finished step from claiming a call it actually answered.
			r.drain()
			return r.collected, nil
		case <-ctx.Done():
			// The wait ends on a cancel, but what already landed is still this
			// step's record. Draining before reporting the cut is what keeps a
			// tool that finished from being settled a second time under the same
			// call id — the settlement would mint a second result part carrying
			// the call's own history ID, and the record would hold it twice.
			r.drain()
			return r.collected, ctx.Err()
		}
	}
}

// ────────────────────────────────────────────────────────────────────────────
//
// What a driver runs: the life of one call, then the leaves.
//
// These four are here rather than in loop.go because no production code outside
// this file calls any of them: the drivers reach runToolCall and sendToolResult,
// runToolCall reaches executeTool and newToolOutput, and executeTool reaches
// newToolOutput. That closes the group, which is why moving one without the
// others would split the chain rather than gather it.
//
// Tests are the exception, and a deliberate one: loop_streaming_tool_test.go
// drives executeTool and runToolCall directly, because the streaming-variant
// dispatch and the unknown-tool path are cheaper to pin at that boundary than by
// composing a whole stream.
// ────────────────────────────────────────────────────────────────────────────

// callTool runs one tool call and turns a panic into this program's error instead
// of letting it end the process.
//
// A tool call runs on its own goroutine in the default mode, where no defer of the
// stream loop can reach it: a bug in a tool — or in the session code the call
// passes through, the confirmation wait and the result frame included — kills the
// process, and with it the conversation the user was in the middle of. streamEvents already refuses to let a panic take content the
// user watched (see its recover); a tool is the same event one layer down, and it
// gets the same answer: the step ends and reports it, the stack goes into the
// error because recovering is what hides it, and what the step had already
// recorded is salvaged exactly as for any other failed step.
//
// A panic deliberately does not become a tool *result*. A result is
// model-visible text that enters history and is re-sent on every later request,
// so a stack in it would follow the conversation around; and the model has no use
// for it — the report the user needs is the one on their screen.
func (l *Loop) callTool(ctx context.Context, tc *ToolInputPart, historyID uint64, em *toolEmitter) (part ContentPart, ran bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			part, ran = nil, false
			err = fmt.Errorf("loop: panic in tool %q: %v\n%s", tc.Name, r, debug.Stack())
		}
	}()
	part, ran = l.runToolCall(ctx, tc, historyID, em)
	return part, ran, nil
}

// runToolCall is the whole life of one tool call: ask for confirmation when the
// tool needs it, execute, and produce the part that answers the call. It is the
// only implementation of that sequence, and the driver decides only when a call
// may start — so a call's cancellation semantics cannot depend on how it was
// scheduled.
//
// ok=false reports a call that never executed (canceled while awaiting
// confirmation), and such a call must stay out of history: an assistant
// tool_use without the tool_result that answers it is a conversation the next
// request cannot build (see gotcha 3). The window the call opened is not left
// to this function either — the step settles every call it leaves without a
// result (settleUnansweredToolCalls), so a path that runs nothing owes no frame.
func (l *Loop) runToolCall(ctx context.Context, tc *ToolInputPart, historyID uint64, em *toolEmitter) (ContentPart, bool) {
	if l.config.Confirmer == nil || !l.config.Confirmer.NeedsConfirm(tc.Name) {
		return l.executeTool(ctx, tc, em, historyID), true
	}

	allowed, err := l.config.Confirmer.Confirm(ctx, tc.ToConfirmRequest())
	if err != nil {
		// The answer could not be had: the wait was canceled, or the ask never
		// reached anyone who could answer. The call did not run, so it must stay
		// out of history — an assistant tool_use without the result answering it
		// is a conversation the next request cannot build. It would have looked
		// as if the call ran and failed, and a model answers a failing tool by
		// running it again.
		//
		// Nothing is returned for the display either: the step is over, and the
		// settlement it runs on the way out answers every call it leaves without
		// a result (settleUnansweredToolCalls).
		return nil, false
	}
	if !allowed {
		return newToolOutput(em, tc.ID, nil, errors.New("Tool execution denied by user"), historyID, l.clock()), true
	}
	return l.executeTool(ctx, tc, em, historyID), true
}

// sendToolResult delivers a tool result to the collector. It is designed
// around two channel states, each with a distinct guarantee:
//
//  1. Room available (common case, ≤16 in-flight results): the first
//     non-blocking send delivers immediately — even if the stream context
//     is already canceled. This is what makes the salvage drain
//     deterministic where the step waits for its calls before draining, so
//     every result that had room lands in resultCh and is recovered. A
//     single select between send and ctx.Done would drop results whenever
//     cancellation raced a just-completed tool. Under a cancel the drain
//     runs while the calls are still running, so a result that lands
//     afterwards reaches the screen and not the record.
//
//  2. Channel full (more in-flight results than the 16-slot buffer): the
//     sender must WAIT rather than drop. On the normal path the collector
//     is actively draining and needs exactly execCount results — dropping
//     would starve it and deadlock the step. The ctx.Done case is the
//     escape hatch for the error path: once the collector has bailed,
//     nobody drains, so a blocked send would hang this goroutine — and
//     with it toolWg.Wait and streamEvents — forever; cancellation releases it.
//
// Net effect: never blocks when delivery is possible, never leaks when it
// isn't, and the salvage drain sees whatever could be delivered before it
// runs.
func sendToolResult(ctx context.Context, resultCh chan<- ContentPart, result ContentPart) {
	// Room available — deliver unconditionally (cancel or not). On error
	// paths the salvage drain, which runs after all tool goroutines
	// settle, picks the result up; on the normal path the collector does.
	select {
	case resultCh <- result:
		return
	default:
	}

	// Channel full — block until the collector drains (normal path), or
	// the stream is canceled (error path: nobody will drain, so drop
	// rather than hang toolWg.Wait forever).
	select {
	case resultCh <- result:
	case <-ctx.Done():
	}
}

// executeTool executes a single tool call and returns the result.
func (l *Loop) executeTool(ctx context.Context, tc *ToolInputPart, em *toolEmitter, historyID uint64) ContentPart {
	at := l.clock()
	var tool *Tool
	for _, t := range l.config.Tools {
		if t.Definition.Name == tc.Name {
			tool = &t
			break
		}
	}

	if tool == nil {
		return newToolOutput(em, tc.ID, nil, fmt.Errorf("unknown tool: %s", tc.Name), historyID, l.clock())
	}

	var content []ContentPart
	var err error
	if tool.ExecuteStreaming != nil {
		// Streaming variant: deliver ephemeral preview snapshots via
		// onDelta while the tool runs. The authoritative result is still
		// the returned []ContentPart — deltas are display-only.
		// Best-effort: a consumer that cannot show it must not stop the tool,
		// which is why preview ignores what emitting returned.
		onDelta := func(text string) { em.preview(tc.ID, historyID, text) }
		content, err = tool.ExecuteStreaming(ctx, tc.Input, onDelta)
	} else {
		content, err = tool.Execute(ctx, tc.Input)
	}
	return newToolOutput(em, tc.ID, content, err, historyID, at)
}

// toolEmitter is the tool plane's one way of saying anything, and the only place
// a tool call can reach the caller's sink from.
//
// It carries two operations with two different policies, and the difference is
// what each one is:
//
//   - A result is a fact about a call, and a fact happens once. So result is
//     claimed per call id: first writer wins.
//   - A preview is a glimpse of a call that has not finished. There is no
//     once-about-it, so preview raises every fragment it is given.
//
// The claim is not defensive habit. A step has the model still writing and a
// tool still running, and it chose to read the model itself while letting tools
// report the moment they finish — which means two goroutines can reach for one
// call: the step settles a call it stopped waiting for, and the tool may finish
// a moment later with an answer of its own. Only two of {step reads the model,
// tool reports at once, one writer per call} can hold, and this mutex is the
// bill for the two that were chosen. Removing it is not simplifying; it is
// picking a different two, and the one it picks makes the screen lag behind the
// tool. See docs/tool-execution.md → "Two Producers, One Window, and the Lock
// That Chooses", and TestOneFramePerCallIsSafeUnderConcurrentReporters for what
// holds it in place.
//
// They are one type because they are one sink, and the sharing is the point
// rather than a convenience. The sink is carried once, so there is no second
// copy of it to go unset — which matters because a lifecycle function that is
// handed the sink directly can be called correctly by a test and unset by
// production, and nothing can tell the difference.
type toolEmitter struct {
	emit func(Event) error
	mu   sync.Mutex
	// claimed is the set of call ids a result has already been raised for. It
	// has to outlive the call that made it: the settlement runs after the step,
	// and a late tool runs after that.
	claimed map[string]bool
	// closed says this step's windows are final: every call it announced has been
	// answered or settled, so a preview from a call still running describes a
	// window that is no longer on screen. See close.
	closed bool
}

func newToolEmitter(emit func(Event) error) *toolEmitter {
	// A caller can hand this no sink, and then both operations drop what they are
	// given — the same behavior as a sink that discards everything. Production
	// never reaches this: the walk normalizes its sink at its two entries (see
	// noEvents), so the emitter is always built with one. The guard is for a
	// caller constructing an emitter directly, and it belongs here rather than at
	// each operation because there is one constructor and two operations.
	if emit == nil {
		emit = func(Event) error { return nil }
	}
	return &toolEmitter{emit: emit, claimed: make(map[string]bool)}
}

// result raises one tool result. A call already claimed is dropped: the window
// it answers has already been closed, by the real result or by the settlement,
// and closing it twice is a screen disagreeing with the record.
//
// What the sink answers with is dropped, and that is a decision, not an
// oversight. A sink's error is how a consumer ends the step it is reading, and
// this goroutine is not reading one: the call is over and its part is already in
// the history the step owns. So the cost of the drop is exact — a consumer
// cannot end a step by refusing a tool result — and the way to end one is the
// task's context, which is the mechanism that reaches every goroutine at once.
// The writer's own path already does the equivalent for a broken pipe, marking
// the output broken and canceling the session from inside writeFrame.
func (e *toolEmitter) result(tr ToolResult) {
	e.mu.Lock()
	dup := e.claimed[tr.CallID]
	e.claimed[tr.CallID] = true
	e.mu.Unlock()
	if dup {
		return
	}
	_ = e.emit(tr)
}

// preview raises one fragment of a call's running output. Never claimed and
// never persisted: the authoritative result is what the call returns.
//
// It is dropped once the step has closed its windows (see close), and unlike
// result it holds the mutex across the emit. That is not an inconsistency but
// the whole of the guarantee: a preview has no claim to fall back on, so the
// mutex is the only thing that can order one against the close. Checking the
// flag and emitting outside the lock would leave the race it exists to prevent —
// a call descheduled between the check and the send lands its fragment after the
// settlement, which is exactly how a canceled call's window ends up showing a
// stray line of output instead of the sentence that stopped it.
//
// Holding the mutex across the emit costs nothing new here: every frame the
// session writes already travels one queue to one writer, so a sender blocks once
// that buffer is full and a sink that has stopped reading stalls every producer
// either way. Nothing takes the emitter's lock from inside a write, so there is no
// order to invert.
//
// The one thing it does add is that close() waits for a preview already on its
// way out, so a sink that has stopped reading stalls the step's cleanup as well
// as its frames. That is not a new way for a step to end late: the settlement
// raises results through this same emitter, and a sink that never reads holds
// that write open too. A step held by a dead adapter is held by the adapter.
func (e *toolEmitter) preview(callID string, historyID uint64, text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	_ = e.emit(ToolPreview{CallID: callID, ID: historyID, Text: text})
}

// close marks this step's windows final, and it is the step's obligation rather
// than the call's: a step that ends on a cancel does not wait for its calls
// (streamEvents skips the wait on purpose, because a tool blocked in a file
// system call cannot be interrupted), so a call can still be running when the
// step settles it. Its result is then dropped by the claim, and before this
// existed its previews were not dropped at all — a Uf frame arriving after the
// settlement overwrote the sentence that answered the call with a fragment of
// the output the step had already given up on.
//
// It is called before the settlement, not after, and that order is the point:
// the settlement is the last word about these windows, so nothing may be raised
// after it. Closing first also means the close waits for any preview already
// emitting (preview holds the mutex across its send), so when it returns no
// preview is in flight and none can start.
//
// result is deliberately not gated by this: the settlement raises results
// through the same emitter, and the claim is what already decides those.
func (e *toolEmitter) close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
}

// newToolOutput creates a ToolOutputPart and raises the result that answers it
// so the UI is notified immediately as each tool finishes.
//
// Note: content is processed (nil → empty, error → TextPart) before the result
// is raised, so what the caller sees is never an empty result for a tool that
// had something to say.
//
// The error → TextPart substitution is the rule that makes a bare error
// readable at all: the parts are the only channel the model has, so a tool that
// fails with nothing else to say is understood through its error string. It is
// a fallback for exactly that case, not a general error channel — it cannot
// amend content that already exists, because it cannot tell which part of that
// content is output and which is the reason. So a tool that produces output of
// its own must state why it stopped inside that output; shell does,
// through commandHeader. Tools that report a stop as (nil, err) —
// edit and write among them — rely on this rule and get it for free.
func newToolOutput(em *toolEmitter, id string, contents []ContentPart, err error, historyID uint64, at time.Time) *ToolOutputPart {
	if contents == nil {
		contents = []ContentPart{}
	}
	isError := err != nil
	if isError && len(contents) == 0 {
		contents = []ContentPart{&TextPart{Text: err.Error()}}
	}
	// Shrink oversized images here, where the result is built: this one value
	// becomes both the UF frame the adapter sees and the part stored in
	// history, so fitting it once keeps the two from disagreeing (and pays the
	// shrink once instead of on every send). The ingest form is used, so an
	// image this client cannot decode is still stored as itself; the send gate
	// turns it into the note where that substitution belongs. See media_fit.go.
	contents = ShrinkImages(contents)
	// The result is its own part with its own time: the moment the tool ended —
	// not the moment the step that asked for it began, which can be minutes
	// earlier (thinking, then a long command, then a confirmation wait). The part
	// carries it, and so does the frame.
	//
	// Reported here, from the call's own goroutine, because the alternative costs
	// more than it saves: reporting from the step's loop would need that loop to
	// read the provider and the tools at once, and reading one source at a time is
	// what lets the step leave the provider whenever it needs to.
	//
	// The price is that two goroutines can reach for one window — this one, and
	// the settlement of a call the step gave up on — which is what the claim in
	// the emitter makes impossible.
	em.result(ToolResult{
		CallID:  id,
		ID:      historyID,
		Parts:   contents,
		IsError: isError,
		// The reason, when there is one. For a settlement this is the note the
		// step chose — "canceled by the user" rather than "did not complete" —
		// and the difference decides what the model does next.
		Cause: err,
		At:    at,
	})
	return &ToolOutputPart{
		ID:      id,
		Output:  contents,
		IsError: isError,
		ContentPartMeta: ContentPartMeta{
			HistoryID: historyID,
			Role:      RoleTool,
			Time:      at,
		},
	}
}
