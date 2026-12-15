// Package providers implements LLM provider clients
package providers

// Anthropic Provider Gotchas:
//
// 1. DUAL SYSTEM PROMPT: --system flag appends extra system prompt rather than
//    replacing default. Both prompts become separate system messages.
//
// 2. THINKING BLOCKS CARRY THEIR SIGNATURE: a reasoning part becomes a `thinking`
//    block, first in the message as this API requires, and nothing else does. An
//    assistant message with no reasoning carries no block. The signature the API
//    issued for a block rides that block back as part of the part's protocol
//    state (llm.ProtocolState), as does a redacted_thinking block's data — the
//    API refuses a thinking block replayed without its signature, so the state is
//    history, not decoration. A part recorded before that state existed replays
//    its text alone.
//    Unlike the OpenAI provider, nothing here is configurable: this wire has one
//    shape (gotcha 7 in openai.go covers the OpenAI-side naming).
//
// 3. AUDIO/VIDEO DEGRADATION: The Messages API defines content blocks for image
//    and document, but none for audio or video — and an unknown block type
//    fails the whole request, not just the attachment. So those parts are
//    serialized as text by anthropicUnsupportedMediaBlock. This is a workaround
//    to delete, not a policy to maintain: the moment the API gains the blocks,
//    the two cases move back onto anthropicMediaBlock and nothing else changes.
//    Contrast with the OpenAI provider, where media is *promoted* to a
//    follow-up user message instead (see openai.go gotcha 6) — that protocol has
//    native audio/video blocks, it just cannot put them on a tool message.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"sort"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/sse"
)

// ============================================================================
// Anthropic Wire Format Types
// ============================================================================

const (
	anthropicBlockTypeText       = "text"
	anthropicBlockTypeImage      = "image"
	anthropicBlockTypeDocument   = "document"
	anthropicBlockTypeThinking   = "thinking"
	anthropicBlockTypeRedacted   = "redacted_thinking"
	anthropicBlockTypeToolResult = "tool_result"
	anthropicBlockTypeToolCall   = "tool_use"

	// anthropicEventTypeError is the SSE event name an error arrives under.
	anthropicEventTypeError = "error"

	// Anthropic SSE delta types
	anthropicDeltaTypeText      = "text_delta"
	anthropicDeltaTypeThinking  = "thinking_delta"
	anthropicDeltaTypeSignature = "signature_delta"
	anthropicDeltaTypeInputJSON = "input_json_delta"

	// The two shapes the provider's own state takes inside
	// llm.ProtocolState.Data: a thinking block's signature, and a
	// redacted_thinking block's opaque data. One struct, because the API hands
	// out one of the two per thinking block and the replay is a field swap.
	anthropicStateSignature = "signature"
	anthropicStateRedacted  = "redacted"
)

// anthropicRequest was removed when thinking configuration moved out
// of typed fields into user-controlled reasoning_N JSON in model.conf.
// The request body is now assembled as map[string]any in StreamMessages,
// with reasoning-specific keys merged in via
// baseProvider.mergeReasoningConfig.

type anthropicSystemMessage struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`

	// For tool calls
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	// For tool result
	ToolCallID string `json:"tool_use_id,omitempty"`
	Content    any    `json:"content,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`

	// For thinking (extended thinking): a pointer so a reasoning part whose text
	// is empty still emits `"thinking": ""`, while every non-thinking block omits
	// the field entirely.
	Thinking *string `json:"thinking,omitempty"`
	// For thinking: the signature the API issued for that block, replayed as
	// received. Without it the API refuses a thinking block, so the part carries
	// it (llm.ProtocolState) rather than this layer inventing one.
	Signature string `json:"signature,omitempty"`
	// For redacted_thinking: the encrypted block itself, also replayed verbatim.
	Data string `json:"data,omitempty"`

	// For image
	Source *anthropicImageSource `json:"source,omitempty"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ============================================================================
// SSE Event Types (Anthropic wire format)
// ============================================================================

// anthropicUsage represents token usage in SSE events.
// Fields use pointers so absent fields stay nil (zero-value merge logic).
type anthropicUsage struct {
	InputTokens     *int64 `json:"input_tokens"`
	OutputTokens    *int64 `json:"output_tokens"`
	CacheReadTokens *int64 `json:"cache_read_input_tokens"`
	CreationTokens  *int64 `json:"cache_creation_input_tokens"`
}

// anthropicSSEMessageStart is the payload for "message_start" events.
type anthropicSSEMessageStart struct {
	Message struct {
		Usage anthropicUsage `json:"usage"`
	} `json:"message"`
}

// anthropicSSEContentBlock is a content block in "content_block_start" events.
type anthropicSSEContentBlock struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
	// Data arrives here for a redacted_thinking block, complete: that block has
	// no deltas, so its start event is the whole of what the API sends.
	Data string `json:"data,omitempty"`
}

// anthropicSSEContentBlockStart is the payload for "content_block_start" events.
type anthropicSSEContentBlockStart struct {
	Index        int                      `json:"index"`
	ContentBlock anthropicSSEContentBlock `json:"content_block"`
}

// anthropicSSEDelta is the delta in "content_block_delta" events.
type anthropicSSEDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	// Signature rides a signature_delta, which is the only event carrying it and
	// arrives after the block's thinking text.
	Signature string `json:"signature,omitempty"`
}

// anthropicSSEContentBlockDelta is the payload for "content_block_delta" events.
type anthropicSSEContentBlockDelta struct {
	Index int               `json:"index"`
	Delta anthropicSSEDelta `json:"delta"`
}

// anthropicSSEContentBlockStop is the payload for "content_block_stop" events.
type anthropicSSEContentBlockStop struct {
	Index int `json:"index"`
}

// anthropicSSEMessageDelta is the payload for "message_delta" events.
type anthropicSSEMessageDelta struct {
	Delta struct {
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
	Usage anthropicUsage `json:"usage"`
}

// anthropicSSEMessageStop is the payload for "message_stop" events.
type anthropicSSEMessageStop struct {
	Usage anthropicUsage `json:"usage"`
}

// anthropicSSEError is the payload for "error" events.
type anthropicSSEError struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// ============================================================================
// Anthropic Provider
// ============================================================================

type AnthropicProvider struct {
	baseProvider
}

// NewAnthropic creates an Anthropic provider from a BaseConfig.
// This is the primary constructor used by the provider factory.
func NewAnthropic(cfg BaseConfig) (*AnthropicProvider, error) {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.anthropic.com"
	}
	p := &AnthropicProvider{}
	p.setBaseConfig(cfg, "claude-3-5-sonnet-20241022")
	if p.apiKey == "" {
		return nil, fmt.Errorf("API key is required")
	}
	return p, nil
}

// StreamMessages streams messages from Anthropic
func (p *AnthropicProvider) StreamMessages(
	ctx context.Context,
	contents []llm.ContentPart,
	tools []llm.ToolDefinition,
	systemPrompt string,
	extraSystemPrompt string,
) (iter.Seq2[llm.StreamEvent, error], error) {
	// Safety net, not the primary path: ingest already shrank every image it
	// could (see media_fit.go), so for ordinary content this does no more than
	// measure a header. It still shrinks, and it is the only place an image
	// that cannot be decoded becomes the note — so a source which forgot to
	// fit degrades to slow, never to a rejected request.
	contents = llm.FitImagesForSend(contents)

	apiMessages := anthropicConvertContents(contents)

	apiTools := make([]anthropicTool, 0, len(tools))
	for _, tool := range tools {
		apiTools = append(apiTools, anthropicTool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: tool.Schema,
		})
	}

	systemMessages := make([]anthropicSystemMessage, 0, 2)
	if systemPrompt != "" {
		systemMessages = append(systemMessages, anthropicSystemMessage{Type: anthropicBlockTypeText, Text: systemPrompt})
	}
	if extraSystemPrompt != "" {
		systemMessages = append(systemMessages, anthropicSystemMessage{Type: anthropicBlockTypeText, Text: extraSystemPrompt})
	}

	// Build request body. The typed struct only covers stable fields;
	// thinking/output_config come from user-configured reasoning_N JSON
	// merged in via baseProvider.mergeReasoningConfig. With no
	// reasoning_N configured, neither field appears in the body — the
	// server falls back to its own defaults.
	body := p.mergeReasoningConfig(map[string]any{
		"model":      p.model,
		"messages":   apiMessages,
		"max_tokens": p.maxTokens,
		"stream":     true,
	})
	if len(systemMessages) > 0 {
		body["system"] = systemMessages
	}
	if len(apiTools) > 0 {
		body["tools"] = apiTools
	}

	req, err := p.buildRequest(ctx, "/v1/messages", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-api-key", p.apiKey)
	req.Header.Set("anthropic-version", "2023-06-01")

	bodyReader, err := p.doRequest(req)
	if err != nil {
		return nil, err
	}

	return p.parseStream(bodyReader), nil
}

// SetReasoningConfigs stores per-level provider wire-format JSON that
// is merged into the request body at the level BaseConfig.ReasoningLevel
// currently holds. nil/empty entries are dropped so an unset level
// produces no fields in the body.
func (p *AnthropicProvider) SetReasoningConfigs(configs map[int]json.RawMessage) {
	p.reasoningConfigs = nil
	if len(configs) == 0 {
		return
	}
	p.reasoningConfigs = make(map[int]json.RawMessage, len(configs))
	for k, v := range configs {
		if len(v) > 0 {
			p.reasoningConfigs[k] = v
		}
	}
}

// ============================================================================
// SSE Stream Parsing (Anthropic named-event format)
//
// The field folding is internal/sse's. What this provider needs from an event is
// its type and its data, and an event with no data is skipped: a keep-alive has
// nothing to hand the state machine.
// ============================================================================

// parseStream returns an iterator that yields SSE events from the Anthropic response.
func (p *AnthropicProvider) parseStream(reader io.Reader) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		defer func() {
			if closer, ok := reader.(io.Closer); ok {
				_ = closer.Close()
			}
		}()

		state := &anthropicStreamState{}
		events := sse.NewReader(reader, maxEventBytes)

		for events.Next() {
			ev := events.Event()
			if ev.Data == "" {
				continue
			}
			if !p.handleEvent(ev.Type, ev.Data, yield, state) {
				return
			}
		}

		if err := sseErr(events.Err()); err != nil {
			yield(nil, err)
			return
		}

		// The body reached EOF with no error and no message_stop. Anthropic
		// sends message_stop to end a message, and it is the only place
		// StepCompleteEvent is emitted, so stopping here without it would
		// return no events and no error: llm.Agent would treat the step as
		// having produced nothing, report the task as a success, and the
		// reasoning and text the user watched stream in would exist only in
		// the display -- never saved, gone on reopen. A truncated task is worth
		// keeping, so this is surfaced as an error and left to llm.Agent, whose
		// failed-step path contributes the streamed blocks plus any completed
		// tool pairs to history.
		//
		// Not synthesizing a StepCompleteEvent here is deliberate: the stop
		// reason would be absent, and presenting a cut connection as a normally
		// finished task is what makes a retry believe the assistant concluded.
		// (OpenAI's parseStream does synthesize at EOF, which preserves content
		// but has the same honesty problem.)
		if !state.sawMessageStop {
			yield(nil, fmt.Errorf("anthropic stream ended before message_stop"))
		}
	}
}

// blockAccumulator remembers one open content block: what kind it is and, for a
// tool_use, its identity. Content itself is not held here — it reaches llm.Agent
// as deltas and is assembled there, so the record cannot depend on this provider
// having also kept a copy.
type blockAccumulator struct {
	blockType string // "text" | "thinking" | "tool_use"
	id        string // tool_use id (empty for text/thinking)
	name      string // tool_use name (empty for text/thinking)
	// emitted records that a delta has already opened this block's stream. A
	// block whose only content is its signature — a thinking block the model
	// answered with nothing, or a redacted one — has no delta of its own, and
	// the assembler refuses state for a block it never opened.
	emitted bool
}

// anthropicStreamState tracks accumulation state during streaming
// pendingClose is the fact that a block closed, before it is delivered: index,
// kind and call identity, never content.
type pendingClose struct {
	blockType string
	id        string
}

type anthropicStreamState struct {
	usage      llm.Usage
	stopReason string

	blocks map[int]*blockAccumulator // index → block still open

	// The server declares each block's index at content_block_start, and that
	// index order is the record's order. Closures are therefore delivered in
	// index order rather than in the order content_block_stop happens to
	// arrive: a boundary event decides both where a block sits in the persisted
	// record and, under --no-delta, where its window is created. Emitting on
	// arrival let a server that stopped block 1 before block 0 record the answer
	// ahead of the thinking that produced it — the ordering bug this protocol
	// layer exists to prevent, reintroduced from inside.
	pendingCloses  map[int]pendingClose
	started        []int
	closureEmitted map[int]bool

	// sawMessageStop records whether the terminal message_stop event arrived.
	// It is the only thing that ends an Anthropic message, and parseStream uses
	// its absence to tell "the server finished" from "the connection stopped".
	sawMessageStop bool
}

func (s *anthropicStreamState) createBlock(index int, blockType, id, name string) *blockAccumulator {
	if s.blocks == nil {
		s.blocks = make(map[int]*blockAccumulator)
	}
	s.blocks[index] = &blockAccumulator{
		blockType: blockType,
		id:        id,
		name:      name,
	}
	if s.started == nil || !s.hasStarted(index) {
		s.started = append(s.started, index)
	}
	return s.blocks[index]
}

func (s *anthropicStreamState) hasStarted(index int) bool {
	for _, i := range s.started {
		if i == index {
			return true
		}
	}
	return false
}

// queueCloseReturn records that a block closed and delivers whatever can now be
// delivered without cutting ahead of an earlier index. A block whose predecessor
// is still open waits; its content is already with llm.Agent, so nothing is
// buffered here but the fact of closure.
func (s *anthropicStreamState) queueCloseReturn(index int, c pendingClose, yield func(llm.StreamEvent, error) bool) bool {
	if s.pendingCloses == nil {
		s.pendingCloses = map[int]pendingClose{}
		s.closureEmitted = map[int]bool{}
	}
	s.pendingCloses[index] = c
	return s.deliverCloses(false, yield)
}

// deliverCloses emits queued closures in the order the server declared. With
// flushAll set (at message_stop) it delivers everything still pending, ascending:
// a server that never closes an early block must not strand the ones behind it.
func (s *anthropicStreamState) deliverCloses(flushAll bool, yield func(llm.StreamEvent, error) bool) bool {
	order := append([]int(nil), s.started...)
	sort.Ints(order)
	for _, i := range order {
		if s.closureEmitted[i] {
			continue
		}
		c, queued := s.pendingCloses[i]
		if !queued {
			if flushAll {
				continue // a block that never closed; nothing to deliver for it
			}
			return true // an earlier block is still open; stop to keep the order
		}
		key := anthropicBlockKey(i)
		var event llm.StreamEvent
		switch c.blockType {
		case anthropicBlockTypeToolCall:
			event = llm.ToolInputCompleteEvent{ID: c.id, Key: key, Position: i + 1}
		case anthropicBlockTypeText:
			event = llm.TextCompleteEvent{Key: key, Position: i + 1}
		case anthropicBlockTypeThinking, anthropicBlockTypeRedacted:
			event = llm.ReasoningCompleteEvent{Key: key, Position: i + 1}
		default:
			s.closureEmitted[i] = true
			continue
		}
		s.closureEmitted[i] = true
		if !yield(event, nil) {
			return false
		}
	}
	return true
}

// closeBlock retires an open block and reports what it was, which is all the
// boundary event needs to say. What the block contained is already with
// llm.Agent's assembler, delivered as deltas.
func (s *anthropicStreamState) closeBlock(index int) (blockType, id string, ok bool) {
	block, ok := s.blocks[index]
	if !ok {
		return "", "", false
	}
	delete(s.blocks, index)
	return block.blockType, block.id, true
}

func (s *anthropicStreamState) setUsage(inputTokens, outputTokens, cacheReadTokens, cacheCreationTokens int64) {
	s.usage = llm.Usage{
		CacheCreationTokens: cacheCreationTokens,
		CacheReadTokens:     cacheReadTokens,
		InputTokens:         inputTokens,
		OutputTokens:        outputTokens,
	}
}

func (s *anthropicStreamState) getUsage() llm.Usage {
	return s.usage
}

func (s *anthropicStreamState) setStopReason(reason string) {
	s.stopReason = reason
}

// anthropicBlockKey names a content block by the index the server declared for
// it in content_block_start. Unlike OpenAI, Anthropic numbers every block in
// one shared index space, so this number is given rather than invented here:
// it is unique within the message, known before any delta arrives, and stable
// for the block's whole life — the properties an identity key needs. A message
// may hold several thinking or text blocks, so a per-kind string would collide;
// the declared index is what keeps them apart.
func anthropicBlockKey(index int) string { return fmt.Sprintf("block:%d", index) }

// anthropicBlockStateData is the shape this provider stores in
// llm.ProtocolState.Data: which kind of thinking block the state belongs to,
// and its opaque payload.
type anthropicBlockStateData struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// anthropicBlockState wraps a signature or a redacted block's data as the
// protocol state of the thinking block it arrived on.
func anthropicBlockState(kind, value string) *llm.ProtocolState {
	data, _ := json.Marshal(anthropicBlockStateData{Kind: kind, Value: value})
	return &llm.ProtocolState{Protocol: protocol.ProtocolAnthropicMessages, Data: data}
}

// anthropicBlockStateOf reads back what anthropicBlockState wrote. A part whose
// state is absent, was written by another protocol, or does not decode is a part
// with no state of ours: replaying the text alone is what this provider did
// before the state existed, and it is the only thing it can do with a state it
// cannot read.
func anthropicBlockStateOf(part llm.ContentPart) (kind, value string, ok bool) {
	st := part.GetState()
	if st == nil || st.Protocol != protocol.ProtocolAnthropicMessages {
		return "", "", false
	}
	var d anthropicBlockStateData
	if err := json.Unmarshal(st.Data, &d); err != nil || d.Value == "" {
		return "", "", false
	}
	return d.Kind, d.Value, true
}

// ============================================================================
// Event Handlers
// ============================================================================

// handleEvent handles a single SSE event. Returns false if iteration should stop.
func (p *AnthropicProvider) handleEvent(eventType, data string, yield func(llm.StreamEvent, error) bool, state *anthropicStreamState) bool {
	switch eventType {
	case "message_start":
		event, ok := unmarshalSSE[anthropicSSEMessageStart](data, yield)
		if !ok {
			return false
		}
		p.mergeUsage(event.Message.Usage, state)

	case "content_block_start":
		return p.handleContentBlockStart(data, yield, state)

	case "content_block_delta":
		event, ok := unmarshalSSE[anthropicSSEContentBlockDelta](data, yield)
		if !ok {
			return false
		}
		return p.handleContentDelta(event.Index, event.Delta, yield, state)

	case "content_block_stop":
		event, ok := unmarshalSSE[anthropicSSEContentBlockStop](data, yield)
		if !ok {
			return false
		}
		return p.handleContentBlockStop(event.Index, yield, state)

	case "message_delta":
		return p.handleMessageDeltaEvent(data, yield, state)

	case "message_stop":
		event, ok := unmarshalSSE[anthropicSSEMessageStop](data, yield)
		if !ok {
			return false
		}
		p.mergeUsage(event.Usage, state)
		state.sawMessageStop = true
		// Release any closure still held back by a block that never closed.
		// A consumer that stopped there has stopped: report it to the caller
		// instead of carrying on with a stream nobody is reading, and do not
		// yield the step's completion to it either — a yield after the consumer
		// said stop is an iteration that was canceled, and the range it is
		// iterating panics on the second one.
		if !state.deliverCloses(true, yield) {
			return false
		}
		return yield(llm.StepCompleteEvent{
			Usage:      state.getUsage(),
			StopReason: state.stopReason,
		}, nil)

	case "ping":
		// Ignore

	case anthropicEventTypeError:
		return p.handleSSEError(data, yield)
	}

	return true
}

// handleContentBlockStart handles content_block_start events.
func (p *AnthropicProvider) handleContentBlockStart(data string, yield func(llm.StreamEvent, error) bool, state *anthropicStreamState) bool {
	event, ok := unmarshalSSE[anthropicSSEContentBlockStart](data, yield)
	if !ok {
		return false
	}
	state.createBlock(event.Index, event.ContentBlock.Type, event.ContentBlock.ID, event.ContentBlock.Name)
	switch event.ContentBlock.Type {
	case anthropicBlockTypeToolCall:
		if !yield(llm.ToolInputStartEvent{
			ID:       event.ContentBlock.ID,
			Name:     event.ContentBlock.Name,
			Key:      anthropicBlockKey(event.Index),
			Position: event.Index + 1,
		}, nil) {
			return false
		}
	case anthropicBlockTypeRedacted:
		// The whole block arrives here and it has no text at all, so the empty
		// delta is what opens its block and the state is the block.
		key, position := anthropicBlockKey(event.Index), event.Index+1
		if !yield(llm.ReasoningDeltaEvent{Key: key, Position: position}, nil) {
			return false
		}
		if state.blocks[event.Index] != nil {
			state.blocks[event.Index].emitted = true
		}
		if !yield(llm.BlockStateEvent{
			Key:      key,
			Position: position,
			State:    anthropicBlockState(anthropicStateRedacted, event.ContentBlock.Data),
		}, nil) {
			return false
		}
	}
	return true
}

// handleContentDelta handles content block delta events.
//
// The index is the content block index from the Anthropic API. Blocks can
// interleave (e.g. thinking[0], text[1], thinking[2], tool_use[3]), so the
// index is critical for the adapter to distinguish multiple blocks of the
// same type within a single step.
func (p *AnthropicProvider) handleContentDelta(index int, delta anthropicSSEDelta, yield func(llm.StreamEvent, error) bool, state *anthropicStreamState) bool {
	block, ok := state.blocks[index]
	if !ok {
		return true
	}
	switch delta.Type {
	case anthropicDeltaTypeText:
		if !yield(llm.TextDeltaEvent{Delta: delta.Text, Key: anthropicBlockKey(index), Position: index + 1}, nil) {
			return false
		}
	case anthropicDeltaTypeThinking:
		block.emitted = true
		if !yield(llm.ReasoningDeltaEvent{Delta: delta.Thinking, Key: anthropicBlockKey(index), Position: index + 1}, nil) {
			return false
		}
	case anthropicDeltaTypeSignature:
		// The signature is the block's protocol state, not its content: it is
		// recorded on the part and reaches no adapter. A thinking block that
		// streamed no text (or was redacted) has no block yet to attach it to.
		if delta.Signature != "" {
			if !block.emitted {
				block.emitted = true
				if !yield(llm.ReasoningDeltaEvent{Key: anthropicBlockKey(index), Position: index + 1}, nil) {
					return false
				}
			}
			if !yield(llm.BlockStateEvent{
				Key:      anthropicBlockKey(index),
				Position: index + 1,
				State:    anthropicBlockState(anthropicStateSignature, delta.Signature),
			}, nil) {
				return false
			}
		}
	case anthropicDeltaTypeInputJSON:
		if !yield(llm.ToolInputDeltaEvent{ID: block.id, Delta: delta.PartialJSON, Key: anthropicBlockKey(index), Position: index + 1}, nil) {
			return false
		}
	}
	return true
}

// handleContentBlockStop handles content_block_stop events
func (p *AnthropicProvider) handleContentBlockStop(index int, yield func(llm.StreamEvent, error) bool, state *anthropicStreamState) bool {
	blockType, id, existed := state.closeBlock(index)
	if !existed {
		// A stop for a block the server never opened declares the end of
		// nothing; llm.Agent has no such block and would ignore it anyway.
		return true
	}
	// Queued rather than emitted: the closure's position in the sequence is the
	// server's declared index, not the accident of when its stop event arrived.
	return state.queueCloseReturn(index, pendingClose{blockType: blockType, id: id}, yield)
}

// handleMessageDeltaEvent handles "message_delta" SSE events.
func (p *AnthropicProvider) handleMessageDeltaEvent(data string, yield func(llm.StreamEvent, error) bool, state *anthropicStreamState) bool {
	event, ok := unmarshalSSE[anthropicSSEMessageDelta](data, yield)
	if !ok {
		return false
	}
	if !p.handleStopReason(event.Delta.StopReason, yield, state) {
		return false
	}
	p.mergeUsage(event.Usage, state)
	return true
}

// handleSSEError handles "error" SSE events.
func (p *AnthropicProvider) handleSSEError(data string, yield func(llm.StreamEvent, error) bool) bool {
	event, ok := unmarshalSSE[anthropicSSEError](data, yield)
	if !ok {
		return false
	}
	if event.Error.Message != "" {
		yield(nil, fmt.Errorf("API error: %s", event.Error.Message))
	} else {
		yield(nil, fmt.Errorf("unknown API error"))
	}
	return false
}

// handleStopReason validates the stop reason and updates state.
func (p *AnthropicProvider) handleStopReason(stopReason string, yield func(llm.StreamEvent, error) bool, state *anthropicStreamState) bool {
	if stopReason == "" {
		return true
	}
	if stopReason == "refusal" {
		yield(nil, fmt.Errorf("model refused to respond: content policy violation"))
		return false
	}
	valid := stopReason == "end_turn" || stopReason == stopReasonMaxTokens ||
		stopReason == "stop_sequence" || stopReason == stopReasonToolUse || stopReason == "pause_turn"
	if !valid {
		yield(nil, fmt.Errorf("stream finished with unexpected stop reason: %s", stopReason))
		return false
	}
	state.setStopReason(stopReason)
	return true
}

// mergeUsage merges partial usage data from an SSE event into the current state.
func (p *AnthropicProvider) mergeUsage(usage anthropicUsage, state *anthropicStreamState) {
	current := state.getUsage()
	if usage.InputTokens != nil {
		current.InputTokens = *usage.InputTokens
	}
	if usage.OutputTokens != nil {
		current.OutputTokens = *usage.OutputTokens
	}
	if usage.CacheReadTokens != nil {
		current.CacheReadTokens = *usage.CacheReadTokens
	}
	if usage.CreationTokens != nil {
		current.CacheCreationTokens = *usage.CreationTokens
	}
	state.setUsage(current.InputTokens, current.OutputTokens, current.CacheReadTokens, current.CacheCreationTokens)
}

// ============================================================================
// Generic SSE Unmarshaling Helper
// ============================================================================

// unmarshalSSE is a generic helper that unmarshals SSE event data into a typed struct.
// On error, it yields the error and returns the zero value with ok=false.
func unmarshalSSE[T any](data string, yield func(llm.StreamEvent, error) bool) (T, bool) {
	var event T
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		var zero T
		yield(nil, fmt.Errorf("failed to parse SSE event: %w", err))
		return zero, false
	}
	return event, true
}

// ============================================================================
// Message Conversion (Anthropic wire format)
// ============================================================================

// groupForAnthropic groups consecutive parts by their Anthropic wire role.
//
// It differs from llm.GroupByRole (which OpenAI uses) in one place: a tool
// result and a user text part both belong to a single "user" message on Anthropic,
// so they are grouped together. GroupByRole would split them, emitting two
// consecutive user messages — invalid for the Messages API, and exactly the
// shape produced when a mid-task summarization prompt lands right after a tool
// result.
//
// Within the merged chunk the order is preserved, so a tool_result block still
// precedes the text block, which is what Anthropic requires.
func groupForAnthropic(contents []llm.ContentPart) [][]llm.ContentPart {
	wireRole := func(r llm.MessageRole) llm.MessageRole {
		if r == llm.RoleTool {
			return llm.RoleUser
		}
		return r
	}
	if len(contents) == 0 {
		return nil
	}
	var chunks [][]llm.ContentPart
	i := 0
	for i < len(contents) {
		role := wireRole(contents[i].GetRole())
		j := i
		for j < len(contents) && wireRole(contents[j].GetRole()) == role {
			j++
		}
		chunks = append(chunks, contents[i:j])
		i = j
	}
	return chunks
}

// anthropicConvertContents converts domain ContentParts to Anthropic wire format.
// Groups consecutive same-role parts into API messages.
//
// Wire-format mappings:
//   - llm.TextPart       → anthropicContentBlock{Type: "text"}
//   - llm.ReasoningPart  → anthropicContentBlock{Type: "thinking"}  (domain "reasoning" → wire "thinking")
//   - llm.ToolInputPart   → anthropicContentBlock{Type: "tool_use"}
//   - llm.ToolOutputPart → anthropicContentBlock{Type: "tool_result"} (role remapped to "user")
func anthropicConvertContents(contents []llm.ContentPart) []anthropicMessage {
	chunks := groupForAnthropic(contents)
	if len(chunks) == 0 {
		return nil
	}

	apiMessages := make([]anthropicMessage, 0, len(chunks))

	for _, chunk := range chunks {
		role := chunk[0].GetRole()

		apiMsg := anthropicMessage{
			Role:    string(role),
			Content: make([]anthropicContentBlock, 0, len(chunk)),
		}

		// In Anthropic API, tool results must be in a "user" role message
		if role == llm.RoleTool {
			apiMsg.Role = wireRoleUser
		}

		for _, part := range chunk {
			if block := anthropicPartToBlock(part); block != nil {
				apiMsg.Content = append(apiMsg.Content, *block)
			}
		}

		apiMessages = append(apiMessages, apiMsg)
	}

	return apiMessages
}

// anthropicPartToBlock converts a domain ContentPart to an Anthropic content block.
// Returns nil for unsupported parts.
//
// Recursion: When handling ToolOutputPart, the function calls itself for each
// sub-part in the result's Content slice. This allows tool results containing
// ImagePart, TextPart, etc. to be serialized as nested content blocks inside
// the tool_result block — matching Anthropic's wire format where
// tool_result.content is an array of content blocks (text, image, etc.).
func anthropicPartToBlock(part llm.ContentPart) *anthropicContentBlock {
	switch v := part.(type) {
	case *llm.TextPart:
		return &anthropicContentBlock{
			Type: anthropicBlockTypeText,
			Text: v.Text,
		}
	case *llm.ImagePart:
		if !llm.FetchableMediaURI(v.URI) {
			return anthropicUnretrievableMediaBlock("image", v.URI)
		}
		return anthropicMediaBlock(anthropicBlockTypeImage, v.URI)
	case *llm.VideoPart, *llm.AudioPart:
		// No native block exists for these — see anthropicUnsupportedMediaBlock.
		return anthropicUnsupportedMediaBlock(part)
	case *llm.DocumentPart:
		if !llm.FetchableMediaURI(v.URI) {
			return anthropicUnretrievableMediaBlock("document", v.URI)
		}
		return anthropicMediaBlock(anthropicBlockTypeDocument, v.URI)
	case *llm.ReasoningPart:
		return anthropicReasoningBlock(v)
	case *llm.ToolInputPart:
		return &anthropicContentBlock{
			Type:  anthropicBlockTypeToolCall,
			ID:    v.ID,
			Name:  v.Name,
			Input: v.Input,
		}
	case *llm.ToolOutputPart:
		block := &anthropicContentBlock{
			Type:       anthropicBlockTypeToolResult,
			ToolCallID: v.ID,
			IsError:    v.IsError,
		}
		// Recursively convert each sub-part to an Anthropic content block.
		// This handles TextPart → text block, ImagePart → image block, etc.
		// via the same anthropicPartToBlock function, enabling nested content
		// inside tool_result (e.g. text + image in a single tool result).
		blocks := make([]anthropicContentBlock, 0, len(v.Output))
		for _, part := range v.Output {
			if b := anthropicPartToBlock(part); b != nil {
				blocks = append(blocks, *b)
			}
		}
		if len(blocks) == 1 && blocks[0].Type == anthropicBlockTypeText {
			// Single text block: use string for backward compat with simpler wire format
			block.Content = blocks[0].Text
		} else {
			// Multiple blocks or non-text: use array format (supports images)
			block.Content = blocks
		}
		return block
	}
	return nil
}

// anthropicReasoningBlock is what a reasoning part replays as: a thinking block
// carrying the text, plus the state the API issued for it — a signature on that
// block, or a redacted_thinking block whose whole body is the data it arrived
// with. A thinking block replayed without its signature is refused by the API,
// so the state is part of the block, not decoration.
func anthropicReasoningBlock(part *llm.ReasoningPart) *anthropicContentBlock {
	text := part.Text
	block := &anthropicContentBlock{
		Type:     anthropicBlockTypeThinking,
		Thinking: &text,
	}
	kind, value, ok := anthropicBlockStateOf(part)
	if !ok {
		return block
	}
	switch kind {
	case anthropicStateSignature:
		block.Signature = value
	case anthropicStateRedacted:
		return &anthropicContentBlock{Type: anthropicBlockTypeRedacted, Data: value}
	}
	return block
}

// anthropicMediaBlock builds an anthropicContentBlock for the media types this
// API accepts as blocks: image and document. Accepts both data URIs and plain
// URLs. Video and audio never reach here — see anthropicUnsupportedMediaBlock.
func anthropicMediaBlock(blockType, uri string) *anthropicContentBlock {
	if mediaType, b64, ok := llm.ParseDataURI(uri); ok {
		return &anthropicContentBlock{
			Type: blockType,
			Source: &anthropicImageSource{
				Type:      "base64",
				MediaType: mediaType,
				Data:      b64,
			},
		}
	}
	// Plain URL — use as-is.
	return &anthropicContentBlock{
		Type: blockType,
		Source: &anthropicImageSource{
			Type: "url",
			URL:  uri,
		},
	}
}

// anthropicUnretrievableMediaBlock is the text placeholder for media whose URI
// this API cannot retrieve. A native image/document block carries the URI as a
// url source, and only data: and http(s): can be fetched, so a bare path, a
// file: URI or an empty string would fail the whole request instead of one
// block — and, being persisted history, every later task with it.
//
// The wording follows anthropicUnsupportedMediaBlock for the same reason: it
// must read as "you did not receive this", never as "a result came back", or
// the model describes media it never perceived.
func anthropicUnretrievableMediaBlock(kind, uri string) *anthropicContentBlock {
	where := uri
	if where == "" {
		where = "no URI"
	}
	return &anthropicContentBlock{
		Type: anthropicBlockTypeText,
		Text: fmt.Sprintf(
			"[Unreadable %s at %s: this API can only retrieve a data: or http(s): URI, so the content was NOT delivered to you and you have not perceived it. Do not describe or quote it.]",
			kind, where),
	}
}

// anthropicUnsupportedMediaBlock degrades media that has no content block in
// the Messages API (video, audio) into a text block.
//
// Sending the native block is not a partial failure — the API rejects the
// entire request — so before this existed, a model that called read_file on a
// clip broke its own next task rather than merely losing an attachment. And
// read_file advertises that it handles video and audio, so the model is
// actively invited to do this.
//
// The wording is the load-bearing part. A terse "[video unsupported]" note
// reads to a model as "I asked for the file and a result came back", so it
// will happily describe media it never received. The text therefore states
// flatly that nothing was delivered, and names the workaround that does work
// on this protocol.
//
// The base64 payload is deliberately excluded: it is usually the largest thing
// in the conversation, and echoing it into a text block would bill every
// following task for bytes no model can use.
func anthropicUnsupportedMediaBlock(part llm.ContentPart) *anthropicContentBlock {
	var kind, uri, remedy string
	switch v := part.(type) {
	case *llm.VideoPart:
		kind, uri = "video", v.URI
		remedy = "To inspect it, extract a frame as an image (e.g. ffmpeg via execute_command)."
	case *llm.AudioPart:
		kind, uri = "audio", v.URI
		remedy = "To inspect it, transcribe it to text (e.g. an available CLI via execute_command)."
	default:
		return nil
	}

	desc := kind
	if mediaType, _, ok := llm.ParseDataURI(uri); ok {
		desc += " (" + mediaType + ")"
	} else {
		desc += " at " + uri
	}
	return &anthropicContentBlock{
		Type: anthropicBlockTypeText,
		Text: fmt.Sprintf(
			"[Unreadable %s: this API has no %s input block, so the content was NOT delivered to you and you have not perceived it. Do not describe or quote it. %s]",
			desc, kind, remedy),
	}
}
