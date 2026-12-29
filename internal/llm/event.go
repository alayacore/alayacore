package llm

// Events: what the agent has to say while it works.
//
// The agent works, then emits; the consumer decides what to do with what arrived.
// Emitting is never conditional on an answer, which is what makes the load-bearing
// invariant below a property of this file rather than a discipline each call site
// upholds: the assembler runs whether or not anyone is listening, so a block
// always gets its history ID and its content.
//
// Two rules hold for the block events:
//
//   - An event describes a block the assembler already accepted. A boundary
//     naming a block the stream never opened produces no event at all: no
//     content, no ID, no empty window.
//   - Only the open mints and only the open times. A delta neither numbers a
//     block nor moves its timestamp, so the ID and At a close carries are the
//     same two values the open carried.
//
// Everything the agent has to say is here, including what arrives from per-tool
// goroutines: ToolResult and ToolPreview are reported by the calls that produced
// them, through the one emitter that raises at most one result per call.

import (
	"context"
	"encoding/json"
	"time"
)

// Event is one thing the agent reports: a block's progress, or a step
// boundary.
//
// The interface is sealed, as ContentPart is: a kind nobody handles is a compile
// error where the value is used rather than a silent drop in a type switch's
// default.
type Event interface {
	event()
}

// BlockKind says which kind of block an event is about. Text and reasoning are
// distinguished by it; a tool block is also identified by CallID, which the
// assembler owns (a call the provider left unnamed is minted one there, and a
// repeated one is renamed — see streamAssembler.claimCallID).
type BlockKind uint8

const (
	BlockText      BlockKind = iota // prose the model wrote
	BlockReasoning                  // reasoning/thinking content
	BlockToolInput                  // a tool call's name and arguments
)

// String names a kind the way the wire does, so a log line, a test failure and
// a frame's "type" all say the same word for the same block.
func (k BlockKind) String() string {
	switch k {
	case BlockText:
		return "text"
	case BlockReasoning:
		return "reasoning"
	case BlockToolInput:
		return "tool-input"
	}
	return "unknown"
}

// BlockOpen announces a block at the moment the stream opened it — before any
// fragment of it is delivered. It is the one event that fixes a block's
// identity: ID and At are minted here and never change, which is what lets an
// adapter build a block's window from this event and have the window agree with
// the part the record stores.
//
// CallID and Name are set for BlockToolInput only and empty otherwise.
type BlockOpen struct {
	Kind   BlockKind
	ID     uint64
	At     time.Time
	CallID string
	Name   string
}

func (BlockOpen) event() {}

// BlockDelta carries one fragment of a block's body.
//
// It carries no time and mints nothing: a fragment is not an arrival, so a block
// that only ever produced deltas is still numbered and timed by the open that
// preceded them. ID is the block's, already assigned.
//
// CallID is set for BlockToolInput and empty otherwise; Text is the fragment.
type BlockDelta struct {
	Kind   BlockKind
	ID     uint64
	CallID string
	Text   string
}

func (BlockDelta) event() {}

// BlockClose reports that a block finished. Text and At are the open's own
// values, so what a consumer was shown live and what the record stores cannot
// disagree about when the block appeared.
//
// The body travels with the close only as the assembler holds it: Text for
// BlockText and BlockReasoning, Input for BlockToolInput (repaired — the same
// value the tool will run with and the history will store).
type BlockClose struct {
	Kind   BlockKind
	ID     uint64
	At     time.Time
	CallID string
	Text   string
	Input  json.RawMessage
}

func (BlockClose) event() {}

// StepOpen announces that a step is beginning, before its request is sent.
//
// A consumer that shows progress counts from this. It carries nothing else: the
// step's content is not known yet and its cost is not known either.
type StepOpen struct {
	Index int
}

func (StepOpen) event() {}

// StepDone reports a step that finished: what it produced, what it cost, and how
// fast it was.
//
// Parts is the whole conversation, not the step's own slice — the caller derives
// the step's new parts from where its own baseline was (see the session's
// stepRecord). Usage is the provider's authoritative count for this step. Stats
// is zero when the step produced no output tokens, which is how a consumer tells
// "nothing to measure" from "the measurement is missing".
//
// Speed rides here rather than in an event of its own: the two are one fact about
// one step, reported to the same consumer, and one event cannot arrive out of
// order while two can.
type StepDone struct {
	Index int
	Parts []ContentPart
	Usage Usage
	Stats StepStats
}

func (StepDone) event() {}

// Retrying says a step's attempt failed transiently and the agent is about to
// wait and make it again — a re-send when the attempt delivered nothing, a
// continuation when its stream was cut (Agent.resumable).
//
// It is emitted before the wait, so a consumer can surface a rate limit while it
// is being handled instead of after the fact. Notice carries the whole of it.
type Retrying struct {
	Notice RetryNotice
}

func (Retrying) event() {}

// Unfinished says how many of a step's tool calls were left without a result
// when the step was cut short and did not wait for them.
//
// The wait is what normally guarantees no call outlives the step. A cut gives
// that up on purpose: a call blocked in a file system call cannot be
// interrupted, and holding the step open for it would mean a cancel that does
// not cancel. So the step ends, and this says what it left behind — the count is
// the honest answer to "did my file change?", which nothing else can tell.
//
// The count is calls with no result, not calls known to be executing: which
// calls are inside their tool is a fact only those calls' own goroutines hold,
// and this is reported at the end of a step that is ending. A call canceled at
// its confirmation prompt is among them, having never run.
type Unfinished struct {
	Count int
}

func (Unfinished) event() {}

// ToolResult is one tool call's answer: the parts it produced, and whether it
// failed.
//
// It is raised by whoever knows it, and there are two of those: the call that
// produced the answer, from its own goroutine and the moment it finished, and the
// settlement of a call the step gave up on waiting for. A cancel is what makes
// both happen at once — the step settles a call on its way out, and the tool may
// finish a moment later with an answer of its own.
//
// So the emitter claims each call id and the first writer wins. Without that, the
// screen and the record can disagree about one call: two frames for it, or a
// window closed with the settlement's sentence while history holds the tool's
// real answer. The claim is what TestOneFramePerCallIsSafeUnderConcurrentReporters
// pins, and it is load-bearing rather than ceremonial — that test runs the two
// raisers on genuinely concurrent paths, because every other test in the area
// waits for one side before looking at the other and so never sees the overlap.
//
// IsError says the call failed. Where the failure is the whole of the result,
// its text is in Parts (a tool that fails with nothing else to say is read
// through its error string); a tool that produced output of its own states why
// it stopped inside that output. So the reason is never only in IsError.
type ToolResult struct {
	CallID  string
	ID      uint64
	Parts   []ContentPart
	IsError bool
	// Cause is why there is no answer, when the step is what ended the call: a
	// tool canceled at its confirmation prompt, a call a cut step left behind.
	// It is nil for a call that ran and failed on its own — there the reason is
	// the tool's own, and it is in Parts as text.
	//
	// It travels because the cause decides what happens next. "did not complete"
	// reads as a tool failing by itself, and a model answers a failing tool by
	// running it again — which is the one thing someone who asked for this to
	// stop does not want. So a caller that shows this must be able to tell the
	// two, and a boolean cannot.
	Cause error
	At    time.Time
}

func (ToolResult) event() {}

// Confirmer decides whether a tool call has to be asked about, and answers when
// it does.
//
// It is one interface rather than two unrelated functions because it is the one
// thing on the boundary that is a genuine request and reply: the agent cannot
// proceed until it has an answer, so unlike every other member of the boundary it
// needs a value back, not a notification. Naming it as a capability says that,
// where two separate functions would only have said "these two go together".
//
// Confirm takes a context, and that is what makes a wait endable. Without one the
// only way out was for the caller to notice the task was over and clean up the
// pending answers behind it; with one, a cancel ends the wait the same way it ends
// everything else, and the cleanup is a backstop rather than
// the mechanism.
type Confirmer interface {
	// NeedsConfirm reports whether a call by this name must be asked about.
	NeedsConfirm(name string) bool

	// Confirm waits for the answer. It is called from the call's own goroutine,
	// which blocks until the answer arrives or ctx ends.
	Confirm(ctx context.Context, req ToolConfirmRequest) (bool, error)
}

// ToolPreview is a running tool's own progress — a command's output so far, a
// download's bytes.
//
// It rides the same stream as every other event and is reported by the call's own
// goroutine, exactly as ToolResult is, so it is as live as a result is: the call
// raises it the moment it has something, without waiting for the provider to
// move.
//
// Display-only and never persisted: the authoritative result is what the call
// returns, and a preview is a glimpse of a tool that has not finished.
type ToolPreview struct {
	CallID string
	ID     uint64
	Text   string
}

func (ToolPreview) event() {}
