package session

// Session manages conversation state and task execution.
//
// ARCHITECTURE:
//   Session uses an actor model: the run() goroutine owns all mutable
//   state, and the task goroutine communicates state changes via typed
//   events on taskEventCh. All cross-goroutine communication is channel-based.
//
//   Four goroutines:
//     1. inputPump — reads frames from input, sends parsed messages
//        to the main loop via s.inputMsgCh.  It has no knowledge of commands
//        and never touches session state.
//     2. run() — main loop that owns Contents, active task, and system
//        info. Processes input messages, dispatches commands, manages
//        cancellation.
//     3. writeLoop — owns Output and is the only goroutine that writes to
//        it once the session has started. Frames reach it through
//        s.outFrameCh; see enqueue. The mirror of inputPump: reading blocks
//        on the stream, writing blocks on the terminal, and neither stage
//        owns session state.
//     4. task goroutine — spawned by run() to execute each task. It
//        receives a copy of s.Contents, accumulates new content parts,
//        publishes finalized parts to run() as they are produced
//        (prompt parts, per-step deltas via stepFinishEvent.NewParts,
//        auto-summarize replacements), and sends the final state back
//        to run() as the task's last event on completion.
//
//   Cross-goroutine communication:
//     inputMsgCh (inputMsg channel)  — inputPump → run()
//     outFrameCh (outFrame)          — anyone → writeLoop (the frames)
//     taskEventCh (taskEvent)        — task → run() (progress, and the result last)
//     taskCancel (func call)         — run() → task (cancellation via cancelRunningTask)
//     mcpService.Events()            — mcpService → run() (MCP init events: connect/OAuth/discover)
//
// Related files:
//   - session_types.go — type definitions (Task, Config, etc.)
//   - session_event.go — taskEvent types for actor model communication
//   - session_model.go — model switching, runtime accessors, reasoning level
//   - model_service.go — model management, provider creation, resolution
//   - session_task.go  — prompt execution: the walk, its event handling and publication
//   - session_step.go  — the state a prompt's step boundaries share
//   - session_loop.go  — the main event loop (run) and task completion
//   - session_steering.go — prompts that arrive mid-task, and their delivery
//   - session_io.go    — command handling, summarize, save
//   - session_output.go — frame write helpers, usage tracking, system info
//   - session_persist.go — session save/load, markdown format

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/protocol"
)

// sessionConfig groups fields that are set once at construction and
// never modified thereafter.
type sessionConfig struct {
	modelService *modelService

	Config

	toolConfirmSet map[string]struct{}

	// clock is the session's clock: every message time the core writes (a part's
	// time, the frame that carries it) is read from here — the block's birth in the
	// assembler is handed this function (LoopConfig.Clock), not the wall
	// clock. Nil means time.Now; a test that pins times sets it instead of
	// sleeping. See Session.now.
	clock func() time.Time
}

// now reads the session's clock: the one set on the session when there is one,
// the wall clock otherwise. It is the single source of "now" for message times.
func (s *Session) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// taskHandle encapsulates the mutable state of a currently running task.
// It is created by beginTask and consumed by handleTaskDone.
// Grouping these fields prevents inconsistent state that could arise from
// out-of-order method calls on individual fields (e.g. setting inProgress
// without a cancel func, or clearing them separately).
type taskHandle struct {
	cancel    context.CancelCauseFunc // cancels the task's context, carrying why; see cancelRunningTask
	step      int                     // current loop step (set via stepStartEvent)
	commandID string                  // CI command ID when started by :continue/:summarize
}

// runState groups fields owned exclusively by the run() goroutine.
// All reads and writes happen in the run() event loop.
type runState struct {
	Contents []chat.ContentPart // flat, ordered, 1:1 with frame — set from task result

	activeTask *taskHandle // non-nil when a task is running; nil when idle

	// pending is the prompt accepted before the session was ready (MCP init
	// still running), waiting for the one transition that makes it runnable.
	// A single slot, not a queue: while it is occupied no task is running, so
	// nothing could be executing behind it.
	pending []chat.ContentPart

	// quitting is set by :quit (handleQuit). The session stops accepting
	// new work and run() returns once nothing is in flight, so a task that
	// is already running still finishes.
	quitting bool

	// inputEnded is set when the adapter says it has no more input (a CE
	// frame) or its stream ends (EOF). No more prompts are accepted; work
	// already accepted — a running task, a deferred prompt — still finishes.
	inputEnded bool

	// taskCommandID holds the command ID of the task that just finished.
	// sendTaskMsg uses it for the completion task message, since activeTask is
	// cleared before the final broadcast.
	taskCommandID string

	// Latest step's speed metrics, set from stepStatsEvent handling and
	// read by sendTaskMsg for the status bar. Reset when a task is accepted
	// (beginTask) so no broadcast ever carries the previous task's values.
	lastStepTPS float64 // latest step's end-to-end tok/s (0 = none/no output)
	lastTTFTMS  int64   // latest step's time-to-first-token (ms)

	inputMsgCh  chan inputMsg // inputPump → run: parsed frames
	taskEventCh chan taskEvent

	// taskEventCh carries everything the task goroutine has to say, the result
	// among it — see taskResultEvent for why the result rides along rather than
	// having a channel of its own.

	// mcpService drives the entire MCP initialization lifecycle.
	// The run() goroutine reads from its Events() channel and reacts:
	//   "auth-required" → shows dialog, sends :mcp-authorize with the code
	//                     and the redirect_uri the browser came back with
	//   "done"         → applies tools, marks MCP ready
	mcpService *mcpService
}

// sharedState groups fields that are either genuinely cross-goroutine
// (synchronized via atomics) or owned by a single goroutine with
// design guarantees that prevent concurrent access.
type sharedState struct {
	ContextTokens int64 // last-known context token count; updated by run() from task events

	// histCounter numbers every part that enters the conversation, and it belongs
	// to the task goroutine alone: the loop is handed it as its numbering
	// (loopDeps.ids), finalizeUserPart takes from it at a splice, and the
	// summarize builds its replacement parts from it — all three run on the task
	// goroutine. run() reads the numbers off the parts it is given and never
	// increments, and construction seeds it past a restored file. It is here
	// rather than in runState because the task goroutine is not run(): the
	// second clause of this struct's rule — one owner, held by design — is what
	// makes a plain uint64 enough.
	histCounter uint64

	// sessionCtx lives as long as the Session does — same lifetime, which is the
	// first half of what makes holding a context defensible here. The second half
	// is CancelTask: it is exported and called from the plainio/terseio SIGINT
	// handlers, a goroutine outside the session with no context of its own to
	// pass, and it needs Done() so a cancel request sent after the session has
	// exited cannot block forever on a channel nobody reads.
	//
	// The two compliant alternatives are both worse. A sessionDone
	// <-chan struct{} field satisfies the linter while being exactly
	// runCtx.Done() — holding half a context and losing the right to call it one,
	// including Err(), which run() uses. And a CancelTask(ctx) parameter would
	// invite callers to pass context.Background(), which is the very thing
	// contextcheck exists to catch, and drops the exit guard named above.
	//
	// Everything in run()'s own call tree takes the context as a parameter
	// instead; only the cross-goroutine entry point reads this field.
	sessionCtx    context.Context //nolint:containedctx // lifetime ≡ Session's; CancelTask is reached from a signal handler with no ctx to pass
	sessionCancel context.CancelFunc

	// confirmChs maps a tool call's id to the channel its answer arrives on.
	//
	// run() owns it and nothing else touches it: the answer arrives as a CI frame,
	// which only run() reads, and a task that ends clears the leftovers. A tool
	// call registers and unregisters through askCh instead of reaching in,
	// which is what let the mutex go.
	confirmChs map[string]chan bool

	// askCh is how a goroutine other than run() reaches the state run() owns.
	// Three things ask today — a task for the steering queue, a tool call for the
	// confirmation registry, an adapter for cancellation of the task in flight —
	// and they share one channel because they are one kind of thing: run() holds
	// the state, someone else needs it, and the answer comes back on the request's
	// own channel.
	//
	// It is allocated by the constructor rather than by run(). The first two askers
	// are goroutines run() spawns, so run() is always past its own setup before
	// they exist; the third is a signal handler that can fire as soon as Start()
	// returns. A field written by one goroutine and read by another with no edge
	// between them is a race however wide the window looks.
	askCh chan ask

	// outFrameCh carries frames to writeLoop, the goroutine that owns Output.
	//
	// It replaces a mutex, and the reason it can is that a frame is a value:
	// tag and value are strings, which Go makes immutable, so a frame handed over
	// cannot be changed by the goroutine that sent it. There is no ownership rule
	// to remember here — nothing about a queued frame is mutable, which is what
	// made the queue safe where a pointer would not have been.
	//
	// Nil until run() starts it, and that nil is the whole of the second path
	// below: before run() there is one goroutine (whoever is constructing the
	// session, writing the restored contents and the startup broadcast), so there
	// is nothing to serialize against. Start() hands that goroutine to the runtime
	// before run() creates the channel, which is the ordering that makes the two
	// paths never overlap.
	outFrameCh chan outFrame

	// shutdownCh tells writeLoop to drain what is already queued and stop, and
	// tells a sender that the writer is gone. run() closes it last — after the
	// terminal frame is enqueued — so the frames the session decided to send still
	// reach the wire.
	shutdownCh chan struct{}

	// steering holds prompts that arrived while a task was in flight, waiting for
	// that task's next step boundary.
	//
	// It belongs to run() alone, and so does steeringSettled below: a task that
	// wants the queue asks for it on askCh rather than reaching in, which
	// is what lets both be plain fields. The queue used to be shared and locked,
	// because run() wrote it (a prompt arrived) and the task drained it (a step
	// boundary, a failure) — two goroutines, one slice.
	//
	// Parts in here are deliberately unnumbered and unechoed — that happens at the
	// splice, once they are out of the queue, and a part that is spliced never
	// comes back here; see session_steering.go.
	steering []chat.ContentPart

	// steeringSettled records that a cancel already settled this task's steering
	// (cancelSteering), so the deferred discard must not decide a second time. The
	// two are not the same event: the words a user types *in the window between
	// ":cancel" and the canceled task unwinding* land in this same session-wide
	// queue, and they are a fresh intent, not the canceled task's.
	//
	// It is set for both fates — by :cancel keep-steering too, where the batch is
	// kept and the deferred discard would otherwise be the thing that destroys it.
	// Clearing it in beginTask makes it per-task.
	//
	// Only run() reads or writes it now. The discard that used to read it ran on
	// the task goroutine, under the same mutex as the queue; it is a message here,
	// so the flag needs no lock of its own.
	steeringSettled bool

	// (the steering ask rides askCh; see below)

	outputBroken atomic.Bool

	// state is the startup lifecycle phase (State), published
	// atomically so adapters can query it from any goroutine. Written
	// only by the run() goroutine (and constructors); see syncState().
	state atomic.Int32
}

// frameQueueDepth is how many frames may be waiting for the writer.
//
// It is a buffer, so it is a policy, and the policy is: deep enough that a
// writer which is merely slow never makes a sender wait, shallow enough that a
// writer which has stopped does not turn into unbounded memory. Streaming frames
// arrive at the rate the model emits them, and a terminal drains far faster than
// that, so in practice the queue never holds more than a handful — the depth is
// for the case where it does.
//
// A sender that finds it full waits. Two things end that wait: the writer takes the
// frame, or the session shuts down — shutdownCh, which enqueue selects on too.
// Cancellation is not one of them: there is no context in that select, so a task
// that has stopped does not release a sender blocked here. And run() is the
// goroutine that closes shutdownCh, in its own deferred teardown, so a run() blocked
// on this send cannot reach the teardown that would close it. For that sender the
// writer draining is the only way out.
//
// So the queue did not buy interruptibility, which it does not have. What it bought
// is that a slow writer stops the others only once the buffer is full, where a mutex
// held across the write stopped every sender the moment it blocked.
const frameQueueDepth = 256

// outFrame is one frame on its way to Output.
//
// Both fields are strings, so a frame is immutable once built: the goroutine
// that queues it cannot change what the writer sends. That is what makes a
// queue a sufficient replacement for a lock here — there is no state to
// serialize, because nothing in the message can be written to.
type outFrame struct {
	tag   string
	value string
}

// Session manages conversation state and task execution.
// Fields are grouped into embedded sub-structs by ownership:
//   - sessionConfig — immutable after construction
//   - runState      — owned by the run() goroutine
//   - sharedState   — cross-goroutine, synchronized via atomics/channels
//     (incl. the startup lifecycle state, State)
type Session struct {
	sessionConfig
	runState
	sharedState

	runDoneCh chan struct{} // closed when run() exits
	CreatedAt time.Time
}

// activeTaskStep returns the current step of the active task, or 0 if idle.
func (s *Session) activeTaskStep() int {
	if s.activeTask != nil {
		return s.activeTask.step
	}
	return 0
}

// Done returns a channel that is closed when run() has exited.
func (s *Session) Done() <-chan struct{} {
	return s.runDoneCh
}

// State returns the session's startup lifecycle phase.
// Safe to call from any goroutine; the value is published atomically.
// External callers may observe StateStarting until run() has processed
// the first events — see setState/syncState for the exact transition points.
func (s *Session) State() State {
	return State(s.state.Load())
}

// setState writes a new lifecycle phase. Transitions to StateReady and
// StateClosed broadcast exactly one SM "session" frame, so adapters have an
// authoritative lifecycle signal: ready to accept prompts, and the session is
// over. No-op when the phase is unchanged. Must only be called from the
// run() goroutine (constructors store the initial StateStarting directly —
// it is never broadcast).
func (s *Session) setState(phase State) {
	if s.State() == phase {
		return
	}
	s.state.Store(int32(phase))
	if phase == StateReady || phase == StateClosed {
		s.writeSystemMsg(protocol.SessionMsg{State: phase.String()})
	}
	if phase == StateReady {
		// Ready is also the deadline for the one check that needs the whole tool
		// list: --tool-confirm names can only be matched against tools that
		// exist, and MCP's arrive with the init that just settled. Doing it here
		// rather than at the two places that reach this phase is what keeps it
		// from being run twice — this function is the transition, and it is
		// idempotent by construction.
		s.announceUnmatchedToolConfirms()
	}
}

// syncState advances the lifecycle state after MCP init progress, and starts a
// prompt that was waiting for it.
//
// The two halves stay in one function but in this order: the ready frame is
// written before the deferred prompt starts, so no client can observe the
// session becoming ready and its first task beginning in the other order.
// Idempotent: only transitions StateInitializing → StateReady once
// mcpService reports ready. Must only be called from the run() goroutine
// (or run()'s own setup); readers use the atomic publish in State().
//
// The deferred prompt is started here rather than in setState: setState is
// "publish this phase" and is also called by run()'s setup, where the slot is
// necessarily empty. Advancing past a stage is this function's job.
func (s *Session) syncState() {
	if s.State() == StateInitializing && s.mcpService.IsReady() {
		s.setState(StateReady)  // 1. the ready frame goes out first
		s.startDeferredPrompt() // 2. then the prompt that waited for it
	}
}

// HasModels returns true if the model manager has at least one model.
func (s *Session) HasModels() bool {
	return s.modelService.HasModels()
}

func (s *Session) ModelConfigPath() string {
	return s.modelService.ModelConfigPath()
}

// GetLoadErrors returns model config parse/validation errors.
func (s *Session) GetLoadErrors() []string { return s.modelService.GetLoadErrors() }

// HasRejected returns true if model configs were present but ALL were
// rejected (no usable models remain).
func (s *Session) HasRejected() bool { return s.modelService.HasRejected() }

// ============================================================================
// Session Lifecycle
// ============================================================================

// LoadOrNew loads a session from file or creates a new one.
//
// A missing file is a new session: `--session` names the file a conversation
// lives in, and the first save creates it. Any other failure to load it — empty,
// unreadable, corrupt, a body that is not a conversation (see invalidToolPair),
// or another protocol version — ends the start with an error naming the file.
// Why that is a refusal rather than a fresh session is docs/architecture.md's
// "Session Persistence"; the error itself says what is wrong with the file.
//
// The returned session is ready to use but NOT yet started — call Start() to
// begin processing input.
func LoadOrNew(cfg Config) (*Session, string, error) {
	cfg.SessionFile = config.ExpandPath(cfg.SessionFile)
	if cfg.SessionFile == "" {
		return buildSession(cfg, nil), cfg.SessionFile, nil
	}

	data, loadErr := loadSession(cfg.SessionFile)
	switch {
	case loadErr == nil:
		// The restored history is replayed by run(), not here: see buildSession
		// for why a session that has not started writes nothing.
		return buildSession(cfg, data), cfg.SessionFile, nil
	case errors.Is(loadErr, os.ErrNotExist):
		return buildSession(cfg, nil), cfg.SessionFile, nil
	default:
		// The only report this failure gets, so it names the file the user asked
		// for as well as what is wrong with it (loadSession's own error says only
		// the latter — see its callers).
		return nil, "", fmt.Errorf("could not load session file %q: %w", cfg.SessionFile, loadErr)
	}
}

// buildSession wires a Session from cfg and, when data is non-nil, from the file
// it was saved as. It does NOT start goroutines — call Start() to begin
// processing input.
//
// One constructor for both cases, because they differ only in what a saved file
// says: its contents, when it was created, its token count, its reasoning level
// and its active model. Two copies of the other forty lines is how a field added
// to a session gets initialized in one path and forgotten in the other.
func buildSession(cfg Config, data *sessionData) *Session {
	ctx, cancel := context.WithCancel(context.Background())

	var contents []chat.ContentPart
	createdAt := time.Now()
	if data != nil {
		contents = data.Contents
		createdAt = data.CreatedAt
	}

	// sessionMetaModel is carried on the model service, which does not exist yet;
	// it is set with the service below.
	var restoredModel string
	if data != nil {
		restoredModel = data.ActiveModel
	}

	s := &Session{
		sessionConfig: sessionConfig{
			Config: cfg,
		},
		runState: runState{
			Contents:    contents,
			taskEventCh: make(chan taskEvent, 64),
		},
		sharedState: sharedState{
			sessionCtx:    ctx,
			sessionCancel: cancel,
			confirmChs:    make(map[string]chan bool),
			// askCh is allocated here rather than in run() because one of its
			// senders is not run()'s: CancelTask is called from an adapter's
			// signal handler, which can arrive the moment Start() returns. Every
			// other asker is a goroutine run() spawns itself, so run() is always
			// past this point before they exist — a sender from outside is not.
			// Allocating it before any goroutine starts is also what keeps the
			// field from being written while CancelTask reads it.
			askCh: make(chan ask),
		},
		runDoneCh: make(chan struct{}),
		CreatedAt: createdAt,
	}
	if data != nil {
		// History IDs are re-issued in record order on load, so the counter
		// resumes past the restored contents (a file carries no ids; see
		// docs/architecture.md's Session Persistence for why).
		s.ContextTokens = data.ContextTokens
		s.histCounter = uint64(len(s.Contents))
	}

	s.initToolConfirmSet(cfg.ToolConfirmTools)

	// The model service is built after the session because what every loop it
	// makes needs is the session itself: who asks about a tool call, the counter
	// that numbers a block, the clock a block's time is read from. Building it
	// here rather than at the top is what lets those be passed as values instead
	// of wired in afterwards — and passing them is the point, because a loop
	// left without them does not fail, it quietly numbers nothing and reads the
	// wall clock.
	modelService := newModelService(
		newModelManager(cfg.ModelConfigPath),
		newRuntimeManager(cfg.RuntimeConfigPath),
		loopDeps{confirmer: s, ids: s.histIncAndGet, clock: s.now},
	)
	modelService.sessionMetaModel = restoredModel
	modelService.overrideModel = cfg.OverrideActiveModel
	modelService.proxyURL = cfg.ProxyURL
	modelService.debugDir = cfg.DebugLogDir
	s.modelService = modelService

	s.modelService.ResolveActiveModel()

	// Reasoning level: an explicit --reasoning-level wins over the session file's
	// saved value, which wins over the default a fresh session starts with (a
	// file that names none is defaulted by parseSessionMeta).
	//
	// modelService.SetReasoningLevel (not Session.SetReasoningLevel) is used so no
	// SM reasoning frame is emitted before the startup broadcast.
	reasoningLevel := config.DefaultReasoningLevel
	if data != nil {
		reasoningLevel = data.ReasoningLevel
	}
	if cfg.ReasoningLevelSet {
		reasoningLevel = cfg.ReasoningLevel
	}
	s.modelService.SetReasoningLevel(reasoningLevel)

	// The context limit is resolved up front (ResolveActiveModel) so the status
	// bar can show "tokens/limit (pct%)" before any API call. It is read from
	// there — one field on the service, not a copy on the session that the task
	// goroutine would have to keep in step.

	s.mcpService = newMCPService(cfg.MCPInit)

	// Session load + replay are synchronous and complete by construction
	// (LoadOrNew), so the initial lifecycle state is Starting.
	s.state.Store(int32(StateStarting))

	// The startup broadcast and the restored history are NOT written here.
	//
	// A session that has not started has nothing to say, and writing here put
	// frames on the wire for a start that was still free to be refused:
	// app.StartSession checks HasModels() after LoadOrNew returns, so a
	// configuration with no usable model had already emitted its version frame
	// and its entire transcript before the program exited with an error.
	//
	// Moving them into run() also means every frame the session writes is written
	// after the writer exists, which is what lets the queue be the only path.
	return s
}

// replayContentsToAdapter sends all content parts to the adapter with history IDs,
// so the adapter can reference them by ID even after session reload.
// No UE markers are needed — writeColored's non-user-tag flush and the
// bufferUserContent / AppendFromFrame incremental path handle grouping.
func (s *Session) replayContentsToAdapter() error {
	for _, part := range s.Contents {
		tag, body, err := contentPartJSON(part, wireID(part.GetHistoryID()))
		if err != nil {
			return fmt.Errorf("corrupt session file: failed to serialize content part (HistoryID=%d): %w", part.GetHistoryID(), err)
		}

		s.writeFrame(tag, body)
	}

	return nil
}

func (s *Session) histIncAndGet() uint64 {
	s.histCounter++
	return s.histCounter
}

// Start begins processing input in a single goroutine.
// Must be called exactly once after construction.
func (s *Session) Start() {
	go s.run()
}

// cancelRunningTask cancels the currently running task via its per-task
// context. Returns true if a task was actually running and was canceled.
func (s *Session) cancelRunningTask() bool {
	if s.activeTask == nil {
		return false
	}
	if s.activeTask.cancel != nil {
		// The reason rides the cancel, so the goroutine that unwinds it can name
		// who stopped the task without being asked.
		s.activeTask.cancel(errCanceledByUser)
		return true
	}
	return false
}

// initToolConfirmSet builds the tool confirmation lookup set from config.
// If ToolConfirmTools is empty, toolConfirmSet stays nil and no tools
// require confirmation.
func (s *Session) initToolConfirmSet(tools []string) {
	if len(tools) == 0 {
		return
	}
	s.toolConfirmSet = make(map[string]struct{}, len(tools))
	for _, name := range tools {
		s.toolConfirmSet[name] = struct{}{}
	}
}

// announceUnmatchedToolConfirms reports --tool-confirm names that no configured
// tool answers to.
//
// Confirmation is the one gate that fails silently when it is off:
// NeedsConfirm only asks whether a name is in the set, so a typo
// ("--tool-confirm serch") leaves every tool unguarded and produces no
// symptom at all — not at startup, not during the task that writes the file the
// gate existed to protect. Validation cannot catch it either, because an MCP
// tool's name does not exist until its server has answered.
//
// The session can, at the one moment the tool list is final: built-ins have been
// known since construction, MCP tools arrive with the init that settles into
// ready, and nothing adds a tool afterwards. So becoming ready is the deadline
// for this check, and saying nothing would be the silent outcome the gate itself
// must not have.
func (s *Session) announceUnmatchedToolConfirms() {
	if len(s.ToolConfirmTools) == 0 {
		return
	}

	known := make(map[string]struct{}, len(s.BaseTools))
	for _, tool := range s.BaseTools {
		known[tool.Definition.Name] = struct{}{}
	}

	unmatched := make([]string, 0, len(s.ToolConfirmTools))
	seen := make(map[string]struct{}, len(s.ToolConfirmTools))
	for _, name := range s.ToolConfirmTools {
		if _, ok := known[name]; ok {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		unmatched = append(unmatched, strconv.Quote(name))
	}
	if len(unmatched) == 0 {
		return
	}

	s.writeNoticef("--tool-confirm names %s, which no configured tool answers to — no tool will ask for confirmation on that account. Check the spelling; an MCP tool's name is known only after its server connects.",
		strings.Join(unmatched, ", "))
}

// errCanceledByUser is the reason a task stopped when a person asked it to.
//
// It is the cause attached to the cancellation rather than a flag beside it,
// because the question it answers — who ended this — has exactly one answer at
// the moment the cancel is made, and putting it there means nothing has to be
// read back afterwards. A task that ended for any other reason carries a
// different cause or none, and the step then says only what it can see.
//
// It is chat's sentinel, not a local one: the reader of this cause is the loop's
// settlement path, and a second value that looks alike would compare unequal.
var errCanceledByUser = chat.ErrCanceledByUser
