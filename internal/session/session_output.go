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
// write error the session context is canceled, which stops the agent
// loop and prevents wasted API calls on a dead adapter.
// ============================================================================

// markOutputBroken sets the broken flag and cancels the session context.
// Idempotent — only the first call has any effect.
func (s *Session) markOutputBroken() {
	if s.outputBroken.CompareAndSwap(false, true) {
		s.sessionCancel()
	}
}

// writeFrame writes a frame. On error, marks output as broken.
func (s *Session) writeFrame(tag string, value string) {
	if err := s.wireFrame(tag, value); err != nil {
		s.markOutputBroken()
	}
}

// writeSystemMsg writes a TagSystemMsg frame. On error, marks output as broken.
func (s *Session) writeSystemMsg(msg protocol.SystemMsg) {
	if err := s.wireSystemMsg(msg); err != nil {
		s.markOutputBroken()
	}
}

// wireFrame and wireSystemMsg are the only two places the session puts bytes on
// the wire, and the only two that take outMu. Everything else writes through
// one of the two helpers above or through one of these.
//
// They report the writer's error and decide nothing: an authoritative frame
// whose write failed means the output is gone and the session is canceled, while
// a delta whose write failed ends the step and leaves the session standing (see
// renderBlock). Which of those a caller is depends on what it is writing, so
// the choice stays with the caller.
//
// The output-broken check runs twice, once before the lock and once inside it:
// another goroutine may have broken the output while this one waited, and
// writing to a writer that has already failed is how a dead adapter turns into
// a slow one.
func (s *Session) wireFrame(tag string, value string) error {
	if s.outputBroken.Load() || s.Output == nil {
		return nil
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if s.outputBroken.Load() || s.Output == nil {
		return nil
	}
	return wire.WriteFrame(s.Output, tag, value)
}

func (s *Session) wireSystemMsg(msg protocol.SystemMsg) error {
	if s.outputBroken.Load() || s.Output == nil {
		return nil
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if s.outputBroken.Load() || s.Output == nil {
		return nil
	}
	return protocol.WriteSystemMsg(s.Output, msg)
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
// answers exactly one CI and every CI the agent can read is answered once.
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
