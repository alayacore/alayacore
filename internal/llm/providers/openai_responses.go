package providers

// Responses Provider Gotchas:
//
// 1. STATELESS BY CONSTRUCTION: store:false is sent on every request and the
//    conversation lives here, not on the server — previous_response_id and the
//    conversations API are never used. That is the whole premise of this agent,
//    and it is also what makes a stored response an input: the history is rebuilt
//    from the record each step, so a server-side copy would be a second one.
//
// 2. THE REASONING ITEM IS THE STATE: store:false costs the server's memory of
//    what the model thought. It comes back only as the reasoning item it was
//    issued — id plus encrypted_content — sent back on the next request. That
//    item rides the record as the part's protocol state; its display channels
//    (summary, content) are what the part already holds as its text and are not
//    stored a second time (openAIResponsesItemState). A reasoning part with no state
//    is left out of the request: the item is the server's opaque object (the
//    only thing the API renders as earlier reasoning), and the text the part
//    holds is its display summary, not a replay of it.
//
// 3. A TOOL CALL HAS TWO IDS: `id` names the item, `call_id` pairs the call with
//    its output. Only `call_id` is the correlation — the same rule Chat
//    Completions states with `tool_call_id`.
//
// 4. MEDIA: image, file and audio have native content items; video does not (it
//    is a reference to an uploaded file or a client-side frame read) and is
//    degraded, as Anthropic degrades audio and video. A tool result carries its
//    media natively — `function_call_output.output` takes content items — so
//    nothing is promoted onto a follow-up message the way Chat Completions needs.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"strings"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/sse"
)

// ============================================================================
// Wire types
// ============================================================================

// openAIResponsesContentItem is one content part of an input message or of a tool
// result's output. One struct for the four kinds: Type selects which field is
// meaningful, as a content item does everywhere else in this tree.
type openAIResponsesContentItem struct {
	Type     string `json:"type"` // input_text | input_image | input_file | input_audio
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	// Filename is required whenever FileData is sent: bare file_data has no
	// other way to carry the file type, and the API answers 400 Missing
	// required parameter without it. The OpenAPI schema's required list names
	// only type, which is why the field can look unused — do not drop it;
	// TestOpenAIResponsesInlineDocumentCarriesTheRequiredFilename pins it.
	Filename string `json:"filename,omitempty"`
	FileData string `json:"file_data,omitempty"`
	FileURL  string `json:"file_url,omitempty"`
	AudioURL string `json:"audio_url,omitempty"`
}

type openAIResponsesMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // string for an assistant message, []openAIResponsesContentItem otherwise
	Type    string `json:"type,omitempty"`
}

type openAIResponsesFunctionCall struct {
	Type      string `json:"type"` // function_call
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAIResponsesFunctionCallOutput struct {
	Type   string `json:"type"` // function_call_output
	CallID string `json:"call_id"`
	Output any    `json:"output"` // string, or []openAIResponsesContentItem
}

type openAIResponsesTool struct {
	Type        string          `json:"type"` // function
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	// Strict is stated rather than left out: omitted, the API picks strict when
	// the schema happens to be compatible and non-strict otherwise, so the same
	// model.conf would be sent two different ways depending on a schema's shape.
	Strict bool `json:"strict"`
}

// The item kinds this provider records. A Response output list may hold others
// (a built-in tool call); those have no part type here and are left out.
const (
	openAIResponsesItemMessage      = "message"
	openAIResponsesItemReasoning    = "reasoning"
	openAIResponsesItemFunctionCall = "function_call"
)

// The two reasoning channels this wire has. The summary is what the API produces
// when the request asks for one (`reasoning: {"summary": "auto"|"concise"|"detailed"}`)
// and is the one a user reads; the raw reasoning text is what some endpoints send
// instead. Both carry the same thinking, so the first channel to speak for an item
// owns it and the other is ignored for that item — reading both would draw it
// twice.
const (
	openAIResponsesReasoningSummary = "summary"
	openAIResponsesReasoningText    = "text"
)

// openAIResponsesSSEItem is the item inside output_item.added / output_item.done. Only
// the identity is read here: the arguments arrive as deltas and the reasoning
// item's body is kept as raw JSON, because the state it becomes is the item's
// fields — trimmed of display text (openAIResponsesItemState), not re-encoded through
// a struct that would know more about the item than this wire does.
type openAIResponsesSSEItem struct {
	Type   string `json:"type"` // message | reasoning | function_call
	ID     string `json:"id"`
	CallID string `json:"call_id"`
	Name   string `json:"name"`
}

type openAIResponsesSSEOutputItem struct {
	OutputIndex int             `json:"output_index"`
	Item        json.RawMessage `json:"item"`
}

type openAIResponsesSSEDelta struct {
	Type        string `json:"type"`
	ItemID      string `json:"item_id"`
	OutputIndex int    `json:"output_index"`
	Delta       string `json:"delta"`
}

// openAIResponsesSSETerminal is the payload of response.completed / response.incomplete
// / response.failed.
type openAIResponsesSSETerminal struct {
	Type     string `json:"type"`
	Response struct {
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Usage openAIResponsesUsage `json:"usage"`
	} `json:"response"`
}

// openAIResponsesUsage is the usage the Responses API reports. Both totals include
// their details — `input_tokens` counts the cached tokens and `output_tokens`
// counts the reasoning tokens — while llm.Usage's buckets are disjoint, so the
// cached count is subtracted out before it is stored (docs/context-tracking.md).
type openAIResponsesUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	InputTokensDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type openAIResponsesSSEError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ============================================================================
// Responses Provider
// ============================================================================

type OpenAIResponsesProvider struct {
	baseProvider
}

// NewOpenAIResponses creates a Responses provider from a BaseConfig.
func NewOpenAIResponses(cfg BaseConfig) (*OpenAIResponsesProvider, error) {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.openai.com/v1"
	}
	p := &OpenAIResponsesProvider{}
	p.setBaseConfig(cfg, "gpt-4o")
	if p.apiKey == "" {
		return nil, fmt.Errorf("API key is required")
	}
	return p, nil
}

// StreamMessages streams one step from the Responses API.
func (p *OpenAIResponsesProvider) StreamMessages(
	ctx context.Context,
	contents []llm.ContentPart,
	tools []llm.ToolDefinition,
	systemPrompt string,
	extraSystemPrompt string,
) (iter.Seq2[llm.StreamEvent, error], error) {
	// The same send-time net the other providers run: images that cannot be
	// decoded become a text note rather than a rejected request (media_fit.go).
	contents = llm.FitImagesForSend(contents)

	body := p.mergeReasoningConfig(map[string]any{
		"model":  p.model,
		"input":  openAIResponsesConvertContents(contents),
		"stream": true,
		// The conversation is this client's. Storing a copy server-side would be
		// a second history to keep in step — and the default is to store.
		"store": false,
		// Without it the reasoning item comes back with no encrypted content,
		// and a stateless replay has nothing to send: the model's own thinking
		// is the one thing the record cannot recompute.
		"include": []string{"reasoning.encrypted_content"},
	})
	if system := joinSystemPrompts(systemPrompt, extraSystemPrompt); system != "" {
		body["instructions"] = system
	}
	if p.maxTokens > 0 {
		body["max_output_tokens"] = p.maxTokens
	}
	if len(tools) > 0 {
		apiTools := make([]openAIResponsesTool, 0, len(tools))
		for _, tool := range tools {
			apiTools = append(apiTools, openAIResponsesTool{
				Type:        "function",
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  tool.Schema,
			})
		}
		body["tools"] = apiTools
		// Same field and same inversion as Chat Completions: the config spells
		// the option negatively so its absent form is the old behavior, and this
		// wire names it positively. Sent whenever tools are, never omitted.
		body["parallel_tool_calls"] = !p.serialToolCalls
	}

	req, err := p.buildRequest(ctx, "/responses", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.apiKey)

	bodyReader, err := p.doRequest(req)
	if err != nil {
		return nil, err
	}

	return p.parseStream(bodyReader), nil
}

// SetReasoningConfigs stores per-level provider wire-format JSON merged into the
// request body at the level BaseConfig.ReasoningLevel currently holds.
func (p *OpenAIResponsesProvider) SetReasoningConfigs(configs map[int]json.RawMessage) {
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
// Domain → wire
// ============================================================================

// openAIResponsesConvertContents turns the record into the input item list.
//
// A run of user parts becomes one message carrying its content items, a run of
// tool results becomes one function_call_output each, and an assistant run
// becomes, in order, whatever each part is: a reasoning item (only when the part
// carries the state the API issued — a reasoning item is the server's opaque
// object, and the part's text is display, so a part with no state has nothing to
// send and is left out), a message for the text, a function_call for a tool
// call.
func openAIResponsesConvertContents(contents []llm.ContentPart) []any {
	items := make([]any, 0, len(contents))
	var userContent []openAIResponsesContentItem

	flushUser := func() {
		if len(userContent) == 0 {
			return
		}
		items = append(items, openAIResponsesMessage{Role: wireRoleUser, Content: userContent})
		userContent = nil
	}

	for _, part := range contents {
		if part.GetRole() == llm.RoleUser {
			if c, ok := openAIResponsesUserContent(part); ok {
				userContent = append(userContent, c)
			}
			continue
		}
		flushUser()
		switch v := part.(type) {
		case *llm.TextPart:
			items = append(items, openAIResponsesMessage{Role: "assistant", Content: v.Text})
		case *llm.ReasoningPart:
			if item := openAIResponsesReasoningItem(part); item != nil {
				items = append(items, item)
			}
		case *llm.ToolInputPart:
			items = append(items, openAIResponsesFunctionCall{
				Type:      openAIResponsesItemFunctionCall,
				CallID:    v.ID,
				Name:      v.Name,
				Arguments: string(v.Input),
			})
		case *llm.ToolOutputPart:
			items = append(items, openAIResponsesFunctionCallOutput{
				Type:   "function_call_output",
				CallID: v.ID,
				Output: openAIResponsesToolOutput(v),
			})
		}
	}
	flushUser()
	return items
}

// openAIResponsesUserContent maps one user part to its content item. A kind the API
// has no item for (video) and a URI it cannot reach degrade to a text note that
// says so — the same rule the other providers follow, because the alternative is
// a request that fails whole and keeps failing, the part being history.
func openAIResponsesUserContent(part llm.ContentPart) (openAIResponsesContentItem, bool) {
	switch v := part.(type) {
	case *llm.TextPart:
		return openAIResponsesContentItem{Type: "input_text", Text: v.Text}, true
	case *llm.ImagePart:
		if !llm.FetchableMediaURI(v.URI) {
			return openAIResponsesContentItem{Type: "input_text", Text: openAIResponsesNotDeliveredNote(part, "this API fetches only a data: or http(s) URI")}, true
		}
		return openAIResponsesContentItem{Type: "input_image", ImageURL: v.URI}, true
	case *llm.DocumentPart:
		return openAIResponsesDocumentItem(part, v.URI), true
	case *llm.AudioPart:
		if _, _, ok := llm.ParseDataURI(v.URI); !ok {
			// input_audio takes a base64 data URL or an uploaded file id; a remote
			// URL is not fetched for audio.
			return openAIResponsesContentItem{Type: "input_text", Text: openAIResponsesNotDeliveredNote(part, "this API takes audio as an inline base64 data URL only")}, true
		}
		return openAIResponsesContentItem{Type: "input_audio", AudioURL: v.URI}, true
	case *llm.VideoPart:
		return openAIResponsesContentItem{Type: "input_text", Text: openAIResponsesNotDeliveredNote(part, "this API has no inline video item (video is a file reference or a client-side frame read)")}, true
	}
	return openAIResponsesContentItem{}, false
}

// openAIResponsesDocumentItem maps a document: inline base64 as `file_data`, a remote
// URL as `file_url`, and nothing else — the same fetchability gate as every
// other media block.
//
// The inline path carries a filename the API requires: the type of bare file_data
// is taken from the name, and a request without one is rejected with 400
// Missing required parameter. DocumentPart has only the URI, so the name is
// derived from the data URI's media type.
func openAIResponsesDocumentItem(part llm.ContentPart, uri string) openAIResponsesContentItem {
	if mediaType, b64, ok := llm.ParseDataURI(uri); ok {
		return openAIResponsesContentItem{Type: "input_file", Filename: openAIResponsesDocumentFilename(mediaType), FileData: b64}
	}
	if llm.FetchableMediaURI(uri) {
		return openAIResponsesContentItem{Type: "input_file", FileURL: uri}
	}
	return openAIResponsesContentItem{Type: "input_text", Text: openAIResponsesNotDeliveredNote(part, "this API fetches only a data: or http(s) URI")}
}

// openAIResponsesDocumentExtensions maps the media types a DocumentPart's data URI
// can carry onto the extension the API reads the file type from. The list
// covers the document, text and office types the Responses file-input guide
// accepts; anything else still gets a filename, just without an extension.
var openAIResponsesDocumentExtensions = map[string]string{
	"application/json":              ".json",
	"application/msword":            ".doc",
	"application/pdf":               ".pdf",
	"application/rtf":               ".rtf",
	"application/vnd.ms-excel":      ".xls",
	"application/vnd.ms-powerpoint": ".ppt",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   ".docx",
	"application/xml": ".xml",
	"text/csv":        ".csv",
	"text/html":       ".html",
	"text/markdown":   ".md",
	"text/plain":      ".txt",
	"text/rtf":        ".rtf",
	"text/xml":        ".xml",
}

func openAIResponsesDocumentFilename(mediaType string) string {
	if ext, ok := openAIResponsesDocumentExtensions[mediaType]; ok {
		return "document" + ext
	}
	return "document"
}

// openAIResponsesToolOutput is a function call's output: the tool's text, or — when the
// result carries media — an array of content items, which is what this wire
// takes where Chat Completions takes a string alone.
func openAIResponsesToolOutput(v *llm.ToolOutputPart) any {
	items := make([]openAIResponsesContentItem, 0, len(v.Output))
	hasMedia := false
	var text strings.Builder
	for _, p := range v.Output {
		c, ok := openAIResponsesUserContent(p)
		if !ok {
			continue
		}
		if c.Type != "input_text" {
			hasMedia = true
		}
		text.WriteString(c.Text)
		items = append(items, c)
	}
	if !hasMedia {
		out := text.String()
		if v.IsError {
			// This wire has no is_error on a tool result either; the failure is
			// marked in the text, as Chat Completions marks it (see openai_chat_completions.go).
			out = "Error: " + out
		}
		return out
	}
	if v.IsError {
		// The media form is a content-item array, not the string that carries
		// the "Error: " prefix — so the marker has to be an item too. Without
		// it a failed result carrying media reached the model looking like a
		// successful one (the one bit a tool failure has nowhere else to go on
		// this wire).
		if len(items) > 0 && items[0].Type == "input_text" {
			items[0].Text = "Error: " + items[0].Text
		} else {
			items = append([]openAIResponsesContentItem{{Type: "input_text", Text: "Error: "}}, items...)
		}
	}
	return items
}

// openAIResponsesNotDeliveredNote is what a media part says when it cannot go out as a
// content item: what the media is, why it cannot, and that nothing was
// perceived. The last clause is the substance — a bare label reads to a model as
// "a file came back", and it will describe what it never received.
func openAIResponsesNotDeliveredNote(part llm.ContentPart, reason string) string {
	return "[" + openAIResponsesMediaLabel(part) + "] — " + reason +
		", so the content was NOT delivered to you and you have not perceived it. Do not describe or quote it."
}

func openAIResponsesMediaLabel(part llm.ContentPart) string {
	switch v := part.(type) {
	case *llm.ImagePart:
		return "Image (" + openAIResponsesMediaType(v.URI) + ")"
	case *llm.DocumentPart:
		return "Document (" + openAIResponsesMediaType(v.URI) + ")"
	case *llm.AudioPart:
		return "Audio (" + openAIResponsesMediaType(v.URI) + ")"
	case *llm.VideoPart:
		return "Video (" + openAIResponsesMediaType(v.URI) + ")"
	}
	return "Media"
}

func openAIResponsesMediaType(uri string) string {
	if mediaType, _, ok := llm.ParseDataURI(uri); ok {
		return mediaType
	}
	return "remote"
}

// openAIResponsesItemState wraps a reasoning item as the part's protocol state.
//
// The state is what the API needs back — the item's id and its encrypted
// payload, plus the rest of the item as it was issued. Its display channels are
// not part of that: `summary` and `content` carry the same thinking the part
// already holds as its text, so keeping the item whole would put a second copy
// of it in the session file and on every later request. See openAIResponsesReplayItem
// for when the item is kept as issued instead.
func openAIResponsesItemState(item json.RawMessage) *llm.ProtocolState {
	if len(item) == 0 || !json.Valid(item) {
		return nil
	}
	return &llm.ProtocolState{Protocol: protocol.ProtocolOpenAIResponses, Data: openAIResponsesReplayItem(item)}
}

// openAIResponsesReplayItem returns the reasoning item as the state keeps it.
//
// With a complete replay payload on the item (an id and a non-empty
// encrypted_content), the display channels are dropped — `content` removed,
// `summary` emptied — and every other field is kept as issued, unknown ones
// included: what the API accepted on the item is what goes back, minus the text
// the part already carries.
//
// Without that payload the text is all the item has to replay — an item with no
// encrypted content is not something this client can strip without emptying it
// of the only thing it holds — so the item is kept byte for byte.
func openAIResponsesReplayItem(item json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(item, &fields); err != nil {
		return item
	}
	var id, encrypted string
	if err := json.Unmarshal(fields["id"], &id); err != nil || id == "" {
		return item
	}
	if err := json.Unmarshal(fields["encrypted_content"], &encrypted); err != nil || encrypted == "" {
		return item
	}
	delete(fields, "content")
	if _, ok := fields["summary"]; ok {
		fields["summary"] = json.RawMessage("[]")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		return item
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

// openAIResponsesReasoningItem returns the reasoning item a part replays as, or nil.
//
// What the state holds is what goes back, byte for byte: the item was trimmed
// once, when it arrived (openAIResponsesItemState), and nothing here decides what to
// send. A part whose state is absent, or was written by another protocol, has
// nothing to send: a reasoning item is the server's opaque object, and the text
// the part holds is its display summary, not a replay of it.
func openAIResponsesReasoningItem(part llm.ContentPart) json.RawMessage {
	st := part.GetState()
	if st == nil || st.Protocol != protocol.ProtocolOpenAIResponses {
		return nil
	}
	if len(st.Data) == 0 || !json.Valid(st.Data) {
		return nil
	}
	return st.Data
}

// ============================================================================
// SSE Stream Parsing
// ============================================================================

// openAIResponsesBlock is one output item being streamed.
type openAIResponsesBlock struct {
	kind     string // message | reasoning | function_call
	key      string
	position int
	callID   string
	// emitted records that a content delta has already opened this block in the
	// assembler. A reasoning item can arrive with no summary text at all, and
	// its state still has to reach the record.
	emitted bool
	// channel is the reasoning channel this block is being read from, fixed by
	// the first one that speaks for it (see openAIResponsesReasoningSummary).
	channel string
}

type openAIResponsesStreamState struct {
	usage      llm.Usage
	stopReason string
	terminal   bool
	toolCalled bool
	blocks     map[int]*openAIResponsesBlock
}

func (s *openAIResponsesStreamState) blockAt(index int) *openAIResponsesBlock {
	if s.blocks == nil {
		s.blocks = map[int]*openAIResponsesBlock{}
	}
	b, ok := s.blocks[index]
	if !ok {
		return nil
	}
	return b
}

func openAIResponsesItemKey(index int) string {
	return fmt.Sprintf("item:%d", index)
}

// parseStream returns an iterator that yields events from the Responses stream.
func (p *OpenAIResponsesProvider) parseStream(reader io.Reader) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		defer func() {
			if closer, ok := reader.(io.Closer); ok {
				_ = closer.Close()
			}
		}()

		state := &openAIResponsesStreamState{}
		events := sse.NewReader(reader, maxEventBytes)
		for events.Next() {
			if !p.handleEvent(events.Event().Data, yield, state) {
				return
			}
		}
		if err := sseErr(events.Err()); err != nil {
			yield(nil, err)
			return
		}

		// A Responses stream ends with an event that says so — response.completed,
		// response.incomplete, response.failed — and a body that stops without one
		// is a stream that was cut. Reporting it as an error is what lets the
		// failed-step path keep what was delivered as partial instead of recording
		// a cut-off answer as a concluded one (docs/providers.md → "Stream
		// termination").
		if !state.terminal {
			yield(nil, fmt.Errorf("openai-responses stream ended before a terminal event"))
		}
	}
}

// handleEvent dispatches one SSE event. The event's own type is read from the
// payload, which every Responses event carries; the SSE "event:" line says the
// same thing and is not required.
func (p *OpenAIResponsesProvider) handleEvent(data string, yield func(llm.StreamEvent, error) bool, state *openAIResponsesStreamState) bool {
	var env struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(data), &env); err != nil {
		yield(nil, fmt.Errorf("openai-responses: malformed event: %w", err))
		return false
	}

	switch env.Type {
	case "response.output_item.added":
		return p.handleItemAdded(data, yield, state)
	case "response.output_item.done":
		return p.handleItemDone(data, yield, state)
	case "response.output_text.delta":
		return p.handleTextDelta(data, yield, state)
	case "response.reasoning_summary_text.delta":
		return p.handleReasoningDelta(data, yield, state, openAIResponsesReasoningSummary)
	case "response.reasoning_text.delta":
		return p.handleReasoningDelta(data, yield, state, openAIResponsesReasoningText)
	case "response.function_call_arguments.delta":
		return p.handleToolArgsDelta(data, yield, state)
	case "response.completed", "response.incomplete", "response.failed":
		return p.handleTerminal(data, yield, state)
	case "error":
		return p.handleErrorEvent(data, yield)
	}
	// Everything else — response.created, content_part.added, the *.done events
	// of a content part, the obfuscation paddings — carries nothing this layer
	// needs.
	return true
}

func (p *OpenAIResponsesProvider) handleItemAdded(data string, yield func(llm.StreamEvent, error) bool, state *openAIResponsesStreamState) bool {
	event, ok := unmarshalSSE[openAIResponsesSSEOutputItem](data, yield)
	if !ok {
		return false
	}
	var item openAIResponsesSSEItem
	if err := json.Unmarshal(event.Item, &item); err != nil {
		yield(nil, fmt.Errorf("openai-responses: malformed item: %w", err))
		return false
	}
	block := &openAIResponsesBlock{
		key:      openAIResponsesItemKey(event.OutputIndex),
		position: event.OutputIndex + 1,
	}
	switch item.Type {
	case openAIResponsesItemMessage:
		block.kind = openAIResponsesItemMessage
	case openAIResponsesItemReasoning:
		block.kind = openAIResponsesItemReasoning
	case openAIResponsesItemFunctionCall:
		block.kind = openAIResponsesItemFunctionCall
		block.callID = item.CallID
		state.toolCalled = true
		if state.blocks == nil {
			state.blocks = map[int]*openAIResponsesBlock{}
		}
		state.blocks[event.OutputIndex] = block
		return yield(llm.ToolInputStartEvent{
			ID:       item.CallID,
			Name:     item.Name,
			Key:      block.key,
			Position: block.position,
		}, nil)
	default:
		// A built-in item (web search, code interpreter) has no part type here;
		// recording nothing beats inventing one.
		return true
	}
	if state.blocks == nil {
		state.blocks = map[int]*openAIResponsesBlock{}
	}
	state.blocks[event.OutputIndex] = block
	return true
}

func (p *OpenAIResponsesProvider) handleTextDelta(data string, yield func(llm.StreamEvent, error) bool, state *openAIResponsesStreamState) bool {
	event, ok := unmarshalSSE[openAIResponsesSSEDelta](data, yield)
	if !ok {
		return false
	}
	block := state.blockAt(event.OutputIndex)
	if block == nil || block.kind != openAIResponsesItemMessage {
		return true
	}
	block.emitted = true
	return yield(llm.TextDeltaEvent{Delta: event.Delta, Key: block.key, Position: block.position}, nil)
}

// handleReasoningDelta reads one of the two reasoning channels. The summary is
// the one a request has to ask for; the raw text is what some endpoints send
// instead. Whichever speaks first for an item owns it: the other is dropped for
// that item rather than concatenated, because both describe the same thinking.
func (p *OpenAIResponsesProvider) handleReasoningDelta(data string, yield func(llm.StreamEvent, error) bool, state *openAIResponsesStreamState, channel string) bool {
	event, ok := unmarshalSSE[openAIResponsesSSEDelta](data, yield)
	if !ok {
		return false
	}
	block := state.blockAt(event.OutputIndex)
	if block == nil || block.kind != openAIResponsesItemReasoning {
		return true
	}
	if block.channel == "" {
		block.channel = channel
	}
	if block.channel != channel {
		return true
	}
	block.emitted = true
	return yield(llm.ReasoningDeltaEvent{Delta: event.Delta, Key: block.key, Position: block.position}, nil)
}

func (p *OpenAIResponsesProvider) handleToolArgsDelta(data string, yield func(llm.StreamEvent, error) bool, state *openAIResponsesStreamState) bool {
	event, ok := unmarshalSSE[openAIResponsesSSEDelta](data, yield)
	if !ok {
		return false
	}
	block := state.blockAt(event.OutputIndex)
	if block == nil || block.kind != openAIResponsesItemFunctionCall {
		return true
	}
	block.emitted = true
	return yield(llm.ToolInputDeltaEvent{ID: block.callID, Delta: event.Delta, Key: block.key, Position: block.position}, nil)
}

func (p *OpenAIResponsesProvider) handleItemDone(data string, yield func(llm.StreamEvent, error) bool, state *openAIResponsesStreamState) bool {
	event, ok := unmarshalSSE[openAIResponsesSSEOutputItem](data, yield)
	if !ok {
		return false
	}
	block := state.blockAt(event.OutputIndex)
	if block == nil {
		return true
	}
	switch block.kind {
	case openAIResponsesItemMessage:
		return yield(llm.TextCompleteEvent{Key: block.key, Position: block.position}, nil)
	case openAIResponsesItemReasoning:
		// The item is the state — kept as what it replays as, trimmed of the
		// text the part already holds (openAIResponsesItemState) — and it can arrive
		// carrying no text at all. The state still belongs in the record, which
		// needs a block to hang on: an empty delta opens one.
		if !block.emitted {
			block.emitted = true
			if !yield(llm.ReasoningDeltaEvent{Key: block.key, Position: block.position}, nil) {
				return false
			}
		}
		if st := openAIResponsesItemState(event.Item); st != nil {
			if !yield(llm.BlockStateEvent{Key: block.key, Position: block.position, State: st}, nil) {
				return false
			}
		}
		return yield(llm.ReasoningCompleteEvent{Key: block.key, Position: block.position}, nil)
	case openAIResponsesItemFunctionCall:
		return yield(llm.ToolInputCompleteEvent{ID: block.callID, Key: block.key, Position: block.position}, nil)
	}
	return true
}

func (p *OpenAIResponsesProvider) handleTerminal(data string, yield func(llm.StreamEvent, error) bool, state *openAIResponsesStreamState) bool {
	event, ok := unmarshalSSE[openAIResponsesSSETerminal](data, yield)
	if !ok {
		return false
	}
	state.terminal = true
	state.usage = openAIResponsesUsageOf(event.Response.Usage)

	switch event.Type {
	case "response.failed":
		message := "openai-responses: response failed"
		if e := event.Response.Error; e != nil && e.Message != "" {
			message = "openai-responses: " + e.Message
		}
		yield(nil, fmt.Errorf("%s", message))
		return false
	case "response.incomplete":
		reason := ""
		if d := event.Response.IncompleteDetails; d != nil {
			reason = d.Reason
		}
		switch reason {
		case "max_output_tokens":
			// The output cap was reached: the same fact the other protocols
			// report as a stop reason, and llm.Agent treats it as a truncation
			// rather than an answer.
			state.stopReason = stopReasonMaxTokens
		case "content_filter":
			yield(nil, fmt.Errorf("content blocked by safety filter"))
			return false
		default:
			yield(nil, fmt.Errorf("openai-responses: response incomplete: %s", reason))
			return false
		}
	}
	if state.stopReason == "" {
		state.stopReason = stopReasonStop
		if state.toolCalled {
			state.stopReason = stopReasonToolUse
		}
	}
	return yield(llm.StepCompleteEvent{Usage: state.usage, StopReason: state.stopReason}, nil)
}

func (p *OpenAIResponsesProvider) handleErrorEvent(data string, yield func(llm.StreamEvent, error) bool) bool {
	var event openAIResponsesSSEError
	if err := json.Unmarshal([]byte(data), &event); err != nil {
		yield(nil, fmt.Errorf("openai-responses: API error"))
		return false
	}
	message := event.Message
	if message == "" {
		message = event.Code
	}
	yield(nil, fmt.Errorf("API error: %s", message))
	return false
}

// openAIResponsesUsageOf maps the wire usage onto the domain's disjoint buckets.
func openAIResponsesUsageOf(u openAIResponsesUsage) llm.Usage {
	cached := u.InputTokensDetails.CachedTokens
	input := u.InputTokens - cached
	if input < 0 {
		input = 0
	}
	return llm.Usage{
		InputTokens:     input,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: cached,
	}
}
