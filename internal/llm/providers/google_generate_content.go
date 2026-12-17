package providers

// Gemini (generateContent) Provider Gotchas:
//
// 1. THE SIGNATURE MUST GO BACK ON THE PART IT CAME ON. Gemini models return a
//    `thoughtSignature` on a part and the API refuses a function-calling step
//    without it on the first functionCall of that step (400, and every later
//    request re-sends the history, so it would end the session). It is the part's
//    protocol state: stored on the part it arrived on and replayed there, never
//    moved to another part and never merged — the API says as much, and a
//    signature moved onto a part that did not have one breaks its positional
//    context. A function call with no signature of this protocol's (a session
//    that ran on another wire, an older file) goes out with Gemini's own
//    documented placeholder for exactly that case, `skip_thought_signature_validator`.
//
// 2. ONE RESPONSE, ALL OF ITS PARTS TOGETHER. Parallel function calls are
//    replayed as `FC1, FC2` and answered as `FR1, FR2` in one user content;
//    sending `FC1, FR1, FC2, FR2` is a 400. The record already holds a step's
//    calls before their results, so the job here is to keep them in one content
//    each rather than to reorder anything.
//
// 3. NO BLOCK INDEXES. A stream is chunks of `parts`, and a part's index inside a
//    chunk is not an identity — the same answer streams across many chunks with
//    index 0 each time. Blocks are therefore opened by a change of kind (thought
//    text → text → function call), which is the only boundary the protocol gives.
//
// 4. THINKING IS CONFIG, AND IT IS NESTED. `thinkingConfig` lives inside
//    `generationConfig` beside `maxOutputTokens`, so the user's reasoning_N JSON
//    merges into that object rather than replacing it (baseProvider's merge is a
//    deep one for objects, and only for objects).
//
// 5. ROLES ARE TWO. `user` and `model`, nothing else: a tool result is a `user`
//    content carrying `functionResponse` parts, and it has to be the content
//    directly after the model content that asked. `functionResponse.response` is
//    an object, so a tool's text is wrapped (`{"result": …}`) and a failure is an
//    `error` key rather than a flag.
//
// 6. A VIDEO'S SETTINGS ARE TWO FIELDS OF ITS OWN. The part's fps is
//    `videoMetadata.fps` (the API's default is 1 fps and it accepts (0, 24], a
//    fractional rate included — 0.5 is a frame every two seconds); its res is a
//    per-part `mediaResolution` level, `MEDIA_RESOLUTION_HIGH` for max
//    (documented for Gemini 3 and 4, experimental; an older model is not
//    documented to act on it, and the preference still goes out). Both are
//    omitted when the part carries nothing, which is how "unset" travels here.
//    Neither is clamped or rewritten on the way out: a rate this API does not
//    accept comes back as a 400 naming the field.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/sse"
)

// googleGenerateContentSkipSignature is the placeholder the API documents for a function call
// that was not generated with a signature — a trace carried over from another
// model, or history from before this state was recorded. It is a sentinel the
// server recognizes ("skip validation"), not a signature the client invents.
const googleGenerateContentSkipSignature = "skip_thought_signature_validator"

// The content kinds this converter keeps apart. A tool result is a user content
// on this wire, and it must stay a content of its own — a send whose parts mix a
// functionResponse with ordinary text is not the shape the API asks for.
const (
	googleGenerateContentKindUser      = "user"
	googleGenerateContentKindModel     = "model"
	googleGenerateContentKindTool      = "tool"
	googleGenerateContentKindText      = "text"
	googleGenerateContentKindReasoning = "reasoning"
)

// The keys a functionResponse's object carries: the tool's answer, or its
// failure. This wire flags a failed tool call by naming the error inside the
// response object rather than by a field of its own.
const (
	googleGenerateContentResponseResultKey = "result"
	googleGenerateContentResponseErrorKey  = "error"
)

// ============================================================================
// Wire types
// ============================================================================

type googleGenerateContentMessage struct {
	Role  string `json:"role,omitempty"`
	Parts []any  `json:"parts"`
}

// googleGenerateContentPart is one part of a content. Type is implicit in which field is set,
// as a ContentPart is everywhere else here.
type googleGenerateContentPart struct {
	Text             string                                 `json:"text,omitempty"`
	Thought          bool                                   `json:"thought,omitempty"`
	ThoughtSignature string                                 `json:"thoughtSignature,omitempty"`
	FunctionCall     *googleGenerateContentFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *googleGenerateContentFunctionResponse `json:"functionResponse,omitempty"`
	InlineData       *googleGenerateContentBlob             `json:"inlineData,omitempty"`
	VideoMetadata    *googleGenerateContentVideoMetadata    `json:"videoMetadata,omitempty"`
	MediaResolution  *googleGenerateContentMediaResolution  `json:"mediaResolution,omitempty"`
}

// googleGenerateContentVideoMetadata carries a video's own sampling rate: the
// API's number is a double and accepts a fractional rate (0.5 = one frame every
// two seconds), and both its default and its range are the API's own — 1 fps
// unless told otherwise, (0, 24] accepted.
type googleGenerateContentVideoMetadata struct {
	FPS float64 `json:"fps,omitempty"`
}

// googleGenerateContentMediaResolution is a per-part resolution level: the
// message shape (`{"level": …}`), unlike the plain string generationConfig
// takes when the level applies to every media part of the request. The API
// documents the per-part form for Gemini 3 and Gemini 4 (experimental, v1beta
// only); an older model is not documented to act on it.
type googleGenerateContentMediaResolution struct {
	Level string `json:"level"`
}

type googleGenerateContentFunctionCall struct {
	Name string          `json:"name"`
	ID   string          `json:"id,omitempty"`
	Args json.RawMessage `json:"args,omitempty"`
}

type googleGenerateContentFunctionResponse struct {
	Name     string         `json:"name"`
	ID       string         `json:"id,omitempty"`
	Response map[string]any `json:"response"`
}

type googleGenerateContentBlob struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type googleGenerateContentTool struct {
	FunctionDeclarations []googleGenerateContentFunctionDeclaration `json:"functionDeclarations"`
}

type googleGenerateContentFunctionDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type googleGenerateContentUsage struct {
	PromptTokenCount        int64 `json:"promptTokenCount"`
	CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
	ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
}

type googleGenerateContentChunkPart struct {
	Text             string `json:"text"`
	Thought          bool   `json:"thought"`
	ThoughtSignature string `json:"thoughtSignature"`
	FunctionCall     *struct {
		Name string          `json:"name"`
		ID   string          `json:"id"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
}

type googleGenerateContentCandidate struct {
	Content struct {
		Parts []googleGenerateContentChunkPart `json:"parts"`
		Role  string                           `json:"role"`
	} `json:"content"`
	FinishReason string `json:"finishReason"`
}

type googleGenerateContentChunk struct {
	Candidates     []googleGenerateContentCandidate `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata *googleGenerateContentUsage `json:"usageMetadata"`
}

// ============================================================================
// Gemini Provider
// ============================================================================

type GoogleGenerateContentProvider struct {
	baseProvider

	// callIDPrefix and callIDSeq name the tool calls the server did not give an
	// id to. The block count the id used to embed is per stream, so two steps
	// of one task produced the same id, and a reloaded session already holds
	// the ids an earlier process invented. A random prefix per provider
	// instance plus a counter keeps them apart within a session and across
	// runs, in characters every wire accepts; the model name is not part of it.
	callIDPrefix string
	callIDSeq    atomic.Uint64
}

// NewGoogleGenerateContent creates a Gemini provider from a BaseConfig. base-url is the host
// the API lives on; the version and the model are the path this provider builds.
func NewGoogleGenerateContent(cfg BaseConfig) (*GoogleGenerateContentProvider, error) {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://generativelanguage.googleapis.com"
	}
	p := &GoogleGenerateContentProvider{}
	p.setBaseConfig(cfg, "gemini-2.5-flash")
	p.callIDPrefix = newGoogleCallIDPrefix()
	if p.apiKey == "" {
		return nil, fmt.Errorf("API key is required")
	}
	return p, nil
}

// newGoogleCallIDPrefix returns the per-provider prefix for invented call ids.
// Opaque to everyone: 8 hex characters, or the nanosecond clock if the random
// source fails — both only need to differ between provider instances.
func newGoogleCallIDPrefix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// nextCallID names one call the server gave no id to. The server's own ids are
// used untouched; this only fills the gap, and stays within the tool-call-id
// characters every protocol accepts ([A-Za-z0-9_]).
func (p *GoogleGenerateContentProvider) nextCallID() string {
	return fmt.Sprintf("call_%s_%d", p.callIDPrefix, p.callIDSeq.Add(1))
}

// StreamMessages streams one step from the generateContent API.
func (p *GoogleGenerateContentProvider) StreamMessages(
	ctx context.Context,
	contents []llm.ContentPart,
	tools []llm.ToolDefinition,
	systemPrompt string,
	extraSystemPrompt string,
) (iter.Seq2[llm.StreamEvent, error], error) {
	contents = llm.FitImagesForSend(contents)

	body := p.mergeReasoningConfig(map[string]any{
		"contents": googleGenerateContentConvertContents(contents),
	})
	if p.maxTokens > 0 {
		// Merged rather than assigned: a reasoning_N block may already have put
		// a generationConfig there (its thinkingConfig lives inside it), and the
		// deep merge in mergeReasoningConfig is what keeps both.
		cfg, _ := body["generationConfig"].(map[string]any)
		if cfg == nil {
			cfg = map[string]any{}
		}
		cfg["maxOutputTokens"] = p.maxTokens
		body["generationConfig"] = cfg
	}
	if parts := googleGenerateContentSystemParts(systemPrompt, extraSystemPrompt); len(parts) > 0 {
		body["systemInstruction"] = googleGenerateContentMessage{Parts: parts}
	}
	if len(tools) > 0 {
		decls := make([]googleGenerateContentFunctionDeclaration, 0, len(tools))
		for _, tool := range tools {
			decls = append(decls, googleGenerateContentFunctionDeclaration{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  tool.Schema,
			})
		}
		body["tools"] = []googleGenerateContentTool{{FunctionDeclarations: decls}}
	}

	suffix := "/v1beta/models/" + url.PathEscape(p.model) + ":streamGenerateContent?alt=sse"
	req, err := p.buildRequest(ctx, suffix, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", p.apiKey)

	bodyReader, err := p.doRequest(req)
	if err != nil {
		return nil, err
	}

	return p.parseStream(bodyReader), nil
}

// SetReasoningConfigs stores per-level provider wire-format JSON merged into the
// request body at the level BaseConfig.ReasoningLevel currently holds.
func (p *GoogleGenerateContentProvider) SetReasoningConfigs(configs map[int]json.RawMessage) {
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

// googleGenerateContentSystemParts is the system instruction: one text part per prompt, the way
// this protocol takes them (its system field is a Content, not a string).
func googleGenerateContentSystemParts(systemPrompt, extraSystemPrompt string) []any {
	parts := make([]any, 0, 2)
	for _, text := range []string{systemPrompt, extraSystemPrompt} {
		if text != "" {
			parts = append(parts, googleGenerateContentPart{Text: text})
		}
	}
	return parts
}

// ============================================================================
// Domain → wire
// ============================================================================

// googleGenerateContentConvertContents turns the record into this protocol's contents: one
// content per run of a role, and a step's calls and their results kept in the
// two contents the API expects them in.
//
// The record stores a step as its model parts followed by the results that
// answer them, which is already the shape this protocol asks for; what the walk
// below has to do is keep it that way. A tool result is a `user` content that
// must follow its model content, so it never merges into a user message beside
// it.
func googleGenerateContentConvertContents(contents []llm.ContentPart) []googleGenerateContentMessage {
	callNames := make(map[string]string, len(contents))
	for _, part := range contents {
		if tc, ok := part.(*llm.ToolInputPart); ok {
			callNames[tc.ID] = tc.Name
		}
	}

	out := make([]googleGenerateContentMessage, 0, len(contents))
	cur, kind := -1, ""
	add := func(role, k string, part googleGenerateContentPart) {
		if cur < 0 || kind != k || out[cur].Role != role {
			out = append(out, googleGenerateContentMessage{Role: role})
			cur = len(out) - 1
			kind = k
		}
		out[cur].Parts = append(out[cur].Parts, part)
	}

	for _, part := range contents {
		switch v := part.(type) {
		case *llm.TextPart:
			if part.GetRole() == llm.RoleUser {
				add(wireRoleUser, googleGenerateContentKindUser, googleGenerateContentPart{Text: v.Text, ThoughtSignature: googleGenerateContentSignatureOf(part)})
				continue
			}
			add(googleGenerateContentKindModel, googleGenerateContentKindModel, googleGenerateContentPart{Text: v.Text, ThoughtSignature: googleGenerateContentSignatureOf(part)})
		case *llm.ReasoningPart:
			// A thinking part replays as a thought part: the same text with
			// `thought: true`, which is what tells the model it is not an answer.
			add(googleGenerateContentKindModel, googleGenerateContentKindModel, googleGenerateContentPart{
				Text:             v.Text,
				Thought:          true,
				ThoughtSignature: googleGenerateContentSignatureOf(part),
			})
		case *llm.ImagePart, *llm.DocumentPart, *llm.AudioPart, *llm.VideoPart:
			role, k := wireRoleUser, googleGenerateContentKindUser
			if part.GetRole() != llm.RoleUser {
				role, k = googleGenerateContentKindModel, googleGenerateContentKindModel
			}
			add(role, k, googleGenerateContentMediaPart(part))
		case *llm.ToolInputPart:
			add(googleGenerateContentKindModel, googleGenerateContentKindModel, googleGenerateContentCallPart(part, v))
		case *llm.ToolOutputPart:
			add(wireRoleUser, googleGenerateContentKindTool, googleGenerateContentResponsePart(v, callNames))
		}
	}
	return out
}

// googleGenerateContentSignatureOf is the signature this part carries, if it carries one of this
// protocol's. The state is a JSON string — the signature as the API returned it.
func googleGenerateContentSignatureOf(part llm.ContentPart) string {
	st := part.GetState()
	if st == nil || st.Protocol != protocol.ProtocolGoogleGenerateContent {
		return ""
	}
	var sig string
	if err := json.Unmarshal(st.Data, &sig); err != nil {
		return ""
	}
	return sig
}

// googleGenerateContentCallPart is a tool call: the name, the call's id (the same one the
// response answers with), the arguments as an object — never an empty or invalid
// one, which the API rejects — and the signature the call was issued with. A
// call with no signature of its own goes out with the documented placeholder,
// because a step of the newest exchange without one is a 400.
func googleGenerateContentCallPart(part llm.ContentPart, tc *llm.ToolInputPart) googleGenerateContentPart {
	sig := googleGenerateContentSignatureOf(part)
	if sig == "" {
		sig = googleGenerateContentSkipSignature
	}
	args := tc.Input
	if len(args) == 0 || !json.Valid(args) {
		args = json.RawMessage(`{}`)
	}
	return googleGenerateContentPart{
		ThoughtSignature: sig,
		FunctionCall: &googleGenerateContentFunctionCall{
			Name: tc.Name,
			ID:   tc.ID,
			Args: args,
		},
	}
}

// googleGenerateContentResponsePart is a tool result. `response` is an object on this wire: the
// tool's text is wrapped in one, and a failure is named rather than flagged.
func googleGenerateContentResponsePart(tr *llm.ToolOutputPart, callNames map[string]string) googleGenerateContentPart {
	name := callNames[tr.ID]
	if name == "" {
		name = tr.ID
	}
	key := googleGenerateContentResponseResultKey
	if tr.IsError {
		key = googleGenerateContentResponseErrorKey
	}
	return googleGenerateContentPart{
		FunctionResponse: &googleGenerateContentFunctionResponse{
			Name:     name,
			ID:       tr.ID,
			Response: map[string]any{key: googleGenerateContentToolOutputText(tr)},
		},
	}
}

// googleGenerateContentToolOutputText is a tool result's text. Media inside a result has no
// block here — the API takes it through a display-name reference this client
// does not build — so it degrades to a note inside the result that says nothing
// was delivered.
func googleGenerateContentToolOutputText(tr *llm.ToolOutputPart) string {
	var text string
	for _, part := range tr.Output {
		switch v := part.(type) {
		case *llm.TextPart:
			text += v.Text
		case *llm.ImagePart:
			text += googleGenerateContentNotDeliveredNote(part)
		case *llm.DocumentPart:
			text += googleGenerateContentNotDeliveredNote(part)
		case *llm.AudioPart:
			text += googleGenerateContentNotDeliveredNote(part)
		case *llm.VideoPart:
			text += googleGenerateContentNotDeliveredNote(part)
		}
	}
	return text
}

// googleGenerateContentMediaPart maps a media part to an inline blob, or to a text note saying
// it was not delivered. A data: URI carries its own bytes; any other URI would
// have to be a Files API or Cloud Storage reference, which this client does not
// issue — a plain https URL is not fetched by the API for media. A video that is
// delivered carries its own settings beside the blob (see
// googleGenerateContentSetVideoSettings).
func googleGenerateContentMediaPart(part llm.ContentPart) googleGenerateContentPart {
	uri := ""
	video, _ := part.(*llm.VideoPart)
	switch v := part.(type) {
	case *llm.ImagePart:
		uri = v.URI
	case *llm.DocumentPart:
		uri = v.URI
	case *llm.AudioPart:
		uri = v.URI
	case *llm.VideoPart:
		uri = v.URI
	}
	if mediaType, b64, ok := llm.ParseDataURI(uri); ok {
		out := googleGenerateContentPart{InlineData: &googleGenerateContentBlob{MimeType: mediaType, Data: b64}}
		if video != nil {
			googleGenerateContentSetVideoSettings(&out, video)
		}
		return out
	}
	return googleGenerateContentPart{Text: googleGenerateContentNotDeliveredNote(part)}
}

// googleGenerateContentSetVideoSettings puts a video's own settings on the part
// it becomes, each in this wire's vocabulary: fps as videoMetadata.fps and
// res = max as a per-part mediaResolution level. A field the part does not carry
// is omitted rather than defaulted — the API then applies its own default (1 fps,
// MEDIA_RESOLUTION_UNSPECIFIED), which is what "unset" means everywhere in this
// core. The values go out as the part has them: the API's limits (fps accepts
// (0, 24]) are the API's to enforce, and a rate it refuses comes back as a 400
// naming the field.
func googleGenerateContentSetVideoSettings(part *googleGenerateContentPart, v *llm.VideoPart) {
	if v.FPS > 0 {
		part.VideoMetadata = &googleGenerateContentVideoMetadata{FPS: v.FPS}
	}
	if v.Res == 1 {
		part.MediaResolution = &googleGenerateContentMediaResolution{Level: "MEDIA_RESOLUTION_HIGH"}
	}
}

func googleGenerateContentNotDeliveredNote(part llm.ContentPart) string {
	label := "Media"
	if mediaType, _, ok := llm.ParseDataURI(mediaURIOf(part)); ok {
		label = mediaType
	}
	return "[" + label + "] — this API takes media inline, from a data: URI (a File API or Cloud Storage reference is " +
		"not issued by this client), so the content was NOT delivered to you and you have not perceived it. " +
		"Do not describe or quote it."
}

func mediaURIOf(part llm.ContentPart) string {
	switch v := part.(type) {
	case *llm.ImagePart:
		return v.URI
	case *llm.DocumentPart:
		return v.URI
	case *llm.AudioPart:
		return v.URI
	case *llm.VideoPart:
		return v.URI
	}
	return ""
}

// ============================================================================
// SSE Stream Parsing
// ============================================================================

// googleGenerateContentBlock is the block currently being streamed. This protocol declares no
// block index — a chunk's parts array restarts at 0 — so a block is opened by a
// change of kind and closed when the next one begins (or the stream ends).
type googleGenerateContentBlock struct {
	key      string
	position int
	kind     string // text | reasoning
	opened   bool   // a delta has been delivered for it
}

type googleGenerateContentStreamState struct {
	usage      llm.Usage
	stopReason string
	finishSeen bool
	toolCalled bool
	blocks     int
	cur        *googleGenerateContentBlock
}

// parseStream returns an iterator that yields events from the Gemini stream.
func (p *GoogleGenerateContentProvider) parseStream(reader io.Reader) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		defer func() {
			if closer, ok := reader.(io.Closer); ok {
				_ = closer.Close()
			}
		}()

		state := &googleGenerateContentStreamState{}
		events := sse.NewReader(reader, maxEventBytes)
		for events.Next() {
			data := events.Event().Data
			if data == "" {
				continue
			}
			if !p.handleChunk(data, yield, state) {
				return
			}
		}
		if err := sseErr(events.Err()); err != nil {
			yield(nil, err)
			return
		}

		// Close whatever is still open, so the streamed answer reaches the record
		// even when the body stopped early: the error below is what marks the
		// step as partial, and the failed-step path keeps these blocks.
		if !state.closeCurrent(yield) {
			return
		}

		// This protocol's stream ends with a `finishReason` on the last candidate
		// — there is no terminal event and no sentinel. A body that stops without
		// one is a cut stream (docs/providers.md → "Stream termination").
		if !state.finishSeen {
			yield(nil, fmt.Errorf("google-generate-content stream ended before a finish reason"))
			return
		}

		stop, err := googleGenerateContentStopReason(state)
		if err != nil {
			yield(nil, err)
			return
		}
		yield(llm.StepCompleteEvent{Usage: state.usage, StopReason: stop}, nil)
	}
}

// handleChunk reads one streaming chunk: its parts, its finish reason and its
// usage.
func (p *GoogleGenerateContentProvider) handleChunk(data string, yield func(llm.StreamEvent, error) bool, state *googleGenerateContentStreamState) bool {
	var chunk googleGenerateContentChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		yield(nil, fmt.Errorf("google-generate-content: malformed chunk: %w", err))
		return false
	}
	if fb := chunk.PromptFeedback; fb != nil && fb.BlockReason != "" {
		// A blocked prompt comes back as a 200 with no candidates: reporting it
		// as an empty answer would make the agent retry a prompt the API refused.
		yield(nil, fmt.Errorf("prompt blocked by safety filter: %s", fb.BlockReason))
		return false
	}
	if chunk.UsageMetadata != nil {
		// Cumulative, not incremental: the last chunk's numbers are the totals.
		state.usage = googleGenerateContentUsageOf(*chunk.UsageMetadata)
	}
	if len(chunk.Candidates) == 0 {
		return true
	}
	cand := chunk.Candidates[0]
	for _, part := range cand.Content.Parts {
		if !p.handlePart(part, yield, state) {
			return false
		}
	}
	if cand.FinishReason != "" {
		state.finishSeen = true
		state.stopReason = cand.FinishReason
	}
	return true
}

// handlePart folds one streamed part into the record.
func (p *GoogleGenerateContentProvider) handlePart(part googleGenerateContentChunkPart, yield func(llm.StreamEvent, error) bool, state *googleGenerateContentStreamState) bool {
	if fc := part.FunctionCall; fc != nil {
		return p.handleFunctionCall(part, fc, yield, state)
	}
	if part.Text == "" && part.ThoughtSignature == "" {
		return true
	}
	kind := googleGenerateContentKindText
	if part.Thought {
		kind = googleGenerateContentKindReasoning
	}
	block, ok := state.openBlock(kind, yield)
	if !ok {
		return false
	}
	if part.Text != "" {
		block.opened = true
		if !block.emit(part.Text, yield) {
			return false
		}
	}
	if part.ThoughtSignature == "" {
		return true
	}
	// A signature can arrive on a part of its own with no text at all. The
	// block still has to exist for the state to hang on: an empty delta opens it.
	if !block.opened {
		block.opened = true
		if !block.emit("", yield) {
			return false
		}
	}
	return yield(llm.BlockStateEvent{
		Key:      block.key,
		Position: block.position,
		State:    googleGenerateContentState(part.ThoughtSignature),
	}, nil)
}

// openBlock is the block a part of this kind belongs to, opening a new one when
// the kind changes. That change is the only boundary this protocol gives: a
// chunk's parts restart at index 0, so nothing else says where one block ended.
func (s *googleGenerateContentStreamState) openBlock(kind string, yield func(llm.StreamEvent, error) bool) (*googleGenerateContentBlock, bool) {
	if s.cur != nil && s.cur.kind == kind {
		return s.cur, true
	}
	if !s.closeCurrent(yield) {
		return nil, false
	}
	s.blocks++
	s.cur = &googleGenerateContentBlock{
		key:      fmt.Sprintf("part:%d", s.blocks),
		position: s.blocks,
		kind:     kind,
	}
	return s.cur, true
}

// emit delivers one delta of the block's kind.
func (b *googleGenerateContentBlock) emit(delta string, yield func(llm.StreamEvent, error) bool) bool {
	if b.kind == googleGenerateContentKindReasoning {
		return yield(llm.ReasoningDeltaEvent{Delta: delta, Key: b.key, Position: b.position}, nil)
	}
	return yield(llm.TextDeltaEvent{Delta: delta, Key: b.key, Position: b.position}, nil)
}

// handleFunctionCall delivers a complete tool call. The arguments arrive whole on
// this wire — no delta stream — so the call is three events in a row: named,
// filled, complete.
func (p *GoogleGenerateContentProvider) handleFunctionCall(part googleGenerateContentChunkPart, fc *struct {
	Name string          `json:"name"`
	ID   string          `json:"id"`
	Args json.RawMessage `json:"args"`
}, yield func(llm.StreamEvent, error) bool, state *googleGenerateContentStreamState) bool {
	if !state.closeCurrent(yield) {
		return false
	}
	state.blocks++
	key, position := fmt.Sprintf("part:%d", state.blocks), state.blocks
	state.toolCalled = true
	// A call with no id is the older behavior (the field is optional), and the
	// record needs an identity to pair the result with: one is minted here and
	// replayed on the call itself, so the response it draws answers the call it
	// was given.
	id := fc.ID
	if id == "" {
		id = p.nextCallID()
	}
	if !yield(llm.ToolInputStartEvent{ID: id, Name: fc.Name, Key: key, Position: position}, nil) {
		return false
	}
	args := string(fc.Args)
	if !yield(llm.ToolInputDeltaEvent{ID: id, Delta: args, Key: key, Position: position}, nil) {
		return false
	}
	if part.ThoughtSignature != "" {
		if !yield(llm.BlockStateEvent{Key: key, Position: position, State: googleGenerateContentState(part.ThoughtSignature)}, nil) {
			return false
		}
	}
	return yield(llm.ToolInputCompleteEvent{ID: id, Key: key, Position: position}, nil)
}

// closeCurrent ends the block being streamed, if one is open.
func (s *googleGenerateContentStreamState) closeCurrent(yield func(llm.StreamEvent, error) bool) bool {
	if s.cur == nil {
		return true
	}
	block := s.cur
	s.cur = nil
	if block.kind == googleGenerateContentKindReasoning {
		return yield(llm.ReasoningCompleteEvent{Key: block.key, Position: block.position}, nil)
	}
	return yield(llm.TextCompleteEvent{Key: block.key, Position: block.position}, nil)
}

// googleGenerateContentState wraps a signature as the part's protocol state: the string the API
// returned, as a JSON string.
func googleGenerateContentState(signature string) *llm.ProtocolState {
	data, _ := json.Marshal(signature)
	return &llm.ProtocolState{Protocol: protocol.ProtocolGoogleGenerateContent, Data: data}
}

// googleGenerateContentStopReason maps the candidate's finish reason onto the stop reason
// llm.Agent reads, or reports the ones that are failures.
func googleGenerateContentStopReason(state *googleGenerateContentStreamState) (string, error) {
	// Called only once a finish reason has arrived — parseStream errors on a
	// stream that ends without one — so every case here names a value the API
	// actually sent.
	switch state.stopReason {
	case "STOP":
		if state.toolCalled {
			return stopReasonToolUse, nil
		}
		return stopReasonStop, nil
	case "MAX_TOKENS":
		return stopReasonMaxTokens, nil
	case "CONTINUATION":
		// The output cap was reached and the API offers a continuation token,
		// which this client does not follow: the answer is truncated, and saying
		// so is what keeps a half sentence from being recorded as concluded.
		return stopReasonMaxTokens, nil
	default:
		return "", fmt.Errorf("google-generate-content: response ended with finish reason %s", state.stopReason)
	}
}

// googleGenerateContentUsageOf maps the wire usage onto the domain's disjoint buckets:
// `promptTokenCount` counts the cached tokens and `candidatesTokenCount` leaves
// the thought tokens out, while the domain's four buckets add up to one total.
func googleGenerateContentUsageOf(u googleGenerateContentUsage) llm.Usage {
	input := u.PromptTokenCount - u.CachedContentTokenCount
	if input < 0 {
		input = 0
	}
	return llm.Usage{
		InputTokens:     input,
		OutputTokens:    u.CandidatesTokenCount + u.ThoughtsTokenCount,
		CacheReadTokens: u.CachedContentTokenCount,
	}
}
