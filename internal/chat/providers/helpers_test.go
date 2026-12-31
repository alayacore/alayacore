package providers_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/providers"
)

// drain reads a stream to its end and returns everything it delivered, together
// with the error that ended it.
//
// io.EOF is not that error: it is the ordinary end of a reply, so a stream that
// finished cleanly comes back with a nil error and the caller does not have to
// tell "ended" from "failed" at every call site.
//
// It reads to the end rather than letting the caller stop early, because every
// test that reads a whole reply wants the whole reply — the order the events
// arrived in is usually the assertion. A test that needs to stop part-way is
// testing the consumer, and the consumer is chat.Loop, which has its own tests.
func drain(s chat.Stream) ([]chat.StreamEvent, error) {
	out := []chat.StreamEvent{}
	for res := range s {
		if res.Err != nil {
			return out, res.Err
		}
		out = append(out, res.Event)
	}
	return out, nil
}

// Media fixtures shared by the wire-level provider tests. Every one is a real
// payload of its type: the send-time image gate measures image headers, so a
// stub that is not a genuine image would be degraded to text instead of
// forwarded and every assertion about a media block would test the wrong thing.
const (
	testVideoURI = "data:video/mp4;base64,AAAA"
	testWavURI   = "data:audio/wav;base64,UklGRiQ="
	testPDFURI   = "data:application/pdf;base64,JVBERi0="
)

var testImageURI = mustPNGDataURI(1, 1)

// mustPNGDataURI encodes a w×h PNG as a data URI.
func mustPNGDataURI(w, h int) string {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		panic(err) // a fixed-size fixture cannot fail to encode
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

// testMsg builds the flat ContentParts a provider call takes from a role and
// the parts of one message. Shared by the unit tests and the integration
// tests, so it lives outside integration_test.go's build tag.
func testMsg(role chat.MessageRole, parts ...chat.ContentPart) []chat.ContentPart {
	for _, p := range parts {
		p.SetRole(role)
	}
	return parts
}

// captureMessages runs the Chat Completions provider against a stub server and
// returns the wire-format messages it received, so assertions are made on the
// real JSON body rather than on internal Go structures.
func captureMessages(t *testing.T, contents []chat.ContentPart) []map[string]any {
	t.Helper()

	var captured []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		captured = reqBody.Messages

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)

	p, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{APIKey: "test-key", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	events, err := p.StreamMessages(context.Background(), contents, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	drain(events)
	return captured
}

// captureAnthropicMessages runs the Anthropic provider against a stub server
// and returns the wire messages it received.
func captureAnthropicMessages(t *testing.T, contents []chat.ContentPart) []map[string]any {
	t.Helper()

	var captured []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		captured = reqBody.Messages

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"role\":\"assistant\",\"content\":[]}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(server.Close)

	p, err := providers.NewAnthropicMessages(providers.BaseConfig{APIKey: "test-key", BaseURL: server.URL, Model: "claude-test"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := p.StreamMessages(context.Background(), contents, nil, "You are helpful", "")
	if err != nil {
		t.Fatal(err)
	}
	drain(events)
	return captured
}

// postOpenAI sends one request through a capturing server and returns the body
// the provider built. The response is a plain text task: only the request is
// under test here. The two system prompts are parameters because callers differ
// in whether they send them.
func postOpenAI(t *testing.T, tools []chat.ToolDefinition, systemPrompt, extraSystemPrompt string) map[string]any {
	t.Helper()

	bodyCh := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			bodyCh <- nil
			t.Errorf("decoding request body: %v", err)
			return
		}
		bodyCh <- got

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	cfg := providers.BaseConfig{APIKey: "test-key", BaseURL: server.URL}
	provider, err := providers.NewOpenAIChatCompletions(cfg)
	if err != nil {
		t.Fatal(err)
	}

	events, err := provider.StreamMessages(context.Background(),
		testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), tools, systemPrompt, extraSystemPrompt)
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	drain(events)

	select {
	case got := <-bodyCh:
		if got == nil {
			t.Fatal("no request body captured")
		}
		return got
	default:
		t.Fatal("the provider never reached the server")
		return nil
	}
}

// wireBlock and wireMessage are the parts of the Anthropic request these tests
// read back.
type wireBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
	Data      string `json:"data"`
}

type wireMessage struct {
	Role    string      `json:"role"`
	Content []wireBlock `json:"content"`
}

// anthropicRequestMessages runs one StreamMessages and returns the messages the
// provider actually put on the wire.
func anthropicRequestMessages(t *testing.T, history []chat.ContentPart) []wireMessage {
	t.Helper()

	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(server.Close)

	provider, err := providers.NewAnthropicMessages(providers.BaseConfig{
		APIKey:         "k",
		BaseURL:        server.URL,
		Model:          "m",
		ReasoningLevel: func() int { return 1 },
	})
	if err != nil {
		t.Fatalf("NewAnthropicMessages: %v", err)
	}

	events, err := provider.StreamMessages(t.Context(), history, nil, "", "")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	if _, streamErr := drain(events); streamErr != nil {
		t.Fatalf("stream: %v", streamErr)
	}

	var request struct {
		Messages []wireMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("unmarshal the request body: %v\n%s", err, body)
	}
	return request.Messages
}

// roles returns the role of each message, for order assertions.
func roles(messages []map[string]any) []string {
	out := make([]string, len(messages))
	for i, m := range messages {
		out[i] = fmt.Sprint(m["role"])
	}
	return out
}

// allBlockTypes collects every "type" value anywhere in the request, including
// blocks nested inside tool_result content. A single flat scan is not enough:
// the media block we must not send lives one level deeper than usual.
func allBlockTypes(t *testing.T, messages []map[string]any) []string {
	t.Helper()
	enc, err := json.Marshal(messages)
	if err != nil {
		t.Fatal(err)
	}
	var generic any
	if err := json.Unmarshal(enc, &generic); err != nil {
		t.Fatal(err)
	}
	var types []string
	var walk func(any)
	walk = func(node any) {
		switch n := node.(type) {
		case []any:
			for _, item := range n {
				walk(item)
			}
		case map[string]any:
			if ty, ok := n["type"].(string); ok {
				types = append(types, ty)
			}
			for _, v := range n {
				walk(v)
			}
		}
	}
	walk(generic)
	return types
}

func contains(types []string, want string) bool {
	for _, ty := range types {
		if ty == want {
			return true
		}
	}
	return false
}

// toolRound builds one user prompt, an assistant tool call per output, and the
// tool results answering them — the smallest record that reaches a provider's
// tool-result path.
func toolRound(toolOutputs ...*chat.ToolOutputPart) []chat.ContentPart {
	inputs := make([]chat.ContentPart, 0, len(toolOutputs))
	for _, o := range toolOutputs {
		inputs = append(inputs, &chat.ToolInputPart{ID: o.ID, Name: "test_tool", Input: json.RawMessage(`{}`)})
	}
	contents := testMsg(chat.RoleUser, &chat.TextPart{Text: "read it"})
	contents = append(contents, testMsg(chat.RoleAssistant, inputs...)...)
	contents = append(contents, testMsg(chat.RoleTool, toParts(toolOutputs)...)...)
	return contents
}

func toParts(outputs []*chat.ToolOutputPart) []chat.ContentPart {
	parts := make([]chat.ContentPart, 0, len(outputs))
	for _, o := range outputs {
		parts = append(parts, o)
	}
	return parts
}

// newMockSSEServer creates an httptest.Server that responds with SSE events.
// The writeFn callback receives the response writer after common headers are
// set; it is responsible for writing the event data.  The server is
// automatically closed when the test finishes via t.Cleanup.
//
// Tests that need to verify request headers should use httptest.NewServer
// directly instead.
func newMockSSEServer(t *testing.T, writeFn func(w io.Writer)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("response writer does not support flushing")
		}
		writeFn(w)
		flusher.Flush()
	}))
	t.Cleanup(server.Close)
	return server
}

// newReasoningCaptureServer returns an httptest.Server that decodes the
// JSON request body into the provided map. Tests assert on this map
// after running the provider.
func newReasoningCaptureServer(t *testing.T, target *map[string]any, sseEvents string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(target); err != nil {
			t.Errorf("decode request body: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, sseEvents)
		flusher.Flush()
	}))
	t.Cleanup(server.Close)
	return server
}

// streamedToolParts joins what a provider streamed into the tool calls it
// describes: identity from the block's start event, arguments accumulated from
// its ToolInputDeltaEvent fragments. That is the same join chat.Loop's assembler
// performs, gathered here so a wire-decoding test can still assert on a call's
// assembled input.
//
// Blocks are tracked by their stream key, not by call ID, because the key is what
// the protocol guarantees to be unique and stable: a server that omits or repeats
// an ID would otherwise merge two calls into one.
func streamedToolParts(events chat.Stream) []chat.ToolInputPart {
	var order []string
	byKey := map[string]*chat.ToolInputPart{}
	all, _ := drain(events)
	for _, event := range all {
		switch e := event.(type) {
		case chat.ToolInputStartEvent:
			if _, seen := byKey[e.Key]; !seen {
				order = append(order, e.Key)
				byKey[e.Key] = &chat.ToolInputPart{}
			}
			part := byKey[e.Key]
			if e.ID != "" {
				part.ID = e.ID
			}
			if e.Name != "" {
				part.Name = e.Name
			}
		case chat.ToolInputDeltaEvent:
			part, seen := byKey[e.Key]
			if !seen {
				order = append(order, e.Key)
				part = &chat.ToolInputPart{}
				byKey[e.Key] = part
			}
			if e.ID != "" && part.ID == "" {
				part.ID = e.ID
			}
			part.Input = append(part.Input, e.Delta...)
		}
	}
	out := make([]chat.ToolInputPart, 0, len(order))
	for _, key := range order {
		out = append(out, *byKey[key])
	}
	return out
}

// stepRecord runs a provider's stream through a real loop step and returns the
// content parts that reached history. Tests asking "what did this task record"
// need this rather than an inspection of the events: the record is assembled by
// chat.Loop, so asserting on events alone would not notice a broken assembly, and
// asserting on a hand-built copy would test the test.
func stepRecord(t *testing.T, provider chat.Provider) []chat.ContentPart {
	return stepRecordWithTools(t, provider)
}

// stepRecordWithTools is stepRecord for streams whose tool calls must actually
// execute, which is the only way their results reach the record.
func stepRecordWithTools(t *testing.T, provider chat.Provider, tools ...chat.Tool) []chat.ContentPart {
	t.Helper()
	parts, err := recordOfStepWithTools(t, provider, tools...)
	if err != nil && !errors.Is(err, chat.ErrMaxStepsExceeded) {
		t.Fatalf("loop step over this stream failed: %v", err)
	}
	return parts
}

// recordOfStep is stepRecord without the verdict: it returns the record a step
// reached history alongside the error the caller saw, for tests whose subject is
// a step that ends in failure. A failed step still publishes, so ignoring the
// error here would hide exactly the thing those tests are about.
func recordOfStep(t *testing.T, provider chat.Provider) ([]chat.ContentPart, error) {
	return recordOfStepWithTools(t, provider)
}

func recordOfStepWithTools(t *testing.T, provider chat.Provider, tools ...chat.Tool) ([]chat.ContentPart, error) {
	t.Helper()
	var published []chat.ContentPart
	var failure error
	loop := chat.NewLoop(chat.LoopConfig{Tools: tools, MaxSteps: 1})
	if _, err := loop.Run(context.Background(), chat.Model{Provider: provider},
		testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}),
		func(ev chat.Event) error {
			d, ok := ev.(chat.StepDone)
			if !ok {
				return nil
			}
			c := d.Parts
			published = append([]chat.ContentPart{}, c...)
			return nil
		}, nil); err != nil {
		failure = err
	}
	// StepDone publishes the accumulated conversation, prompt included. A
	// test asking what *this task* recorded wants the assistant's parts only.
	var step []chat.ContentPart
	for _, p := range published {
		if p.GetRole() != chat.RoleUser {
			step = append(step, p)
		}
	}
	return step, failure
}

// stepEventOf streams the same response again and returns the step event, for a
// test that already consumed the first stream collecting tool calls.
func stepEventOf(t *testing.T, provider chat.Provider) *chat.StepCompleteEvent {
	t.Helper()
	events, err := provider.StreamMessages(context.Background(),
		testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	all, _ := drain(events)
	for _, event := range all {
		if e, ok := event.(chat.StepCompleteEvent); ok {
			return &e
		}
	}
	return nil
}

// stepUsage runs one step and returns the usage its terminal event reported.
func stepUsage(t *testing.T, provider chat.Provider) chat.Usage {
	t.Helper()
	var usage chat.Usage
	loop := chat.NewLoop(chat.LoopConfig{MaxSteps: 1})
	_, err := loop.Run(context.Background(), chat.Model{Provider: provider}, testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), func(ev chat.Event) error {
		d, ok := ev.(chat.StepDone)
		if !ok {
			return nil
		}
		usage = d.Usage
		return nil
	}, nil)
	if err != nil && !errors.Is(err, chat.ErrMaxStepsExceeded) {
		t.Fatalf("step: %v", err)
	}
	return usage
}

// describe renders the assistant-visible parts of a record as "reasoning:<text>"
// and "text:<text>" entries, for order and salvage assertions.
func describe(parts []chat.ContentPart) []string {
	var out []string
	for _, p := range parts {
		switch v := p.(type) {
		case *chat.ReasoningPart:
			out = append(out, "reasoning:"+v.Text)
		case *chat.TextPart:
			if p.GetRole() == chat.RoleAssistant {
				out = append(out, "text:"+v.Text)
			}
		}
	}
	return out
}

// contentBlocks returns a message's content as block maps, or nil when the
// content is a plain string (which is what a tool message must be).
func contentBlocks(t *testing.T, msg map[string]any) []map[string]any {
	t.Helper()
	arr, ok := msg["content"].([]any)
	if !ok {
		return nil
	}
	blocks := make([]map[string]any, 0, len(arr))
	for _, b := range arr {
		bm, ok := b.(map[string]any)
		if !ok {
			t.Fatalf("content block is %T, want object", b)
		}
		blocks = append(blocks, bm)
	}
	return blocks
}

func blockTypes(blocks []map[string]any) []string {
	out := make([]string, len(blocks))
	for i, b := range blocks {
		out[i] = fmt.Sprint(b["type"])
	}
	return out
}
