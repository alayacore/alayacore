package session

// A test that drives a task without run() has to stand in for run(), and run()
// now does more than drain two channels: it owns the steering queue, so a task
// that reaches a step boundary asks it for whatever is waiting.
//
// serveSteering is that stand-in. It answers the ask the same way run() does —
// hand over everything queued — and stops when the test ends.
//
// It exists because the queue has one owner. A session with no owner to ask is
// a session whose task would wait forever, and the alternative — letting the
// task reach into the slice when nobody is listening — is exactly the shared
// state this design removed.

import "testing"

// serveSteering answers steering requests on s.steeringReqCh until the test ends.
// Call it after the session is built and before the task runs.
func serveSteering(t *testing.T, s *Session) {
	t.Helper()
	if s.steeringReqCh == nil {
		s.steeringReqCh = make(chan steeringReq)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			select {
			case req := <-s.steeringReqCh:
				req.reply <- s.takeSteering()
			case <-done:
				return
			}
		}
	}()
}
