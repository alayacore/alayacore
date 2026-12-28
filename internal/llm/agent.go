package llm

// Agent Tool-Calling Gotchas:
//
// 1. ONSTEPFINISH RECEIVES FULL HISTORY: OnStepFinish callback receives
//    the complete allContents slice (full conversation history), not just
//    the current step's content parts. The session layer derives the
//    step's new parts from this (the suffix after the previous step's
//    offset) and accumulates them into its Contents incrementally; the
//    authoritative final state is committed on task completion.
//    OnToolOutput should only send UI notifications, not append to
//    session contents.
//
// 2. INCOMPLETE TOOL CALLS ON CANCEL: When user cancels mid-tool-call, content may have
//    tool_use without matching tool_result. Clean up these orphaned tool calls before the
//    next API request to prevent errors.
//
// 3. TOOL RESULTS MUST MATCH TOOL CALLS 1:1: attachToolResults pairs each result
//    with its tool call by ID, and leaves no call without its answer — a nil
//    part in the step history panics later in GroupByRole. Identity is the
//    assembler's (streamAssembler.claimCallID): a call the provider left unnamed
//    is minted an id and a repeated one is renamed, so a step never reaches
//    execution holding two calls that one result cannot be told apart by. What
//    is left is a call whose result never arrived, and attachToolResults says
//    what it does with one and why the policy is the caller's.
//
// 4. TOOL GOROUTINES NEVER OUTLIVE STREAM: tool goroutines run under a per-stream
//    context tracked by a WaitGroup. On any error or early return the context is
//    canceled and all goroutines are awaited before streamEvents returns, so no
//    tool keeps executing (and no side effects happen) after the stream has
//    errored, and no goroutine leaks. See streamEvents and sendToolResult.
//    A cancel is the one exception, and the reason it is one is that a call
//    blocked in a file system call cannot be interrupted: waiting for it would
//    make the cancel a cancel that does not cancel.
//
// 5. ONE TOOL LIFECYCLE: confirm → execute → produce-result lives in
//    runToolCall alone. The driver decides when a call may start and nothing
//    else (see the toolRunner comment in agent_execution.go), so anything that
//    changes what a tool call does belongs in runToolCall, never in a driver;
//    anything that changes when calls start belongs in a driver, never in
//    streamEvents.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// ErrMaxStepsExceeded is returned when the agent loop reaches the configured maximum number of steps
// without the model producing a final text-only response.
var ErrMaxStepsExceeded = errors.New("agent loop exceeded maximum steps")

// ErrResponseTruncated is returned when the model's response was cut short
// due to hitting the output token limit (max_tokens / length).
var ErrResponseTruncated = errors.New("response truncated: hit output token limit")

// ErrNoAnswer is returned when a step the provider reported as finished holds no
// answer: no text and no tool call — reasoning alone is the shape providers reject
// (`content or tool_calls must be set`). The step is resumed, not re-sent.
var ErrNoAnswer = errors.New(reasonNoAnswer)

// Tool represents an executable tool
type Tool struct {
	Definition ToolDefinition
	Execute    func(ctx context.Context, input json.RawMessage) ([]ContentPart, error)

	// ExecuteStreaming is an optional streaming variant of Execute.
	// When set, the agent calls it instead of Execute. The onDelta
	// callback delivers ephemeral tool result preview snapshots for
	// display only (TagUserFDelta/Uf frames) — never used to assemble
	// the authoritative result, which is the returned []ContentPart.
	ExecuteStreaming func(ctx context.Context, input json.RawMessage, onDelta func(text string)) ([]ContentPart, error)
}

// AgentConfig configures the agent
type AgentConfig struct {
	Provider          Provider
	Tools             []Tool
	SystemPrompt      string // Default system prompt (base)
	ExtraSystemPrompt string // User-provided extra system prompt via --system flag
	MaxSteps          int

	// InputModalities is the active model's declared input modalities
	// (model.conf `input-modalities`), applied once per request before the
	// provider serializes anything — see FitInputModalities.
	//
	// nil means "not declared", which leaves the protocol's own matrix in
	// charge; that is what every model.conf without the key means, and it is
	// also the zero value AgentConfig literals get. An empty non-nil slice
	// declares a model that takes no media at all.
	InputModalities []string
}

// Agent orchestrates tool-calling loops
type Agent struct {
	config AgentConfig

	// callIDPrefix and callIDSeq name the tool calls a provider left without a
	// usable id (see streamAssembler.claimCallID). A random prefix per agent
	// plus a counter keeps an invented id from meeting one already in the
	// conversation — an earlier step's, or one an earlier process wrote into a
	// session file that was reopened — in the characters every wire accepts
	// ([A-Za-z0-9_]); the model name is not part of it.
	callIDPrefix string
	callIDSeq    atomic.Uint64
}

// NewAgent creates a new agent
func NewAgent(config AgentConfig) *Agent {
	// <= 0 means "no limit". Treating only 0 as unlimited left a negative
	// bound (from a hand-edited session file, say) to disable the loop
	// entirely while still reporting ErrMaxStepsExceeded.
	if config.MaxSteps <= 0 {
		config.MaxSteps = math.MaxInt
	}
	return &Agent{config: config, callIDPrefix: newCallIDPrefix()}
}

// newCallIDPrefix returns the per-agent prefix for invented call ids. Opaque to
// everyone: 8 hex characters, or the nanosecond clock if the random source
// fails — both only need to differ between agents.
func newCallIDPrefix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// nextCallID names one call a provider left without a usable id. A provider's
// own ids are used untouched; this only fills the gap.
func (a *Agent) nextCallID() string {
	return fmt.Sprintf("call_%s_%d", a.callIDPrefix, a.callIDSeq.Add(1))
}

// StreamCallbacks receives streaming events
//
// at is a block's time: the moment the stream opened it, taken with its history
// ID and carried on every callback that writes one of the block's frames
// (OnTextStart/OnTextComplete, OnReasoningStart/OnReasoningComplete,
// OnToolInputStart/OnToolInputComplete). The part the block becomes carries the
// same value (assembledBlock.at), so what an adapter is shown and what the
// record stores cannot disagree. Deltas carry no time: they neither open a
// block nor move its timestamp. OnToolOutput's at is its own moment — the tool
// ended — because a tool result is its own part, later than the call's time.
type StreamCallbacks struct {
	// OnTextStart / OnReasoningStart fire once per block, when the stream
	// opens it — the moment its history ID is minted and before any fragment
	// of it is delivered. They are the content-plane counterpart of
	// OnToolInputStart: the one hook that can announce a block whose
	// authoritative frame (the empty AX) is what an adapter builds its window
	// from. They fire whether or not any delta callback is registered, because
	// a block is announced in every mode; what differs is whether content
	// follows as deltas or rides the completion frame.
	OnTextStart         func(historyID uint64, at time.Time) error
	OnReasoningStart    func(historyID uint64, at time.Time) error
	OnTextDelta         func(delta string, historyID uint64) error
	OnTextComplete      func(text string, historyID uint64, at time.Time) error
	OnReasoningDelta    func(delta string, historyID uint64) error
	OnReasoningComplete func(text string, historyID uint64, at time.Time) error
	OnToolInputStart    func(toolCallID, name string, historyID uint64, at time.Time) error
	OnToolInputDelta    func(toolCallID, delta string, historyID uint64) error
	OnToolInputComplete func(toolCallID string, input json.RawMessage, historyID uint64, at time.Time) error
	OnToolOutput        func(toolCallID string, contents []ContentPart, err error, historyID uint64, at time.Time) error
	OnToolOutputDelta   func(toolCallID, text string, historyID uint64) error

	// OnToolConfirm is called for each tool that requires user confirmation.
	// It returns a channel that receives the user's decision (true = allowed).
	// Only tools for which ToolNeedsConfirm returned true trigger this callback.
	// The callback is called from a per-tool goroutine that blocks on the
	// returned channel until the user responds.
	OnToolConfirm func(request ToolConfirmRequest) <-chan bool

	// ToolNeedsConfirm reports whether a tool requires user confirmation.
	// If nil, no tools trigger confirmation — they all execute immediately.
	ToolNeedsConfirm func(name string) bool

	// OnRetry is called when a step's attempt — its request, or the stream that
	// answered it — failed transiently and the agent is about to wait and make it
	// again: a re-send when the attempt delivered nothing, a continuation when its
	// stream was cut (see resumeStep). It fires before the wait, so a caller can
	// surface the rate limit (or other transient failure) while it is being
	// handled instead of after the fact. Optional.
	OnRetry func(RetryNotice) error

	// OnUnfinishedToolCalls reports how many of a step's tool calls were left
	// without a result when the step was cut short and did not wait for them.
	// Optional.
	//
	// The wait is what normally guarantees no call outlives the step. A cut
	// gives that up on purpose: a call blocked in a file system call cannot be
	// interrupted, and holding the step open for it would mean a cancel that
	// does not cancel. So the step ends, and this says what it left behind —
	// the count is the honest answer to "did my file change?", which nothing
	// else can tell.
	//
	// The count is calls with no result, not calls known to be executing: which
	// calls are inside their tool is a fact only those calls' own goroutines
	// hold, and this is reported at the end of a step that is ending. A call
	// canceled at its confirmation prompt is among them, having never run.
	OnUnfinishedToolCalls func(count int) error

	// StepCanceled reports whether a person asked for this task to stop.
	//
	// It exists because ctx cancellation does not say who ended it, and more
	// than one thing does: a person asking for the stop, the session tearing
	// down, and a failed write to the adapter. Only the caller knows which, so
	// only the caller can say. Optional — a caller that does not provide it
	// leaves the step unable to attribute the stop, and the step then says only
	// what it can see.
	StepCanceled func() bool

	OnStepStart  func(step int) error
	OnStepFinish func(contents []ContentPart, usage Usage) error

	// OnBeforeSend is called at the top of every step, before that step's
	// request is sent, with the history as it currently stands. It may return
	// a replacement history (e.g. a compacted conversation); a nil return
	// leaves the history unchanged, and a non-nil error aborts the task.
	//
	// When a replacement is returned it becomes the working history for this
	// and every subsequent step, and is what a final StreamResult reports. The
	// caller owns the replacement's numbering: the agent does not renumber the
	// parts it is handed, because they were numbered when the caller produced
	// them (see Session's mid-task auto-summarization).
	//
	// Providing this hook is also what lets a step that was cut mid-answer be
	// resumed: the trailing user part its continuation needs is the caller's to
	// append, so a prompt without the hook is not resumed (see resumeStep).
	OnBeforeSend func(contents []ContentPart) ([]ContentPart, error)

	// OnStepStats reports per-step speed metrics (TTFT, duration, tok/s)
	// computed from the provider's authoritative usage. Fired after the
	// step's stream completes and before OnStepFinish. Not fired for
	// failed/canceled steps that never produced a StepCompleteEvent.
	OnStepStats func(StepStats) error

	// IDGen provides unique history IDs. Called once per content block
	// (first delta for Ax, once for each AF/UF). The returned ID is
	// passed to callbacks and stored on the ContentPart.
	IDGen func() uint64

	// Now is the clock block times are read from (the `at` above, and the
	// time a tool result is timestamped with). Nil means time.Now; the session
	// passes its own clock here so every message time — a block's, a tool
	// result's, a user part's — comes from one source, and a test can pin it
	// instead of sleeping. See StreamCallbacks.clock and streamAssembler.now.
	Now func() time.Time
}

// clock reads the run's clock: the caller's when it supplied one (Now), the
// wall clock otherwise.
func (c StreamCallbacks) clock() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// ToolConfirmRequest represents a single tool call awaiting user confirmation.
type ToolConfirmRequest struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// StreamResult is the final result of streaming.
// Contents is the full conversation history (allContents).
// Usage is the total token usage summed across all steps.
//
// Note: Both fields are also available per-step via OnStepFinish callback.
// StreamResult serves as a convenience return for callers that don't use
// the callback or want a final summary after Stream() returns.
type StreamResult struct {
	Contents []ContentPart
	Usage    Usage
}

// beforeSend applies the OnBeforeSend hook, returning the history the step
// should be sent on: the hook's replacement when it returns one, otherwise the
// history it was given. A nil-returning hook and a nil hook are one case here —
// both mean "unchanged" — which keeps the loop's own control flow flat.
func beforeSend(callbacks StreamCallbacks, contents []ContentPart) ([]ContentPart, error) {
	if callbacks.OnBeforeSend == nil {
		return contents, nil
	}
	next, err := callbacks.OnBeforeSend(contents)
	if err != nil {
		return nil, err
	}
	if next == nil {
		return contents, nil
	}
	return next, nil
}

// Stream executes the agent with streaming callbacks.
//
// Each tool call is confirmed and executed as soon as its arguments complete (on
// ToolInputCompleteEvent), so calls overlap. Whether a call can start while later
// calls are still streaming is decided by the provider, not here: Anthropic
// closes a tool block mid-message, while OpenAI delivers every closure together
// after its stream ends — so on OpenAI the overlap is between the tools, not
// between a tool and the stream. See docs/providers.md → "Complete-event order".
func (a *Agent) Stream(ctx context.Context, contents []ContentPart, callbacks StreamCallbacks) (*StreamResult, error) {
	allContents := make([]ContentPart, len(contents))
	copy(allContents, contents)

	var totalUsage Usage
	// resumes counts the steps in a row that were resumed because their stream
	// was cut mid-answer (see resumeStep). A step that lands clears it: the same
	// budget bounds a broken connection that never recovers, not a long task that
	// loses the network once every few steps. It is separate from sendWithRetry's
	// own attempt budget, and bounded by the same maxRetries.
	var resumes int

	for step := 1; step <= a.config.MaxSteps; step++ {
		// OnBeforeSend runs before the step is announced and before its
		// request is built, so a caller that rewrites the history (e.g. to
		// compact it) does so for a step that has not started yet.
		next, err := beforeSend(callbacks, allContents)
		if err != nil {
			return nil, err
		}
		allContents = next

		if callbacks.OnStepStart != nil {
			if cbErr := callbacks.OnStepStart(step); cbErr != nil {
				return nil, cbErr
			}
		}

		// One attempt is the request and its stream together, and sendWithRetry
		// re-sends both as a unit — see its docs for what "delivered nothing"
		// means and why that is the only thing it retries. A step is announced
		// once (OnStepStart above) however many attempts it takes.
		attempt, err := a.sendWithRetry(ctx, allContents, callbacks)
		if err != nil {
			// A failed step may still have executed tools whose side effects
			// already happened (file writes, commands). Fold their salvaged
			// input+result pairs into the history, so the continuation this
			// failure may become — or the user's own :continue, once the
			// budget is spent — sees a state consistent with reality.
			if len(attempt.contents) > 0 {
				allContents = append(allContents, attempt.contents...)
				if callbacks.OnStepFinish != nil {
					if cbErr := callbacks.OnStepFinish(allContents, attempt.usage); cbErr != nil {
						return nil, cbErr
					}
				}
			}
			// A step whose stream was cut after it delivered content cannot be
			// re-sent — the content is on screen and in history — but it can be
			// finished. resumeStep decides that, announcing the wait through
			// OnRetry; a nil return means the next step is the continuation, on
			// the history that now holds the salvage.
			if resumeErr := a.resumeStep(ctx, step, resumes, err, callbacks); resumeErr != nil {
				return nil, resumeErr
			}
			resumes++
			continue
		}
		resumes = 0

		allContents = append(allContents, attempt.contents...)

		// Complete the step stats: authoritative output tokens from the
		// provider usage; TPS is 0 for tool-only steps or degenerate
		// durations. Fired before OnStepFinish so consumers can publish
		// the stats ahead of the step-finish broadcast.
		if err := a.completeStepStats(callbacks, step, attempt.usage, &attempt.stats); err != nil {
			return nil, err
		}

		if callbacks.OnStepFinish != nil {
			if err := callbacks.OnStepFinish(allContents, attempt.usage); err != nil {
				return nil, err
			}
		}

		totalUsage.InputTokens += attempt.usage.InputTokens
		totalUsage.OutputTokens += attempt.usage.OutputTokens

		if attempt.truncated {
			return &StreamResult{Contents: allContents, Usage: totalUsage}, ErrResponseTruncated
		}
		if !hasToolInputs(attempt.contents) {
			return &StreamResult{Contents: allContents, Usage: totalUsage}, nil
		}
	}

	return &StreamResult{Contents: allContents, Usage: totalUsage}, ErrMaxStepsExceeded
}

// stepOutcome is what one successful attempt of a step produced: the record the
// step contributes to history, its usage, whether the model was cut off, and the
// stats the caller completes once the step number is known. On a failed attempt
// contents holds the salvage — what streamed before the failure — so a step that
// dies part-way still contributes the tool pairs whose side effects happened.
type stepOutcome struct {
	contents  []ContentPart
	usage     Usage
	truncated bool
	stats     StepStats
}

// sendWithRetry runs one step's attempt — its request and its stream — and
// re-sends the whole attempt on a failure that delivered nothing: a transient
// pre-stream failure (see IsRetryable), or a stream that ended with an error
// before it recorded anything (streamBreakError).
//
// The condition is "delivered nothing", and streamBreakError and
// streamAssembler.empty are where it is defined. A request that failed inside
// StreamMessages cannot have delivered anything, and neither can a stream that
// died before it recorded anything — which is why both are re-sent. Once a block
// has been opened the error comes back marked as a streamCutError: nothing is
// re-sent, because content the user already watched stream in cannot be taken
// back, and the step loop resumes it instead (resumeStep).
//
// A broken stream is retried by construction rather than by classification: a
// stream failure never arrives inside a *url.Error and carries no status, so
// asking IsRetryable would only ever say no.
//
// Each retry is announced through callbacks.OnRetry *before* the wait, so the
// adapter can show what is happening; the wait itself is interruptible, so
// :cancel is honored during a backoff. The attempt's own start time is what feeds
// the stats, so retry waits are charged to neither TTFT nor tok/s.
func (a *Agent) sendWithRetry(ctx context.Context, contents []ContentPart, callbacks StreamCallbacks) (stepOutcome, error) {
	// The model's own declaration is applied once per request, here rather than
	// in each provider: it is a fact about the model, not about the wire, and
	// every provider would otherwise need the same walk. It only narrows — the
	// provider's own media gate still runs and still has the last word.
	contents = FitInputModalities(contents, a.config.InputModalities)

	for attempt := 1; ; attempt++ {
		attemptStart := time.Now()

		var out stepOutcome
		events, err := a.config.Provider.StreamMessages(
			ctx, contents, a.toolDefinitions(), a.config.SystemPrompt, a.config.ExtraSystemPrompt)
		if err != nil {
			// The prefix every log and doc has used for a request that never
			// produced a stream. A stream failure below is reported in the
			// provider's own words instead.
			err = fmt.Errorf("provider stream failed: %w", err)
		} else {
			out.contents, out.usage, out.truncated, err = a.streamEvents(ctx, events, callbacks, attemptStart, &out.stats)
		}
		if err == nil {
			return out, nil
		}

		// The caller's cancellation outranks the failure it caused, and it is
		// checked first for two reasons. An attempt abandoned mid-flight comes
		// back as whatever the transport or the stream was doing at the time — a
		// reset, a closed socket, an EOF — and the next attempt would refuse to
		// run, so announcing a retry would be a lie. And the budget has no say in
		// it: a cancel that lands on the last attempt is still the user's
		// decision, not the failure the budget happened to end on.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return out, ctxErr
		}

		var broke *streamBreakError
		retryable := errors.As(err, &broke) || IsRetryable(err)

		retriesUsed := attempt - 1
		if retriesUsed >= maxRetries || !retryable {
			return out, err
		}

		if waitErr := announceAndWait(ctx, retriesUsed+1, err, callbacks); waitErr != nil {
			return out, waitErr
		}
	}
}

// resumeStep finishes a step that delivered content and stopped: a stream cut by an
// error (streamCutError), or a model that reasoned and stopped without answering
// (ErrNoAnswer). The content is on the adapter's screen and in history, so it cannot
// be re-sent — the step is continued instead, the user's own `:continue`.
//
// What the continuation carries is the caller's, because the history is: whether a
// trailing "Continue" is added is the same rule `:continue` follows, and it already
// lives with the history (Session.stepUserParts). So a caller without that hook is
// not resumed — it gets the error and answers it its own way.
//
// The budget is maxRetries consecutive resumes, cleared by a step that lands, and a
// continuation spends the step budget as one.
func (a *Agent) resumeStep(ctx context.Context, step, resumes int, err error, callbacks StreamCallbacks) error {
	var cut *streamCutError
	if !errors.As(err, &cut) && !errors.Is(err, ErrNoAnswer) {
		return err
	}
	if callbacks.OnBeforeSend == nil {
		return err
	}
	if resumes >= maxRetries || step >= a.config.MaxSteps {
		return err
	}
	// The caller's cancellation outranks the failure it caused, and the budget
	// has no say in it — the same rule sendWithRetry states for the last
	// attempt. This is a backstop rather than the usual path: an attempt its
	// caller gave up on comes back from sendWithRetry already reported as the
	// cancellation, so what is left here is a cancel that lands after that,
	// inside OnStepFinish. What it prevents is announcing a resume whose wait
	// would return the cancellation at once.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return announceAndWait(ctx, resumes+1, err, callbacks)
}

// completeStepStats fills the authoritative fields of a step's stats
// (step number, output tokens from provider usage, tok/s) and fires
// OnStepStats.
//
// TokensPerSec is the end-to-end throughput — OutputTokens over
// the whole round-trip Duration (request/network latency and TTFT
// included). Deliberately simple and gate-free: any completed step with
// output tokens gets a speed, so the display never blanks out. It is NOT
// the server-side decode rate (that cannot be observed exactly from the
// client; subtracting TTFT would inflate short/burst outputs). Returns
// the callback error, if any.
func (a *Agent) completeStepStats(callbacks StreamCallbacks, step int, stepUsage Usage, stepStats *StepStats) error {
	stepStats.Step = step
	stepStats.OutputTokens = stepUsage.OutputTokens
	if stepStats.Duration > 0 && stepStats.OutputTokens > 0 {
		stepStats.TokensPerSec = float64(stepStats.OutputTokens) / stepStats.Duration.Seconds()
	}
	if callbacks.OnStepStats != nil {
		return callbacks.OnStepStats(*stepStats)
	}
	return nil
}

// streamEvents iterates streaming events, firing callbacks and assembling the
// step's record. Returns the assembled content parts (assistant response +
// tool results), usage, and whether the response was truncated. History IDs are
// minted by the assembler on each block's first appearance and passed to
// callbacks, so a window on screen and the part that gets persisted are the same
// block.
//
// An error that arrives with the record still empty comes back wrapped in a
// *streamBreakError: it means this attempt delivered nothing, which is what lets
// the caller re-send it (see sendWithRetry). An error that arrives once a block
// has been opened comes back wrapped in a *streamCutError instead: the attempt
// cannot be re-sent, and the step loop resumes it (see resumeStep).
//
// Tool goroutines (started per ToolInputCompleteEvent) are tracked with a
// WaitGroup and run under a per-stream context. On ANY exit path — stream error,
// callback failure, pairing failure, or a panic inside the loop — the context is
// canceled first and all tool goroutines are waited on before returning, so no
// tool keeps executing (and no goroutine leaks) after the stream has errored.
// Once they settle, the deferred salvage builds the step's record from whatever
// streamed: reasoning and text as received, plus every tool call whose result
// arrived. A panic is converted into the step's error rather than allowed to
// unwind, because the task goroutine has no recover and a crash would discard
// content the user already watched.
//
//nolint:gocyclo // switch dispatch over 8 event types with callback guards
func (a *Agent) streamEvents(ctx context.Context, events iter.Seq2[StreamEvent, error], callbacks StreamCallbacks, stepStart time.Time, stats *StepStats) (stepContents []ContentPart, stepUsage Usage, truncated bool, err error) {
	var results []ContentPart // tool outputs as they are collected
	// completed records that the step's terminal event arrived, which is what
	// makes any later error the stream's epilogue rather than its verdict (see
	// the loop below).
	completed := false

	// Per-stream context, canceled on every exit path (defer below).
	// Deriving from the caller's ctx keeps task cancellation working:
	// when the caller cancels, this ctx is canceled too, and vice versa.
	streamCtx, cancelStream := context.WithCancel(ctx)

	// Channel for collecting all tool execution results.
	// Buffered so sender goroutines exit immediately after execution.
	// Capacity 16 covers all tool results in practice.
	resultCh := make(chan ContentPart, 16)

	// Tracks in-flight tool goroutines. Deferred cleanup order (LIFO):
	//   cancelStream (+ the wait, unless the step was cut) → salvage → settle
	//   → report what the cut left running
	// cancelStream must run before the wait so canceled tools terminate; the wait
	// is skipped when the caller stopped the step, because a call that cannot be
	// interrupted would otherwise outlast the cancel that asked for it.
	// salvage runs after them, so all
	// surviving sends are already in resultCh and the drain is
	// deterministic (no race with in-flight senders).
	//
	// What a failed step still contributes: the reasoning and text streamed so
	// far, plus tool pairs whose results arrived. The content a step produced is
	// part of what happened — replaying a bare tool_use to an endpoint that
	// expects the reasoning alongside it shows the model a task it never emitted,
	// and the longer the thinking, the worse that reads. A partial answer is kept
	// for the same reason max_tokens truncation keeps one: it is what lets
	// :continue resume the task.

	// The step's record, assembled here from the stream: content, block
	// identity, history IDs, and layout. One assembler serves every path out of
	// this function — a step that finished, one that errored, one that was
	// canceled — so what a task contributes to history cannot depend on how it
	// ended. Its IDs are minted when a block first appears, which is the same
	// moment an adapter first hears about it, so a window on screen and the part
	// that gets persisted are two views of one block.
	//
	// callbacks.IDGen may be nil: a caller that does not persist content asks for
	// no numbering, and the blocks still carry their content. Tool call ids are
	// the assembler's own: a call the provider did not name is minted one there,
	// so no step reaches execution with an id that cannot pair its result.
	assembler := newStreamAssembler(callbacks.IDGen, a.nextCallID, callbacks.Now)

	var toolWg sync.WaitGroup

	// One frame per call. A call takes exactly one result and the record holds
	// exactly one, so the screen showing two is the screen disagreeing with the
	// history — and the case that produces two is a cancel: the step settles a
	// call on its way out, and the tool may still finish afterwards and report.
	//
	// First writer wins, which is what makes the two agree. A tool that reports
	// while the step is still collecting has its result in the record and the
	// settlement skips it; a tool that reports after the step has gone has its
	// frame dropped, because the settlement already answered. Either way what a
	// person reads is what the next request is sent.
	//
	// Reached from both goroutines — the step settles, tools report — so the
	// claim is guarded. A plain map and a mutex rather than sync.Map: every key
	// is written exactly once and read to test for that write, which is the
	// write-heavy shape sync.Map is documented not to suit.
	var claimedMu sync.Mutex
	claimed := make(map[string]bool)
	oncePerCall := callbacks
	if callbacks.OnToolOutput != nil {
		oncePerCall.OnToolOutput = func(id string, contents []ContentPart, err error, historyID uint64, at time.Time) error {
			claimedMu.Lock()
			dup := claimed[id]
			claimed[id] = true
			claimedMu.Unlock()
			if dup {
				return nil
			}
			return callbacks.OnToolOutput(id, contents, err, historyID, at)
		}
	}

	// The driver for this step's tool calls. Nothing else in this function knows
	// how they are scheduled: the event loop hands calls to it, and the
	// collection below asks it to finish.
	runner := a.newToolRunner(oncePerCall, resultCh, &toolWg)

	// Report what a cut left running, after the salvage below has collected
	// every result that did arrive — so the count is calls with no result, not
	// calls that had not reported yet. Registered before the settle below, so it
	// runs last of the three.
	defer func() { reportUnfinishedToolCalls(ctx, callbacks, assembler, results) }()

	// Settle whatever this step leaves unanswered, on the way out (see
	// settleUnansweredToolCalls). Registered before the salvage below so it runs
	// after it — defers are LIFO — because the drain there is what collects the
	// results a tool goroutine did manage to deliver, and that is the difference
	// between a call that answered and one that never will.
	defer func() { settleUnansweredToolCalls(oncePerCall, assembler, results) }()

	defer func() {
		// A panic in the loop below is a bug, and a bug is not a reason to take
		// the user's content with it: what they watched stream in is already in
		// the assembler, so convert the panic into the step's error and let the
		// salvage run. The caller then handles it as it handles any failed step —
		// record saved, error reported, session still alive. Without this the
		// named err stays nil, the salvage below skips itself, and the unwinding
		// reaches the task goroutine, which has no recover: the process dies
		// holding nothing.
		//
		// The stack goes into the error because recovering is what hides it, and
		// a swallowed panic nobody can diagnose is worse than a crash.
		panicked := false
		if r := recover(); r != nil {
			panicked = true
			err = fmt.Errorf("agent: panic while streaming the step: %v\n%s", r, debug.Stack())
		}
		if err == nil && !panicked {
			return
		}
		// A cut step keeps what it streamed. A call whose result never arrived is
		// settled with the sentence its cause calls for, and the reported IDs are
		// ignored here on purpose: a step that was cut is expected to have calls
		// it never answered, and settling them is what keeps the record agreeing
		// with the window that was closed with the same sentence.
		results = collectResults(results, resultCh)
		if contributed, _ := attachToolResults(assembler.parts(), results, callbacks.clock(), incompleteNote(callbacks)); len(contributed) > 0 {
			stepContents = contributed
		}
	}()
	defer func() {
		cancelStream()
		// A cancel is the user asking for this to stop, and the wait is what
		// would keep asking after that. A tool call blocked in a file system
		// call cannot be interrupted — Go has no way to cancel one — so waiting
		// here means a cancel that does not cancel: the step never ends, and
		// neither does the task.
		if stepCanceled(ctx) {
			return
		}
		toolWg.Wait()
	}()

	for event, err := range events {
		if err != nil {
			// An error that arrives *after* the step's terminal event is about
			// the bytes that follow the answer, not about the answer: the model
			// finished, and a socket that dies afterwards cannot un-finish what
			// it finished. Break rather than return, because the step's tool
			// calls are complete and still have to be collected below — and let
			// the next step's request report the connection if it really is
			// gone, which it will, loudly and with a retry.
			if completed {
				break
			}
			// Nothing recorded means nothing was delivered, so the attempt can
			// be re-sent (streamBreakError). Boundaries for blocks the stream
			// never opened — the OpenAI provider closes all three — are not
			// delivery, which is why this asks the record, not an event count.
			if assembler.empty() {
				return nil, Usage{}, false, &streamBreakError{err: err}
			}
			// Something was delivered, so the same failure is marked as a cut:
			// it is not re-sent, it is resumed (see Agent.resumeStep). Marking
			// it here rather than letting the step loop guess keeps the
			// distinction structural — a callback error, a pairing defect or a
			// panic is a failure of this program, and no amount of asking the
			// model again repairs one.
			return nil, Usage{}, false, &streamCutError{err: err}
		}

		// A note on every case below: the content method runs before the
		// callback guard, and so does the history ID it mints along with the
		// block. Whether the caller wants to *display* a block must not decide
		// whether that block *has an ID* or *has content* — a missing callback
		// used to leave the persisted part holding the zero value,
		// indistinguishable from "never numbered".
		switch e := event.(type) {
		case TextDeltaEvent:
			stats.setFirstToken(stepStart)
			opened := assembler.text(e.Position, e.Key, e.Delta)
			if opened && callbacks.OnTextStart != nil {
				if err := callbacks.OnTextStart(assembler.historyID(e.Key), assembler.openedAt(e.Key)); err != nil {
					return nil, Usage{}, false, err
				}
			}
			if callbacks.OnTextDelta != nil {
				if err := callbacks.OnTextDelta(e.Delta, assembler.historyID(e.Key)); err != nil {
					return nil, Usage{}, false, err
				}
			}

		case TextCompleteEvent:
			// A boundary naming a block the stream never opened is refused here
			// and at the assembler: no content, no ID, no empty window.
			exists := assembler.close(e.Position, e.Key)
			if exists && callbacks.OnTextComplete != nil {
				if err := callbacks.OnTextComplete(assembler.body(e.Key), assembler.historyID(e.Key), assembler.openedAt(e.Key)); err != nil {
					return nil, Usage{}, false, err
				}
			}

		case ReasoningDeltaEvent:
			stats.setFirstToken(stepStart)
			opened := assembler.reasoning(e.Position, e.Key, e.Delta)
			if opened && callbacks.OnReasoningStart != nil {
				if err := callbacks.OnReasoningStart(assembler.historyID(e.Key), assembler.openedAt(e.Key)); err != nil {
					return nil, Usage{}, false, err
				}
			}
			if callbacks.OnReasoningDelta != nil {
				if err := callbacks.OnReasoningDelta(e.Delta, assembler.historyID(e.Key)); err != nil {
					return nil, Usage{}, false, err
				}
			}

		case ReasoningCompleteEvent:
			exists := assembler.close(e.Position, e.Key)
			if exists && callbacks.OnReasoningComplete != nil {
				if err := callbacks.OnReasoningComplete(assembler.body(e.Key), assembler.historyID(e.Key), assembler.openedAt(e.Key)); err != nil {
					return nil, Usage{}, false, err
				}
			}

		case ToolInputStartEvent:
			// The id comes back from the assembler rather than from the event:
			// it is the one the call is known by from here on, minted when the
			// provider named none (or named one another call holds).
			id := assembler.toolStart(e.Position, e.Key, e.ID, e.Name)
			if callbacks.OnToolInputStart != nil {
				if err := callbacks.OnToolInputStart(id, e.Name, assembler.historyID(e.Key), assembler.openedAt(e.Key)); err != nil {
					return nil, Usage{}, false, err
				}
			}

		case ToolInputDeltaEvent:
			stats.setFirstToken(stepStart)
			assembler.toolArgs(e.Position, e.Key, e.Delta)
			if callbacks.OnToolInputDelta != nil {
				id := assembler.callID(e.Key)
				if id == "" {
					// No start event has named this block, so nothing was shown
					// for it either: pass the event's own id along, as before.
					id = e.ID
				}
				if err := callbacks.OnToolInputDelta(id, e.Delta, assembler.historyID(e.Key)); err != nil {
					return nil, Usage{}, false, err
				}
			}

		case ToolInputCompleteEvent:
			if !assembler.close(e.Position, e.Key) {
				break // a call with no streamed arguments is not a call to run
			}
			// The assembled arguments, repaired, become the part that both
			// execution and history use — one value for both, so a tool cannot
			// run with an input different from the one it was recorded with.
			id, name, args := assembler.toolCall(e.Key)
			if name == "" {
				// A tool_use needs a name to be replayed: every provider's
				// request builder sends it back under that name, and the
				// session file refuses a frame without one. A provider that
				// completed a call without ever naming it has not described a
				// call — fail the step here rather than record a part no later
				// request can build (or write a session file that cannot load).
				if id == "" {
					// No start event named this block, so the assembler has none
					// and the event's own is the only one there is to report.
					id = e.ID
				}
				return nil, Usage{}, false, fmt.Errorf("provider streamed a tool call without a name (call-id %q)", id)
			}
			input := json.RawMessage(args)
			repairToolInput(&input, name, a.config.Tools)
			tc, created := assembler.beginToolCall(e.Key, input)
			if tc == nil {
				// The key was opened as a different kind of block, so this
				// boundary describes something the stream never started.
				break
			}
			if !created {
				// A repeated boundary for a call already started: a provider
				// (or a proxy) sent ToolInputCompleteEvent twice for one call.
				// The first boundary delivered the frame and started the call;
				// starting it again would execute the tool a second time, so
				// the repeat ends here.
				break
			}

			if callbacks.OnToolInputComplete != nil {
				if err := callbacks.OnToolInputComplete(tc.ID, tc.Input, tc.HistoryID, tc.Time); err != nil {
					return nil, Usage{}, false, err
				}
			}
			runner.add(streamCtx, tc, genHistoryID(callbacks))

		case BlockStateEvent:
			// State is recorded and not displayed: an adapter draws content, and
			// a signature is not content. Nothing here is guarded by a callback,
			// for the same reason the delta methods are not — whether anyone is
			// watching must not decide whether the record keeps what the protocol
			// needs replayed.
			assembler.state(e.Position, e.Key, e.State)

		case StepCompleteEvent:
			stepUsage = e.Usage
			// The record is built here from what streamed, exactly as the
			// failed-step path above builds it from what streamed — same
			// assembler, so a step cannot be described two ways depending on how
			// it ended. Tool calls are still incomplete at this point: their
			// results are collected below and attached there.
			stepContents = assembler.parts()
			completed = true
			if e.StopReason == "max_tokens" || e.StopReason == "length" {
				truncated = true
			}
			// Truncation outranks this: it says why the reply stopped.
			if !truncated && !answered(stepContents) {
				return nil, Usage{}, false, ErrNoAnswer
			}
			// Stream ended: capture the round-trip duration (request →
			// stream end, TTFT included). Tool execution happens after
			// this event (parallel goroutines collected below), so tool
			// time is excluded from the speed measurement.
			stats.Duration = time.Since(stepStart)
		}
	}

	// Collect the step's tool results. The driver decides what "collect" means —
	// waiting on goroutines launched during the stream, or running the calls now —
	// and a canceled step hands back the results it did produce along with the
	// error, so the deferred salvage can still record them.
	stepResults, runErr := runner.finish(streamCtx)
	results = append(results, stepResults...)
	if runErr != nil {
		return nil, Usage{}, false, runErr
	}

	// Attach each result to the call it answers, in the order the model made
	// them. A step that claims it finished must have answered every call it
	// recorded, so anything it could not answer is a defect to fail on rather
	// than content to drop.
	reordered, incomplete := attachToolResults(stepContents, results, time.Time{}, errToolCallIncomplete)
	if len(incomplete) > 0 {
		return nil, Usage{}, false, fmt.Errorf("tool call %q has no result in a step that finished", incomplete[0])
	}
	stepContents = reordered

	return stepContents, stepUsage, truncated, nil
}

// errToolCallIncomplete is what the window of a call that never finished shows.
// It states the only thing the step knows for certain: no result is coming.
//
// It is the whole of that sentence — the task edge settles its stragglers
// without one, because a window there carries no record of what the missing
// frame would have said.
var errToolCallIncomplete = errors.New("tool call did not complete")

// errCanceledByUser is what a call a person stopped shows instead.
//
// Naming the cause matters because the cause decides what happens next: "did not
// complete" reads as a tool failing on its own, and a model answers a failing
// tool by running it again — which is the one thing someone who asked for this
// to stop does not want.
//
// It is written only from what the caller attests (see userCanceled), never from
// ctx cancellation, which does not say who ended it. And it says nothing about
// whether the call ran, deliberately: a stop leaves one call mid-execution and
// another canceled at its confirmation prompt and never run, and the step cannot
// tell them apart, so any claim either way is false for one of them.
var errCanceledByUser = errors.New("canceled by the user")

// stepCanceled reports whether this step was cut short by its context ending.
//
// It answers *whether*, not *by whom*, and those are two questions with two
// different sources of evidence — see userCanceled. The ctx it checks is the
// caller's, not the per-stream one: cancelStream is deferred on every exit path,
// so the stream's ctx is always done by the time a step is over. Every other way
// out of a step — a provider error, a panic — leaves the caller's ctx live.
func stepCanceled(ctx context.Context) bool { return ctx.Err() != nil }

// userCanceled reports whether a person asked for this to stop.
//
// Only the caller can answer it. ctx cancellation is evidence that a step ended,
// not evidence of who ended it: a person asking for the stop, the session
// tearing down and a failed write to the adapter all end the same context, and
// only the first is a decision someone made.
func userCanceled(callbacks StreamCallbacks) bool {
	return callbacks.StepCanceled != nil && callbacks.StepCanceled()
}

// incompleteNote is the sentence a call this step leaves without a result is
// answered with: the stop's cause when the caller named one, the generic
// sentence otherwise. Both callers that settle a call ask here, so the window on
// screen and the part in history cannot disagree about why.
func incompleteNote(callbacks StreamCallbacks) error {
	if userCanceled(callbacks) {
		return errCanceledByUser
	}
	return errToolCallIncomplete
}

// settleUnansweredToolCalls closes the tool windows this step opened and left
// without a result, so none of them is left spinning.
//
// A window is opened by the first frame about a call and closed by the frame that
// answers it (UF). However a step ends — a provider stream cut mid-answer, a
// cancel, a panic in a tool — what it can leave the adapter holding is the same:
// a window with nothing behind it. The call's arguments never finished streaming,
// so it never became a part and no result can arrive; or it was canceled while
// awaiting confirmation; or its tool panicked. On screen those are one bug: a
// spinner turning for a tool that is not running, indistinguishable from one that
// is, and it keeps turning until the task ends.
//
// So the obligation is the step's, and it is stated once, here, rather than at
// each path that can end one: every call a step announced is either answered or
// settled by the time the step returns. The frame is display-only — the part it
// returns is discarded — because a call that never completed must stay out of
// history, where an assistant tool_use without the tool_result answering it is a
// conversation the next request cannot build. It settles a window the adapter
// already holds, so it goes out through the same callback that would have
// answered the call: a caller with no OnToolOutput has no windows either.
func settleUnansweredToolCalls(callbacks StreamCallbacks, assembler *streamAssembler, results []ContentPart) {
	if callbacks.OnToolOutput == nil {
		return
	}
	note := incompleteNote(callbacks)
	for _, b := range assembler.toolBlocks() {
		if !resultAnswers(b.id, results) {
			_ = newToolOutput(callbacks, b.id, nil, note, b.histID)
		}
	}
}

// reportUnfinishedToolCalls says how many of a step's calls a cut left without
// a result, and only then: for any other way out of the step the wait ran, so
// every call had finished and there is nothing to report.
//
// It reports on the cut, not on who caused it. Whatever ended the caller's
// context left the calls behind the same way, and the question the count answers
// — may a file still change — does not depend on the cause. Naming a cause is
// incompleteNote's to do, and only when the caller attests one.
//
// What the count does and does not claim is OnUnfinishedToolCalls' to say.
func reportUnfinishedToolCalls(ctx context.Context, callbacks StreamCallbacks, assembler *streamAssembler, results []ContentPart) {
	if !stepCanceled(ctx) || callbacks.OnUnfinishedToolCalls == nil {
		return
	}
	n := 0
	for _, b := range assembler.toolBlocks() {
		if !resultAnswers(b.id, results) {
			n++
		}
	}
	if n > 0 {
		_ = callbacks.OnUnfinishedToolCalls(n)
	}
}

// resultAnswers reports whether some result in results answers the call with
// this id.
func resultAnswers(id string, results []ContentPart) bool {
	for _, r := range results {
		if tr, ok := r.(*ToolOutputPart); ok && tr.ID == id {
			return true
		}
	}
	return false
}

// genHistoryID numbers a part that was not streamed — a tool result, which the
// model's reply never mentions and which the step's assembler therefore never
// saw. It takes from the same counter as the streamed blocks, so the two kinds
// stay in one sequence with no gap and no collision.
//
// streamEvents calls it once per completed call, before handing that call to any
// driver, so numbering follows arrival and switching modes cannot renumber a
// conversation.
func genHistoryID(callbacks StreamCallbacks) uint64 {
	if callbacks.IDGen != nil {
		return callbacks.IDGen()
	}
	return 0
}

// answered reports whether a step said anything to the user: text, or a tool call,
// never reasoning alone (see ErrNoAnswer).
func answered(contents []ContentPart) bool {
	for _, p := range contents {
		switch p.(type) {
		case *TextPart, *ToolInputPart:
			return true
		}
	}
	return false
}

// hasToolInputs reports whether a step's record contains a tool call, which is
// what decides whether the agent loop continues to execute it or the task is
// over.
func hasToolInputs(contents []ContentPart) bool {
	for _, p := range contents {
		if _, ok := p.(*ToolInputPart); ok {
			return true
		}
	}
	return false
}

func (a *Agent) toolDefinitions() []ToolDefinition {
	defs := make([]ToolDefinition, len(a.config.Tools))
	for i, tool := range a.config.Tools {
		defs[i] = tool.Definition
	}
	return defs
}

// repairToolInput repairs a tool input in-place using the tool's schema.
// If the tool is not found or has no schema, the input is left unchanged.
func repairToolInput(input *json.RawMessage, toolName string, tools []Tool) {
	if schema := findToolSchema(toolName, tools); schema != nil {
		if fixed := RepairToolInput(*input, schema); string(fixed) != string(*input) {
			*input = fixed
		}
	}
}

// findToolSchema looks up a tool by name and returns its JSON Schema.
// Returns nil if the tool is not found or has no schema defined.
func findToolSchema(toolName string, tools []Tool) json.RawMessage {
	for _, t := range tools {
		if t.Definition.Name == toolName && len(t.Definition.Schema) > 0 {
			return t.Definition.Schema
		}
	}
	return nil
}
