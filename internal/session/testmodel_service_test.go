package session

// A task test builds a Session by hand, which means it also has to state the two
// things production states through the model service: which loop the task runs
// on, and the context window its threshold is measured against.

import "github.com/alayacore/alayacore/internal/chat"

// testModelService returns a service whose published runtime is loop, carrying
// provider (may be nil) and contextLimit (0 disables the threshold, as --auto-summarize's
// 0 does).
func testModelService(loop *chat.Loop, provider chat.Provider, contextLimit int64) *modelService {
	return &modelService{runtime: modelRuntime{
		loop:         loop,
		model:        chat.Model{Provider: provider},
		contextLimit: contextLimit,
	}}
}

// setTestContextLimit sets the window a task's threshold is measured against, for
// the tests that raise or lower it after the session is built.
func setTestContextLimit(s *Session, limit int64) {
	s.modelService.runtime.contextLimit = limit
}
