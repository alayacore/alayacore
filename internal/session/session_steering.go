package session

// Steering: a prompt that arrives while a task is already running.
//
// One task runs at a time and there is no queue of tasks, so such a prompt is
// spliced into the running one at its next step boundary. The argument for that
// shape is docs/architecture.md → "Steering — a prompt that arrives mid-task".
//
// What this file owns is the queue, and its single ownership: run() holds it, and
// the task goroutine asks for it on askCh. run() rather than the task because run()
// has to settle the queue at moments the task cannot notice — a cancel settles it
// before the task's context ends, a failure settles it before the error reaches
// the user, and a prompt arriving mid-task is admitted or refused on the spot. The
// task is reading a stream, not selecting, so it could not answer any of those in
// time.
//
// NOTHING ENFORCES THIS. There is no lock and nothing marks these methods as
// run()'s, so calling takeSteering or queueSteering from a signal handler or any
// other goroutine is a data race on a slice another goroutine appends to — and
// neither the compiler nor a test will say so unless one happens to interleave
// under -race. The queue is single-owner by call graph, not by construction: the
// question when adding a caller is not "does this compile" but "am I run()".

import (
	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
)

// maxSteeringParts bounds the queue. A prompt arriving with a task in flight is
// accepted only while there is room, so a client that sends without reading
// cannot grow the session's memory without limit; past the bound the prompt is
// refused with the same `state-busy` error a busy session has always returned. The
// bound is on parts, not messages, because that is what the queue stores — an
// attachment-heavy prompt occupies more of it than a sentence.
const maxSteeringParts = 16

// ask is a request from a goroutine other than run() for state run() owns.
//
// They share a channel because they are one kind of thing: run() holds the
// state, someone else needs it, and the answer comes back on the request. The
// kinds are steeringReq, confirmReq, cancelReq, reasoningLevelReq and
// videoConfigReq.
//
// Values, not pointers, like taskEvent and inputMsg: the reply is a channel,
// which is a reference already.
type ask interface {
	ask()
}

// cancelReq is a request to stop the task in flight, from a goroutine that has
// no other way in — the adapters' SIGINT handlers, which cannot go through the
// input pipe because that pipe is what closed.
//
// It asks run() rather than canceling itself because run() owns activeTask:
// reading it from here would be the shared state the rest of this design gave
// up. reply carries whether a task was running and was stopped, which is the
// caller's answer and not a fact about the session.
type cancelReq struct {
	reply chan bool
}

func (cancelReq) ask() {}

// steeringReq is the task goroutine asking run() for the queue.
//
// It asks for one thing only: the batch. What happens to the queue when a task
// ends is not a question — it is a fact about the task, and it travels on the
// task's own result (taskResultEvent.err), so run() learns both at once and
// cannot act on them in the wrong order.
type steeringReq struct {
	reply chan []chat.ContentPart
}

func (steeringReq) ask() {}

// runtimeReq is the task goroutine asking run() for the model a step runs on.
//
// The answer carries the loop, the model, the context window and the name: a
// step needs the window to decide whether to compact, and a window from a
// different model than the provider would decide it on a number that no longer
// describes the request.
type runtimeReq struct {
	reply chan modelRuntime
}

func (runtimeReq) ask() {}

// reasoningLevelReq is the task goroutine asking run() for the reasoning level.
//
// It exists because the level is run()'s and the reader is not: a provider calls
// this once per request while building a body, from the task goroutine, and
// :reasoning-level-set can land in between. Asking is what makes the promise
// "from the next request on" true without handing the field to a second
// goroutine — the answer is the current value, not a copy that ages.
type reasoningLevelReq struct {
	reply chan int
}

func (reasoningLevelReq) ask() {}

// videoConfigReq is the task goroutine asking run() for the video default.
//
// Same reason as the reasoning level's: :video-config-set can land while a task
// runs, and the reader is the task. Asking also settles what reading the field
// twice would not — fps and res arrive as one value, so a default changed
// mid-part cannot pair the new fps with the old resolution.
type videoConfigReq struct {
	reply chan videoConfig
}

func (videoConfigReq) ask() {}

// queueSteering appends parts to the steering queue, reporting whether they
// fitted. Called from run() (submitPrompt) — never from a task goroutine.
func (s *Session) queueSteering(parts []chat.ContentPart) bool {
	if len(s.steering)+len(parts) > maxSteeringParts {
		return false
	}
	s.steering = append(s.steering, parts...)
	return true
}

// takeSteering removes and returns everything currently queued, preserving
// order.
//
// run() calls it directly, from deliverLeftoverSteering, after a task ends. A
// task asks for it through askSteering instead — the two are the same operation
// on the same slice, and only one of them is on this goroutine.
func (s *Session) takeSteering() []chat.ContentPart {
	if len(s.steering) == 0 {
		return nil
	}
	parts := s.steering
	s.steering = nil
	return parts
}

// askSteering is how the task goroutine takes the queue: it asks run() for it and
// waits for the answer.
//
// The reply channel is buffered, so run() is never blocked handing it over — a
// step boundary cannot stall the loop that is also serving input and cancels.
// The wait gives up once run() has exited, which is the same guard every other
// cross-goroutine send here carries: nothing will answer after that, and a step
// boundary parked on the question would hold the task for the life of the
// process.
func (s *Session) askSteering() []chat.ContentPart {
	reply := make(chan []chat.ContentPart, 1)
	select {
	case s.askCh <- steeringReq{reply: reply}:
		return <-reply
	case <-s.runDoneCh:
		return nil
	}
}

// askRuntime is how the task goroutine reaches the model a step runs on: it asks
// run() for the state in force and waits for the answer.
//
// run() rather than a field read, for the same reason as the queue and the
// reasoning level: the model is the user's configuration, it is written by run()
// alone, and a task that read it directly would be reading state another
// goroutine owns. Asking per step is what lets a switch land on the next step.
// The reply is buffered so run() is never blocked handing it over, and the wait
// gives up once run() has exited.
func (s *Session) askRuntime() modelRuntime {
	reply := make(chan modelRuntime, 1)
	select {
	case s.askCh <- runtimeReq{reply: reply}:
		return <-reply
	case <-s.runDoneCh:
		return modelRuntime{}
	}
}

// discardQueuedSteering drops whatever is still in the queue and says so — the
// reason a failed or canceled task does not leave its steering to run on
// afterwards. Only the queue: a part a step had already spliced was sent and
// echoed, so it is in the conversation, and nothing here takes it back.
//
// A no-op for a task a cancel already settled. cancelSteering handled those words
// at the instant of the cancel, and a second drain here would sweep up whatever
// the user typed afterwards, while the task was still unwinding
// (TestPostCancelSteeringSurvivesDeferredDiscard) — under keepQueuedSteering it
// would drop the very batch the cancel spared.
func (s *Session) discardQueuedSteering() {
	dropped := false
	if !s.steeringSettled && len(s.steering) > 0 {
		s.steering = nil
		dropped = true
	}
	if dropped {
		s.writeSteering(protocol.SteeringDropped, protocol.SteeringDroppedFailed,
			"steering dropped — the task ended before it could be delivered")
	}
}

// steeringOnCancel is what a cancel does with the queue.
type steeringOnCancel int

const (
	// dropQueuedSteering takes the queue with the canceled task. This is what a
	// bare :cancel does — stop means stop — and the only fate a cancel reached
	// without the user's words can have (SIGINT and CancelTask() land here).
	dropQueuedSteering steeringOnCancel = iota

	// keepQueuedSteering leaves the queue for deliverLeftoverSteering, which
	// promotes it to the next prompt (:cancel keep-steering). The user asked
	// for that task by asking for the words.
	keepQueuedSteering
)

// cancelSteering settles the queue's fate when a running task is canceled, and
// records that it did so the canceled task's deferred discard stays a no-op.
//
// That second half is the point. The queue is session-wide, so words typed after
// ":cancel" but before the task finishes unwinding land in it too — and cancelTask
// settles at the instant of the cancel, which is the boundary the policy draws. A
// drain in the unwinding window would take that post-cancel input and, under
// keepQueuedSteering, the batch the user asked to keep.
//
// Reports whether anything was dropped, i.e. whether the user must be told. False
// under keepQueuedSteering does not mean "nothing happened": deliverLeftoverSteering
// reports that batch as delivered, and two reports for one batch would break the
// one-terminal-phase contract.
func (s *Session) cancelSteering(fate steeringOnCancel) bool {
	s.steeringSettled = true
	if fate == keepQueuedSteering || len(s.steering) == 0 {
		return false
	}
	s.steering = nil
	return true
}

// deliverLeftoverSteering hands steering still queued when a task ends to the
// ordinary prompt path, so it becomes the next task.
//
// Whatever is left here arrived after the task's last boundary, and every way the
// task ended has already dealt with what it did not want: a failure dropped the
// queue, a cancel dropped it unless :cancel keep-steering asked for this. So what
// remains is intent the user stands behind — typed while the last answer was still
// streaming — and promoting it is what makes "type the next thing while it is
// working" work.
//
// Called from handleTaskDone after Contents is committed, so nothing is racing
// this: the task's own last word about the queue is answered before the result
// that gets us here.
func (s *Session) deliverLeftoverSteering() {
	parts := s.takeSteering()
	if len(parts) == 0 {
		return
	}
	if s.quitting {
		// The session is leaving and would refuse the task anyway; dropping the
		// parts here is what keeps them from holding the exit open. It is still
		// a drop of accepted input, so it is announced like every other — the
		// steering contract is total: every queued submission ends in exactly
		// one terminal phase.
		s.writeSteering(protocol.SteeringDropped, protocol.SteeringDroppedQuit,
			"steering dropped — the session is quitting")
		return
	}
	// The batch is delivered as the next prompt. Report it before submitPrompt
	// spawns the task goroutine that echoes the words, so the report precedes the
	// echo.
	s.writeSteering(protocol.SteeringDelivered, "", "")
	s.submitPrompt(parts)
}

// confirmReq is one ask about the confirmation registry, which run() owns.
//
// waiting is the channel this call blocks on, and reply receives whether the
// registration was taken. A removal carries neither: it only names the call whose
// entry should go, and run() drops it.
type confirmReq struct {
	callID string

	// A registration: waiting is the channel the call blocks on, and reply says
	// whether it was taken.
	waiting chan bool
	reply   chan bool

	// A removal: done, closed once the entry is gone.
	//
	// The wait is what keeps the registry honest. Removing asynchronously would
	// leave the entry in place for a moment, and a later call under the same id
	// would be denied by a prompt no longer on any screen. Call ids are minted or
	// come from the provider, so reuse is unlikely — and the window it leaves is
	// one round trip on the path only cancellation takes.
	done chan struct{}
}

func (confirmReq) ask() {}

// handleConfirmReq answers one ask from a tool call.
//
// A second request for an id already waiting is denied rather than queued: the
// one command the plane has, :tool-confirm <call-id>, cannot tell two calls
// sharing an id apart, so answering the shown one must not release the other —
// and overwriting its channel would park that goroutine forever.
func (s *Session) handleConfirmReq(req confirmReq) {
	if req.waiting == nil {
		delete(s.confirmChs, req.callID)
		close(req.done)
		return
	}
	if _, pending := s.confirmChs[req.callID]; pending {
		req.reply <- false
		return
	}
	s.confirmChs[req.callID] = req.waiting
	req.reply <- true
}
