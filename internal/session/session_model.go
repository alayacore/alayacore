package session

// Session model management: switching models, accessing runtime state,
// and syncing reasoning levels.
//
// These are thin wrappers over modelService. The model service
// owns the modelManager, runtimeManager, provider/loop instances,
// and model resolution logic.

import (
	"github.com/alayacore/alayacore/internal/chat"
)

// ============================================================================
// Model Switching
// ============================================================================

// SwitchModel switches the session to use a new model.
func (s *Session) SwitchModel(modelConfig *modelConfig) error {
	if err := s.modelService.SwitchModel(modelConfig); err != nil {
		return err
	}
	s.announceModelSwitch(modelConfig)
	return nil
}

// announceModelSwitch broadcasts the model that was just made the active one,
// and tells a running task's user where the switch lands. Split from SwitchModel
// so :model-set can build the provider before it rewrites the active-model state
// and persist — a failed build must leave both untouched — and announce only
// after both have landed.
func (s *Session) announceModelSwitch(modelConfig *modelConfig) {
	s.sendSystemInfo(systemInfoModel)
	// The step in flight keeps the provider it was handed — a switch writes state,
	// it does not reach into a request that is streaming — and the next step asks
	// for the state, so the switch lands there. Say so where it happens: the
	// alternative is a user watching an answer arrive from a model they believe
	// they already left.
	if s.activeTask != nil {
		s.writeNoticef("model switched to %q; the step in flight finishes on the previous model, and the next step uses this one", modelConfig.Name)
	}
}

// InitError returns a non-nil error if session construction encountered a
// fatal problem (e.g. --model specified a non-existent model).
func (s *Session) InitError() error {
	return s.modelService.initError
}

func (s *Session) activeModelName() string {
	if s.modelService == nil {
		return ""
	}
	// The model in force names itself, and a session that has not switched yet
	// falls back to the manager — a read that is run()'s, like this whole function.
	// A task reaches the name by asking instead (see askRuntime).
	if rt := s.modelService.runtime; rt.modelName != "" {
		return rt.modelName
	}
	return s.modelService.ActiveModelName()
}

// GetRuntimeLoadErrors returns parse errors collected while loading
// runtime.conf (typos, unknown keys, etc.).
func (s *Session) GetRuntimeLoadErrors() []string {
	if s.modelService == nil || s.modelService.runtimeMgr == nil {
		return nil
	}
	return s.modelService.runtimeMgr.getLoadErrors()
}

func (s *Session) ensureLoopInitialized() error {
	return s.modelService.EnsureInitialized(s.BaseTools, s.SystemPrompt, s.ExtraSystemPrompt, s.MaxSteps)
}

// ============================================================================
// Settings
// ============================================================================

// SetReasoningLevel sets the reasoning level.
func (s *Session) SetReasoningLevel(level int) {
	s.modelService.reasoningLevel = level
	s.sendSystemInfo(systemInfoReasoning)
}

// ============================================================================
// Accessors (run()'s goroutine)
// ============================================================================

// Loop returns the session's loop, or nil before the first one is built.
func (s *Session) Loop() *chat.Loop { return s.modelService.runtime.loop }

// contextLimit is the window the request being built is measured against: the
// published model's, or the resolved model's own number before one is published.
func (s *Session) contextLimit() int64 {
	if rt := s.modelService.runtime; rt.model.Provider != nil {
		return rt.contextLimit
	}
	return s.modelService.ActiveModelContextLimit()
}
