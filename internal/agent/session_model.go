package agent

// Session model management: switching models, creating providers,
// syncing reasoning levels.
//
// These are thin wrappers over modelService. The model service
// owns the modelManager, runtimeManager, provider/agent instances,
// and model resolution logic.

import (
	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
)

// ============================================================================
// Model Switching
// ============================================================================

// SwitchModel switches the session to use a new model.
func (s *Session) SwitchModel(modelConfig *modelConfig) error {
	if err := s.modelService.SwitchModel(modelConfig, s.BaseTools, s.SystemPrompt, s.ExtraSystemPrompt, s.MaxSteps); err != nil {
		return err
	}
	s.sendSystemInfo(systemInfoModel)
	// A task in flight is running on the agent that was just replaced, and it
	// will keep running on it: processPrompt captured its snapshot when the task
	// started, so the agent loop cannot change model under itself. Say so where
	// it happens — the alternative is a user watching an answer arrive from a
	// model they believe they already left.
	if s.activeTask != nil {
		s.writeNoticef("model switched to %q; the task in flight finishes on the previous model, and the next prompt uses this one", modelConfig.Name)
	}
	return nil
}

// warnStateAfterSwitch says what the conversation still carries that the model
// just switched to may not be able to use.
//
// Protocol state is scoped to its issuer, and the tag names a protocol rather
// than an account: an openai-responses reasoning item decrypts only for the
// organization and model family that issued it, and a google-generate-content
// thoughtSignature only for the model family and project that issued it.
// Neither model.conf nor the model selector says whether two entries share an
// issuer, so a switch to another model on the same protocol may leave the
// state the record holds unusable. The switch is the one moment this can be
// said before the next prompt finds out:
//
//   - openai-responses: an incompatible family drops that reasoning, and a
//     different organization answers 400 invalid_encrypted_content
//     (docs/providers.md, "The item is the issuer's").
//   - google-generate-content: an incompatible family or project has the
//     service omit those thoughts and the request still succeeds, and a
//     signature from another backend has been reported as a 400 corrupted
//     thought signature (docs/providers.md, "The signature is the issuer's").
//
// anthropic-messages is deliberately absent: its signature is documented as
// compatible across platforms — a value generated on one works on another —
// and the few account-bound models drop blocks the account cannot use without
// an error. A re-selection of the active entry, or a reload that kept it,
// changes no target and says nothing.
func (s *Session) warnStateAfterSwitch(prev, next *modelConfig) {
	if next == nil || sameModelTarget(prev, next) {
		return
	}
	switch next.ProtocolType {
	case protocol.ProtocolOpenAIResponses:
		s.warnStateFor(protocol.ProtocolOpenAIResponses,
			"the conversation carries reasoning items from an openai-responses model; they replay only to the organization and model family that issued them — an incompatible family drops that reasoning, and a different organization has been reported to answer 400 invalid_encrypted_content (switch back to the model that issued them)")
	case protocol.ProtocolGoogleGenerateContent:
		s.warnStateFor(protocol.ProtocolGoogleGenerateContent,
			"the conversation carries thought signatures from a google-generate-content model; they replay only to the model family and project that issued them — an incompatible family or project has the service omit those thoughts (the request still succeeds), and a signature from another backend has been reported to answer 400 (switch back to the model that issued them)")
	}
}

// warnStateFor writes msg once when the record carries state tagged with proto.
func (s *Session) warnStateFor(proto, msg string) {
	for _, part := range s.Contents {
		if st := part.GetState(); st != nil && st.Protocol == proto {
			s.writeNotice(msg)
			return
		}
	}
}

// sameModelTarget reports whether prev and next name the same target: the entry
// reloaded or re-selected, rather than a move to another model or endpoint. It
// compares what a request is sent to — protocol, base-url, api-key, model-id —
// and not the entry's ID, which a reload re-issues in file order.
func sameModelTarget(prev, next *modelConfig) bool {
	if prev == nil || next == nil {
		return false
	}
	return prev.ProtocolType == next.ProtocolType &&
		prev.BaseURL == next.BaseURL &&
		prev.APIKey == next.APIKey &&
		prev.ModelID == next.ModelID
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

func (s *Session) ensureAgentInitialized() error {
	if err := s.modelService.EnsureInitialized(s.BaseTools, s.SystemPrompt, s.ExtraSystemPrompt, s.MaxSteps); err != nil {
		return err
	}
	// The lazy build publishes its snapshot with the limit it was built from
	// (EnsureInitialized -> SwitchModel -> publishRuntime), so there is nothing
	// to sync here: the task reads that one value.
	return nil
}

// ============================================================================
// Settings
// ============================================================================

// SetReasoningLevel sets the reasoning level.
func (s *Session) SetReasoningLevel(level int) {
	s.modelService.SetReasoningLevel(level)
	s.sendSystemInfo(systemInfoReasoning)
}

// SetVideoConfig sets the default video FPS and resolution.
func (s *Session) SetVideoConfig(fps int, resolution int) {
	s.modelService.SetVideoConfig(fps, resolution)
	s.sendSystemInfo(systemInfoVideoConfig)
}

// ============================================================================
// Accessors (for task goroutine)
// ============================================================================

// Agent returns the current LLM agent. Called from the task goroutine.
func (s *Session) Agent() *llm.Agent {
	if rt := s.modelService.currentRuntime(); rt != nil {
		return rt.agent
	}
	return nil
}

// currentRuntime is the single snapshot a task works from: the agent it runs on
// and the context limit that agent's window sets. Taking it once, at the top of
// a task, is what keeps a switch from landing in the middle of one.
func (s *Session) currentRuntime() *modelRuntime { return s.modelService.currentRuntime() }

// contextLimit is the window the request being built is measured against. The
// published snapshot answers for an initialized session; before the first agent
// exists, the resolved model's number does (that is the value the status bar
// shows from startup).
func (s *Session) contextLimit() int64 {
	if rt := s.currentRuntime(); rt != nil {
		return rt.contextLimit
	}
	return s.modelService.contextLimit.Load()
}
