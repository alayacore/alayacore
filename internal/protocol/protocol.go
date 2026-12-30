// Package protocol defines the high-level message types and wire format
// for the AlayaCore communication protocol.
//
// It provides the SystemMsg interface and the payload types an adapter decodes
// (task, model, steering, mcp, session, … — the whole set is in sm.go, with the
// decoder that reads them), the tool data structures (ToolInputData,
// ToolOutputData), and helpers for reading, writing and decoding system messages
// as frames.
//
// The protocol layer depends on the internal/wire package for low-level frame
// encoding.
package protocol

import (
	"encoding/json"
	"io"

	"github.com/alayacore/alayacore/internal/wire"
)

// SystemMsgType constants identify the type field of a TagSystemMsg frame.
// These are used by adapters to dispatch system messages without string literals.
type SystemMsgType string

const (
	MsgTypeError              SystemMsgType = "error"
	MsgTypeNotice             SystemMsgType = "notice"
	MsgTypeTask               SystemMsgType = "task"
	MsgTypeModel              SystemMsgType = "model"
	MsgTypeModelList          SystemMsgType = "model-list"
	MsgTypeTheme              SystemMsgType = "theme"
	MsgTypeThemeList          SystemMsgType = "theme-list"
	MsgTypeReasoningLevel     SystemMsgType = "reasoning-level"
	MsgTypeToolConfirmRequest SystemMsgType = "tool-confirm-request"
	MsgTypeMCP                SystemMsgType = "mcp"
	MsgTypeSession            SystemMsgType = "session"
	MsgTypeVersion            SystemMsgType = "version"
	MsgTypeSteering           SystemMsgType = "steering"
)

// Session states — the "state" field of a "session" system message. These are
// the two the wire carries, and the only two: ready (initialization settled,
// prompts are accepted) and closed (the terminal frame, sent as run() exits).
// The session's own phase machine has phases before ready (constructing,
// initializing MCP), and they stay inside the agent — a value declared here is
// one an adapter may branch on, so a name here has to be one a frame can carry.
const (
	SessionStateReady  = "ready"
	SessionStateClosed = "closed"
)

// MCP init statuses — the "status" field of an "mcp" system message. The values
// live here so that an adapter compares a name rather than a literal and a new
// status cannot reach the wire under a spelling only its producer knows.
//
// Canceled is not one of them: a canceled initialization is reported as "done",
// because what a client does about it is the same (stop waiting). The init
// package keeps "canceled" for its own event vocabulary.
const (
	MCPStatusConnecting   = "connecting"
	MCPStatusConnected    = "connected"
	MCPStatusFailed       = "failed"
	MCPStatusAuthRequired = "auth-required"
	MCPStatusAuthRunning  = "auth-running"
	MCPStatusDone         = "done"
)

// MCPStatuses is every value the status field can carry, for the guide's check.
var MCPStatuses = []string{
	MCPStatusConnecting,
	MCPStatusConnected,
	MCPStatusFailed,
	MCPStatusAuthRequired,
	MCPStatusAuthRunning,
	MCPStatusDone,
}

// Steering phases — the "phase" field of a "steering" system message, which
// reports the lifecycle of prompts a user sends while a task is running (see
// the session package's session_steering.go). Granularity differs by design:
// Queued and Refused are per submission (one per accepted / rejected prompt),
// while Delivered and Dropped are per batch — the whole steering queue is
// spliced or discarded together, never in part.
const (
	SteeringQueued    = "queued"    // accepted into the steering queue
	SteeringDelivered = "delivered" // spliced into the run (or promoted to the next prompt)
	SteeringDropped   = "dropped"   // discarded because the task did not land
	SteeringRefused   = "refused"   // not queued: the steering queue was full
)

// Reasons carried by a Dropped steering message.
const (
	SteeringDroppedCanceled = "canceled" // the running task was canceled
	SteeringDroppedFailed   = "failed"   // the task ended without landing
	SteeringDroppedQuit     = "quit"     // the session is quitting, so it will not run
)

// SystemMsg is implemented by all TagSystemMsg payloads.
type SystemMsg interface {
	SystemMsgType() string
}

// SystemMsgEnvelope is the wire format for TagSystemMsg.
type SystemMsgEnvelope struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// ParseSystemMsg parses a TagSystemMsg value into its type and payload.
// Returns the envelope on success, or an error if the JSON is malformed.
func ParseSystemMsg(value string) (SystemMsgEnvelope, error) {
	var env SystemMsgEnvelope
	if err := json.Unmarshal([]byte(value), &env); err != nil {
		return SystemMsgEnvelope{}, err
	}
	return env, nil
}

// EncodeSystemMsg marshals msg into the frame it will travel as: the TagSystemMsg
// tag and the envelope value.
//
// It is WriteSystemMsg's first half, split so a caller can hand the frame to
// whoever owns the output rather than writing it here. The session does exactly
// that — its frames go to a goroutine that owns Output — and keeping the encoding
// in one place is what lets the two halves agree: the bytes on the wire are the
// same whether a caller writes them or queues them.
func EncodeSystemMsg(msg SystemMsg) (tag, value string, err error) {
	data, err := json.Marshal(msg)
	if err != nil {
		return "", "", err
	}
	env, err := json.Marshal(SystemMsgEnvelope{Type: msg.SystemMsgType(), Data: data})
	if err != nil {
		return "", "", err
	}
	return wire.TagSystemMsg, string(env), nil
}

// WriteSystemMsg marshals msg as a TagSystemMsg frame.
func WriteSystemMsg(w io.Writer, msg SystemMsg) error {
	tag, value, err := EncodeSystemMsg(msg)
	if err != nil {
		return err
	}
	return wire.WriteFrame(w, tag, value)
}

// ModelInfo is the wire format for a model in system messages (model-list).
// It mirrors the session's modelConfig JSON tags exactly (including the
// absence of omitempty on core fields) so the wire bytes stay identical
// to the previous format for backward compatibility.
//
// Reasoning0/1/2 carry raw provider-level JSON (e.g. {"thinking":{...},
// "output_config":{...}} for Anthropic or {"thinking":{...},
// "reasoning_effort":"..."} for OpenAI) that the provider merges into
// the request body at the corresponding reasoning level (0=off, 1=normal,
// 2=max). They are user-controlled because each provider family has its
// own thinking/effort vocabulary.
type ModelInfo struct {
	ID             int             `json:"id"`
	Name           string          `json:"name"`
	ProtocolType   string          `json:"protocol-type"`
	BaseURL        string          `json:"base-url"`
	APIKey         string          `json:"api-key"`
	ModelID        string          `json:"model-id"`
	ContextLimit   int64           `json:"context-limit"`
	MaxTokens      int             `json:"max-tokens"`
	Reasoning0     json.RawMessage `json:"reasoning-0,omitempty"`
	Reasoning1     json.RawMessage `json:"reasoning-1,omitempty"`
	Reasoning2     json.RawMessage `json:"reasoning-2,omitempty"`
	ReasoningField string          `json:"reasoning-field,omitempty"`

	// InputModalities mirrors modelConfig's json tag for the same reason, and
	// the omission would be worse here: with omitempty an empty list ("this
	// model takes no media") would leave as an absent field and read as the
	// other setting — two values on the wire, one spelling. Null (nil) is the
	// undeclared value and travels as such.
	InputModalities []string `json:"input-modalities"`
}

// Content kind values carried by a content item's "type" field. The
// image/audio/video/document values mirror wire.Kind* — the wire vocabulary.
const (
	TypeText      = "text"
	TypeReasoning = "reasoning"
	TypeImage     = wire.KindImage
	TypeVideo     = wire.KindVideo
	TypeAudio     = wire.KindAudio
	TypeDocument  = wire.KindDocument
)

// ContentMeta is the frame-level metadata embedded in every content frame's
// body. These fields are orthogonal to the content itself.
//
//   - ID is the history id. It is set only on *output* content frames; it is
//     absent on input (the core assigns it) and in the session file (loading
//     re-issues it in record order, so a file carries no id — see
//     docs/architecture.md, "History IDs are not in the file").
//   - Time is the block's time (RFC3339): when the core opened the block whose
//     frame this is — for a tool result, when the tool ended. It rides the
//     authoritative frames and the session file; deltas (ephemeral) and input
//     do not carry it. "The authoritative frames" includes the empty AX that
//     opens a content block (its start frame): the window an adapter builds
//     from that frame takes its timestamp from this field, which is why the
//     frame carrying it must open the block — an adapter has no clock of its
//     own to fill the gap with. One block, one time: its opening and closing
//     frames and its part in the file carry the same value.
//   - State is the protocol state the part must be replayed with (a signature, an
//     encrypted reasoning item). It rides the session file only. A frame is
//     display, and an adapter has no use for a signature — so the rule that keeps
//     a live history id out of a file keeps protocol state out of a frame, and
//     the two are one argument: whichever medium this is, it carries the half of
//     the metadata that belongs to it.
type ContentMeta struct {
	ID    string     `json:"id,omitempty"`
	Time  string     `json:"time,omitempty"`
	State *PartState `json:"state,omitempty"`
}

// PartState mirrors chat.ProtocolState across the adapter/agent boundary and into
// the session file; the domain type is the one this decodes into, and the two
// are the same JSON by construction (session.serialization converts, and the key
// parity is pinned by a test). It is named for where it hangs rather than what it
// is, as ModelInfo is: the protocol package does not import the domain, so it
// carries the shape while the domain carries the meaning.
type PartState struct {
	Protocol string          `json:"protocol"`
	Data     json.RawMessage `json:"data"`
}

// Protocol types — the model.conf `protocol-type` vocabulary, and the tag
// ProtocolState.Protocol carries. One set of names because four things have to
// agree: the factory dispatches on them, the model config validates against
// them, the state in a session file is tagged with the one that wrote it, and an
// adapter renders them.
//
// Each names a wire protocol, not a vendor: openai-chat-completions is also what
// DeepSeek, Qwen and Ollama serve, and anthropic-messages is what DeepSeek's
// /anthropic endpoint serves. A protocol this build implements is listed here;
// one it does not must not be (a config that named an unimplemented protocol
// would pass validation and then fail in the factory).
const (
	ProtocolOpenAIChatCompletions = "openai-chat-completions"
	ProtocolOpenAIResponses       = "openai-responses"
	ProtocolAnthropicMessages     = "anthropic-messages"
	ProtocolGoogleGenerateContent = "google-generate-content"
)

// ProtocolTypes is every protocol type this build speaks, in declaration order.
// A caller that needs the set — validation, an error message naming the
// alternatives — ranges over this rather than restating the names.
var ProtocolTypes = []string{
	ProtocolOpenAIChatCompletions,
	ProtocolOpenAIResponses,
	ProtocolAnthropicMessages,
	ProtocolGoogleGenerateContent,
}

// KnownProtocolType reports whether s names a protocol this build speaks.
func KnownProtocolType(s string) bool {
	for _, p := range ProtocolTypes {
		if p == s {
			return true
		}
	}
	return false
}

// ContentItem is one piece of content: the body of a UX or AX frame, and each
// element of a tool result's output. Type selects which payload field is
// meaningful; the same shape is used at the top level and when nested, so there
// is exactly one content-item vocabulary. A field belonging to another kind is
// refused where the item is read into a part — never quietly dropped.
type ContentItem struct {
	Type string  `json:"type"`
	Text string  `json:"text,omitempty"`
	URI  string  `json:"uri,omitempty"`
	FPS  float64 `json:"fps,omitempty"` // video only; 0 = unset, may be fractional (0.5)
	Res  int     `json:"res,omitempty"` // video only
}

// ContentData is the JSON payload for a content frame (UX/AX): a content item
// plus the frame-level metadata.
type ContentData struct {
	ContentMeta
	ContentItem
}

// ToolInputData is the JSON payload for TagAssistantF (AF).
// A frame with a non-empty CallID and Name and empty Input is a preliminary
// "start" frame that announces the tool name. All other frames carry the
// actual tool arguments.
//
// CallID is the tool_call_id — the value that pairs an AF with its UF. It is
// NOT the history id (the two coexist: the history id places the frame in the
// transcript, call-id pairs the call with its result).
type ToolInputData struct {
	CallID string          `json:"call-id"`
	Name   string          `json:"name,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	ContentMeta
}

// ToolOutputData is the JSON payload for TagUserF (UF).
// Output is an array of content items (text, image, etc.).
// IsError indicates whether the tool completed with an error.
type ToolOutputData struct {
	CallID  string        `json:"call-id"`
	Output  []ContentItem `json:"output"`
	IsError bool          `json:"is-error,omitempty"`
	ContentMeta
}

// ToolInputDeltaData is the JSON payload for TagAssistantFDelta (Af).
// Carries a partial JSON chunk of tool arguments during streaming.
type ToolInputDeltaData struct {
	CallID string `json:"call-id"`
	Delta  string `json:"delta"`
	ContentMeta
}

// ToolOutputDeltaData is the JSON payload for TagUserFDelta (Uf).
// Carries a tool result preview snapshot for display only. Ephemeral:
// frames may be dropped, coalesced, or ignored by adapters. The
// authoritative tool result always arrives via TagUserF (UF).
type ToolOutputDeltaData struct {
	CallID string `json:"call-id"`
	Text   string `json:"text"`
	ContentMeta
}

// Placeholders in the "mcp" system message's url field. The session builds the
// authorization URL with them left raw — only an adapter knows the port its
// callback server got and the state it generated — and the adapter substitutes
// them before opening the browser. A URL that still contains one after
// substitution is a bug: the provider would be asked to redirect to
// "{{redirect_uri}}".
const (
	MCPPlaceholderRedirectURI = "{{redirect_uri}}"
	MCPPlaceholderState       = "{{state}}"
)

// CmdMsg is the JSON payload for TagCommandIn (CI) — a command request
// from the adapter to the agent.
//
// Args is an opaque string (the command's argument text, e.g. "/tmp/x.alaya").
// Its syntax is defined by each command, not by the transport layer. It is a
// string, where AF's "input" is a JSON object of tool arguments: the two
// planes agree on what a request carries, not on how it is spelled.
//
// CommandID is generated by the adapter and echoed back in the matching
// CmdResultMsg. It is NOT a call-id: that name belongs to the tool plane,
// where it is the provider's tool_call_id (the value a model sees and an
// adapter matches AF to UF by). A command request has no provider behind it,
// and the same value already travels as "command-id" in the task SM, so one
// value has one name on the wire.
type CmdMsg struct {
	CommandID string `json:"command-id"`
	Name      string `json:"name"`           // command name, no ":" prefix (e.g. "save")
	Args      string `json:"args,omitempty"` // argument string, command-defined syntax
}

// CmdResultMsg is the JSON payload for TagCommandOut (CO) — the result of
// a command.
//
// It is not UF with different words: a command result is opaque and
// command-defined, not a content-item array, and it is not a conversation
// record, so there is no ContentMeta (no id, no time). Only IsError is shared
// with UF, because it means the same thing in both planes; "output" is not,
// because UF's is typed content and this one is whatever the command returns.
//
//   - IsError=false: Result is the command's structured result (schema defined
//     per command; may be null for fire-and-forget commands).
//   - IsError=true:  Result is a CmdError object (uniform error schema).
type CmdResultMsg struct {
	CommandID string          `json:"command-id"`
	Result    json.RawMessage `json:"result"`
	IsError   bool            `json:"is-error,omitempty"`
}

// CmdError is the uniform error object carried in CmdResultMsg.Result when
// IsError is true. Code is machine-readable, Text is the human-readable line for
// display — text, the name every other human-readable string on the wire uses
// (error, notice and steering SM payloads, a tool result's content item).
type CmdError struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

// Command error codes — the "code" field of a CmdError. They are wire values: a
// client branches on them, so they are written once here rather than as
// literals at each refusal, and docs/commands.md's table is checked against this
// list.
//
// One construction rule, and one axis: the first segment says what a caller can
// do about it, the rest names the cause. A client may match the prefix to get
// the coarse answer, or the whole string for the detail — so the vocabulary can
// grow a cause without teaching every client a new branch.
//
//	request-  the request cannot be satisfied as sent  → change what is asked
//	config-   the installation or model setup is at fault → fix the configuration
//	state-    nothing is wrong; the session is not in a position to act → wait
//	io-       a file operation failed → check the path and permissions
//	internal- a bug: the state a command needs was never built → report it
const (
	ErrCodeRequestInvalidArgs    = "request-invalid-args"    // the arguments do not match the usage line
	ErrCodeRequestUnknownCommand = "request-unknown-command" // the name is not a command
	ErrCodeRequestNotFound       = "request-not-found"       // the thing named does not exist, or is not pending
	ErrCodeRequestModelUnknown   = "request-model-unknown"   // no model has that id
	ErrCodeRequestInvalidState   = "request-invalid-state"   // the request cannot be satisfied by this history (e.g. forking across an unpaired tool call)

	ErrCodeConfigMissing      = "config-missing"       // nothing is configured to act on: no model, no MCP server, no session file
	ErrCodeConfigModelInvalid = "config-model-invalid" // the config parsed but models were rejected
	ErrCodeConfigModelFailed  = "config-model-failed"  // the model subsystem failed: switching, rebuilding, or creating the provider
	ErrCodeConfigUnsupported  = "config-unsupported"   // the feature does not exist in this adapter mode

	ErrCodeStateBusy            = "state-busy"              // a task is already running
	ErrCodeStateShuttingDown    = "state-shutting-down"     // the session is ending
	ErrCodeStateMCPNotReady     = "state-mcp-not-ready"     // MCP initialization or authorization is pending
	ErrCodeStateNotInProgress   = "state-not-in-progress"   // nothing is in flight to act on
	ErrCodeStateNothingToCancel = "state-nothing-to-cancel" // no task and no held prompt

	ErrCodeIOReadFailed  = "io-read-failed"  // a file could not be read: the model config, a theme file
	ErrCodeIOWriteFailed = "io-write-failed" // a file could not be written: the session, the runtime settings

	ErrCodeInternalNotInitialized = "internal-not-initialized" // a subsystem that should exist does not
	// ErrCodeInternalUnclassified names a bug inside the session: a handler that
	// returned a bare error, or a command the registry dispatched with no
	// declaration to read its arguments from. Every refusal above exists so that
	// a client can act on the cause; this one tells it nothing.
	ErrCodeInternalUnclassified = "internal-unclassified"
)

// CmdErrorCodes is every code above, for the docs table's check. The list and
// the constants are the same fact written twice on purpose: the check compares
// the documentation against this slice, and a constant missing from here is a
// code no test would notice.
var CmdErrorCodes = []string{
	ErrCodeRequestInvalidArgs,
	ErrCodeRequestUnknownCommand,
	ErrCodeRequestNotFound,
	ErrCodeRequestModelUnknown,
	ErrCodeRequestInvalidState,
	ErrCodeConfigMissing,
	ErrCodeConfigModelInvalid,
	ErrCodeConfigModelFailed,
	ErrCodeConfigUnsupported,
	ErrCodeStateBusy,
	ErrCodeStateShuttingDown,
	ErrCodeStateMCPNotReady,
	ErrCodeStateNotInProgress,
	ErrCodeStateNothingToCancel,
	ErrCodeIOReadFailed,
	ErrCodeIOWriteFailed,
	ErrCodeInternalNotInitialized,
	ErrCodeInternalUnclassified,
}

// ErrorMsg is a system error message (type "error").
type ErrorMsg struct {
	Text string `json:"text"`
}

func (ErrorMsg) SystemMsgType() string { return string(MsgTypeError) }

// NoticeMsg is a system notice (type "notice").
type NoticeMsg struct {
	Text string `json:"text"`
}

func (NoticeMsg) SystemMsgType() string { return string(MsgTypeNotice) }

// ToolConfirmMsg is sent when a tool call needs user confirmation (type
// "tool-confirm-request"). It is a one-way request: the user's decision is
// returned via the :tool-confirm / :tool-decline commands (CI frames), not via
// an SM response. The request and the answer are different speech acts, so they
// do not share a wire string: the SM asks, the command answers.
//
// CallID is the tool_call_id being confirmed (the same value AF carries).
type ToolConfirmMsg struct {
	CallID string `json:"call-id"`
}

func (ToolConfirmMsg) SystemMsgType() string { return string(MsgTypeToolConfirmRequest) }
