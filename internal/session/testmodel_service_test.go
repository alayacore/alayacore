package session

// A task test builds a Session by hand, which means it also has to state the one
// thing production states through the model service: which loop the task runs
// on, and the context window that loop's threshold is measured against. This is
// that marriage, in the same shape SwitchModel publishes it, so a test cannot
// leave the two disagreeing.

import "github.com/alayacore/alayacore/internal/chat"

// testModelService returns a service whose published runtime is loop, carrying
// provider (may be nil) and contextLimit (0 disables the threshold, as --auto-summarize's
// 0 does).
func testModelService(loop *chat.Loop, provider chat.Provider, contextLimit int64) *modelService {
	ms := &modelService{provider: provider}
	ms.contextLimit.Store(contextLimit)
	ms.publishRuntime(loop)
	return ms
}

// setTestContextLimit republishes the current window without touching the loop,
// for the tests that raise or lower it after the session is built. It goes
// through the same publish path a real switch uses, so the snapshot a task reads
// cannot disagree with the number the test set.
func setTestContextLimit(s *Session, limit int64) {
	s.modelService.contextLimit.Store(limit)
	var loop *chat.Loop
	if rt := s.modelService.currentRuntime(); rt != nil {
		loop = rt.loop
	}
	s.modelService.publishRuntime(loop)
}
