package session

// Steering: a prompt that arrives while a task is already running.
//
// One task runs at a time and there is no task queue, so such a prompt is
// spliced into the running task at that task's next step boundary rather than
// parked or refused. The argument for that shape — why the boundary is the only
// injection point, where a batch ends up on every outcome, and why only a
// userPrompt may take the words — is docs/architecture.md → "Steering — a prompt
// that arrives mid-task", and it is stated once there rather than here as well.
//
// What this file adds is the queue, and the rule that keeps it single-owner:
// run() holds it, and the task goroutine asks for it on askCh. Every
// function below is run()'s — a task that wants the queue sends a request rather
// than reaching into a slice another goroutine is appending to. That is what
// replaced the mutex this used to sit under.
//
// WHY run() AND NOT THE TASK
//
// The task goroutine is the obvious candidate — it is the one that takes the
// words at a step boundary — and it is the wrong one. run() has to settle the
// queue at moments when the task is busy inside the walk:
//
//   - a cancel settles it *before* the task's context is canceled, so the
//     canceled task's own discard stays a no-op (cancelSteering)
//   - a failure settles it before the error reaches the user, so what they type
//     afterwards is theirs (handleTaskDone)
//   - a prompt that arrives mid-task is admitted or refused on the spot
//     (queueSteering)
//
// None of those can wait for the task to notice something. It is reading a
// stream, not selecting on a channel, so a request sent to it would sit there
// while run() waited for an answer that could not come — and run() would be
// holding the cancel it was trying to send.
//
// WHAT THIS DOES NOT PROTECT AGAINST
//
// The mutex it replaced would have made a wrong caller safe: whoever took the
// lock was correct, whatever goroutine they were. There is no lock now, and
// nothing standing in for one. These are ordinary methods on Session — nothing
// marks them run()'s, and the tests already call several of them directly from
// the test goroutine, which is safe there only because those tests run one
// goroutine.
//
// So calling takeSteering or queueSteering from a signal handler, or from any
// goroutine that is not run(), is a data race on a slice another goroutine is
// appending to. Nothing will say so: not the compiler, not a review of this
// file, and not a test unless one happens to interleave and -race happens to
// be watching.
//
// That is the trade this made, and it is worth naming before someone makes it
// again by accident. The queue is single-owner by convention and by call graph,
// not by construction. If you are adding a caller, the question to answer is
// not "does this compile" but "am I run()".
//
// It is weaker than the equivalent guarantee around writeLoop, which is a real
// goroutine that owns Output and has no other door in. Making the queue look
// like that would mean moving it into run()'s own scope — four call sites that
// live in four different functions today — or into another package, which these
// four functions cannot leave without tangling with submitPrompt and cancelTask.
// Neither buys what the cost is.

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
// state, someone else needs it, and the answer comes back on the request. An
// interface rather than a struct of optionals because "exactly one is set" is
// then the type's business instead of a comment's: the kinds are steeringReq,
// confirmReq, cancelReq and reasoningLevelReq, and answerAsk says which is which
// by taking them.
//
// Values, not pointers, like taskEvent and inputMsg. The pointer bought nothing:
// the reply is a channel, which is a reference already, so answerAsk sends on
// r.reply whether r is a value or a pointer — and it took confirmReq back to a
// value the moment it had it. What a pointer would have added is a heap
// allocation per request and a door for the asker to keep mutating what run()
// was handed. Each kind is small enough that the copy is the cheaper thing: 8,
// 8 and 40 bytes.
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

// discardQueuedSteering drops whatever is still in the queue and says so. It is
// the "not spliced" half of the policy above, and the reason a failed or
// canceled task does not leave its steering to run on afterwards. Only the queue:
// a part a step had already spliced was sent and echoed, so it is in the
// conversation, and nothing here can or should take it back.
//
// It is a no-op for a task a cancel already settled (steeringSettled). Those
// words are handled by cancelSteering the moment the cancel is processed; a
// second drain here would sweep up whatever the user typed *after* the cancel,
// while the canceled task was still unwinding — input that never belonged to the
// task being discarded (see TestPostCancelSteeringSurvivesDeferredDiscard).
// Under keepQueuedSteering the no-op is load-bearing for the queue itself: the
// batch a cancel spared is the batch this would otherwise drop.
//
// The notice is what keeps the drop from being the silent kind: these words are
// in neither the transcript nor the session file, so the user has to be told,
// and retyping them is their call to make.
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

// steeringOnCancel is what a cancel does with the queue. Named rather than a
// bare bool for the reason promptKind is: the value is read at the call site,
// where "false" would say only "do not drop" and not that the queue is being
// handed to the promotion path instead.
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
// The second half is the point, and it holds in both modes. The queue is
// session-wide, so a prompt the user types after ":cancel" but before the task
// goroutine finishes unwinding lands in it too. cancelTask settles at the
// instant of the cancel, which is exactly the boundary the policy draws ("only
// what is queued at this instant"); the deferred discard runs later, in that
// unwinding window, and must therefore not decide again — a drain there would
// take the post-cancel input and, under keepQueuedSteering, the very batch the
// user asked to keep.
//
// Reports whether anything was actually dropped, i.e. whether the user must be
// told. It is false under keepQueuedSteering for a reason that is not "nothing
// happened": the batch's report is deliverLeftoverSteering's to write, as
// "delivered", and two reports for one batch would break the one-terminal-phase
// contract.
func (s *Session) cancelSteering(fate steeringOnCancel) bool {
	s.steeringSettled = true
	if fate == keepQueuedSteering || len(s.steering) == 0 {
		return false
	}
	s.steering = nil
	return true
}

// deliverLeftoverSteering hands steering that is still queued when a task ends
// to the ordinary prompt path, so it becomes the next task.
//
// What is queued at that point is, by construction, input that arrived after the
// task's last step boundary — and the task either landed (so it is the user's
// next request, typed while the last answer was still streaming), failed (in
// which case it asked for the queue to be dropped), or was canceled (dropped by
// cancelTask, unless the cancel kept it: :cancel keep-steering, whose whole
// meaning is that this function gets the batch and promotes it). Either way what
// is left here is intent the user stands behind, and it is delivered rather than
// held: this is the case that makes "type the next thing while it is working"
// work.
//
// Ordering: called from run()'s handleTaskDone, after Contents has been
// committed and the idle state broadcast. The task's last word about the queue —
// its discard, if it failed — is answered before it sends the result, and the
// result is what gets us here, so nothing is racing this.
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
	// It waits, and the wait is what keeps the registry honest. Removing
	// asynchronously would leave the entry in place for a moment, and a later call
	// under the same id would be denied by a prompt that is no longer on any
	// screen — which is exactly what the removal exists to prevent. Call ids come
	// from the provider or are minted, so reuse is unlikely; "unlikely" is what a
	// mutex used to make impossible, and this is one round trip on the path that
	// only cancellation takes.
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
