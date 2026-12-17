package elm

// Message markers for the test-only message types. Msg is sealed (messages.go),
// so a test model's own message has to declare itself one, exactly as a
// production message type does.

func (backlogMsg) isMsg()   {}
func (cmdTrigger) isMsg()   {}
func (cmdResultMsg) isMsg() {}
func (batchResult) isMsg()  {}
func (seqResult) isMsg()    {}
func (seqTrigger) isMsg()   {}
func (tickTrigger) isMsg()  {}
func (tickDone) isMsg()     {}
func (execTrigger) isMsg()  {}
func (execResult) isMsg()   {}

// panicMsg drives TestProgramPanicRecovery: a message whose handling panics.
type panicMsg struct{}

func (panicMsg) isMsg() {}
