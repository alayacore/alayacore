// session_event.go

package session

import (
	"time"

	"github.com/alayacore/alayacore/internal/chat"
)

// Session actor model: channel-based state communication between the
// task goroutine and the run() goroutine.
//
// The task goroutine sends state mutations as typed events on taskEventCh.
// The run() goroutine processes them by type-switching in its main loop.
// This keeps all cross-goroutine communication explicit and auditable
// — the entire package uses channels and atomics for synchronization.

// taskEvent is a state mutation sent from the task goroutine to run().
// Each concrete type carries only its own fields — no shared struct.
type taskEvent interface {
	taskEvent()
}

// stepStartEvent signals that a new loop step has started.
type stepStartEvent struct {
	Step int
}

func (stepStartEvent) taskEvent() {}

// contentsEvent publishes the whole conversation; run() takes ownership of it.
//
// Sent at every point the history is well formed — a user part finalized, a
// compaction's replacement, a step that landed with its tool calls paired, the end
// of a task — and never mid-step, where a tool call may still be missing its
// result and a history holding an orphaned one loads fine and fails on the next
// prompt. That is what makes a mid-task :save a file worth writing.
//
// The parts are shared with the task's own history on purpose, not copied: every
// part is finalized (history ID, role, repaired tool input) before it is published
// and MUST NOT be mutated afterwards. That immobility is what makes the shared
// objects race-free, and what lets the adapter, the stored session and the task's
// own history resolve one ID to one object — a deep copy would hand each a
// different one.
//
// The array is shared too, and that is safe for two reasons rather than one: run()
// is the only goroutine that writes s.Contents and the only one that reads it, and
// nothing ever writes a part inside a published slice's length. The task grows its
// own history by appending, which lands past that length or reallocates, so the
// published view is never overwritten.
type contentsEvent struct {
	Contents []chat.ContentPart
}

func (contentsEvent) taskEvent() {}

// contextTokensEvent sets the context size: what run() reports on the status bar
// and the auto-summarize threshold reads.
//
// Two places send it, because they are one fact. A finished step reports what its
// request cost; a summarize reports what the conversation became once the history
// it summarized was thrown away — those steps measured the OLD context, and that
// number is now wrong.
//
// Zero means unknown, and run() leaves the previous value standing on it: a
// provider that stops reporting usage must not read as an empty context, which
// would switch auto-summarize off for the rest of the session.
type contextTokensEvent struct {
	Tokens int64
}

func (contextTokensEvent) taskEvent() {}

// contextTokens is the size of the context a request was sent on. The four buckets
// of one Usage are disjoint by construction — each provider reports a total that
// already includes its cached count and subtracts it before storing — which is what
// makes summing them one total rather than a double count
// (docs/context-tracking.md → "Cache tokens are additive").
func contextTokens(u chat.Usage) int64 {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheCreationTokens
}

// stepStatsEvent carries the just-finished step's speed: output tokens over the
// round-trip duration, no averaging. Sent before that step's conversation and
// context count, so the broadcast that follows sees all three.
//
// Only a userPrompt's steps report it: a summarize's steps are deliberately not
// announced, and a speed on the bar for them would be a number for work the status
// bar is not showing (see promptKind).
type stepStatsEvent struct {
	TokensPerSec     float64
	TimeToFirstToken time.Duration
}

func (stepStatsEvent) taskEvent() {}

// sendEvent sends a task event to the run() goroutine.
//
// It gives up once run() has exited: nothing drains the channel after that, so a
// sender that kept waiting would hold its goroutine for the life of the process,
// and a session that is over has nowhere to write what the event describes anyway.
// runDoneCh is that fact stated once — run() closes it as its last act — and a
// session that was never started has no channel to receive from either.
func (s *Session) sendEvent(ev taskEvent) {
	select {
	case s.taskEventCh <- ev:
	case <-s.runDoneCh:
	}
}

// taskResultEvent is what a task goroutine hands back when it is done: the
// contents it produced, and the error that ended it if there was one.
//
// The error is a fact about the task, not an instruction. Whether the steering
// queue is dropped or promoted is run()'s decision to make from it — a task has no
// business knowing there is a queue.
//
// It rides on the result rather than being a message of its own because run() acts
// on it at the same moment as the contents, and two messages could arrive in
// either order — the wrong one hands a task that never landed words meant for a
// task that was never asked for. Being the task's last event on the one channel is
// also what makes "the result is last" true: run() takes one message per
// iteration, so everything sent ahead of it has been handled.
type taskResultEvent struct {
	contents []chat.ContentPart

	// err is why the task did not produce its answer, or nil when it did. The
	// task reports it to the adapter itself; run() reads the same value only to
	// decide what happens to the queue.
	err error
}

func (taskResultEvent) taskEvent() {}
