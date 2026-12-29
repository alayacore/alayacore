// Package llm provides a custom LLM client with streaming support
package llm

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// DefaultMaxTokens is the maximum output tokens used when the user doesn't
// specify one: an eighth of a 1M context, the window it is calibrated for. A
// long task needs the room — a coding agent writes large code blocks, multi-file
// changes and long tool call chains — but a window of 262144 or less has to name
// its own cap. At this value such a window leaves the prompt half of itself or
// less, and that caps the --auto-summarize threshold with it, since a request is
// accepted only while prompt + max_tokens fits the window
// (docs/context-tracking.md).
const DefaultMaxTokens = 131072

// MessageRole represents the role of a message
type MessageRole string

const (
	RoleSystem    MessageRole = "system"
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleTool      MessageRole = "tool"
)

// ContentPart represents a part of message content.
//
// The interface is sealed: only the part types declared in this file satisfy
// it, each through its isContentPart marker below. Sealing makes the set of
// content kinds closed on purpose — a part must be one the protocol and every
// provider know how to carry, so a kind nobody handles is a compile error
// where the value is used, not a silent drop in a type switch's default.
type ContentPart interface {
	isContentPart()
	GetHistoryID() uint64
	SetHistoryID(uint64)
	GetRole() MessageRole
	SetRole(MessageRole)
	GetTime() time.Time
	SetTime(time.Time)
	GetState() *ProtocolState
	SetState(*ProtocolState)
}

// ProtocolState is the transport state a protocol requires us to replay
// with the part it arrived on: an Anthropic thinking signature (or a redacted
// thinking block's data), a Gemini thoughtSignature, a Responses reasoning
// item. The domain never interprets Data — only the provider named by Protocol
// reads it, and only when that name is its own.
//
// It exists because two of the three protocols reject a request that omits it:
// Anthropic refuses a thinking block replayed without its signature, and Gemini
// refuses a function-calling step whose first call carries none. The cost of
// getting this wrong is not one request — the same history is re-sent by every
// later task, so a missing signature ends the session. A part is produced by one
// model response, so it carries at most one protocol's state, and a part that
// arrived from a user or a tool carries none.
type ProtocolState struct {
	// Protocol is a protocol type — the same vocabulary model.conf's
	// protocol-type and the factory's dispatch use, so a provider's name and
	// the tag on its state cannot drift apart.
	Protocol string `json:"protocol"`
	// Data is that protocol's own encoding: what the protocol needs back, and
	// not a copy of what the part already holds (a Responses reasoning item's
	// display text is dropped; a signature is opaque to begin with). What is
	// stored here is what goes back, byte for byte. Each protocol documents its
	// shape in docs/internal/data-mapping.md.
	Data json.RawMessage `json:"data"`
}

// ContentPartMeta holds the metadata common to all ContentPart types.
// Embedded in each concrete ContentPart to avoid duplicating
// the field accessors.
//
// Time is when the block appeared: the moment the stream opened the part's
// block (a tool result: when the tool ended), timestamped where the block is
// assembled — the assembler for a streamed block, newToolOutput for a result —
// with the value the block's frames carry (persisted, and replayed). It is
// never consulted when serializing a request to a provider — serialization is
// a pure function of the record.
//
// State is the one exception to that rule, and only in appearance: it is
// replayed because that is what the protocol asked for, and what it carries is
// the protocol's own payload — not the part's text, which stays the record's
// single copy of it.
type ContentPartMeta struct {
	HistoryID uint64         `json:"-"`
	Role      MessageRole    `json:"-"`
	Time      time.Time      `json:"-"`
	State     *ProtocolState `json:"-"`
}

func (m *ContentPartMeta) GetHistoryID() uint64      { return m.HistoryID }
func (m *ContentPartMeta) SetHistoryID(id uint64)    { m.HistoryID = id }
func (m *ContentPartMeta) GetRole() MessageRole      { return m.Role }
func (m *ContentPartMeta) SetRole(r MessageRole)     { m.Role = r }
func (m *ContentPartMeta) GetTime() time.Time        { return m.Time }
func (m *ContentPartMeta) SetTime(t time.Time)       { m.Time = t }
func (m *ContentPartMeta) GetState() *ProtocolState  { return m.State }
func (m *ContentPartMeta) SetState(s *ProtocolState) { m.State = s }

// TextPart represents text content
type TextPart struct {
	ContentPartMeta
	Text string
}

// ImagePart represents an image content (data:image/...;base64,... or URL)
type ImagePart struct {
	ContentPartMeta
	URI string
}

// VideoPart represents a video content (data:video/...;base64,... or URL).
//
// FPS and Res are the video's own encoding settings, captured when the part
// enters the record (from the adapter, or the session default) and never read
// from live global state at serialization time. Res is 0 (default) or 1 (max);
// FPS 0 means "unset" and the provider picks its own default rate, and a rate
// may be fractional (0.5 is a frame every two seconds). The zero pair (FPS and
// Res both 0) is "no settings of its own" — a part that carries either field is
// carrying its own settings, both as given, so Res may appear with FPS 0: the
// named resolution at the provider's default rate.
type VideoPart struct {
	ContentPartMeta
	URI string
	FPS float64
	Res int
}

// AudioPart represents an audio content (data:audio/...;base64,... or URL)
type AudioPart struct {
	ContentPartMeta
	URI string
}

// DocumentPart represents a document content (data:application/...;base64,... or URL)
type DocumentPart struct {
	ContentPartMeta
	URI string
}

// MediaContentPart returns the appropriate ContentPart for a MIME type.
// Supported prefixes:
//
//	image/ → ImagePart
//	video/ → VideoPart
//	audio/ → AudioPart
//	default → DocumentPart
//
// Note: text/* MIME types should be decoded to TextPart by the caller
// before calling this function.
func MediaContentPart(mimeType, dataURI string) ContentPart {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return &ImagePart{URI: dataURI}
	case strings.HasPrefix(mimeType, "video/"):
		return &VideoPart{URI: dataURI}
	case strings.HasPrefix(mimeType, "audio/"):
		return &AudioPart{URI: dataURI}
	default:
		return &DocumentPart{URI: dataURI}
	}
}

// ReasoningPart represents reasoning/thinking content.
type ReasoningPart struct {
	ContentPartMeta
	Text string
}

// ToolInputPart represents a tool call stored in conversation history.
type ToolInputPart struct {
	ContentPartMeta
	ID    string
	Input json.RawMessage
	Name  string
}

// ToConfirmRequest builds a ToolConfirmRequest from a ToolInputPart.
func (tc *ToolInputPart) ToConfirmRequest() ToolConfirmRequest {
	return ToolConfirmRequest{
		ID:    tc.ID,
		Name:  tc.Name,
		Input: tc.Input,
	}
}

// ToolOutputPart represents a tool execution result.
type ToolOutputPart struct {
	ContentPartMeta
	ID      string
	Output  []ContentPart
	IsError bool
}

// isContentPart seals ContentPart to the part types declared above.
//
// The marker is declared per type, not inherited from the embedded
// ContentPartMeta, so that embedding the metadata is not by itself enough to
// become a part: a new kind has to opt in here, and forgetting to leaves it
// unsatisfying ContentPart — a compile error at the point someone first tries
// to use it as one, rather than a value that reaches a switch with no case.
func (*TextPart) isContentPart()       {}
func (*ReasoningPart) isContentPart()  {}
func (*ImagePart) isContentPart()      {}
func (*VideoPart) isContentPart()      {}
func (*AudioPart) isContentPart()      {}
func (*DocumentPart) isContentPart()   {}
func (*ToolInputPart) isContentPart()  {}
func (*ToolOutputPart) isContentPart() {}

// ToolDefinition defines a tool that can be called
type ToolDefinition struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// Usage tracks token usage.
type Usage struct {
	CacheCreationTokens int64
	CacheReadTokens     int64
	InputTokens         int64
	OutputTokens        int64
}

// StepStats captures speed metrics for a single LLM round trip (step).
//
//   - Duration is measured from step start (recorded before
//     Provider.StreamMessages, so request/network latency is included)
//     to the provider stream end (StepCompleteEvent). Tool execution
//     time — which happens in parallel after the stream ends — is
//     excluded.
//   - TokensPerSec is the END-TO-END throughput: output tokens per
//     second of the whole round trip, latency (TimeToFirstToken)
//     included. It is deliberately simple and always computable for any
//     completed step with output tokens — no reliability gates. It is
//     NOT the server-side decode speed (e.g. llama.cpp's eval time): the
//     client cannot observe that exactly, and any attempt to estimate it
//     (subtracting TTFT) is systematically inflated for short or burst
//     outputs. Expect this value to be <= the server's decode rate.
//   - OutputTokens comes from the provider's authoritative usage.
//
// A zero-value StepStats (Duration == 0) means the step never completed
// (canceled or failed) and carries no speed information.
type StepStats struct {
	Step             int
	OutputTokens     int64
	Duration         time.Duration // end-to-end: request → stream end (incl. TTFT)
	TokensPerSec     float64       // OutputTokens / Duration (end-to-end throughput)
	TimeToFirstToken time.Duration
}

// setFirstToken records the time-to-first-token on the step's first output
// delta (text, reasoning, or tool-call arguments). Idempotent — the first
// delta wins, later ones leave it untouched.
func (s *StepStats) setFirstToken(stepStart time.Time) {
	if s.TimeToFirstToken == 0 {
		s.TimeToFirstToken = time.Since(stepStart)
	}
}

// StreamEvent represents a streaming event
type StreamEvent interface {
	isStreamEvent()
}

// TextDeltaEvent represents text content streaming
type TextDeltaEvent struct {
	Delta string

	// Key identifies which content block this fragment belongs to. Every
	// streaming event carries it, and llm.Agent assembles the step's blocks
	// under it — so a block's content, its history ID and its place in the
	// record are held by one object from first byte to persisted part, with no
	// positional assumption and no later binding step. Opaque: only ever
	// compared for equality, never ordered, added to, or used as an array
	// index. Providers choose the naming (see internal/llm/providers).
	Key string

	// Position is where this block belongs in the step's record: 1-based, so
	// the zero value means "not declared" and a consumer can tell a missing
	// declaration from the first slot. It travels with the content because a
	// block's closure — the other place layout is declared — may never arrive: a
	// stream cut before any block closes orders the record by arrival, which can
	// invert the shape the protocol defines for an assistant message.
	// 1-based rather than 0-based also keeps a provider that never declares
	// anything from accidentally claiming the first slot.
	Position int
}

func (TextDeltaEvent) isStreamEvent() {}

// TextCompleteEvent signals that a text block ended. It carries no content: the
// body arrived through TextDeltaEvent and llm.Agent's assembler holds it. A
// provider that receives a whole block at once sends one delta with the entire
// text and then this boundary.
type TextCompleteEvent struct {
	// Key identifies the content block; see TextDeltaEvent.Key.
	Key string
	// Position is this block's slot in the record; see TextDeltaEvent.Position.
	Position int
}

func (TextCompleteEvent) isStreamEvent() {}

// ReasoningDeltaEvent represents reasoning content streaming
type ReasoningDeltaEvent struct {
	Delta string
	// Key identifies the content block; see TextDeltaEvent.Key.
	Key string
	// Position is this block's slot in the record; see TextDeltaEvent.Position.
	Position int
}

func (ReasoningDeltaEvent) isStreamEvent() {}

// ReasoningCompleteEvent signals that a reasoning block ended. It carries no
// content; see TextCompleteEvent for the rule.
type ReasoningCompleteEvent struct {
	// Key identifies the content block; see TextDeltaEvent.Key.
	Key string
	// Position is this block's slot in the record; see TextDeltaEvent.Position.
	Position int
}

func (ReasoningCompleteEvent) isStreamEvent() {}

// ToolInputStartEvent signals that a tool call has started
type ToolInputStartEvent struct {
	ID   string
	Name string
	// Key identifies the content block; see TextDeltaEvent.Key.
	Key string
	// Position is this block's slot in the record; see TextDeltaEvent.Position.
	Position int
}

func (ToolInputStartEvent) isStreamEvent() {}

// ToolInputDeltaEvent signals a partial JSON chunk of tool arguments.
type ToolInputDeltaEvent struct {
	ID    string
	Delta string
	// Key identifies the content block; see TextDeltaEvent.Key.
	Key string
	// Position is this block's slot in the record; see TextDeltaEvent.Position.
	Position int
}

func (ToolInputDeltaEvent) isStreamEvent() {}

// ToolInputCompleteEvent signals that a tool call's arguments finished
// streaming. It carries the call ID for adapter routing but not the arguments:
// they arrived through ToolInputDeltaEvent and llm.Agent's assembler holds them,
// which is what lets a step that was cut still know the calls it received.
type ToolInputCompleteEvent struct {
	ID string
	// Key identifies the content block; see TextDeltaEvent.Key.
	Key string
	// Position is this block's slot in the record; see TextDeltaEvent.Position.
	Position int
}

func (ToolInputCompleteEvent) isStreamEvent() {}

// StepCompleteEvent represents completion of an agentic step.
//
// It reports what the step ended with and nothing about what it contained: the
// step's content parts are assembled from the events by llm.Agent, on this path
// and on the ones that never reach it, so a provider cannot describe a task
// differently depending on how it ended.
type StepCompleteEvent struct {
	Usage      Usage
	StopReason string
}

func (StepCompleteEvent) isStreamEvent() {}

// BlockStateEvent carries the protocol state a provider received for one block.
//
// It is not content: nothing here reaches an adapter, and it carries no body.
// It travels with the block it belongs to and is recorded there, because the
// state came with that part of the stream — the rule that a step's record is
// built from what streamed applies to the signature as much as to the text.
//
// It never opens a block. A block's kind is the block's, not the state's: a
// part that carries a signature and no text opens its block with one empty
// delta and then reports the state, and a state naming a block the stream never
// opened is refused, exactly as a boundary naming one is.
type BlockStateEvent struct {
	Key      string
	Position int
	State    *ProtocolState
}

func (BlockStateEvent) isStreamEvent() {}

// Provider defines the interface for LLM providers.
//
// StreamMessages opens a request and returns the reply as a channel of events.
// Three obligations come with it, and none of them is checkable at compile time,
// so they are stated here:
//
//   - Send, and close. The channel closing is how the step learns the reply is
//     over; a provider that returns a channel it never closes hangs the step.
//   - Stop on the context. The context is the caller's attempt, not the task's,
//     and a provider still sending after the step ends finds it done at the next
//     send. Ignoring it leaks a goroutine per step and nothing reports it.
//   - Own the response body. The provider opened it, so the provider closes it —
//     on every path, including the one where the consumer left first. There is no
//     Close for the consumer to call, because a consumer does not hold it.
//
// An error returned here means the request never produced a reply, which is a
// different thing from a reply that broke: the first is re-sent, the second is
// reported as a stream failure. See sendWithRetry for how the two are told apart.
type Provider interface {
	StreamMessages(ctx context.Context, contents []ContentPart, tools []ToolDefinition, systemPrompt string, extraSystemPrompt string) (Stream, error)
	SetReasoningConfigs(configs map[int]json.RawMessage)
}
