package session

// Session persistence: saving, loading, and displaying sessions.
//
// The serialization format (markdown + frame) and low-level I/O are
// owned by persistence.go. This file contains Session-specific wrappers
// that add the session's metadata when saving.

import (
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
)

// ============================================================================
// Load / Save — Session wrappers
// ============================================================================

// saveContentToFile saves the current session's contents with its metadata.
//
// Reads two fields run() owns — ContextTokens and the reasoning level — so it
// must be called from the run() goroutine. The task goroutine must use
// saveContentToFileWithContext instead, passing values it owns or has asked for:
// run() writes both while a task runs, so a task-goroutine read of either is a
// data race.
func (s *Session) saveContentToFile(path string, contents []chat.ContentPart) error {
	level := 0
	if s.modelService != nil {
		level = s.modelService.reasoningLevel
	}
	return s.saveContentToFileWithContext(path, contents, s.ContextTokens, level)
}

// saveContentToFileWithContext is saveContentToFile with the two run()-owned
// values stated by the caller, for callers that do not own them.
//
// contextTokens comes from the caller's own accounting; reasoningLevel is either
// run()'s field or a question asked of it. Either way this function reads
// neither, which is what lets one writer serve every goroutine that saves.
func (s *Session) saveContentToFileWithContext(path string, contents []chat.ContentPart, contextTokens int64, reasoningLevel int) error {
	meta := sessionMeta{
		CreatedAt:      s.CreatedAt,
		UpdatedAt:      time.Now(),
		ActiveModel:    s.activeModelName(),
		MessageVersion: protocol.MessageVersion,
		ReasoningLevel: reasoningLevel,
		ContextTokens:  contextTokens,
	}
	// The error travels unwrapped: this layer knows nothing about it that the
	// caller (a command, or the auto-save) does not say better.
	return saveSessionFile(path, meta, contents)
}
