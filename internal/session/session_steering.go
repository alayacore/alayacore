package session

import (
	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
)

// Steering: a prompt that arrives while a task is already running.
//
// One task runs at a time and there is no task queue, so such a prompt is
// spliced into the running task at that task's next step boundary rather than
// parked or refused. The argument for that shape — why the boundary is the only
// injection point, where a batch ends up on every outcome, and why only a
// userPrompt may take the words — is docs/architecture.md → "Steering — a prompt
// that arrives mid-task", and it is stated once there rather than here as well.
//
// What this file adds is the queue itself, and one invariant worth naming at the
// point it can be broken: takeSteering is called from two places that cannot
// overlap — a step boundary on the task goroutine, and a task's end on run(),
// which is reached through the task goroutine's own last message. So no batch is
// ever taken twice, and nothing needs to claim one first.

// maxSteeringParts bounds the queue. A prompt arriving with a task in flight is
// accepted only while there is room, so a client that sends without reading
// cannot grow the session's memory without limit; past the bound the prompt is
// refused with the same `state-busy` error a busy session has always returned. The
// bound is on parts, not messages, because that is what the queue stores — an
// attachment-heavy prompt occupies more of it than a sentence.
const maxSteeringParts = 16

// queueSteering appends parts to the steering queue, reporting whether they
// fitted. Called from run() (submitPrompt) — never from a task goroutine.
func (s *Session) queueSteering(parts []chat.ContentPart) bool {
	s.steeringMu.Lock()
	defer s.steeringMu.Unlock()
	if len(s.steering)+len(parts) > maxSteeringParts {
		return false
	}
	s.steering = append(s.steering, parts...)
	return true
}

// takeSteering removes and returns everything currently queued, preserving
// order. Called at a step boundary (the task goroutine) and after a task ends
// (run()); the two cannot overlap — see deliverLeftoverSteering.
func (s *Session) takeSteering() []chat.ContentPart {
	s.steeringMu.Lock()
	defer s.steeringMu.Unlock()
	if len(s.steering) == 0 {
		return nil
	}
	parts := s.steering
	s.steering = nil
	return parts
}

// discardQueuedSteering drops whatever is still in the queue and says so. It is
// the "not spliced" half of the policy above, and the reason a failed or
// canceled task does not leave its steering to run on afterwards. Only the
// queue: a part a step had already spliced was sent and echoed, so it is in the
// conversation, and nothing here can or should take it back.
//
// It is a no-op for a task a cancel already settled (steeringDrained). Those
// words are handled by cancelSteering the moment the cancel is processed; a
// second drain here would sweep up whatever the user typed *after* the cancel,
// while the canceled task was still unwinding — input that never belonged to
// the task being discarded (see TestPostCancelSteeringSurvivesDeferredDiscard).
// Under keepQueuedSteering the no-op is load-bearing for the queue itself: the
// batch a cancel spared is the batch this would otherwise drop.
//
// The notice is what keeps the drop from being the silent kind: these words are
// in neither the transcript nor the session file, so the user has to be told,
// and retyping them is their call to make.
func (s *Session) discardQueuedSteering() {
	s.steeringMu.Lock()
	dropped := false
	if !s.steeringDrained && len(s.steering) > 0 {
		s.steering = nil
		dropped = true
	}
	s.steeringMu.Unlock()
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
	s.steeringMu.Lock()
	defer s.steeringMu.Unlock()
	s.steeringDrained = true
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
// which case processPrompt already drained the queue), or was canceled (drained
// by cancelTask, unless the cancel kept it: :cancel keep-steering, whose whole
// meaning is that this function gets the batch and promotes it). Either way what
// is left here is intent the user stands behind, and it is delivered rather than
// held: this is the case that makes "type the next thing while it is working"
// work.
//
// Ordering: called from run()'s handleTaskDone, after Contents has been
// committed and the idle state broadcast. The task goroutine's last touch of the
// queue is its discard, which happens before it sends taskResultCh — and
// taskResultCh is what gets us here — so no boundary can be racing this.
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
	// spawns the task goroutine that echoes the words, so the report precedes
	// the echo.
	s.writeSteering(protocol.SteeringDelivered, "", "")
	s.submitPrompt(parts)
}
