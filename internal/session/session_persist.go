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
// Reads ContextTokens, so it must be called from the run() goroutine, which
// owns that field. The task goroutine must use saveContentToFileWithContext
// instead, passing a count it owns — run() writes ContextTokens while the task
// runs, so a task-goroutine read of it is a data race.
func (s *Session) saveContentToFile(path string, contents []chat.ContentPart) error {
	return s.saveContentToFileWithContext(path, contents, s.ContextTokens)
}

// saveContentToFileWithContext is saveContentToFile with an explicit context
// size, for callers that do not own — or must not read — s.ContextTokens.
func (s *Session) saveContentToFileWithContext(path string, contents []chat.ContentPart, contextTokens int64) error {
	reasoningLevel := 0
	if s.modelService != nil {
		// Atomic: this runs on the task goroutine when a mid-task summarize backs
		// up, while run() may be applying a :reasoning-level-set the user sent.
		reasoningLevel = s.modelService.ReasoningLevel()
	}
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
