package elm

// The message set: every type the event loop may deliver. Msg is sealed to these
// (program.go), which is what makes "a message nobody handles" impossible to
// smuggle in — an unmarked type is a compile error at the point someone tries to
// send it, not a silent drop in Update.
//
// This list is the whole set. A component's reported facts are Results
// (result.go), not messages, and are deliberately absent here: a selection, an
// editor request and a confirm outcome never travel through the loop.
//
// Handled by Program.handleMsg and never reaching model.Update:
//
//	QuitMsg, SuspendMsg, ExecMsg, BatchMsg, SequenceMsg, ForceRepaintMsg
//
// Handled by Terminal.Update:
//
//	KeyMsg (KeyPressMsg), PasteMsg, FocusMsg, BlurMsg, ScreenSizeMsg, TickMsg,
//	SubmitTickMsg, ThemePreviewMsg, SessionLoadedMsg, SessionLoadingErrorMsg,
//	EditorStartMsg, EditorFinishedMsg, DisplayErrorMsg, DisplayNoticeMsg

func (QuitMsg) isMsg()                {}
func (InputEndedMsg) isMsg()          {}
func (SignalQuitMsg) isMsg()          {}
func (SuspendMsg) isMsg()             {}
func (execMsg) isMsg()                {}
func (BatchMsg) isMsg()               {}
func (sequenceMsg) isMsg()            {}
func (ForceRepaintMsg) isMsg()        {}
func (KeyPressMsg) isMsg()            {}
func (PasteMsg) isMsg()               {}
func (FocusMsg) isMsg()               {}
func (BlurMsg) isMsg()                {}
func (ScreenSizeMsg) isMsg()          {}
func (TickMsg) isMsg()                {}
func (SubmitTickMsg) isMsg()          {}
func (ThemePreviewMsg) isMsg()        {}
func (SessionLoadedMsg) isMsg()       {}
func (SessionLoadingErrorMsg) isMsg() {}
func (EditorStartMsg) isMsg()         {}
func (EditorFinishedMsg) isMsg()      {}
func (DisplayErrorMsg) isMsg()        {}
func (DisplayNoticeMsg) isMsg()       {}
