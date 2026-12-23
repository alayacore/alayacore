package llm

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
)

// This file is the whole of "run a tool call": the two drivers that decide when a
// call starts, the lifecycle every call goes through, and the leaves that execute
// a tool and turn its output into a history part. Nothing here assembles a step
// or reads a stream — that is agent.go, and the seam between the two files is the
// newToolRunner and the two methods it returns.
//
// A step's tool calls are run by one of two drivers, behind this interface.
// streamEvents never asks which one it was given: it hands each completed call to
// add while the stream runs, and calls finish once the stream has ended. The mode
// is read exactly once, in newToolRunner, and has no other footprint in the
// streaming loop.
//
// Two drivers exist because the modes differ in one thing that cannot be shared:
// when a call may start. The parallel driver launches a call as soon as its
// arguments finish streaming, so calls overlap each other and the rest of the
// stream; the serial driver cannot know the model's full sequence until the stream
// is over. What a call *does* — confirmation, execution, its result, and what
// cancellation means — lives in runToolCall, shared, so neither driver can drift
// from the other on the semantics that matter.
//
// The stream's context is passed to both methods rather than stored on the
// driver: revive's context-as-argument rule is on, and this package holds no
// context in any struct — the driver borrows the stream's lifetime, it does not
// own it.
//
// One obligation comes with passing instead of holding: both methods must be
// given the same per-stream context. The parallel driver launches work under the
// one it gets in add and decides when to stop waiting under the one it gets in
// finish, so two different contexts would split its cancellation — a goroutine
// that cannot be canceled by anything the wait reacts to. streamEvents calls both
// a few lines apart with one local variable, which is why this is a comment and
// not a mechanism.
type toolRunner interface {
	// add takes one call whose arguments have completed, with the history ID
	// already minted for the result it will produce. The ID is minted by the
	// caller rather than here because numbering follows arrival, and arrival has
	// stopped by the time finish runs.
	add(ctx context.Context, tc *ToolInputPart, historyID uint64)

	// finish runs whatever has not run yet and returns every result the step
	// produced. A non-nil error means the step was cut short with calls
	// outstanding, or that a call failed this program rather than itself (a
	// panic, see callTool); the results produced up to that point come back with
	// it, so salvage can record the side effects that really happened.
	finish(ctx context.Context) ([]ContentPart, error)
}

// newToolRunner picks the driver for the agent's configured mode.
//
// The result channel and WaitGroup are passed in rather than owned: their
// deferred cancellation and wait are what guarantee no tool outlives the stream,
// and the salvage drain reads the channel directly, so both have to stay visible
// to streamEvents. The parallel driver uses them; the serial driver has no use
// for either — it is the only thing running, with nothing to wait for and no one
// to gather results from.
//
// The channel is bidirectional, not send-only, because the one driver that uses
// it both sends results into it and drains it in finish. sendToolResult still
// takes a send-only view, so the send half keeps its direction check.
func (a *Agent) newToolRunner(callbacks StreamCallbacks, resultCh chan ContentPart, wg *sync.WaitGroup) toolRunner {
	if a.config.SerialToolCalls {
		return &serialToolRunner{agent: a, callbacks: callbacks}
	}
	return &parallelToolRunner{
		agent:     a,
		callbacks: callbacks,
		resultCh:  resultCh,
		wg:        wg,
		failures:  make(chan error, 1),
	}
}

// queuedCall is a tool call the serial driver has accepted but not started.
type queuedCall struct {
	part      *ToolInputPart
	historyID uint64
}

// serialToolRunner runs a step's calls one at a time, in the order the model made
// them, each awaited before the next begins.
//
// It exists because a great many models and servers have no notion of parallel
// tool calls. Getting those endpoints to emit one call at a time is not something
// a client can enforce; the ordering is what the model observes as a consequence,
// so that is what the client enforces.
//
// The queue arrives in the model's own call order, because every provider
// declares it rather than let transport decide: Chat Completions sorts tool
// closures by `tool_calls[].index`, Anthropic delivers them by block index,
// Responses closes them one item at a time, and Gemini opens them in the order
// its parts carried them (see docs/providers.md → "Complete-event order"). The
// driver imposes no order of its own — it runs the queue as built.
//
// Starting only after the stream ends buys two properties the parallel driver
// cannot have: a stream that fails before then runs nothing at all, and a
// cancellation between two calls leaves the executed pairs recorded while the
// never-started calls are dropped. Hence finish reporting the context error
// rather than returning a short list: streamEvents' strict pairing would otherwise
// call "tool result missing" a defect over a call the cancellation legitimately
// prevented.
type serialToolRunner struct {
	agent     *Agent
	callbacks StreamCallbacks
	queue     []queuedCall
}

// The context is deliberately not taken here: nothing starts at add time, and the
// one that will run this call is the one finish is handed.
func (r *serialToolRunner) add(_ context.Context, tc *ToolInputPart, historyID uint64) {
	r.queue = append(r.queue, queuedCall{part: tc, historyID: historyID})
}

func (r *serialToolRunner) finish(ctx context.Context) ([]ContentPart, error) {
	results := make([]ContentPart, 0, len(r.queue))
	for _, q := range r.queue {
		result, ran, err := r.agent.callTool(ctx, q.part, q.historyID, r.callbacks)
		if err != nil {
			return results, err
		}
		if ran {
			results = append(results, result)
		}
		// Checked after the call, not before, so a tool that ran into a
		// cancellation mid-flight still reports its result — which is what the
		// parallel driver would have delivered for the same call.
		if err := ctx.Err(); err != nil {
			return results, err
		}
	}
	return results, nil
}

// parallelToolRunner launches one goroutine per call the moment its arguments
// complete, so calls overlap each other — and, where a provider closes a tool
// block mid-stream, the calls still streaming behind it. Results are gathered in
// whatever order they happen to arrive.
//
// The step's history order does not depend on that arrival order:
// attachToolResults re-pairs every result with its call by ID, in the sequence the
// model used.
type parallelToolRunner struct {
	agent     *Agent
	callbacks StreamCallbacks
	resultCh  chan ContentPart
	wg        *sync.WaitGroup

	// launched counts goroutines, and finish waits for exactly that many
	// results. A call canceled while awaiting confirmation sends none — it never
	// executed — so the wait is a select on the context rather than a bare
	// receive. Without that, the step would deadlock on a result that can never
	// arrive; the deferred cancel settles the goroutines and salvage recovers
	// whatever did.
	launched int

	// failures carries a call that panicked. One slot, because the first program
	// failure ends the step and a second must not block the goroutine that would
	// report it: a blocked sender would keep toolWg from settling, and the step
	// would hang instead of failing.
	failures chan error
}

func (r *parallelToolRunner) add(ctx context.Context, tc *ToolInputPart, historyID uint64) {
	r.launched++
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		result, ran, err := r.agent.callTool(ctx, tc, historyID, r.callbacks)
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

func (r *parallelToolRunner) finish(ctx context.Context) ([]ContentPart, error) {
	results := make([]ContentPart, 0, r.launched)
	for i := 0; i < r.launched; i++ {
		select {
		case result := <-r.resultCh:
			results = append(results, result)
		case err := <-r.failures:
			// A call that panicked sends no result, so the count can never be
			// reached: this case is what ends the wait, and it says what
			// happened instead of letting the step look like a call whose
			// result is missing.
			return results, err
		case <-ctx.Done():
			return results, ctx.Err()
		}
	}
	return results, nil
}

// ────────────────────────────────────────────────────────────────────────────
//
// What a driver runs: the life of one call, then the leaves.
//
// These four are here rather than in agent.go because no production code outside
// this file calls any of them: the drivers reach runToolCall and sendToolResult,
// runToolCall reaches executeTool and newToolOutput, and executeTool reaches
// newToolOutput. That closes the group, which is why moving one without the
// others would split the chain rather than gather it.
//
// Tests are the exception, and a deliberate one: agent_streaming_tool_test.go
// drives executeTool and runToolCall directly, because the streaming-variant
// dispatch and the unknown-tool path are cheaper to pin at that boundary than by
// composing a whole stream.
// ────────────────────────────────────────────────────────────────────────────

// callTool runs one tool call and turns a panic into this program's error instead
// of letting it end the process.
//
// A tool call runs on its own goroutine in the default mode, where no defer of the
// stream loop can reach it: a bug in a tool — or in a callback into the session
// that the call passes through, the confirmation wait and the output frame
// included — used to kill the process, and with it the conversation the user was
// in the middle of. streamEvents already refuses to let a panic take content the
// user watched (see its recover); a tool is the same event one layer down, and it
// gets the same answer: the step ends and reports it, the stack goes into the
// error because recovering is what hides it, and what the step had already
// recorded is salvaged exactly as for any other failed step.
//
// A panic deliberately does not become a tool *result*. A result is
// model-visible text that enters history and is re-sent on every later request,
// so a stack in it would follow the conversation around; and the model has no use
// for it — the report the user needs is the one on their screen.
func (a *Agent) callTool(ctx context.Context, tc *ToolInputPart, historyID uint64, callbacks StreamCallbacks) (part ContentPart, ran bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			part, ran = nil, false
			err = fmt.Errorf("agent: panic in tool %q: %v\n%s", tc.Name, r, debug.Stack())
		}
	}()
	part, ran = a.runToolCall(ctx, tc, historyID, callbacks)
	return part, ran, nil
}

// runToolCall is the whole life of one tool call: ask for confirmation when the
// tool needs it, execute, and produce the part that answers the call. It is the
// only implementation of that sequence — the parallel driver runs it in a
// goroutine per call, the serial driver runs it in a loop — so the two modes
// cannot disagree about what a denied, failed, or canceled call means.
//
// ok=false reports a call that never executed (canceled while awaiting
// confirmation), and such a call must stay out of history: an assistant
// tool_use without the tool_result that answers it is a conversation the next
// request cannot build (see gotcha 3). The window the call opened is not left
// to this function either — the step settles every call it leaves without a
// result (settleUnansweredToolCalls), so a path that runs nothing owes no frame.
func (a *Agent) runToolCall(ctx context.Context, tc *ToolInputPart, historyID uint64, callbacks StreamCallbacks) (ContentPart, bool) {
	if callbacks.ToolNeedsConfirm == nil || !callbacks.ToolNeedsConfirm(tc.Name) {
		return a.executeTool(ctx, tc, callbacks, historyID), true
	}

	select {
	case allowed := <-callbacks.OnToolConfirm(tc.ToConfirmRequest()):
		if !allowed {
			return newToolOutput(callbacks, tc.ID, nil, errors.New("Tool execution denied by user"), historyID), true
		}
		return a.executeTool(ctx, tc, callbacks, historyID), true
	case <-ctx.Done():
		// Canceled while waiting for confirmation — the tool never executed, so
		// it must NOT enter the salvaged history (it would look as if it ran and
		// failed; both collectors bail on the same cancellation, so no result can
		// deadlock either of them). Nothing is returned for the display either:
		// the step is over, and the settlement it runs on the way out answers
		// every call it leaves without a result (settleUnansweredToolCalls).
		return nil, false
	}
}

// sendToolResult delivers a tool result to the collector. It is designed
// around two channel states, each with a distinct guarantee:
//
//  1. Room available (common case, ≤16 in-flight results): the first
//     non-blocking send delivers immediately — even if the stream context
//     is already canceled. This is what makes the salvage drain
//     deterministic: salvage runs after all tool goroutines settle, so
//     every result that had room lands in resultCh and is recovered. A
//     single select between send and ctx.Done here would randomly drop
//     results when cancellation raced a just-completed tool — the bug
//     this two-step design replaces.
//
//  2. Channel full (more in-flight results than the 16-slot buffer): the
//     sender must WAIT rather than drop. On the normal path the collector
//     is actively draining and needs exactly execCount results — dropping
//     would starve it and deadlock the step. The ctx.Done case is the
//     escape hatch for the error path: once the collector has bailed,
//     nobody drains, so a blocked send would hang this goroutine — and
//     with it toolWg.Wait and Stream — forever; cancellation releases it.
//
// Net effect: never blocks when delivery is possible, never leaks when it
// isn't, and the salvage drain always sees whatever could be delivered.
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
func (a *Agent) executeTool(ctx context.Context, tc *ToolInputPart, callbacks StreamCallbacks, historyID uint64) ContentPart {
	var tool *Tool
	for _, t := range a.config.Tools {
		if t.Definition.Name == tc.Name {
			tool = &t
			break
		}
	}

	if tool == nil {
		return newToolOutput(callbacks, tc.ID, nil, fmt.Errorf("unknown tool: %s", tc.Name), historyID)
	}

	var content []ContentPart
	var err error
	if tool.ExecuteStreaming != nil {
		// Streaming variant: deliver ephemeral preview snapshots via
		// onDelta while the tool runs. The authoritative result is still
		// the returned []ContentPart — deltas are display-only.
		onDelta := func(text string) {
			if callbacks.OnToolOutputDelta != nil {
				// Preview frames are best-effort: a write failure must
				// not abort the tool execution.
				_ = callbacks.OnToolOutputDelta(tc.ID, text, historyID)
			}
		}
		content, err = tool.ExecuteStreaming(ctx, tc.Input, onDelta)
	} else {
		content, err = tool.Execute(ctx, tc.Input)
	}
	return newToolOutput(callbacks, tc.ID, content, err, historyID)
}

// newToolOutput creates a ToolOutputPart and fires the OnToolOutput callback
// so the UI is notified immediately as each tool finishes.
//
// Note: content is processed (nil → empty, error → TextPart) BEFORE the
// callback fires, so the callback always receives meaningful display text.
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
func newToolOutput(callbacks StreamCallbacks, id string, contents []ContentPart, err error, historyID uint64) *ToolOutputPart {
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
	// earlier (thinking, then a long command, then a confirmation wait). The UF
	// frame and the stored part carry this one value, read from the run's clock.
	at := callbacks.clock()
	if callbacks.OnToolOutput != nil {
		_ = callbacks.OnToolOutput(id, contents, err, historyID, at)
	}
	return &ToolOutputPart{ID: id, Output: contents, IsError: isError, ContentPartMeta: ContentPartMeta{HistoryID: historyID, Role: RoleTool, Time: at}}
}
