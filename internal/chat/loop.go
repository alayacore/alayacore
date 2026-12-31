package chat

// Loop Tool-Calling Gotchas:
//
// 1. STEPDONE CARRIES FULL HISTORY: a step's StepDone event carries the complete
//    conversation, not just the step's own parts. The session layer derives the
//    step's new parts from this (the suffix after the previous step's
//    offset) and accumulates them into its Contents incrementally; the
//    authoritative final state is committed on task completion. A ToolResult
//    event is for the UI, not for history: the assembler owns the record, and
//    reporting a result must not append to it a second time.
//
// 2. INCOMPLETE TOOL CALLS ON A CUT STEP: a step that ends before the loop ran the
//    calls it announced leaves tool_use without matching tool_result. Clean up these
//    orphaned tool calls before the next API request to prevent errors.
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
//    else (see the parallelToolRunner comment in loop_execution.go), so anything that
//    changes what a tool call does belongs in runToolCall, never in a driver;
//    anything that changes when calls start belongs in a driver, never in
//    streamEvents.
//
// 6. ONE CARRIER FOR THE SINK: the caller's event function reaches a tool call
//    through exactly one object, the toolEmitter, and nothing else carries it.
//    Two carriers of one value is one too many: a second copy is a second thing
//    that can go unset, and the code that forgot cannot tell.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// ErrMaxStepsExceeded is returned when the loop reaches the configured maximum
// number of steps without the model producing a final text-only response.
var ErrMaxStepsExceeded = errors.New("loop exceeded maximum steps")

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
	// When set, the loop calls it instead of Execute. The onDelta
	// callback delivers ephemeral tool result preview snapshots for
	// display only (TagUserFDelta/Uf frames) — never used to assemble
	// the authoritative result, which is the returned []ContentPart.
	ExecuteStreaming func(ctx context.Context, input json.RawMessage, onDelta func(text string)) ([]ContentPart, error)
}

// LoopConfig configures the loop
type LoopConfig struct {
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
	// also the zero value LoopConfig literals get. An empty non-nil slice
	// declares a model that takes no media at all.
	InputModalities []string

	// Confirmer asks about the tool calls that need asking before they run.
	// Nil means nothing is gated.
	//
	// It is here rather than on each call because it never varies within a
	// loop: it is a property of the session and its --tool-confirm list, and
	// the loop outlives any one task.
	Confirmer Confirmer

	// IDs numbers the content blocks a step produces, one per block, in the
	// order they first appear.
	//
	// Nil means the loop numbers them itself, from a counter it owns — which is
	// what a caller that keeps no conversation wants, and it is why nil is safe
	// here. Numbering nothing would not be the absence of a number: every block
	// would come out carrying the same one, which is worse than either alternative
	// because a consumer correlating a window with a part by ID sees a single
	// bucket and cannot tell. A default that is wrong for everyone is not a
	// default.
	//
	// A caller that persists supplies its own, because the numbers have to
	// continue past the ones a reopened session file already holds, and only that
	// caller knows where they left off.
	IDs func() uint64

	// Clock is where block times and tool-result times are read from, so every
	// message time comes from one source. Nil means the wall clock.
	//
	// Unlike IDs, nil here is a correct value rather than a convenient one: a
	// block's time read from the wall clock is a real time, and the only thing
	// supplying one buys is determinism for a test. The two fields differ because
	// their nil cases differ — one produced a wrong value and one produced a
	// right one — not because they were configured the same way.
	Clock func() time.Time
}

// clock is the run's clock: the loop's, or the wall clock when it set none.
func (l *Loop) clock() time.Time {
	if l.config.Clock != nil {
		return l.config.Clock()
	}
	return time.Now()
}

// nextHistoryID numbers one part: the caller's counter when it supplied one
// (LoopConfig.IDs), and the loop's own otherwise.
//
// It is one rule for both kinds of part a step mints — a streamed block and a
// tool result the model's reply never mentions and the step's assembler
// therefore never saw — so the two stay in one sequence with no gap and no
// collision.
//
// There is no path from an LoopConfig to numbering nothing, and that is the
// point: for an Loop that would not be the absence of a number, it would be
// every part carrying the same one, which a consumer correlating a window with
// a part by ID cannot tell from a single bucket. The assembler does accept no
// numbering at all, but only a caller exercising it directly can ask for that.
//
// The loop's own counter starts at 1 so that a caller still reading 0 as "no
// number" is never handed one by mistake: 0 is what an unnumbered block looks
// like.
func (l *Loop) nextHistoryID() uint64 {
	if l.config.IDs != nil {
		return l.config.IDs()
	}
	return l.idSeq.Add(1)
}

// Loop orchestrates tool-calling loops
type Loop struct {
	config LoopConfig

	// callIDPrefix and callIDSeq name the tool calls a provider left without a
	// usable id (see streamAssembler.claimCallID). A random prefix per loop
	// plus a counter keeps an invented id from meeting one already in the
	// conversation — an earlier step's, or one an earlier process wrote into a
	// session file that was reopened — in the characters every wire accepts
	// ([A-Za-z0-9_]); the model name is not part of it.
	callIDPrefix string
	callIDSeq    atomic.Uint64

	// idSeq numbers parts when the caller supplied no numbering of its own (see
	// nextHistoryID). It is per loop, which is right for the caller that needs it —
	// one that keeps no conversation, so there are no earlier numbers to continue
	// past — and wrong for one that does, which is why such a caller sets IDs.
	idSeq atomic.Uint64
}

// NewLoop creates a new loop
func NewLoop(config LoopConfig) *Loop {
	// <= 0 means "no limit". Treating only 0 as unlimited left a negative
	// bound (from a hand-edited session file, say) to disable the loop
	// entirely while still reporting ErrMaxStepsExceeded.
	if config.MaxSteps <= 0 {
		config.MaxSteps = math.MaxInt
	}
	return &Loop{config: config, callIDPrefix: newCallIDPrefix()}
}

// newCallIDPrefix returns the per-loop prefix for invented call ids. Opaque to
// everyone: 8 hex characters, or the nanosecond clock if the random source
// fails — both only need to differ between loops.
func newCallIDPrefix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// nextCallID names one call a provider left without a usable id. A provider's
// own ids are used untouched; this only fills the gap.
func (l *Loop) nextCallID() string {
	return fmt.Sprintf("call_%s_%d", l.callIDPrefix, l.callIDSeq.Add(1))
}

// ToolConfirmRequest represents a single tool call awaiting user confirmation.
type ToolConfirmRequest struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// RunResult is the final result of a walk: the whole conversation it left behind,
// and the tokens every step of it cost.
//
// Both are also reported per step, on that step's StepDone event. This is the
// summary a caller that is not listening to events asks for.
type RunResult struct {
	Contents []ContentPart
	Usage    Usage
}

// Prepare rewrites the history before the next step's request goes out, and
// returns the history to send.
//
// It runs as the first act of each iteration of the walk, in the walk's own
// goroutine, and the walk waits for it. That is what lets it do real work —
// compact the history, splice in words the user typed while the last step ran —
// rather than being a hook the loop calls and then moves past. A hook that does
// real work is a nested call: this one reaches a compaction, which summarizes,
// which runs a task of its own, and the walk is simply not going anywhere while
// it happens.
//
// Nil means the walk has no step boundary. Nothing is rewritten between steps,
// and a step that ends on an error is not resumed: a resume means sending another
// request, a request has to end on something the model will answer, and building
// that ending is what a boundary is for. Without one there is nowhere to put the
// continuation, so the failure is the walk's to report.
type Prepare func(ctx context.Context, hist []ContentPart) ([]ContentPart, error)

// Step is what one round trip contributed to the conversation.
type Step struct {
	// Added is what the step contributed — the model's reply and the results of
	// any tools it called. On a step that ended in an error these are the
	// salvaged pairs: the side effects that already happened, so the history
	// still agrees with the machine.
	//
	// It is the step's own slice, not the conversation: a caller driving Step
	// appends it to the history it owns. The StepDone event carries the whole
	// conversation, because that is what a consumer publishing progress needs —
	// the two are deliberately different and named for it.
	Added []ContentPart
	Usage Usage
	// Stats is zero when the step ended on an error, which is how a consumer
	// tells "never completed" from "completed and measured nothing".
	Stats     StepStats
	Truncated bool // the model hit its output limit
	// AskedForTools says the model called tools, so there is another round to
	// make: its answers are the request the next step is built from.
	AskedForTools bool
}

// Step runs one round trip: the request and its retries, the stream, the tools
// it announced, and the salvage of whatever they produced if it ends early.
//
// Run is a loop over it, and that is the only loop. A caller that wants one round
// trip calls this; a caller that wants a task calls Run.
func (l *Loop) Step(ctx context.Context, hist []ContentPart, emitEvents func(Event) error, index int) (Step, error) {
	// Applied here and in Run, and nowhere else, so the interior never has to
	// ask whether there is a sink. See noEvents.
	emitEvents = noEvents(emitEvents)
	if cbErr := emitEvents(StepOpen{Index: index}); cbErr != nil {
		return Step{}, cbErr
	}

	var out Step
	// One attempt is the request and its stream together, and sendWithRetry
	// re-sends both as a unit — see its docs for what "delivered nothing" means
	// and why that is the only thing it retries. A step is announced once, above,
	// however many attempts it takes.
	attempt, err := l.sendWithRetry(ctx, hist, emitEvents)
	out.Added = attempt.contents
	out.Usage = attempt.usage

	// The conversation as this step leaves it, built fresh rather than by
	// appending to the caller's slice: hist belongs to the caller and may have
	// spare capacity this step has no right to write into.
	conversation := func() []ContentPart {
		full := make([]ContentPart, 0, len(hist)+len(attempt.contents))
		return append(append(full, hist...), attempt.contents...)
	}

	if err != nil {
		// A step that ended on an error never completed, so its stats stay zero.
		// The salvaged pairs are still reported: they are on screen and in
		// history, and a consumer that is told about the step should be told what
		// it left behind.
		if len(attempt.contents) > 0 {
			if cbErr := emitEvents(StepDone{Index: index, Parts: conversation(), Usage: attempt.usage}); cbErr != nil {
				return out, cbErr
			}
		}
		return out, err
	}

	l.completeStepStats(index, attempt.usage, &attempt.stats)
	out.Stats = attempt.stats
	out.Truncated = attempt.truncated
	out.AskedForTools = hasToolInputs(attempt.contents)

	if cbErr := emitEvents(StepDone{Index: index, Parts: conversation(), Usage: attempt.usage, Stats: attempt.stats}); cbErr != nil {
		return out, cbErr
	}
	return out, nil
}

// walk is one task's walk through its steps: the history it is building, what
// each step cost, and the sink and boundary every step reports into.
//
// The state belongs to the walk rather than to one step's call. step counts up
// across the whole walk, resumes is spent by it and reset by each step that
// lands, and total accumulates over every step that completed — none of that is
// one step's to own, and all of it is one walk's.
type walk struct {
	// What every step reports into, and which does not change while it walks.
	loop    *Loop
	emit    func(Event) error
	prepare Prepare

	// step numbers the steps this walk has taken, from 1. A resumed step is a
	// step: the continuation consumes a number, which is what keeps a walk that
	// keeps resuming from also walking forever.
	step int

	// hist is the history being built. A boundary replaces it wholesale and every
	// step appends what it contributed.
	hist []ContentPart

	// resumes counts the continuations this walk has spent. It is counted here
	// rather than left to the caller because it is a property of one walk: two
	// callers walking the same loop should not each get a full allowance, and a
	// caller that forgot to count would resume a broken connection forever.
	resumes int

	total Usage
}

// result is what the walk has produced so far, and what a task hands back however
// it ended.
func (w *walk) result() *RunResult { return &RunResult{Contents: w.hist, Usage: w.total} }

// stepOnce walks one step: the boundary that rewrites the history, the round
// trip, what the step contributed, and whether the task is over.
//
// A nil result with a nil error means the walk continues. Anything else ends it,
// and the error says why — the three ways a task ends each carry their own, and a
// bool could not hold which of them fired.
func (w *walk) stepOnce(ctx context.Context) (*RunResult, error) {
	w.step++

	if w.prepare != nil {
		next, err := w.prepare(ctx, w.hist)
		if err != nil {
			return nil, err
		}
		w.hist = next
	}

	out, err := w.loop.Step(ctx, w.hist, w.emit, w.step)
	w.hist = append(w.hist, out.Added...)

	// Counted before the error check, because the tokens were spent whether or not
	// the step landed: a resumed step cost what it cost, and a walk that forgot
	// them would report a total lower than the bill. RunResult.Usage promises the
	// tokens every step cost, and this is where that promise is kept.
	w.total.InputTokens += out.Usage.InputTokens
	w.total.OutputTokens += out.Usage.OutputTokens

	if err != nil {
		// A step that ended on an error may still have run tools whose side
		// effects happened; Step reports them and they are in hist now, so the
		// history agrees with the machine whatever happens next.
		//
		// Whether to carry on is resumable's to say, and only with a boundary:
		// see Prepare for why the two are the same question.
		if w.prepare != nil && w.loop.resumable(w.step, w.resumes, err) {
			if werr := w.loop.waitForRetry(ctx, w.resumes+1, err, w.emit); werr != nil {
				return nil, werr
			}
			w.resumes++
			return nil, nil
		}
		return nil, err
	}
	w.resumes = 0

	// The three ways a task ends, each with the reason a caller acts on.
	switch {
	case out.Truncated:
		return w.result(), ErrResponseTruncated
	case !out.AskedForTools:
		return w.result(), nil
	case w.step >= w.loop.config.MaxSteps:
		return w.result(), ErrMaxStepsExceeded
	}
	return nil, nil
}

// Run walks steps until the model stops asking for tools, the budget runs out, or
// something ends the task. It is the walk, and there is one: this is the only
// place the rules for ending a task live.
//
// Each tool call is confirmed and executed as soon as its arguments complete, so
// calls overlap. Whether a call can start while later calls are still streaming is
// decided by the provider, not here: Anthropic closes a tool block mid-message,
// while OpenAI delivers every closure together after its stream ends — so on
// OpenAI the overlap is between the tools, not between a tool and the stream. See
// docs/providers.md → "Complete-event order".
//
// prepare is nil for a walk with no step boundary, which is the whole difference
// between a task and a summarize: see Prepare for what a boundary is for and why
// a walk without one cannot resume.
func (l *Loop) Run(ctx context.Context, contents []ContentPart, emitEvents func(Event) error, prepare Prepare) (*RunResult, error) {
	w := &walk{
		loop:    l,
		emit:    noEvents(emitEvents),
		prepare: prepare,
		hist:    make([]ContentPart, len(contents)),
	}
	copy(w.hist, contents)

	for {
		res, err := w.stepOnce(ctx)
		if res != nil || err != nil {
			return res, err
		}
	}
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

// sendOnce makes one attempt at a step's request and its stream, under a context
// of its own.
//
// One context per attempt, and the provider is given it rather than the caller's.
// That is what lets a reply end with the step: the provider's goroutine selects
// on this context at every send, so canceling it here stops the reply and releases
// the body, and there is nothing for a consumer to Close. The caller's retry wait
// uses the caller's context — a backoff belongs to the task, not to the attempt
// that ended.
//
// attemptStart is this attempt's own clock, and it is what feeds the stats, so a
// retry wait is charged to neither TTFT nor tok/s.
func (l *Loop) sendOnce(ctx context.Context, contents []ContentPart, emitEvents func(Event) error) (stepOutcome, error) {
	attemptStart := time.Now()
	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()

	events, err := l.config.Provider.StreamMessages(
		attemptCtx, contents, l.toolDefinitions(), l.config.SystemPrompt, l.config.ExtraSystemPrompt)
	if err != nil {
		// The prefix every log and doc has used for a request that never produced
		// a stream. A stream failure below is reported in the provider's own words
		// instead.
		return stepOutcome{}, fmt.Errorf("provider stream failed: %w", err)
	}
	return l.streamEvents(attemptCtx, events, emitEvents, attemptStart)
}

// stopReason reports why a failed attempt ends the walk, or nil when another is
// allowed. It decides nothing about the failure's own merits — IsRetryable and
// streamBreakError say that — only whether the walk may act on it.
//
// The caller's cancellation is checked first and outranks the failure it caused,
// for two reasons. An attempt abandoned mid-flight comes back as whatever the
// transport or the stream was doing at the time — a reset, a closed socket, an
// EOF — and the next attempt would refuse to run, so announcing a retry would be
// a lie. And the budget has no say in it: a cancel that lands on the last attempt
// is still the user's decision, not the failure the budget happened to end on.
func (l *Loop) stopReason(ctx context.Context, err error, attempt int) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var broke *streamBreakError
	if attempt-1 >= maxRetries || !(errors.As(err, &broke) || IsRetryable(err)) {
		return err
	}
	return nil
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
// back, and the caller resumes it instead (Loop.resumable).
//
// A broken stream is retried by construction rather than by classification: a
// stream failure never arrives inside a *url.Error and carries no status, so
// asking IsRetryable would only ever say no.
//
// Each retry is announced through the Retrying event *before* the wait, so the
// adapter can show what is happening; the wait itself is interruptible, so
// :cancel is honored during a backoff.
func (l *Loop) sendWithRetry(ctx context.Context, contents []ContentPart, emitEvents func(Event) error) (stepOutcome, error) {
	// The model's own declaration is applied once per request, here rather than
	// in each provider: it is a fact about the model, not about the wire, and
	// every provider would otherwise need the same walk. It only narrows — the
	// provider's own media gate still runs and still has the last word.
	//
	// Once per step rather than once per attempt: every attempt sends the same
	// fitted contents, so fitting is not paid again for each re-send.
	contents = FitInputModalities(contents, l.config.InputModalities)

	for attempt := 1; ; attempt++ {
		out, err := l.sendOnce(ctx, contents, emitEvents)
		if err == nil {
			return out, nil
		}
		if stop := l.stopReason(ctx, err, attempt); stop != nil {
			return out, stop
		}
		if waitErr := announceAndWait(ctx, attempt, err, emitEvents); waitErr != nil {
			return out, waitErr
		}
	}
}

// completeStepStats fills the authoritative fields of a step's stats (step
// number, output tokens from provider usage, tok/s). It reports nothing: the
// stats ride out on the step's StepDone event.
//
// TokensPerSec is the end-to-end throughput — OutputTokens over the whole
// round-trip Duration, request and network latency and TTFT included.
// Deliberately simple and gate-free: any completed step with output tokens gets
// a speed, so the display never blanks out. It is NOT the server-side decode
// rate, which cannot be observed exactly from the client — subtracting TTFT
// would inflate short and bursty outputs.
func (l *Loop) completeStepStats(step int, stepUsage Usage, stepStats *StepStats) {
	stepStats.Step = step
	stepStats.OutputTokens = stepUsage.OutputTokens
	if stepStats.Duration > 0 && stepStats.OutputTokens > 0 {
		stepStats.TokensPerSec = float64(stepStats.OutputTokens) / stepStats.Duration.Seconds()
	}
}

// streamEvents receives the provider's events and assembles the step's record
// from them, reporting each block on the way. History IDs are minted by the assembler on
// each block's first appearance and carried on the events, so a window on screen
// and the part that gets persisted are the same block.
//
// An error that arrives with the record still empty comes back wrapped in a
// *streamBreakError: it means this attempt delivered nothing, which is what lets
// the caller re-send it (see sendWithRetry). An error that arrives once a block
// has been opened comes back wrapped in a *streamCutError instead: the attempt
// cannot be re-sent, and the caller resumes it (Loop.resumable and
// Loop.waitForRetry, which is what a caller driving Step uses to do so).
//
// Tool goroutines, started when a call's arguments complete, are tracked with a
// WaitGroup and run under a per-stream context. On ANY exit path — stream error,
// a sink that failed, a pairing failure, or a panic inside the loop — the context is
// canceled first and all tool goroutines are waited on before returning, so no
// tool keeps executing (and no goroutine leaks) after the stream has errored.
// Once they settle, the salvage builds the step's record from whatever streamed:
// reasoning and text as received, plus every tool call whose result arrived. A
// panic is converted into the step's error rather than allowed to unwind, because
// the task goroutine has no recover and a crash would discard content the user
// already watched.
func (l *Loop) streamEvents(ctx context.Context, stream Stream, emitEvents func(Event) error, stepStart time.Time) (out stepOutcome, err error) {
	r := l.newStepRun(&out, emitEvents, stepStart)

	// Per-stream context, canceled on every exit path (salvage below). Deriving
	// from the caller's ctx keeps task cancellation working: when the caller
	// cancels, this ctx is canceled too, and vice versa.
	streamCtx, cancelStream := context.WithCancel(ctx)

	// The recover is in the deferred function itself rather than inside salvage,
	// and that matters: recover reports a panic only to the function the defer
	// named, so a closure one level down gets nil back. See reportPanic in
	// stream.go for the same rule.
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("loop: panic while streaming the step: %v\n%s", p, debug.Stack())
		}
		r.salvage(ctx, streamCtx, cancelStream, err)
	}()

	if err = r.consume(streamCtx, stream); err != nil {
		// What the step spent travels with the error: the model consumed those
		// tokens whether or not the reply landed, and a caller totalling a walk has
		// to be told so.
		return *r.out, err
	}
	return r.collect(streamCtx)
}

// stepRun is one step's assembly: the record being built from the stream, the
// sink every block is reported into, and the rest of what the events act on.
//
// It exists because three places act on one state — the loop that reads the
// stream, the salvage that runs on the way out, and the collection after it —
// and because the events are its methods, which is what each handler's inputs
// are now. That last part is what the argument against handlers was about:
// splitting the reader out "would mean passing the assembler, the emitter and
// the step's state into eight handlers". A receiver is not passing, so the
// argument does not reach this shape.
type stepRun struct {
	loop    *Loop
	as      *streamAssembler
	emit    func(Event) error
	emitter *toolEmitter
	runner  *parallelToolRunner

	// out is the outcome the caller reads, and salvage writes contents into it
	// on the way out — which is why it is a pointer to the caller's value rather
	// than a copy.
	out *stepOutcome

	// results holds every tool result taken out of the runner, so the salvage
	// can tell a call that answered from one that never will.
	results []ContentPart

	// completed records that the step's terminal event arrived, which is what
	// makes any later error the stream's epilogue rather than its verdict.
	completed bool

	stepStart time.Time
}

// newStepRun starts one step's assembly. The result channel and WaitGroup are
// passed to the runner rather than owned here because their deferred cancellation
// and wait are what keep a tool from outliving the stream — see streamEvents.
func (l *Loop) newStepRun(out *stepOutcome, emitEvents func(Event) error, stepStart time.Time) *stepRun {
	// The step's record, assembled from the stream: content, block identity,
	// history IDs, and layout. One assembler serves every path out of the step —
	// a step that finished, one that errored, one that was canceled — so what a
	// task contributes to history cannot depend on how it ended. Its IDs are
	// minted when a block first appears, which is the same moment an adapter
	// first hears about it, so a window on screen and the part that gets
	// persisted are two views of one block.
	//
	// The numbering is the caller's or the loop's own, never none — see
	// nextHistoryID for why "number nothing" is not a state an Loop can be in.
	// Tool call ids are the assembler's own: a call the provider did not name is
	// minted one there, so no step reaches execution with an id that cannot pair
	// its result.
	as := newStreamAssembler(l.nextHistoryID, l.nextCallID, l.config.Clock)

	// The emitter is shared with the settlement, and that sharing is the point:
	// a call gets exactly one result frame, whether it is the tool that answered
	// or the step settling a call it gave up on. See toolEmitter.
	em := newToolEmitter(emitEvents)

	// Buffered so sender goroutines exit immediately after execution. Capacity 16
	// covers all tool results in practice.
	resultCh := make(chan ContentPart, 16)
	var toolWg sync.WaitGroup

	runner := l.newParallelToolRunner(em, resultCh, &toolWg)

	return &stepRun{
		loop:      l,
		as:        as,
		emit:      emitEvents,
		emitter:   em,
		runner:    runner,
		out:       out,
		stepStart: stepStart,
	}
}

// consume reads the reply and applies each event to the record.
//
// The reply arrives as messages, so this reads them and nothing more: it does not
// fetch, does not close, and does not decide when the provider stops. The channel
// closing is the reply ending, and a result carrying an error is the reply having
// broken — two different things, which is why there is one sentinel error fewer
// than before.
//
// Tool results are still reported by the calls that produced them, not by this
// loop. The price is that two goroutines can reach for one window — a tool that
// answers after the step settled it — which is what the emitter's claim makes
// impossible.
func (r *stepRun) consume(streamCtx context.Context, stream Stream) error {
	for res := range stream {
		if res.Err != nil {
			// An error that arrives *after* the step's terminal event is about the
			// bytes that follow the answer, not about the answer: the model
			// finished, and a socket that dies afterwards cannot un-finish what it
			// finished. Break rather than return, because the step's tool calls are
			// complete and still have to be collected — and let the next step's
			// request report the connection if it really is gone, which it will,
			// loudly and with a retry.
			if r.completed {
				break
			}
			return r.classify(res.Err)
		}
		if err := r.apply(streamCtx, res.Event); err != nil {
			return err
		}
	}
	return nil
}

// classify marks a stream error that ended the reply before its answer, and the
// marker is what the caller acts on.
//
// A panic inside the provider is a bug in this program, not a reply that broke,
// and it is reported as such: it is not cut, so it is not resumed, and the task
// ends with what it salvaged rather than sending the same request again per
// resume.
//
// Nothing recorded means nothing was delivered, so the attempt can be re-sent.
// Boundaries for blocks the stream never opened — the OpenAI provider closes all
// three — are not delivery, which is why this asks the record, not an event
// count. Something was delivered, so the same failure is marked as a cut: it is
// not re-sent, it is resumed. Marking it here rather than letting the step loop
// guess keeps the distinction structural — a sink that failed, a pairing defect
// or a panic is a failure of this program, and no amount of asking the model again
// repairs one.
func (r *stepRun) classify(err error) error {
	var panicked *providerPanicError
	if errors.As(err, &panicked) {
		return err
	}
	if r.as.empty() {
		return &streamBreakError{err: err}
	}
	return &streamCutError{err: err}
}

// apply dispatches one event to the handler that assembles it.
func (r *stepRun) apply(streamCtx context.Context, ev StreamEvent) error {
	switch e := ev.(type) {
	case TextDeltaEvent:
		return r.onTextDelta(e)
	case TextCompleteEvent:
		return r.onTextComplete(e)
	case ReasoningDeltaEvent:
		return r.onReasoningDelta(e)
	case ReasoningCompleteEvent:
		return r.onReasoningComplete(e)
	case ToolInputStartEvent:
		return r.onToolInputStart(e)
	case ToolInputDeltaEvent:
		return r.onToolInputDelta(e)
	case ToolInputCompleteEvent:
		// The one handler that needs the stream's context: it is the one that
		// starts goroutines, and they run under it. The package holds no context
		// in a struct — see parallelToolRunner — so it arrives as a parameter.
		return r.onToolInputComplete(streamCtx, e)
	case BlockStateEvent:
		return r.onBlockState(e)
	case StepCompleteEvent:
		return r.onStepComplete(e)
	}
	return nil
}

// onTextDelta appends a text fragment and reports the block.
func (r *stepRun) onTextDelta(e TextDeltaEvent) error {
	r.out.stats.setFirstToken(r.stepStart)
	opened := r.as.text(e.Position, e.Key, e.Delta)
	return emitBlockDelta(r.emit, r.as, BlockText, e.Key, e.Delta, opened)
}

// onTextComplete reports the block's whole body.
func (r *stepRun) onTextComplete(e TextCompleteEvent) error {
	return r.closeBlock(e.Position, e.Key, BlockText)
}

// onReasoningDelta appends a reasoning fragment and reports the block.
func (r *stepRun) onReasoningDelta(e ReasoningDeltaEvent) error {
	r.out.stats.setFirstToken(r.stepStart)
	opened := r.as.reasoning(e.Position, e.Key, e.Delta)
	return emitBlockDelta(r.emit, r.as, BlockReasoning, e.Key, e.Delta, opened)
}

// onReasoningComplete reports the block's whole body.
func (r *stepRun) onReasoningComplete(e ReasoningCompleteEvent) error {
	return r.closeBlock(e.Position, e.Key, BlockReasoning)
}

// closeBlock reports a text or reasoning block's closure. The two are the same
// operation on a different kind, which is why they are one method rather than two
// that must be kept in step.
//
// A boundary naming a block the stream never opened is refused here and at the
// assembler: no content, no ID, no empty window.
func (r *stepRun) closeBlock(position int, key string, kind BlockKind) error {
	if !r.as.close(position, key) {
		return nil
	}
	return r.emit(BlockClose{Kind: kind, ID: r.as.historyID(key), At: r.as.openedAt(key), Text: r.as.body(key)})
}

// onToolInputStart names a call. The id comes back from the assembler rather than
// from the event: it is the one the call is known by from here on, minted when the
// provider named none (or named one another call holds).
func (r *stepRun) onToolInputStart(e ToolInputStartEvent) error {
	id := r.as.toolStart(e.Position, e.Key, e.ID, e.Name)
	return r.emit(BlockOpen{Kind: BlockToolInput, ID: r.as.historyID(e.Key), At: r.as.openedAt(e.Key), CallID: id, Name: e.Name})
}

// onToolInputDelta appends arguments and reports the fragment.
func (r *stepRun) onToolInputDelta(e ToolInputDeltaEvent) error {
	r.out.stats.setFirstToken(r.stepStart)
	r.as.toolArgs(e.Position, e.Key, e.Delta)
	id := r.as.callID(e.Key)
	if id == "" {
		// No start event has named this block, so nothing was shown for it
		// either: pass the event's own id along.
		id = e.ID
	}
	return r.emit(BlockDelta{Kind: BlockToolInput, ID: r.as.historyID(e.Key), CallID: id, Text: e.Delta})
}

// onToolInputComplete finishes a call's arguments and starts it.
//
// ctx is the stream's context and the only reason any handler takes one: this is
// the handler that launches goroutines, and they run under it.
func (r *stepRun) onToolInputComplete(ctx context.Context, e ToolInputCompleteEvent) error {
	if !r.as.close(e.Position, e.Key) {
		return nil // a call with no streamed arguments is not a call to run
	}
	// The assembled arguments, repaired, become the part that both execution and
	// history use — one value for both, so a tool cannot run with an input
	// different from the one it was recorded with.
	id, name, args := r.as.toolCall(e.Key)
	if name == "" {
		// A tool_use needs a name to be replayed: every provider's request builder
		// sends it back under that name, and the session file refuses a frame
		// without one. A provider that completed a call without ever naming it has
		// not described a call — fail the step here rather than record a part no
		// later request can build (or write a session file that cannot load).
		if id == "" {
			// No start event named this block, so the assembler has none and the
			// event's own is the only one there is to report.
			id = e.ID
		}
		return fmt.Errorf("provider streamed a tool call without a name (call-id %q)", id)
	}
	input := json.RawMessage(args)
	repairToolInput(&input, name, r.loop.config.Tools)
	tc, created := r.as.beginToolCall(e.Key, input)
	if tc == nil {
		// The key was opened as a different kind of block, so this boundary
		// describes something the stream never started.
		return nil
	}
	if !created {
		// A repeated boundary for a call already started: a provider (or a proxy)
		// sent ToolInputCompleteEvent twice for one call. The first boundary
		// delivered the frame and started the call; starting it again would execute
		// the tool a second time, so the repeat ends here.
		return nil
	}
	if err := r.emit(BlockClose{Kind: BlockToolInput, ID: tc.HistoryID, At: tc.Time, CallID: tc.ID, Input: tc.Input}); err != nil {
		return err
	}
	r.runner.add(ctx, tc, r.loop.nextHistoryID())
	return nil
}

// onBlockState records the protocol state that arrived for a block.
//
// State is recorded and not displayed: an adapter draws content, and a signature
// is not content. Nothing here is conditional on the consumer, for the same
// reason the delta methods are not — whether anyone is watching must not decide
// whether the record keeps what the protocol needs replayed.
func (r *stepRun) onBlockState(e BlockStateEvent) error {
	r.as.state(e.Position, e.Key, e.State)
	return nil
}

// onStepComplete closes the step's record.
func (r *stepRun) onStepComplete(e StepCompleteEvent) error {
	r.out.usage = e.Usage
	// The record is built here from what streamed, exactly as the failed-step path
	// builds it from what streamed — same assembler, so a step cannot be described
	// two ways depending on how it ended. Tool calls are still incomplete at this
	// point: their results are collected by collect and attached there.
	r.out.contents = r.as.parts()
	r.completed = true
	if e.StopReason == "max_tokens" || e.StopReason == "length" {
		r.out.truncated = true
	}
	// Truncation outranks this: it says why the reply stopped.
	if !r.out.truncated && !answered(r.out.contents) {
		return ErrNoAnswer
	}
	// Stream ended: capture the round-trip duration (request → stream end, TTFT
	// included). Tool execution happens after this event, so tool time is excluded
	// from the speed measurement.
	r.out.stats.Duration = time.Since(r.stepStart)
	return nil
}

// collect takes the step's tool results and pairs them with the calls they answer.
//
// The driver decides what "take" means — waiting on goroutines launched during the
// stream, or running the calls now — and a canceled step hands back the results it
// did produce along with the error, so the salvage can still record them.
//
// A step that claims it finished must have answered every call it recorded, so
// anything it could not answer is a defect to fail on rather than content to drop.
func (r *stepRun) collect(streamCtx context.Context) (stepOutcome, error) {
	results, err := r.runner.finish(streamCtx)
	// Recorded before the error is looked at: the salvage reads these, and a step
	// that ended early is exactly the one that needs them.
	r.results = results
	if err != nil {
		return stepOutcome{}, err
	}
	reordered, incomplete := attachToolResults(r.out.contents, r.results, time.Time{}, errToolCallIncomplete)
	if len(incomplete) > 0 {
		return stepOutcome{}, fmt.Errorf("tool call %q has no result in a step that finished", incomplete[0])
	}
	r.out.contents = reordered
	return *r.out, nil
}

// salvage is the step's one cleanup, in the order it has to happen. Every step is
// load-bearing on the one before it. cancelStream before the wait, so a canceled
// tool is released rather than waited out; the wait before the drain, so every
// send that was going to land has landed; the drain before the settlement, because
// the drain is what collects the results a tool goroutine did deliver, and that is
// the difference between a call that answered and one that never will; the
// settlement before the count, so the count is calls with no result rather than
// calls that had not reported yet.
//
// The step's context ends here, and what makes that honest is not timing but
// ownership: the provider's goroutine stops at its next send, which is not promised
// to be soon, and everything it may still be writing — its parse state, the
// channel, the body it opened — is its own and none of it is the caller's.
//
// err is the step's error as the deferred caller found it; the panic that became
// that error was already converted, because recover only reports to the function
// the defer named.
func (r *stepRun) salvage(ctx context.Context, streamCtx context.Context, cancelStream context.CancelFunc, err error) {
	cancelStream()

	// Not on a cancel: gotcha 4 at the top of this file says why.
	if !stepCanceled(ctx) {
		r.runner.wg.Wait()
	}

	if err != nil {
		// Whatever is still in flight is taken here, so the settlement below can
		// tell a call that answered from one that never will. The reported IDs are
		// ignored on purpose: a cut step is expected to have calls it never
		// answered.
		r.results, _ = r.runner.finish(streamCtx)
		if contributed, _ := attachToolResults(r.as.parts(), r.results, r.loop.clock(), incompleteNote(ctx)); len(contributed) > 0 {
			r.out.contents = contributed
		}
	}

	// Closed before the settlement raises anything through them, and through the
	// emitter so its claim holds — see toolEmitter.close.
	r.emitter.close()
	settleUnansweredToolCalls(ctx, r.emitter, r.as, r.results)
	reportUnfinishedToolCalls(ctx, r.emit, r.as, r.results)
}

// errToolCallIncomplete is what the window of a call that never finished shows.
// It states the only thing the step knows for certain: no result is coming.
//
// It is the whole of that sentence — the task edge settles its stragglers
// without one, because a window there carries no record of what the missing
// frame would have said.
var errToolCallIncomplete = errors.New("tool call did not complete")

// ErrCanceledByUser is the cause a canceller attaches when a person asked for
// the task to stop, and what a call a person stopped shows instead of the generic
// sentence.
//
// Naming the cause matters because the cause decides what happens next: "did not
// complete" reads as a tool failing on its own, and a model answers a failing
// tool by running it again — which is the one thing someone who asked for this
// to stop does not want.
//
// It is attached only from what the caller attests (see userCanceled), never from
// ctx cancellation, which does not say who ended it. And it says nothing about
// whether the call ran, deliberately: a stop leaves one call mid-execution and
// another canceled at its confirmation prompt and never run, and the step cannot
// tell them apart, so any claim either way is false for one of them.
//
// It is exported because the two ends of this are in different packages: whoever
// cancels a task attaches the reason, and whoever settles a cut call reads it.
// A sentinel per package would be two values that look alike and compare
// unequal, and the session attaching one while the step looked for the other
// would answer every cut call with the sentence that claims nothing.
var ErrCanceledByUser = errors.New("canceled by the user")

// errCanceledByUser is the package-internal spelling.
var errCanceledByUser = ErrCanceledByUser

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
func userCanceled(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errCanceledByUser)
}

// incompleteNote is the sentence a call this step leaves without a result is
// answered with: the stop's cause when the caller named one, the generic
// sentence otherwise. Both callers that settle a call ask here, so the window on
// screen and the part in history cannot disagree about why.
func incompleteNote(ctx context.Context) error {
	if userCanceled(ctx) {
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
// settled by the time the step returns.
//
// These are display-only events: a call that never completed must stay out of
// history, where an assistant tool_use without the tool_result answering it is a
// conversation the next request cannot build. They are raised from the same loop
// that raises real results, which is why no two of them can describe one call.
func settleUnansweredToolCalls(ctx context.Context, em *toolEmitter, assembler *streamAssembler, results []ContentPart) {
	note := incompleteNote(ctx)
	for _, b := range assembler.toolBlocks() {
		if !resultAnswers(b.id, results) {
			em.result(ToolResult{
				CallID:  b.id,
				ID:      b.histID,
				IsError: true,
				Cause:   note,
				Parts:   []ContentPart{&TextPart{Text: note.Error()}},
				At:      assembler.now(),
			})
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
// What the count does and does not claim is Unfinished's to say.
func reportUnfinishedToolCalls(ctx context.Context, emitEvents func(Event) error, assembler *streamAssembler, results []ContentPart) {
	if !stepCanceled(ctx) {
		return
	}
	n := 0
	for _, b := range assembler.toolBlocks() {
		if !resultAnswers(b.id, results) {
			n++
		}
	}
	if n > 0 {
		_ = emitEvents(Unfinished{Count: n})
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

// noEvents is the sink for a caller that asked for no events.
//
// It is applied at the two public entries and nowhere else, which is the whole
// point: inside the package the sink is never nil, so no call site has to ask and
// no call site can forget to. A guard at each delivery instead would be one place
// to remember per call site, and "the sink may be nil" would be a state the
// interior had to carry.
func noEvents(emitEvents func(Event) error) func(Event) error {
	if emitEvents != nil {
		return emitEvents
	}
	return func(Event) error { return nil }
}

// emitBlockDelta emits one fragment of a streaming block: its open when this
// fragment is what opened it, then the fragment.
//
// Text and reasoning are the same operation on a different kind, which is why
// they are one function rather than two that must be kept in step.
func emitBlockDelta(emitEvents func(Event) error, as *streamAssembler, kind BlockKind, key, delta string, opened bool) error {
	id := as.historyID(key)
	if opened {
		if err := emitEvents(BlockOpen{Kind: kind, ID: id, At: as.openedAt(key)}); err != nil {
			return err
		}
	}
	return emitEvents(BlockDelta{Kind: kind, ID: id, Text: delta})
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
// what decides whether the loop continues to execute it or the task is
// over.
func hasToolInputs(contents []ContentPart) bool {
	for _, p := range contents {
		if _, ok := p.(*ToolInputPart); ok {
			return true
		}
	}
	return false
}

func (l *Loop) toolDefinitions() []ToolDefinition {
	defs := make([]ToolDefinition, len(l.config.Tools))
	for i, tool := range l.config.Tools {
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

// resumable reports whether a failed step may be continued, and whether it still
// may: a stream cut after the step delivered content, or a reply with nothing in
// it. Anything else — a permanent failure, a spent budget, a step count that ran
// out — is the walk's to report.
//
// It answers only the first half of the question. The other half is whether
// anything can build the request a continuation sends, and that is the boundary's
// to decide (see Prepare): a request has to end on something the model will
// answer, Anthropic answers one ending on an assistant message with a 400, and on
// a model that still accepts it the reading is "keep writing this message". A
// walk with no boundary cannot invent that ending, so it reports the failure
// rather than sending a request the provider may reject for a shape the walk made
// up. That is why the walk checks its boundary before asking here.
//
// The budget is counted by the walk rather than left to anyone else because it is
// a property of one walk: an allowance spent by one walk is spent, and a walk that
// forgot to count would resume a broken connection forever.
func (l *Loop) resumable(step, resumes int, err error) bool {
	var cut *streamCutError
	if !errors.As(err, &cut) && !errors.Is(err, ErrNoAnswer) {
		return false
	}
	return resumes < maxRetries && step < l.config.MaxSteps
}

// waitForRetry announces that a resumed attempt is about to be made, then sleeps
// out its backoff. It returns the context's error when the wait was cut short,
// which is the caller's signal to stop.
//
// Announcing before the wait is the point: a rate limit being handled should be
// visible while it is being handled, not after the fact.
func (l *Loop) waitForRetry(ctx context.Context, n int, err error, emitEvents func(Event) error) error {
	return announceAndWait(ctx, n, err, emitEvents)
}
