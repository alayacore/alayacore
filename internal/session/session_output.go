package session

// Session output helpers: writing frames to the adapter output,
// tracking token usage, and broadcasting system info.
//
// Broadcasting overview:
//
//   Guaranteed broadcasts (critical state transitions):
//     beginTask()                    → sendSystemInfo(systemInfoTask)  — task accepted (in-progress, before the goroutine starts)
//     handleTaskEvent(stepStartEvent)  → sendSystemInfo(systemInfoTask)  — step counter
//     handleTaskEvent(stepFinishEvent) → Contents append (NewParts) + sendSystemInfo(systemInfoTask) — token count update
//     handleTaskEvent(promptPartsEvent)      → Contents append (user/Continue parts)
//     handleTaskEvent(contentsReplacedEvent) → Contents wholesale replacement (auto-summarize)
//     handleTaskEvent(setContextTokensEvent) → sendSystemInfo(systemInfoTask) — summary correction
//     handleTaskDone()                 → Contents final replacement + auto-save + sendSystemInfo(systemInfoTask) — task completion
//     handleModelSet/ModelLoad         → sendSystemInfo(systemInfoModel) — model switch
//     SetReasoningLevel()              → sendSystemInfo(systemInfoReasoning)
//     handleThemeSet()                 → sendSystemInfo(systemInfoTheme)
//
// All state reads in sendSystemInfo are from fields owned by run()
// or from atomic fields — no mutex needed.

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/theme"
	"github.com/alayacore/alayacore/internal/version"
	"github.com/alayacore/alayacore/internal/wire"
)

// systemInfoKind selects which state to broadcast to the adapter.
// Used instead of string literals to avoid silent typos.
type systemInfoKind int

const (
	systemInfoAll       systemInfoKind = iota // all state
	systemInfoTask                            // task progress (step, in-progress)
	systemInfoModel                           // active model
	systemInfoTheme                           // active theme
	systemInfoReasoning                       // reasoning level
)

// ============================================================================
// frame Write Helpers
//
// All writes check for a previously broken output stream.  On the first
// write error the session context is canceled, which stops the loop
// loop and prevents wasted API calls on a dead adapter.
// ============================================================================

// abandonOutput ends the session, because the session does not survive its
// output.
//
// A frame that could not be delivered means the reader is not there. Everything
// written after it goes to nobody, and the tokens that produced it are already
// spent — so the first failure ends the session instead of being reported. There
// is nowhere to report it to, and what has to stop is the work: canceling
// returns run() and takes every task context derived from sessionCtx with it.
//
// Calling it more than once is fine; that is what context.CancelFunc is for.
func (s *Session) abandonOutput() { s.sessionCancel() }

// writeFrame writes a frame. On error, the session ends.
func (s *Session) writeFrame(tag string, value string) {
	if err := s.wireFrame(tag, value); err != nil {
		s.abandonOutput()
	}
}

// writeSystemMsg writes a TagSystemMsg frame. On error, the session ends.
func (s *Session) writeSystemMsg(msg protocol.SystemMsg) {
	if err := s.wireSystemMsg(msg); err != nil {
		s.abandonOutput()
	}
}

// wireFrame and wireSystemMsg are the only two places the session puts a frame
// on the wire, and the only two that touch the output queue. Everything else
// writes through one of the two helpers above or through one of these.
//
// Neither writes. Both hand the frame to writeLoop, the goroutine that owns
// Output, which is what replaced the mutex that used to serialize them: one
// writer means there is nothing to serialize against. A frame is two strings, so
// handing one over cannot let the sender change what is written — see outFrame.
//
// They report whether the frame was handed over, and decide nothing beyond it.
// A write that fails is found by the writer, not here: the writer stops writing
// and cancels the session, which is the same outcome the caller used to reach by
// returning the error. What a caller loses is knowing *which* frame failed, and
// the one place that acted on that (renderBlock ending the step on a delta
// failure) now ends it through the cancellation instead — see writeLoop.
//
// There is no check here for whether the output has already failed. Whether a
// write will fail is the writer's knowledge alone, and a sender that guessed at
// it would need to be told — which is how the last version of this grew an atomic
// on the Session. Frames queued after the writer gives up are dropped by it, so
// the trip costs a channel hand-off rather than a failed syscall.
func (s *Session) wireFrame(tag string, value string) error {
	if s.Output == nil {
		return nil
	}
	return s.enqueue(outFrame{tag: tag, value: value})
}

func (s *Session) wireSystemMsg(msg protocol.SystemMsg) error {
	if s.Output == nil {
		return nil
	}
	tag, value, err := protocol.EncodeSystemMsg(msg)
	if err != nil {
		return err
	}
	return s.enqueue(outFrame{tag: tag, value: value})
}

// enqueue hands one frame to the writer.
//
// The nil queue is the session before it has started: whoever is constructing it
// writes the restored contents and the startup broadcast, and there is no second
// goroutine to collide with — Start() hands the constructing goroutine to the
// runtime before run() creates the queue, so the two paths never overlap. It is
// also the path a test that never started a session takes, which is most of them.
//
// Otherwise the frame goes to writeLoop. The send gives up when the writer is
// gone rather than blocking forever: shutdownCh is closed as run()'s last act,
// after the terminal frame is queued, so anything still trying to speak after
// that has nothing to say to.
func (s *Session) enqueue(f outFrame) error {
	if s.outFrameCh == nil {
		return wire.WriteFrame(s.Output, f.tag, f.value)
	}
	select {
	case s.outFrameCh <- f:
		return nil
	case <-s.shutdownCh:
		return errOutputClosed
	}
}

// errOutputClosed reports that the writer is gone, so the frame did not go out.
var errOutputClosed = errors.New("session output is closed")

// writeLoop is the goroutine that owns Output, and the only one that writes to
// it once the session has started.
//
// It owns nothing else and decides nothing: it takes a frame and writes it. When
// the write fails it stops writing and cancels the session — the same reaction
// the callers used to take on the error they were handed, reached from the one
// place that now knows a write failed.
//
// It is the mirror of inputPump, and the symmetry is the point: reading has its
// own goroutine because it blocks on the stream, and writing has one because it
// blocks on the terminal. Both are pure stages — neither owns session state, and
// neither makes a decision — which is what lets run() stay the only owner of
// everything else.
//
// `dead` is the one piece of state here, and it is a local for exactly that
// reason: this goroutine is the only one that writes, so it is the only one with
// any business knowing whether writing still means anything. Once a frame failed,
// every frame after it is going to a reader that is not there, and draining the
// queue is still right — a sender blocked on a full queue would otherwise wait
// for a writer that has stopped reading.
func (s *Session) writeLoop() {
	dead := false

	write := func(f outFrame) {
		if dead {
			return
		}
		if err := wire.WriteFrame(s.Output, f.tag, f.value); err != nil {
			dead = true
			s.abandonOutput()
		}
	}

	for {
		select {
		case f := <-s.outFrameCh:
			write(f)
		case <-s.shutdownCh:
			// Drain what is already queued before stopping, so the frames run()
			// decided to send — the terminal state among them — still reach the
			// wire. Stopping on the signal alone would drop the last thing the
			// session said.
			for {
				select {
				case f := <-s.outFrameCh:
					write(f)
				default:
					return
				}
			}
		}
	}
}

func (s *Session) writeError(msg string) {
	s.writeSystemMsg(protocol.ErrorMsg{Text: msg})
}

func (s *Session) writeErrorf(format string, args ...any) {
	s.writeError(fmt.Sprintf(format, args...))
}

// writeTaskError reports a failed task to the adapter. An auto-summarization
// failure is a presentation case: its error value is the lowercase, unprefixed
// autoSummarizationError, and the adapter is shown the same
// "Auto-summarization failed: ..." sentence the task-start paths write.
func (s *Session) writeTaskError(err error) {
	var autoErr *autoSummarizationError
	if errors.As(err, &autoErr) {
		s.writeError(autoSummarizationFailed(autoErr.err))
		return
	}
	s.writeError(err.Error())
}

func (s *Session) writeNotice(msg string) {
	s.writeSystemMsg(protocol.NoticeMsg{Text: msg})
}

func (s *Session) writeNoticef(format string, args ...any) {
	s.writeNotice(fmt.Sprintf(format, args...))
}

// writeSteering reports one steering lifecycle event as an SM "steering"
// frame. phase is one of protocol.Steering*; reason and text are optional
// (see protocol.SteeringMsg).
func (s *Session) writeSteering(phase, reason, text string) {
	s.writeSystemMsg(protocol.SteeringMsg{Phase: phase, Reason: reason, Text: text})
}

// writeCmdResult writes a CO (Command Output) frame for one command request.
//
// commandID is that request's id and is never empty: the input plane refuses a
// CI it cannot read or cannot correlate (see handleInputFrame), so every CO
// answers exactly one CI and every CI the loop can read is answered once.
//
// On success, result is serialized into Result (nil → JSON null).
// On error, Result carries a uniform CmdError object; cmdErr codes are
// preserved, and a plain error defaults to internal-unclassified — a bug, since every
// refusal in this tree names its cause (see protocol.ErrCodeInternalUnclassified).
func (s *Session) writeCmdResult(commandID string, result any, err error) {
	msg := protocol.CmdResultMsg{CommandID: commandID}

	switch {
	case err != nil:
		msg.IsError = true
		code := protocol.ErrCodeInternalUnclassified
		var ce *cmdErr
		if errors.As(err, &ce) {
			code = ce.Code
		}
		data, marshalErr := json.Marshal(protocol.CmdError{Code: code, Text: err.Error()})
		if marshalErr != nil {
			data = json.RawMessage(`{"code":"internal-unclassified","text":"failed to serialize command error"}`)
		}
		msg.Result = data
	case result != nil:
		data, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			// A serialization failure is itself a command error.
			msg.IsError = true
			msg.Result = json.RawMessage(`{"code":"internal-unclassified","text":"failed to serialize command result"}`)
		} else {
			msg.Result = data
		}
	default:
		msg.Result = json.RawMessage("null")
	}

	data, marshalErr := json.Marshal(msg)
	if marshalErr != nil {
		// Last resort: drop the frame entirely (writeFrame would corrupt).
		return
	}
	s.writeFrame(wire.TagCommandOut, string(data))
}

// ============================================================================
// System Info Broadcasting
// ============================================================================

// sendSystemInfo sends one or more TagSystemMsg frames to the adapter.
// Must only be called from the run() goroutine.
func (s *Session) sendSystemInfo(kind systemInfoKind) {
	switch kind {
	case systemInfoAll:
		s.sendMessageVersionMsg()
		s.sendTaskMsg()
		s.sendModelListMsg()
		s.sendModelMsg()
		if !s.NoTheme {
			s.sendThemeListMsg()
			s.sendThemeMsg()
		}
		s.sendReasoningMsg()
	case systemInfoTask:
		s.sendTaskMsg()
	case systemInfoModel:
		s.sendModelMsg()
	case systemInfoTheme:
		if !s.NoTheme {
			s.sendThemeMsg()
		}
	case systemInfoReasoning:
		s.sendReasoningMsg()
	}
}

func (s *Session) sendMessageVersionMsg() {
	s.writeSystemMsg(protocol.MessageVersionMsg{
		MessageVersion: protocol.MessageVersion,
		CoreVersion:    version.Version,
	})
}

func (s *Session) sendTaskMsg() {
	// command ID: prefer the running task's; fall back to the just-finished
	// task's (activeTask is nil during the completion broadcast).
	commandID := s.taskCommandID
	if s.activeTask != nil {
		commandID = s.activeTask.commandID
	}
	s.writeSystemMsg(protocol.TaskMsg{
		InProgress:    s.activeTask != nil,
		CurrentStep:   s.activeTaskStep(),
		MaxSteps:      s.MaxSteps,
		ContextTokens: s.ContextTokens,
		CommandID:     commandID,
		StepTPS:       s.lastStepTPS,
		TTFTMS:        s.lastTTFTMS,
	})
}

func (s *Session) sendModelMsg() {
	ms := s.modelService
	s.writeSystemMsg(protocol.ModelMsg{
		ActiveModelID:   ms.ActiveModelID(),
		ActiveModelName: ms.ActiveModelName(),
		ContextLimit:    ms.contextLimit.Load(),
	})
}

// sendModelListMsg sends the full model list.
func (s *Session) sendModelListMsg() {
	ms := s.modelService
	if !ms.HasModels() {
		return
	}
	s.writeSystemMsg(protocol.ModelListMsg{
		Models: toModelInfos(ms.GetModels()),
	})
}

func (s *Session) sendThemeMsg() {
	rm := s.modelService.runtimeMgr
	if rm == nil {
		return
	}
	name := rm.getActiveTheme()
	s.writeSystemMsg(protocol.ThemeMsg{Name: name})
}

// loadThemeFromFile loads a theme from a file path and returns it as the wire's
// entry: the name and the palette as JSON, which is how the palette travels
// without protocol importing internal/theme (protocol.ThemeEntry says why).
// Returns parse errors from theme loading (unknown fields, type mismatches), or
// an error when the file cannot be read at all — the caller reports it, so a
// theme the user wrote is never silently absent from the list.
func loadThemeFromFile(path string) (protocol.ThemeEntry, []string, error) {
	name := strings.TrimSuffix(filepath.Base(path), ".conf")
	t, errs, err := theme.LoadTheme(path)
	if err != nil {
		return protocol.ThemeEntry{}, nil, err
	}
	palette, err := json.Marshal(t)
	if err != nil {
		return protocol.ThemeEntry{}, nil, err
	}
	return protocol.ThemeEntry{Name: name, Theme: palette}, errs, nil
}

// sendThemeListMsg sends the full list of available themes with content.
// Called once on startup so the TUI can cache theme data; skipped entirely
// for non-TUI modes (NoTheme). Parse errors from theme files are sent as
// frame error messages so the TUI sees them.
func (s *Session) sendThemeListMsg() {
	if s.ThemesFolder == "" {
		return
	}
	confs, err := filepath.Glob(filepath.Join(s.ThemesFolder, "*.conf"))
	if err != nil {
		// Glob only fails on a pattern it cannot parse, and this pattern
		// carries the user's own folder: a path with an unmatched bracket
		// (legal on Unix) would otherwise leave the list empty and unsent,
		// which is the same silence as a folder that holds no themes.
		s.writeError(fmt.Sprintf("themes folder %s: %v", s.ThemesFolder, err))
		return
	}
	infos := make([]protocol.ThemeEntry, 0, len(confs))
	for _, path := range confs {
		info, errs, err := loadThemeFromFile(path)
		// Parse errors are shown even when the theme loaded: a value the reader
		// could not represent means the UI is styling less than the file asked
		// for. A read failure is shown too — the theme is missing from the list
		// the selector offers, and silence would look like the file is not there.
		for _, e := range errs {
			s.writeError(e)
		}
		if err != nil {
			s.writeError(fmt.Sprintf("%s: %v", filepath.Base(path), err))
			continue
		}
		infos = append(infos, info)
	}
	if len(infos) > 0 {
		s.writeSystemMsg(protocol.ThemeListMsg{Themes: infos})
	}
}

func (s *Session) sendReasoningMsg() {
	s.writeSystemMsg(protocol.ReasoningLevelMsg{Level: s.modelService.ReasoningLevel()})
}
