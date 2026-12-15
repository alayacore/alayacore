package agent

// Type definitions for the session package.
// Kept separate for readability — no logic, just data structures.

import (
	"fmt"
	"io"
	"time"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/mcp"
	"github.com/alayacore/alayacore/internal/protocol"
)

// ============================================================================
// SessionState — startup lifecycle
// ============================================================================

// SessionState represents the startup lifecycle phase of a Session.
//
// Initialization consists of exactly one synchronous phase (session file
// load + replay, guaranteed complete by construction) and one asynchronous
// phase (MCP init, when MCP servers are configured). State transitions are
// owned by the run() goroutine: constructors store SessionStarting,
// run() sets the initial phase, setState()/syncState() (session.go) advance
// it once MCP init settles, and run()'s exit stores SessionClosed.
//
// IMPORTANT: agent/provider creation is deliberately lazy (happens on the
// first task, and MCP init completion resets an already-created agent so it
// is rebuilt with MCP tools). It is therefore NOT part of SessionState —
// SessionReady does not imply an agent exists.
type SessionState int32

const (
	// SessionStarting: the Session has been constructed; session file load
	// and replay (if any) are complete. Fatal load errors abort startup
	// before Start(), so this phase implies a usable, replayed session.
	SessionStarting SessionState = iota

	// SessionInitializing: Start() has been called and MCP initialization
	// is in progress (only reached when MCP servers are configured).
	SessionInitializing

	// SessionReady: MCP initialization has settled (done, canceled, or
	// aborted) — or was never configured. Prompts are accepted.
	SessionReady

	// SessionClosed: the session has ended. This is a terminal phase, never
	// a startup one: run() broadcasts it once on its way out, after every
	// other frame, and nothing else is written afterwards. State() never
	// leaves it, so beginTask's "must be ready" check keeps refusing new
	// work.
	SessionClosed
)

// String returns a stable, human-readable name for the state. The two phases
// before ready never ride the wire — setState broadcasts only SessionReady and
// SessionClosed — so their names are this package's, while those two come from
// protocol (the field's vocabulary where a frame can carry it).
func (s SessionState) String() string {
	switch s {
	case SessionStarting:
		return "starting"
	case SessionInitializing:
		return "initializing"
	case SessionReady:
		return protocol.SessionStateReady
	case SessionClosed:
		return protocol.SessionStateClosed
	default:
		return fmt.Sprintf("SessionState(%d)", int(s))
	}
}

// ============================================================================
// TagSystemMsg (SM) payload types
//
// Every payload an adapter decodes lives in internal/protocol, beside the
// MsgType* constants that name them: they cross the adapter/agent boundary, and
// a shape spelled on both sides is how a field rename became a silently dropped
// frame (see protocol/sm.go). That includes the two theme payloads, whose
// palette travels as raw JSON precisely so protocol need not import
// internal/theme (protocol/sm.go says why).
// ============================================================================

// sessionMeta is the frontmatter metadata.
//
// MessageVersion is the adapter protocol version this file was written by
// (protocol.MessageVersion says what the number means); parseSessionMeta accepts
// nothing but that one number.
//
// A video's fps/res is not session metadata: it travels on the content item that
// carries the video (protocol.ContentItem), stamped when the video entered the
// record.
type sessionMeta struct {
	CreatedAt      time.Time `config:"created-at"`
	UpdatedAt      time.Time `config:"updated-at"`
	ActiveModel    string    `config:"active-model,omitempty"`
	MessageVersion int       `config:"message-version,omitempty"`
	ReasoningLevel int       `config:"reasoning-level"`
	ContextTokens  int64     `config:"context-tokens,omitempty"`
}

// taskResultCh carries the final content list from the task goroutine to run().

// sessionData is the persisted form of a Session.
type sessionData struct {
	sessionMeta
	Contents []llm.ContentPart // source of truth on reload
}

// SessionConfig bundles all configuration for creating or restoring a session,
// so a constructor takes one value instead of a dozen positional parameters.
type SessionConfig struct {
	// IO — required, provided by the adapter.
	Input  io.Reader
	Output io.Writer

	// Files — paths to configuration and session files. Empty means default / none.
	SessionFile       string
	ModelConfigPath   string
	RuntimeConfigPath string
	ThemesFolder      string

	// Agent behavior
	BaseTools         []llm.Tool
	SystemPrompt      string
	ExtraSystemPrompt string
	MaxSteps          int
	ToolConfirmTools  []string // tool names requiring user confirmation (empty = no confirmation)
	ReasoningLevel    int      // startup reasoning level (0=off, 1=normal, 2=max)
	ReasoningLevelSet bool     // true when set explicitly (CLI flag wins over the session file's saved level)

	// Feature flags
	DebugLogDir   string // "" = disabled (when flag not set), "." = write to CWD, or any path
	AutoSummarize int    // 0 = disabled, 1-100 = enabled with this threshold percentage
	ProxyURL      string
	NoTheme       bool // If true, skip all theme loading, detection, and broadcasting
	NoDelta       bool // If true, suppress the delta frames (Ax, Af, Uf); use complete frames only

	// External dependencies.
	//
	// MCPInit handles MCP initialization lifecycle (connect, OAuth, discover).
	// When non-nil, the session reads from its Events() channel in the main
	// loop and applies results (tools, system prompt, manager) internally.
	MCPInit *mcp.Initializer

	// Override
	OverrideActiveModel string // If set, overrides the active model (must exist in model config)
}
