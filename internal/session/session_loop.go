package session

// Session event loop: main select loop.
//
// The run() goroutine owns all mutable state. It processes events from
// the input pump, the task goroutine, and system info requests.
//
// There is no task queue: one task runs at a time, and a prompt that arrives
// while one is in flight is neither parked as a second task nor refused — it is
// spliced into the running task at that task's next step boundary (steering;
// see session_steering.go), and refused with BUSY only when the steering queue
// is full. The one prompt that *is* held is one that arrives before the session
// is ready (MCP init still running) — it waits in a single slot, because a
// client cannot see that stage and one at EOF has no way to send the prompt
// again (see submitPrompt).
//
// What lives where:
//   - session_task.go:        prompt processing, the loop, auto-summarization
//   - session_loop.go:        event loop
//   - session_io.go:          input pump, command dispatch

import (
	"github.com/alayacore/alayacore/internal/mcp"
	"github.com/alayacore/alayacore/internal/protocol"
)

// ============================================================================
// Main Event Loop
// ============================================================================

// run is the main event loop. It processes:
//   - Input messages from the user (via inputPump → inputMsgCh)
//   - Task state changes (via task goroutine → taskEventCh)
//   - Task completion signals (via taskResultCh)
//   - MCP initialization events (via mcpService.Events())
func (s *Session) run() {
	// The writer's queue and its exit signal. Declared before the deferred
	// teardown because that teardown waits on the signal.
	s.frameCh = make(chan outFrame, frameQueueDepth)
	s.shutdownCh = make(chan struct{})
	writerDone := make(chan struct{})

	// The session's last act, in this order: stop the housekeeping (task
	// goroutines see sessionCtx done), publish the terminal state — which is
	// enqueued after every other frame, since the writer sends them in order —
	// retire the writer, and only then wake the in-process waiters of Done().
	//
	// Waiting for the writer before closing runDoneCh is what keeps Done()
	// meaning what it always meant: when it fires, every frame the session
	// decided to send has gone out, the terminal state among them. Closing the
	// queue and returning would leave the last frames sitting in the buffer for
	// whoever was waiting on Done().
	defer func() {
		s.sessionCancel()
		s.setState(StateClosed)
		close(s.shutdownCh)
		<-writerDone
		close(s.runDoneCh)
	}()

	// Start MCP initialization — the goroutine sends events that
	// we read from mcpService.Events() in the main select below.
	s.mcpService.Start(s.sessionCtx)

	s.inputMsgCh = make(chan inputMsg, 100)
	go s.inputPump()

	// The steering queue's request channel. Created here rather than only in the
	// constructor because a session built by hand and started still needs it: the
	// queue is run()'s, so the thing that asks for it is created by the thing that
	// holds it.
	s.askCh = make(chan ask)

	// The writer starts here rather than in the constructor because everything
	// written before this point belongs to the constructing goroutine alone —
	// see enqueue for the two paths and why they cannot overlap.
	go func() {
		defer close(writerDone)
		s.writeLoop()
	}()

	// The startup broadcast, then the restored history — in that order, which is
	// the order the constructor used to write them in. Both belong to run() rather
	// than to buildSession: a session that has not started has nothing to say, and
	// a start can still be refused after the session exists (app checks that
	// there is a model to run).
	s.sendSystemInfo(systemInfoAll)
	if err := s.replayContentsToAdapter(); err != nil {
		// Reported rather than stored: InitError is read before Start(), so a
		// failure found here has no earlier reader. It is not reachable from a
		// file this build loaded — the loader only produces part types
		// contentPartJSON knows — so this is a guard, not a path.
		s.writeError(err.Error())
	}

	// Capture the MCP events channel once. When the channel is closed
	// (init complete), we set mcpEvents to nil to disable the select case.
	mcpEvents := s.mcpService.Events()

	// Initial lifecycle state: with MCP configured, the session stays
	// Initializing until the init events settle; without MCP, it is
	// Ready from the start (mcpService.IsReady() is true by construction)
	// and setState broadcasts the session-ready frame here.
	if s.mcpService.IsReady() {
		s.setState(StateReady)
	} else {
		s.setState(StateInitializing)
	}

	// Capture the input channel in a local: the loop stops selecting on it once
	// the stream ends, while s.inputMsgCh itself must stay valid — inputPump
	// sends on that field.
	ch := s.inputMsgCh

	// Post-initialization MCP reports. Nil when MCP is not configured, and a
	// nil channel never fires.
	mcpNotices := s.mcpService.Notices()

	for {
		if s.shouldExit() {
			return
		}

		select {
		case msg, ok := <-ch:
			if !ok {
				// The adapter's stream ended (EOF): no more input, but the
				// input is not what is in flight — a running task or a
				// deferred prompt still is. Clear the case so it cannot spin
				// on a channel that is permanently ready, and let the loop
				// finish what was already accepted.
				s.inputEnded = true
				ch = nil
				continue
			}
			s.handleInputMsg(msg)

		case done := <-s.cancelReqCh:
			_, err := s.cancelTask(dropQueuedSteering)
			done <- err == nil

		case ev := <-s.taskEventCh:
			s.handleTaskEvent(ev)

		case result := <-s.taskResultCh:
			s.handleTaskDone(result)

		case a := <-s.askCh:
			s.answerAsk(a)

		case evt, ok := <-mcpEvents:
			if !ok {
				// A closed channel stays ready forever, so the case has to go.
				mcpEvents = nil
				s.mcpEventsClosed()
				break
			}
			s.handleMCPEvent(&evt)

		case n := <-mcpNotices:
			s.handleMCPNotice(n)

		case <-s.sessionCtx.Done():
			return
		}
	}
}

// mcpEventsClosed handles the end of the MCP initialization event stream. The
// caller disables the case: a closed channel stays ready forever.
//
// A stream that ends without a terminal event is a bug or a crash, not a
// cancellation — saying "canceled" there would blame the user for it. Either
// way the init has settled, so the lifecycle advances.
func (s *Session) mcpEventsClosed() {
	if !s.mcpService.IsReady() {
		s.mcpService.MarkAborted()
		s.writeError("MCP initialization aborted unexpectedly.")
		s.writeSystemMsg(protocol.MCPMsg{Status: protocol.MCPStatusDone})
	}
	s.syncState()
}

// shouldExit reports whether run() can return: the session's context is done
// (its output broke, or the process is going away), or its input has ended or a
// quit was accepted *and* nothing is in flight.
//
// "Nothing in flight" is the point. A task that is still running is work the
// user asked for, and so is a prompt accepted before the session was ready: the
// session holds them rather than dropping them, which is only possible because
// the input end is a fact about the input, not a teardown of the conversation.
func (s *Session) shouldExit() bool {
	if s.sessionCtx.Err() != nil {
		return true
	}
	return (s.quitting || s.inputEnded) && s.activeTask == nil && s.pending == nil
}

// handleMCPEvent processes a single MCP initialization event.
// Called from the main loop when an event arrives on mcpService.Events().
func (s *Session) handleMCPEvent(evt *mcp.InitEvent) {
	action := s.mcpService.HandleEvent(evt)
	if action == nil {
		return
	}

	if action.SystemMsg != nil {
		s.writeSystemMsg(*action.SystemMsg)
	}

	// Display InitFailed errors in the chat window.
	if evt.Type == mcp.InitFailed && evt.Error != "" {
		s.writeErrorf("MCP: %v", evt.Error)
	}

	if action.ApplyResult {
		// The only write to either. Tools and system prompt are the provider's
		// cached prefix, and MCP content is frozen into them here for the life
		// of the session: rewriting that prefix would invalidate the cache for
		// the whole conversation behind it. That is why this block is guarded by
		// mcpService.ready (one InitDone, applied once) and why a server that
		// changes afterwards is reported as an error answered with a restart —
		// see handleMCPNotice.
		if action.Tools != nil {
			s.BaseTools = append(s.BaseTools, action.Tools...)
		}
		if action.SysFragment != "" {
			s.SystemPrompt += action.SysFragment
		}
		// Recreate loop if it was already initialized.
		if s.Loop() != nil {
			s.modelService.Reset()
		}
		serverCount := 0
		if action.Manager != nil {
			serverCount = action.Manager.ActiveServerCount()
		}
		s.writeNoticef("MCP servers initialized: %d servers, %d tools loaded",
			serverCount, len(action.Tools))
		s.reportMCPToolCost(action.ServerCosts)
	}

	if action.Aborted {
		s.writeError("MCP initialization canceled.")
	}

	// MCP init may have settled (InitDone/canceled) — advance the
	// lifecycle state. Idempotent; safe after every event.
	s.syncState()
}

// handleTaskDone processes a task completion signal from the task goroutine.
func (s *Session) handleTaskDone(result taskResult) {
	s.flushPendingEvents()

	// A task that did not land takes the steering it was holding with it, and then
	// the user is told why.
	//
	// Both here, and in this order, because the order is the guarantee. The rule is
	// that what the user types *after seeing the failure* is theirs and is not
	// swept up — so the queue has to be settled before the error reaches them, not
	// after. Reporting the failure from the task goroutine would put the user's
	// eyes on it first and leave a window where a keystroke lands in a queue that
	// has not been settled yet.
	//
	// It also precedes the completion broadcast below, so the notice saying the
	// words were dropped arrives ahead of the frame saying the task is over.
	if result.err != nil {
		s.discardQueuedSteering()
		s.writeTaskError(result.err)
	}
	if s.activeTask != nil {
		// Preserve the command ID for the final task message — activeTask is
		// cleared below, before the completion broadcast.
		s.taskCommandID = s.activeTask.commandID
		// Let the task's context go. A task that ended on its own never had its
		// cancel func called, and a child context stays registered with its
		// parent until it is: one node per finished task, kept for the life of
		// the session. The goroutine it belonged to has already returned (that
		// is why this runs), so this cancels nothing that is still running — it
		// unregisters the node.
		if s.activeTask.cancel != nil {
			s.activeTask.cancel(nil)
		}
	}
	s.activeTask = nil

	// The task is over: no confirmation prompt can be answered anymore.
	// Drop any channels left behind by canceled tasks (the user never
	// responded, so resolveToolConfirm never removed them).
	s.cleanupConfirmChannels()

	if len(result.contents) > 0 {
		s.Contents = result.contents
	}

	if s.SessionFile != "" {
		if err := s.saveContentToFile(s.SessionFile, s.Contents); err != nil {
			s.writeErrorf("Auto-save failed: %v", err)
		}
	}

	s.sendSystemInfo(systemInfoTask)

	// Anything the user steered that is still queued when the task ends — the
	// task ended without another step boundary, or the words arrived after the
	// last one — becomes the next prompt. Dropping it here would lose input the
	// user watched leave the input box. (What a task that failed or was
	// canceled had queued was already drained: processPrompt's deferred
	// discard, or cancelTask. And a batch a step had already spliced is in the
	// conversation already, so neither reaches here.)
	s.deliverLeftoverSteering()
}

// flushPendingEvents drains remaining taskEventCh events from the
// just-finished task before the next one starts.
func (s *Session) flushPendingEvents() {
	for {
		select {
		case ev := <-s.taskEventCh:
			s.handleTaskEvent(ev)
		default:
			return
		}
	}
}

// handleTaskEvent processes a state change event from the task goroutine.
func (s *Session) handleTaskEvent(ev taskEvent) {
	switch e := ev.(type) {
	case stepStartEvent:
		if s.activeTask != nil {
			s.activeTask.step = e.Step
		}
		// Speed needs no reset here: beginTask cleared it when this task was
		// accepted, so the step-1 broadcast cannot carry the previous task's
		// values.
		s.sendSystemInfo(systemInfoTask)

	case stepStatsEvent:
		// Speed metrics for the just-finished step; the values are read by the
		// stepFinishEvent broadcast that follows (FIFO).
		//
		// TokensPerSec is the simple end-to-end throughput of the step
		// (output tokens / round-trip duration). Steps with no output
		// tokens carry 0, which clears the displayed speed — nothing
		// to measure.
		s.lastStepTPS = e.TokensPerSec
		s.lastTTFTMS = e.TimeToFirstToken.Milliseconds()

	case stepFinishEvent:
		if len(e.NewParts) > 0 {
			s.Contents = append(s.Contents, e.NewParts...)
		}
		newContext := e.InputTokens + e.OutputTokens + e.CacheReadTokens + e.CacheCreationTokens
		if newContext > 0 {
			s.ContextTokens = newContext
		}
		s.sendSystemInfo(systemInfoTask)

	case promptPartsEvent:
		s.Contents = append(s.Contents, e.Parts...)

	case contentsReplacedEvent:
		s.Contents = e.Contents

	case setContextTokensEvent:
		if e.Tokens > 0 {
			s.ContextTokens = e.Tokens
		}
		s.sendSystemInfo(systemInfoTask)
	}
}

// answerAsk answers one request from another goroutine.
//
// Answering here rather than letting the asker reach in is the whole of what
// replaced the two mutexes: run() owns the queue and the registry, and everyone
// else asks. Which ask it is decides what gets answered, and that decision lives
// here so the loop stays a list of sources rather than a list of behaviors.
func (s *Session) answerAsk(a ask) {
	if a.steering != nil {
		a.steering.reply <- s.takeSteering()
		return
	}
	s.handleConfirmReq(*a.confirm)
}
