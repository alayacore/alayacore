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

// stepFinishEvent signals that a loop step has completed. It carries the
// step's newly produced content parts (NewParts) plus token usage metadata.
//
// Ownership: NewParts is a view into the loop's internal accumulation.
// The run() goroutine copies the element pointers into its own Contents
// slice and never retains the view — the loop may keep appending to the
// underlying array afterwards. Every part in NewParts is finalized
// (history ID, role, repaired tool input) and MUST NOT be mutated after
// publication; immutability-after-publish is the contract that makes the
// shared part objects race-free.
//
// The authoritative final contents still arrive via taskResultCh on task
// completion — these per-step deltas only give :save/:fork mid-task
// visibility and are self-corrected by the final replacement.
type stepFinishEvent struct {
	NewParts            []chat.ContentPart
	InputTokens         int64
	OutputTokens        int64
	CacheReadTokens     int64
	CacheCreationTokens int64
}

func (stepFinishEvent) taskEvent() {}

// stepStatsEvent carries the just-finished step's speed metrics from the
// task goroutine to run(), which stores them (lastStepTPS/lastTTFTMS) for the
// status bar broadcast. No averaging is performed — the reported value is the
// latest step's simple end-to-end throughput (output tokens / round-trip
// duration). It is sent before the matching stepFinishEvent, so the finish
// broadcast always sees the updated values (single-sender FIFO on
// taskEventCh).
type stepStatsEvent struct {
	TokensPerSec     float64
	TimeToFirstToken time.Duration
}

func (stepStatsEvent) taskEvent() {}

// promptPartsEvent publishes finalized content parts that entered the
// task's working copy outside the loop (user prompt parts, the
// "Continue" marker, a steering batch at the splice). run() appends them to
// Contents. Parts must be finalized (IDs assigned) and immutable after
// publication.
type promptPartsEvent struct {
	Parts []chat.ContentPart
}

func (promptPartsEvent) taskEvent() {}

// contentsReplacedEvent publishes a wholesale replacement of the
// conversation while a task is running (the auto-summarize result — from the
// task-start summarize or the between-steps compaction). Unlike append events, the
// replacement slice is copied before publication: the task goroutine keeps
// appending to its own copy afterwards, while run() takes full ownership of
// the published one. Sent only when auto-summarization succeeds.
type contentsReplacedEvent struct {
	Contents []chat.ContentPart
}

func (contentsReplacedEvent) taskEvent() {}

// cloneParts returns a shallow copy of parts (pointer array only — the
// ContentPart objects themselves are shared and immutable after publish).
// Used for ownership transfer on replacement events: the published slice
// must not alias a slice the task goroutine keeps mutating.
func cloneParts(parts []chat.ContentPart) []chat.ContentPart {
	return append([]chat.ContentPart(nil), parts...)
}

// setContextTokensEvent sets ContextTokens on the run() goroutine.
// Used by summarizeContents() to correct the value after the stepFinishEvent
// from processPrompt overwrites it with the full old-context token count.
type setContextTokensEvent struct {
	Tokens int64
}

func (setContextTokensEvent) taskEvent() {}

// sendEvent sends a task event to the run() goroutine.
//
// It waits while the loop is behind — the channel is buffered, so a block means
// run() is seriously backed up — and it gives up once run() has exited, which is
// what runDoneCh closed means. After that nothing drains the channel: a sender
// that kept waiting would hold its goroutine, and whatever it had already
// computed, for the life of the process, and a session that is over has nowhere
// to write what the event describes anyway.
//
// The exit is read from runDoneCh rather than from the session's context because
// it is the same fact stated once: run() closes the channel as its last act, and a
// session that was never started (a partial construction in a test) has no channel
// to receive from, which blocks exactly as it always did.
func (s *Session) sendEvent(ev taskEvent) {
	select {
	case s.taskEventCh <- ev:
	case <-s.runDoneCh:
	}
}

// taskResult is what a task goroutine hands back when it is done.
//
// It carries one fact about the task itself — the error that ended it — and
// nothing about what should follow from it. Whether that means the steering
// queue is dropped or promoted is run()'s decision, made from the fact: a task
// has no business knowing there is a steering queue, and a field named after
// the consequence would be the task deciding something it cannot see the whole
// board for.
//
// An error rather than a bool because the task has one. Every way a task fails
// to produce its answer — a failed walk, a task-start summarization that could
// not run, a cancellation — arrives as an error, so representing it as one costs
// nothing and says more. It also gives the zero value the safe meaning: no error
// is the task that finished, so a bare taskResult{} reads as "it landed" rather
// than the destructive reading a false bool would carry.
//
// The fact rides on the result rather than being a message of its own because
// run() acts on it at the same moment as the contents: it settles the queue and
// then delivers whatever is left, as the next prompt. Two messages would let
// those arrive in either order, and the wrong order hands a task that never
// landed the words meant for a task that was never asked for. One message cannot
// be reordered.
type taskResult struct {
	contents []chat.ContentPart

	// err is why the task did not produce its answer, or nil when it did. The
	// task reports it to the adapter itself; run() reads the same value only to
	// decide what happens to the queue.
	err error
}

// sendTaskResult hands the finished task back to run(), which is the one message
// that ends a task.
//
// It carries the same guard as sendEvent, and for the same reason, even though
// nothing observes it today: taskResultCh is buffered with room for one, and only
// one task runs at a time, so the send always has a place to go and never parks.
// That is three facts holding at once — the buffer's capacity, the single-task
// gate in beginTask, and run() having drained the previous result before the next
// task starts — and none of them is visible from here. A guard costs nothing on
// the path that works and turns a latent park into a drop on the one where run()
// has exited while a task was still in flight (its output broke, or the process is
// going away), which is the same situation sendEvent already handles.
//
// The contents are lost either way once run() is gone: there is no one left to
// write them to Contents or to the session file. Dropping them is not a second
// outcome, it is the same outcome reached without holding a goroutine.
func (s *Session) sendTaskResult(contents []chat.ContentPart, err error) {
	select {
	case s.taskResultCh <- taskResult{contents: contents, err: err}:
	case <-s.runDoneCh:
	}
}
