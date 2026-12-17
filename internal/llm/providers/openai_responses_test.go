package providers_test

// The Responses provider: what it sends and what it keeps. The properties worth
// pinning are the ones this protocol differs on — the stored reasoning item is
// the state, a tool call is paired by call_id, the usage totals are inclusive
// where the domain's buckets are disjoint, and a stream that ends without its
// terminal event is a cut stream rather than a finished one.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/llm/providers"
	"github.com/alayacore/alayacore/internal/protocol"
)

// openAIResponsesBody writes the given event payloads as an SSE stream.
func openAIResponsesBody(payloads ...string) func(io.Writer) {
	return func(w io.Writer) {
		for _, p := range payloads {
			fmt.Fprintf(w, "data: %s\n\n", p)
		}
	}
}

const openAIResponsesCompleted = `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":100,"output_tokens":20,"input_tokens_details":{"cached_tokens":40},"output_tokens_details":{"reasoning_tokens":0}}}}`

// jsonEqual reports whether two JSON texts encode the same value.
func jsonEqual(t *testing.T, got []byte, want string) bool {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("unmarshal the expected JSON: %v", err)
	}
	return reflect.DeepEqual(g, w)
}

// openAIResponsesStream runs one step's stream against a stub body and returns the
// record the step built.
func openAIResponsesStream(t *testing.T, body func(io.Writer), tools ...llm.Tool) []llm.ContentPart {
	t.Helper()
	server := newMockSSEServer(t, body)
	provider, err := providers.NewOpenAIResponses(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	return stepRecordWithTools(t, provider, tools...)
}

// openAIResponsesRequest runs one StreamMessages against a stub that records the
// request body, and returns what the provider sent.
func openAIResponsesRequest(t *testing.T, cfg providers.BaseConfig, history []llm.ContentPart, tools []llm.ToolDefinition) map[string]any {
	t.Helper()

	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}`+"\n\n")
	}))
	t.Cleanup(server.Close)

	if cfg.APIKey == "" {
		cfg.APIKey = "k"
	}
	cfg.BaseURL = server.URL
	if cfg.Model == "" {
		cfg.Model = "m"
	}
	provider, err := providers.NewOpenAIResponses(cfg)
	if err != nil {
		t.Fatalf("NewOpenAIResponses: %v", err)
	}
	events, err := provider.StreamMessages(t.Context(), history, tools, "base system", "extra system")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	for _, err := range events {
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
	}
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("unmarshal request: %v\n%s", err, body)
	}
	return request
}

func TestOpenAIResponsesTextStreamsIntoTheRecord(t *testing.T) {
	record := openAIResponsesStream(t, openAIResponsesBody(
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hel"}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"lo"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}}`,
		openAIResponsesCompleted,
	))

	var text string
	for _, p := range record {
		if tp, ok := p.(*llm.TextPart); ok && tp.GetRole() == llm.RoleAssistant {
			text = tp.Text
		}
	}
	if text != "Hello" {
		t.Errorf("assistant text = %q, want %q (record: %v)", text, "Hello", record)
	}
}

// The request says what the agent needs it to say: stateless, with reasoning
// carried back, and no server-side conversation id of any kind.
func TestOpenAIResponsesRequestIsStateless(t *testing.T) {
	request := openAIResponsesRequest(t, providers.BaseConfig{}, testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), nil)

	if got, ok := request["store"]; !ok || got != false {
		t.Errorf("store = %v (present %v), want false: the conversation is the client's", got, ok)
	}
	if _, ok := request["previous_response_id"]; ok {
		t.Error("previous_response_id is sent: the conversation lives here")
	}
	if _, ok := request["conversation"]; ok {
		t.Error("conversation is sent: the conversation lives here")
	}
	include, ok := request["include"].([]any)
	if !ok || len(include) != 1 || include[0] != "reasoning.encrypted_content" {
		t.Errorf("include = %v, want reasoning.encrypted_content", request["include"])
	}
	if request["instructions"] != "base system\n\nextra system" {
		t.Errorf("instructions = %q, want the two system prompts joined", request["instructions"])
	}
	if request["stream"] != true {
		t.Error("stream is not set")
	}
	if _, ok := request["truncation"]; ok {
		t.Error("truncation is sent: the default (disabled) is what this client wants")
	}
}

// The reasoning item is the state, and the state keeps what the wire needs
// back: the item's identity and encrypted payload, plus whatever else the item
// carried. Its display channels — `summary` and `content` — are what the part
// already holds as its text, so the state drops them: the record stores the
// thinking once, and the next request replays the item, not a second copy of
// the text.
func TestOpenAIResponsesReasoningStateKeepsTheReplayItem(t *testing.T) {
	const (
		item   = `{"id":"rs_1","type":"reasoning","status":"completed","content":[{"type":"reasoning_text","text":"raw thinking"}],"summary":[{"type":"summary_text","text":"think"}],"encrypted_content":"gAAAA"}`
		replay = `{"encrypted_content":"gAAAA","id":"rs_1","status":"completed","summary":[],"type":"reasoning"}`
	)
	record := openAIResponsesStream(t, openAIResponsesBody(
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"think"}`,
		`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"answer"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}}`,
		openAIResponsesCompleted,
	))

	var reasoning *llm.ReasoningPart
	for _, p := range record {
		if r, ok := p.(*llm.ReasoningPart); ok {
			reasoning = r
		}
	}
	if reasoning == nil {
		t.Fatalf("no reasoning part in the record: %v", record)
	}
	if reasoning.Text != "think" {
		t.Errorf("reasoning text = %q, want the summary", reasoning.Text)
	}
	st := reasoning.GetState()
	if st == nil || st.Protocol != protocol.ProtocolOpenAIResponses {
		t.Fatalf("state = %+v, want the reasoning item", st)
	}
	if !jsonEqual(t, st.Data, replay) {
		t.Errorf("state data = %s, want the replay item %s", st.Data, replay)
	}
	if strings.Contains(string(st.Data), "think") {
		t.Errorf("state still carries the display text: %s", st.Data)
	}

	// The next request carries the replay item, not the display copy.
	history := make([]llm.ContentPart, 0, len(record)+1)
	history = append(history, record...)
	history = append(history, &llm.TextPart{Text: "thanks", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}})
	request := openAIResponsesRequest(t, providers.BaseConfig{}, history, nil)
	input, _ := request["input"].([]any)
	found := false
	var want any
	if err := json.Unmarshal([]byte(replay), &want); err != nil {
		t.Fatalf("unmarshal the expected item: %v", err)
	}
	for _, raw := range input {
		if reflect.DeepEqual(raw, want) {
			found = true
		}
	}
	if !found {
		t.Errorf("the reasoning item is not in the next request: %v", input)
	}
}

// A reasoning item can arrive with no summary text at all. The state is still
// the block's whole content, so the part survives with empty text — and when the
// state is absent (another protocol's reasoning, or none), there is nothing to
// send and nothing to keep.
func TestOpenAIResponsesReasoningWithoutSummaryKeepsItsState(t *testing.T) {
	const (
		item   = `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAAA"}`
		replay = `{"encrypted_content":"gAAAA","id":"rs_1","summary":[],"type":"reasoning"}`
	)
	record := openAIResponsesStream(t, openAIResponsesBody(
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"answer"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}}`,
		openAIResponsesCompleted,
	))

	var reasoning *llm.ReasoningPart
	for _, p := range record {
		if r, ok := p.(*llm.ReasoningPart); ok {
			reasoning = r
		}
	}
	if reasoning == nil {
		t.Fatalf("the state-only reasoning item was dropped: %v", record)
	}
	if reasoning.Text != "" {
		t.Errorf("text = %q, want empty", reasoning.Text)
	}
	if st := reasoning.GetState(); st == nil || !jsonEqual(t, st.Data, replay) {
		t.Errorf("state = %+v, want %s", st, replay)
	}
}

// The replay payload is what decides whether the display text can go: an item
// that carries no id or no encrypted_content has nothing else to send, so its
// text is not a copy of something the part holds — it is all the item has — and
// the item is kept as issued. A summary key the item did not carry is not
// invented, either.
func TestOpenAIResponsesReasoningStateKeepsAnIncompleteItemAsIssued(t *testing.T) {
	const (
		noEncrypted = `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"think"}]}`
		noID        = `{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}],"encrypted_content":"gAAAA"}`
		noSummary   = `{"id":"rs_1","type":"reasoning","encrypted_content":"gAAAA"}`
	)
	cases := []struct {
		name string
		item string
		want string
	}{
		{"no encrypted_content", noEncrypted, noEncrypted},
		{"no id", noID, noID},
		{"no summary key", noSummary, `{"encrypted_content":"gAAAA","id":"rs_1","type":"reasoning"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := openAIResponsesStream(t, openAIResponsesBody(
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`,
				`{"type":"response.output_item.done","output_index":0,"item":`+tc.item+`}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant"}}`,
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"answer"}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}}`,
				openAIResponsesCompleted,
			))
			var reasoning *llm.ReasoningPart
			for _, p := range record {
				if r, ok := p.(*llm.ReasoningPart); ok {
					reasoning = r
				}
			}
			if reasoning == nil {
				t.Fatalf("the reasoning item was dropped: %v", record)
			}
			st := reasoning.GetState()
			if st == nil || !jsonEqual(t, st.Data, tc.want) {
				t.Errorf("state = %+v, want %s", st, tc.want)
			}
		})
	}
}

// A reasoning part with no state of this protocol's is not sendable: a reasoning
// item is the server's opaque object, and the part's text is its display
// summary, not a replay. It is left out rather than turned into text the model
// never said.
func TestOpenAIResponsesSkipsReasoningWithoutItsState(t *testing.T) {
	foreign := &llm.ReasoningPart{Text: "another protocol's thinking", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}}
	foreign.SetState(&llm.ProtocolState{Protocol: protocol.ProtocolAnthropicMessages, Data: json.RawMessage(`{"kind":"signature","value":"x"}`)})

	request := openAIResponsesRequest(t, providers.BaseConfig{}, []llm.ContentPart{
		&llm.TextPart{Text: "hi", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		foreign,
		&llm.TextPart{Text: "answer", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}},
		&llm.TextPart{Text: "next", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	}, nil)

	encoded, _ := json.Marshal(request["input"])
	if strings.Contains(string(encoded), "another protocol") {
		t.Errorf("foreign reasoning text reached the wire: %s", encoded)
	}
	if strings.Contains(string(encoded), "reasoning") {
		t.Errorf("a reasoning item was invented for a part with no state: %s", encoded)
	}
}

// A tool call is paired by call_id — the item's own id names the item, not the
// correlation — and the output goes back as its own item.
func TestOpenAIResponsesToolCallUsesCallID(t *testing.T) {
	readFile := llm.Tool{
		Definition: llm.ToolDefinition{Name: "read-file"},
		Execute: func(_ context.Context, _ json.RawMessage) ([]llm.ContentPart, error) {
			return []llm.ContentPart{&llm.TextPart{Text: "package main"}}, nil
		},
	}

	record := openAIResponsesStream(t, openAIResponsesBody(
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read-file","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"path\":"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"\"main.go\"}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"read-file","arguments":"{\"path\":\"main.go\"}"}}`,
		openAIResponsesCompleted,
	), readFile)

	var call *llm.ToolInputPart
	var result *llm.ToolOutputPart
	for _, p := range record {
		switch v := p.(type) {
		case *llm.ToolInputPart:
			call = v
		case *llm.ToolOutputPart:
			result = v
		}
	}
	if call == nil || call.ID != "call_1" || call.Name != "read-file" {
		t.Fatalf("tool call = %+v, want call_1/read-file (record: %v)", call, record)
	}
	if string(call.Input) != `{"path":"main.go"}` {
		t.Errorf("arguments = %s, want the streamed JSON", call.Input)
	}
	if result == nil || result.ID != "call_1" {
		t.Fatalf("tool result = %+v, want one paired by call_1", result)
	}

	// The next request carries the call and its output, both keyed by call_id.
	history := make([]llm.ContentPart, 0, len(record)+1)
	history = append(history, record...)
	history = append(history, &llm.TextPart{Text: "thanks", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}})
	request := openAIResponsesRequest(t, providers.BaseConfig{}, history, nil)
	encoded, _ := json.Marshal(request["input"])
	for _, want := range []string{
		`"type":"function_call"`, `"call_id":"call_1"`, `"name":"read-file"`,
		`"type":"function_call_output"`, `"output":"package main"`,
	} {
		if !strings.Contains(string(encoded), want) {
			t.Errorf("request input lacks %s: %s", want, encoded)
		}
	}
}

// The usage totals are inclusive and the domain's buckets are not: the cached
// count is subtracted out, or every context measurement would count it twice.
func TestOpenAIResponsesUsageBucketsAreDisjoint(t *testing.T) {
	server := newMockSSEServer(t, openAIResponsesBody(
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"ok"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}`,
		`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":1000,"output_tokens":200,"input_tokens_details":{"cached_tokens":600},"output_tokens_details":{"reasoning_tokens":150}}}}`,
	))
	provider, err := providers.NewOpenAIResponses(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	usage := stepUsage(t, provider)
	if usage.InputTokens != 400 || usage.CacheReadTokens != 600 || usage.OutputTokens != 200 {
		t.Errorf("usage = %+v, want input 400, cache 600, output 200 (the total split, not doubled)", usage)
	}
}

// The output cap reached is a truncation, spelled the way llm.Agent reads it.
func TestOpenAIResponsesIncompleteMaxTokensIsTruncation(t *testing.T) {
	server := newMockSSEServer(t, openAIResponsesBody(
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"half an ans"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"half an ans"}]}}`,
		`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":5}}}`,
	))
	provider, err := providers.NewOpenAIResponses(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := provider.StreamMessages(t.Context(), testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var stop string
	for e, err := range events {
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		if sc, ok := e.(llm.StepCompleteEvent); ok {
			stop = sc.StopReason
		}
	}
	if stop != "max_tokens" {
		t.Errorf("stop reason = %q, want max_tokens", stop)
	}
}

// A body that stops without a terminal event is a cut stream, and the error says
// so — the same rule the other protocols follow.
func TestOpenAIResponsesStreamWithoutTerminalEventIsAnError(t *testing.T) {
	server := newMockSSEServer(t, openAIResponsesBody(
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"half"}`,
	))
	provider, err := providers.NewOpenAIResponses(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := provider.StreamMessages(t.Context(), testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for _, err := range events {
		if err != nil {
			gotErr = err
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "terminal event") {
		t.Fatalf("error = %v, want one naming the missing terminal event", gotErr)
	}
	if !strings.Contains(gotErr.Error(), "openai-responses") {
		t.Fatalf("error = %v, want one naming the protocol", gotErr)
	}
}

// A failed response and an error event are both errors, not empty answers.
func TestOpenAIResponsesFailureIsAnError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		want    string
	}{
		{"failed response", `{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"boom"}}}`, "boom"},
		{"error event", `{"type":"error","code":"rate_limit_exceeded","message":"slow down"}`, "slow down"},
		{"content filter", `{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"}}}`, "safety filter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newMockSSEServer(t, openAIResponsesBody(tc.payload))
			provider, err := providers.NewOpenAIResponses(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			events, err := provider.StreamMessages(t.Context(), testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), nil, "", "")
			if err != nil {
				t.Fatal(err)
			}
			var gotErr error
			for _, err := range events {
				if err != nil {
					gotErr = err
				}
			}
			if gotErr == nil || !strings.Contains(gotErr.Error(), tc.want) {
				t.Fatalf("error = %v, want one mentioning %q", gotErr, tc.want)
			}
		})
	}
}

// Media has native items for image, file and audio; video does not, and a URI
// the server cannot fetch is a text note rather than a request that fails whole.
func TestOpenAIResponsesMediaMapping(t *testing.T) {
	const png = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	const pdf = "data:application/pdf;base64,JVBERi0="
	history := []llm.ContentPart{
		&llm.TextPart{Text: "look", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.ImagePart{URI: png, ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.DocumentPart{URI: pdf, ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.AudioPart{URI: "data:audio/wav;base64,UklGRg==", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.VideoPart{URI: png, ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.AudioPart{URI: "https://example.com/a.wav", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.ImagePart{URI: "file:///tmp/x.png", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	}
	request := openAIResponsesRequest(t, providers.BaseConfig{}, history, nil)
	encoded, _ := json.Marshal(request["input"])

	for _, want := range []string{
		`"type":"input_image"`,
		`"image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="`,
		`"type":"input_file"`,
		`"filename":"document.pdf"`,
		`"file_data":"JVBERi0="`,
		`"type":"input_audio"`,
		`"audio_url":"data:audio/wav;base64,UklGRg=="`,
		"NOT delivered to you",
	} {
		if !strings.Contains(string(encoded), want) {
			t.Errorf("input lacks %s: %s", want, encoded)
		}
	}
	if strings.Contains(string(encoded), "https://example.com/a.wav") {
		t.Errorf("a remote audio URL was sent as a block: %s", encoded)
	}
	if strings.Contains(string(encoded), "file:///tmp/x.png") {
		t.Errorf("an unfetchable image URI was sent as a block: %s", encoded)
	}
}

// The API requires a filename whenever file_data is sent: without one it
// answers 400 Missing required parameter: 'input[N].content[M]'. The OpenAPI
// schema's required list names only type, so the field once looked unused and
// was removed — this test is what keeps it from being removed again.
func TestOpenAIResponsesInlineDocumentCarriesTheRequiredFilename(t *testing.T) {
	cases := []struct {
		name string
		uri  string
		want string
	}{
		{"pdf", "data:application/pdf;base64,JVBERi0=", "document.pdf"},
		{"markdown", "data:text/markdown;base64,IyBoaQ==", "document.md"},
		{"unmapped media type", "data:application/octet-stream;base64,AAAA", "document"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := openAIResponsesRequest(t, providers.BaseConfig{}, []llm.ContentPart{
				&llm.DocumentPart{URI: tc.uri, ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
			}, nil)
			item := openAIResponsesInputFile(t, request)
			if item["filename"] != tc.want {
				t.Errorf("filename = %v, want %q (file_data without one is rejected by the API)", item["filename"], tc.want)
			}
			if _, ok := item["file_data"]; !ok {
				t.Errorf("input_file carries no file_data: %v", item)
			}
		})
	}

	// A file_url document carries no file_data and needs no filename.
	request := openAIResponsesRequest(t, providers.BaseConfig{}, []llm.ContentPart{
		&llm.DocumentPart{URI: "https://example.com/report.pdf", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	}, nil)
	item := openAIResponsesInputFile(t, request)
	if _, ok := item["filename"]; ok {
		t.Errorf("file_url document carries a filename: %v", item)
	}
	if item["file_url"] != "https://example.com/report.pdf" {
		t.Errorf("file_url = %v, want the document URL", item["file_url"])
	}
}

// openAIResponsesInputFile returns the first input_file content item in a captured
// request.
func openAIResponsesInputFile(t *testing.T, request map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(request["input"])
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	var input []map[string]any
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatalf("decode input: %v", err)
	}
	for _, message := range input {
		content, _ := message["content"].([]any)
		for _, rawItem := range content {
			item, _ := rawItem.(map[string]any)
			if item["type"] == "input_file" {
				return item
			}
		}
	}
	t.Fatalf("no input_file item in %s", raw)
	return nil
}

// A tool result's media rides the function_call_output's own content array: this
// wire takes items there, where Chat Completions takes a string alone and has to
// promote media to a follow-up message.
func TestOpenAIResponsesToolOutputCarriesMediaNatively(t *testing.T) {
	const png = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	result := &llm.ToolOutputPart{
		ID: "call_1",
		Output: []llm.ContentPart{
			&llm.TextPart{Text: "screenshot"},
			&llm.ImagePart{URI: png},
		},
		ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleTool},
	}
	history := []llm.ContentPart{
		&llm.TextPart{Text: "take a screenshot", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
		&llm.ToolInputPart{ID: "call_1", Name: "shot", Input: json.RawMessage(`{}`), ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}},
		result,
	}
	request := openAIResponsesRequest(t, providers.BaseConfig{}, history, nil)
	encoded, _ := json.Marshal(request["input"])
	if !strings.Contains(string(encoded), `"type":"function_call_output"`) || !strings.Contains(string(encoded), `"type":"input_image"`) {
		t.Errorf("media did not ride the output item: %s", encoded)
	}
	// No promoted follow-up user message: the output item carries it.
	if strings.Count(string(encoded), `"role":"user"`) != 1 {
		t.Errorf("the media was promoted to a message of its own: %s", encoded)
	}
}

// The tool declaration is this wire's flat shape, with `strict` stated rather
// than left to the API's judgment, and parallel_tool_calls follows the same
// inversion the Chat Completions provider applies.
func TestOpenAIResponsesToolsAndSerialMode(t *testing.T) {
	tools := []llm.ToolDefinition{{
		Name:        "read-file",
		Description: "read a file",
		Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
	}}

	request := openAIResponsesRequest(t, providers.BaseConfig{}, testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), tools)
	encodedTools, _ := json.Marshal(request["tools"])
	if !strings.Contains(string(encodedTools), `"name":"read-file"`) ||
		!strings.Contains(string(encodedTools), `"strict":false`) ||
		strings.Contains(string(encodedTools), `"function":{`) {
		t.Errorf("tools = %s, want the flat function shape with strict stated", encodedTools)
	}
	if request["parallel_tool_calls"] != true {
		t.Errorf("parallel_tool_calls = %v, want true when serial-tool-calls is unset", request["parallel_tool_calls"])
	}

	serial := openAIResponsesRequest(t, providers.BaseConfig{SerialToolCalls: true}, testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), tools)
	if serial["parallel_tool_calls"] != false {
		t.Errorf("parallel_tool_calls = %v, want false when serial-tool-calls is set", serial["parallel_tool_calls"])
	}

	// With no tools there is nothing to batch, and neither field travels.
	none := openAIResponsesRequest(t, providers.BaseConfig{}, testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), nil)
	if _, ok := none["tools"]; ok {
		t.Errorf("tools is sent with none: %v", none["tools"])
	}
	if _, ok := none["parallel_tool_calls"]; ok {
		t.Errorf("parallel_tool_calls is sent with no tools: %v", none["parallel_tool_calls"])
	}
}

// The output cap is this wire's name for max_tokens.
func TestOpenAIResponsesMaxOutputTokens(t *testing.T) {
	request := openAIResponsesRequest(t, providers.BaseConfig{MaxTokens: 4096}, testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), nil)
	if request["max_output_tokens"] != float64(4096) {
		t.Errorf("max_output_tokens = %v, want 4096", request["max_output_tokens"])
	}
}

// The wire has two reasoning channels and a request has to ask for the summary
// one. An endpoint that streams the raw text instead — the summary channel never
// speaks for that item — is still read, and an item that carries both is drawn
// once: whichever channel speaks first owns it.
func TestOpenAIResponsesReadsEitherReasoningChannelOnce(t *testing.T) {
	const item = `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAAA"}`
	open := `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`
	done := `{"type":"response.output_item.done","output_index":0,"item":` + item + `}`
	// The step also answers, so it is a step rather than a reasoning-only reply
	// llm.Agent refuses as unanswered.
	answer := []string{
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","role":"assistant"}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"answer"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}}`,
	}

	cases := []struct {
		name  string
		body  []string
		want  string
		notes string
	}{
		{
			name: "raw reasoning text only",
			body: []string{
				open,
				`{"type":"response.reasoning_text.delta","item_id":"rs_1","output_index":0,"content_index":0,"delta":"raw thinking"}`,
				done,
				answer[0], answer[1], answer[2],
				openAIResponsesCompleted,
			},
			want: "raw thinking",
		},
		{
			name: "both channels: the first to speak wins",
			body: []string{
				open,
				`{"type":"response.reasoning_text.delta","item_id":"rs_1","output_index":0,"content_index":0,"delta":"raw thinking"}`,
				`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"summary thinking"}`,
				done,
				answer[0], answer[1], answer[2],
				openAIResponsesCompleted,
			},
			want: "raw thinking",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := openAIResponsesStream(t, openAIResponsesBody(tc.body...))
			var text string
			for _, p := range record {
				if r, ok := p.(*llm.ReasoningPart); ok {
					text = r.Text
				}
			}
			if text != tc.want {
				t.Errorf("reasoning text = %q, want %q (drawn once, from one channel)", text, tc.want)
			}
		})
	}
}

// This wire has no is_error on a tool result, and the media form's output is a
// content-item array rather than the string that carries the "Error: " prefix
// — so a failed result with media needs the marker as an item. Without it the
// one bit a tool failure has on this wire vanished whenever the result also
// carried an image or a file.
func TestOpenAIResponsesToolOutputMarksErrorWithMedia(t *testing.T) {
	const png = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	tests := []struct {
		name   string
		output []llm.ContentPart
		want   string
	}{
		{
			name:   "text first",
			output: []llm.ContentPart{&llm.TextPart{Text: "could not read"}, &llm.ImagePart{URI: png}},
			want:   `"text":"Error: could not read"`,
		},
		{
			name:   "media first",
			output: []llm.ContentPart{&llm.ImagePart{URI: png}, &llm.TextPart{Text: "partial"}},
			want:   `"text":"Error: "`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &llm.ToolOutputPart{
				ID:              "call_1",
				IsError:         true,
				Output:          tt.output,
				ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleTool},
			}
			history := []llm.ContentPart{
				&llm.TextPart{Text: "read it", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
				&llm.ToolInputPart{ID: "call_1", Name: "read-file", Input: json.RawMessage(`{}`), ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant}},
				result,
			}
			request := openAIResponsesRequest(t, providers.BaseConfig{}, history, nil)
			encoded, _ := json.Marshal(request["input"])
			if !strings.Contains(string(encoded), tt.want) {
				t.Errorf("failed media result carries no error marker (%s): %s", tt.want, encoded)
			}
			if !strings.Contains(string(encoded), `"type":"input_image"`) {
				t.Errorf("media did not ride the output item: %s", encoded)
			}
		})
	}
}
