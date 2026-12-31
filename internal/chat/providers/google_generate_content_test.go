package providers_test

// The Gemini provider: what goes out, what comes back, and the two rules that
// make this protocol different from the other three — a signature that must go
// back on the part it arrived on, and a step's calls and results kept in the two
// contents the API expects them in (interleaved, the API answers 400).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/providers"
	"github.com/alayacore/alayacore/internal/protocol"
)

// googleGenerateContentBody writes the given chunks as an SSE stream.
func googleGenerateContentBody(chunks ...string) func(io.Writer) {
	return func(w io.Writer) {
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
	}
}

const googleGenerateContentTextChunk = `{"candidates":[{"content":{"parts":[{"text":"Hel"},{"text":"lo"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":100,"candidatesTokenCount":20,"thoughtsTokenCount":30,"cachedContentTokenCount":40}}`

// googleGenerateContentStream runs one step's stream against a stub body and returns the record.
func googleGenerateContentStream(t *testing.T, body func(io.Writer), tools ...chat.Tool) []chat.ContentPart {
	t.Helper()
	server := newMockSSEServer(t, body)
	provider, err := providers.NewGoogleGenerateContent(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "gemini-test"})
	if err != nil {
		t.Fatal(err)
	}
	return stepRecordWithTools(t, provider, tools...)
}

// googleGenerateContentRequest runs one StreamMessages and returns the request the provider
// built, plus the path and headers it used.
func googleGenerateContentRequest(t *testing.T, cfg providers.BaseConfig, history []chat.ContentPart, tools []chat.ToolDefinition) (map[string]any, *http.Request) {
	t.Helper()

	var body []byte
	var seen *http.Request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+googleGenerateContentTextChunk+"\n\n")
	}))
	t.Cleanup(server.Close)

	if cfg.APIKey == "" {
		cfg.APIKey = "k"
	}
	cfg.BaseURL = server.URL
	if cfg.Model == "" {
		cfg.Model = "gemini-test"
	}
	provider, err := providers.NewGoogleGenerateContent(cfg)
	if err != nil {
		t.Fatalf("NewGoogleGenerateContent: %v", err)
	}
	events, err := provider.StreamMessages(t.Context(), history, tools, "base system", "extra system")
	if err != nil {
		t.Fatalf("StreamMessages: %v", err)
	}
	if _, streamErr := drain(events); streamErr != nil {
		t.Fatalf("stream: %v", streamErr)
	}
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("unmarshal request: %v\n%s", err, body)
	}
	return request, seen
}

// googleGenerateContentMessages decodes a request's contents so an assertion is about fields
// rather than about the key order a map marshals in.
func googleGenerateContentMessages(t *testing.T, request map[string]any) []map[string]any {
	t.Helper()
	raw, err := json.Marshal(request["contents"])
	if err != nil {
		t.Fatalf("marshal contents: %v", err)
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode contents: %v", err)
	}
	return out
}

// googleGenerateContentParts is the parts array of one content.
func googleGenerateContentParts(t *testing.T, content map[string]any) []map[string]any {
	t.Helper()
	raw, _ := json.Marshal(content["parts"])
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode parts: %v", err)
	}
	return out
}

func TestGoogleGenerateContentTextMapsToTheRecordAndUsageBucketsAreDisjoint(t *testing.T) {
	record := googleGenerateContentStream(t, googleGenerateContentBody(googleGenerateContentTextChunk))

	var text string
	for _, p := range record {
		if tp, ok := p.(*chat.TextPart); ok && tp.GetRole() == chat.RoleAssistant {
			text = tp.Text
		}
	}
	if text != "Hello" {
		t.Errorf("assistant text = %q, want %q", text, "Hello")
	}

	server := newMockSSEServer(t, googleGenerateContentBody(googleGenerateContentTextChunk))
	provider, err := providers.NewGoogleGenerateContent(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "gemini-test"})
	if err != nil {
		t.Fatal(err)
	}
	usage := stepUsage(t, provider)
	// promptTokenCount counts the cached tokens, candidatesTokenCount leaves the
	// thought tokens out; the domain's buckets add up to one total.
	if usage.InputTokens != 60 || usage.CacheReadTokens != 40 || usage.OutputTokens != 50 {
		t.Errorf("usage = %+v, want input 60, cache 40, output 50", usage)
	}
}

// The request goes where this API lives: the version and the model are the path,
// and the key is a header. base-url is the host.
func TestGoogleGenerateContentRequestPathAndHeaders(t *testing.T) {
	_, req := googleGenerateContentRequest(t, providers.BaseConfig{}, testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), nil)
	if got, want := req.URL.Path, "/v1beta/models/gemini-test:streamGenerateContent"; got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	if req.URL.Query().Get("alt") != "sse" {
		t.Errorf("query = %q, want alt=sse", req.URL.RawQuery)
	}
	if req.Header.Get("x-goog-api-key") != "k" {
		t.Errorf("x-goog-api-key = %q", req.Header.Get("x-goog-api-key"))
	}
}

// Both system prompts become parts of one systemInstruction, and roles are this
// protocol's two.
func TestGoogleGenerateContentSystemInstructionAndRoles(t *testing.T) {
	request, _ := googleGenerateContentRequest(t, providers.BaseConfig{}, []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.TextPart{Text: "hello", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
		&chat.TextPart{Text: "again", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}, nil)

	si, ok := request["systemInstruction"].(map[string]any)
	if !ok {
		t.Fatalf("systemInstruction = %v, want an object carrying the parts", request["systemInstruction"])
	}
	encoded, _ := json.Marshal(si["parts"])
	if !strings.Contains(string(encoded), `"base system"`) || !strings.Contains(string(encoded), `"extra system"`) {
		t.Errorf("systemInstruction parts = %s, want both prompts", encoded)
	}

	contents, _ := request["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("contents = %d, want 3", len(contents))
	}
	for i, wantRole := range []string{"user", "model", "user"} {
		c := contents[i].(map[string]any)
		if c["role"] != wantRole {
			t.Errorf("contents[%d].role = %v, want %q", i, c["role"], wantRole)
		}
	}
}

// A thought part replays as a thought part, and the signature goes back on the
// part it arrived on — never moved to another one.
func TestGoogleGenerateContentSignatureStaysOnItsPart(t *testing.T) {
	record := googleGenerateContentStream(t, googleGenerateContentBody(
		`{"candidates":[{"content":{"parts":[{"text":"weighing it","thought":true},{"text":"42"}],"role":"model"},"finishReason":"STOP"}]}`,
	))
	// The fixture above has no signature; drive one in through the state instead
	// so the round trip is what is being tested.
	if len(record) < 2 {
		t.Fatalf("record = %v, want a reasoning part and a text part", record)
	}
	record[0].SetState(&chat.ProtocolState{
		Protocol: protocol.ProtocolGoogleGenerateContent,
		Data:     json.RawMessage(`"sig-abc"`),
	})

	request, _ := googleGenerateContentRequest(t, providers.BaseConfig{}, append(record, &chat.TextPart{Text: "next", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}}), nil)
	encoded, _ := json.Marshal(request["contents"])

	if !strings.Contains(string(encoded), `{"text":"weighing it","thought":true,"thoughtSignature":"sig-abc"}`) {
		t.Errorf("the signature did not ride its own part: %s", encoded)
	}
	if strings.Contains(string(encoded), `"thoughtSignature":"sig-abc","text":"42"`) {
		t.Errorf("the signature was moved onto another part: %s", encoded)
	}
}

// A signature arriving on a part of its own — no text at all — still reaches the
// record: the empty delta opens the block, and the state is the block.
func TestGoogleGenerateContentSignatureOnlyPartSurvives(t *testing.T) {
	record := googleGenerateContentStream(t, googleGenerateContentBody(
		`{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"sig-only"}],"role":"model"},"finishReason":"STOP"}]}`,
	))
	var found bool
	for _, p := range record {
		if st := p.GetState(); st != nil {
			found = true
			if st.Protocol != protocol.ProtocolGoogleGenerateContent {
				t.Errorf("state protocol = %q", st.Protocol)
			}
			if string(st.Data) != `"sig-only"` {
				t.Errorf("state data = %s, want the signature as a JSON string", st.Data)
			}
		}
	}
	if !found {
		t.Fatalf("the signature-only part was dropped: %v", record)
	}
}

// A function call: the arguments arrive whole, the call is replayed with its id,
// and the response answers with the same name and id. A call whose signature is
// missing goes out with the documented placeholder rather than a 400.
func TestGoogleGenerateContentFunctionCallAndResponse(t *testing.T) {
	readFile := chat.Tool{
		Definition: chat.ToolDefinition{Name: "read"},
		Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return []chat.ContentPart{&chat.TextPart{Text: "package main"}}, nil
		},
	}
	record := googleGenerateContentStream(t, googleGenerateContentBody(
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read","id":"call_1","args":{"path":"main.go"}},"thoughtSignature":"sig-1"}],"role":"model"},"finishReason":"STOP"}]}`,
	), readFile)

	var call *chat.ToolInputPart
	for _, p := range record {
		if c, ok := p.(*chat.ToolInputPart); ok {
			call = c
		}
	}
	if call == nil || call.ID != "call_1" || call.Name != "read" {
		t.Fatalf("tool call = %+v, want call_1/read", call)
	}
	if string(call.Input) != `{"path":"main.go"}` {
		t.Errorf("args = %s", call.Input)
	}
	if st := call.GetState(); st == nil || string(st.Data) != `"sig-1"` {
		t.Errorf("the call's state = %+v, want its signature", st)
	}

	history := make([]chat.ContentPart, 0, len(record)+1)
	history = append(history, record...)
	history = append(history, &chat.TextPart{Text: "done", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}})
	request, _ := googleGenerateContentRequest(t, providers.BaseConfig{}, history, nil)
	contents := googleGenerateContentMessages(t, request)

	callPart := googleGenerateContentParts(t, contents[0])[0]
	fc, _ := callPart["functionCall"].(map[string]any)
	if fc["name"] != "read" || fc["id"] != "call_1" {
		t.Errorf("the call is not replayed whole: %v", callPart)
	}
	if callPart["thoughtSignature"] != "sig-1" {
		t.Errorf("the call's signature = %v, want it on the call's own part", callPart["thoughtSignature"])
	}
	responsePart := googleGenerateContentParts(t, contents[1])[0]
	fr, _ := responsePart["functionResponse"].(map[string]any)
	if fr["name"] != "read" || fr["id"] != "call_1" {
		t.Errorf("the response does not answer by name and id: %v", responsePart)
	}
	resp, _ := fr["response"].(map[string]any)
	if resp["result"] != "package main" {
		t.Errorf("response.result = %v, want the tool's text", resp["result"])
	}

	// Same call with no signature of this protocol's: the placeholder.
	bare := &chat.ToolInputPart{ID: "call_2", Name: "read", Input: json.RawMessage(`{}`), ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}}
	req2, _ := googleGenerateContentRequest(t, providers.BaseConfig{}, []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		bare,
		&chat.ToolOutputPart{ID: "call_2", Output: []chat.ContentPart{&chat.TextPart{Text: "ok"}}, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool}},
	}, nil)
	part2 := googleGenerateContentParts(t, googleGenerateContentMessages(t, req2)[1])[0]
	if part2["thoughtSignature"] != googleGenerateContentSkipSignaturePlaceholder {
		t.Errorf("a call with no signature was sent with %v, want the placeholder", part2["thoughtSignature"])
	}
}

// The placeholder is the server's own sentinel; naming it here keeps the test
// honest about which string is going out.
const googleGenerateContentSkipSignaturePlaceholder = "skip_thought_signature_validator"

// A failure is a named key in the response object, not a flag.
func TestGoogleGenerateContentToolErrorIsNamedInTheResponse(t *testing.T) {
	call := &chat.ToolInputPart{ID: "c1", Name: "read", Input: json.RawMessage(`{}`), ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}}
	result := &chat.ToolOutputPart{ID: "c1", Output: []chat.ContentPart{&chat.TextPart{Text: "no such file"}}, IsError: true, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool}}
	request, _ := googleGenerateContentRequest(t, providers.BaseConfig{}, []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		call, result,
		&chat.TextPart{Text: "ok", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
		&chat.TextPart{Text: "next", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}, nil)
	encoded, _ := json.Marshal(request["contents"])
	if !strings.Contains(string(encoded), `"response":{"error":"no such file"}`) {
		t.Errorf("a failed result is not named as an error: %s", encoded)
	}
}

// Parallel calls stay together: one model content with both calls, then one user
// content with both responses. Interleaved, the API answers 400.
func TestGoogleGenerateContentParallelCallsKeepTheirTurns(t *testing.T) {
	history := []chat.ContentPart{
		&chat.TextPart{Text: "weather?", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.ToolInputPart{ID: "c1", Name: "weather", Input: json.RawMessage(`{"city":"sh"}`), ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
		&chat.ToolInputPart{ID: "c2", Name: "weather", Input: json.RawMessage(`{"city":"tyo"}`), ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
		&chat.ToolOutputPart{ID: "c1", Output: []chat.ContentPart{&chat.TextPart{Text: "cloudy"}}, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool}},
		&chat.ToolOutputPart{ID: "c2", Output: []chat.ContentPart{&chat.TextPart{Text: "sunny"}}, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool}},
		&chat.TextPart{Text: "both", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
		&chat.TextPart{Text: "thanks", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}
	request, _ := googleGenerateContentRequest(t, providers.BaseConfig{}, history, nil)
	contents, _ := request["contents"].([]any)

	// user prompt, model (2 calls), user (2 responses), model (text), user
	if len(contents) != 5 {
		t.Fatalf("contents = %d, want 5 (calls and responses each in one content): %v", len(contents), contents)
	}
	modelCalls := contents[1].(map[string]any)["parts"].([]any)
	if len(modelCalls) != 2 {
		t.Fatalf("the model content holds %d parts, want both calls", len(modelCalls))
	}
	responses := contents[2].(map[string]any)["parts"].([]any)
	if len(responses) != 2 {
		t.Fatalf("the response content holds %d parts, want both responses", len(responses))
	}
	if contents[2].(map[string]any)["role"] != "user" {
		t.Errorf("the tool responses' role = %v, want user", contents[2].(map[string]any)["role"])
	}
}

// A stream that stops without a finish reason is a cut stream, and the blocks it
// delivered still reach the record.
func TestGoogleGenerateContentStreamWithoutFinishReasonIsAnError(t *testing.T) {
	server := newMockSSEServer(t, googleGenerateContentBody(
		`{"candidates":[{"content":{"parts":[{"text":"half"}],"role":"model"}}]}`,
	))
	provider, err := providers.NewGoogleGenerateContent(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "gemini-test"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := provider.StreamMessages(t.Context(), testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	if _, err := drain(events); err != nil {
		gotErr = err
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "finish reason") {
		t.Fatalf("error = %v, want one naming the missing finish reason", gotErr)
	}
	if !strings.Contains(gotErr.Error(), "google-generate-content") {
		t.Fatalf("error = %v, want one naming the protocol", gotErr)
	}
}

// The reasons that are failures, and the one that is a truncation.
func TestGoogleGenerateContentFinishReasons(t *testing.T) {
	for _, tc := range []struct {
		reason   string
		wantErr  string // "" means a step, and wantStop says which
		wantStop string
	}{
		{"STOP", "", "stop"},
		{"MAX_TOKENS", "", "max_tokens"},
		{"CONTINUATION", "", "max_tokens"},
		{"SAFETY", "SAFETY", ""},
		{"MALFORMED_FUNCTION_CALL", "MALFORMED_FUNCTION_CALL", ""},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			server := newMockSSEServer(t, googleGenerateContentBody(
				fmt.Sprintf(`{"candidates":[{"content":{"parts":[{"text":"x"}],"role":"model"},"finishReason":%q}]}`, tc.reason),
			))
			provider, err := providers.NewGoogleGenerateContent(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "gemini-test"})
			if err != nil {
				t.Fatal(err)
			}
			events, err := provider.StreamMessages(t.Context(), testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), nil, "", "")
			if err != nil {
				t.Fatal(err)
			}
			all, gotErr := drain(events)
			var stop string
			for _, e := range all {
				if sc, ok := e.(chat.StepCompleteEvent); ok {
					stop = sc.StopReason
				}
			}
			if tc.wantErr != "" {
				if gotErr == nil || !strings.Contains(gotErr.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want one naming %s", gotErr, tc.wantErr)
				}
				return
			}
			if gotErr != nil {
				t.Fatalf("error = %v, want none", gotErr)
			}
			if stop != tc.wantStop {
				t.Errorf("stop reason = %q, want %q", stop, tc.wantStop)
			}
		})
	}
}

// A blocked prompt comes back as a 200 with no candidates: an error, not an
// empty answer.
func TestGoogleGenerateContentBlockedPromptIsAnError(t *testing.T) {
	server := newMockSSEServer(t, googleGenerateContentBody(`{"promptFeedback":{"blockReason":"SAFETY"}}`))
	provider, err := providers.NewGoogleGenerateContent(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "gemini-test"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := provider.StreamMessages(t.Context(), testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	if _, err := drain(events); err != nil {
		gotErr = err
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "SAFETY") {
		t.Fatalf("error = %v, want one naming the block reason", gotErr)
	}
}

// Media goes inline as a data URI; anything else is a note, because the API does
// not fetch a URL and this client issues no Files API reference.
func TestGoogleGenerateContentMediaMapping(t *testing.T) {
	const png = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	request, _ := googleGenerateContentRequest(t, providers.BaseConfig{}, []chat.ContentPart{
		&chat.TextPart{Text: "look", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.ImagePart{URI: png, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.ImagePart{URI: "https://example.com/a.png", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}, nil)
	parts := googleGenerateContentParts(t, googleGenerateContentMessages(t, request)[0])
	if len(parts) != 3 {
		t.Fatalf("parts = %v, want text, an inline blob and a note", parts)
	}
	blob, _ := parts[1]["inlineData"].(map[string]any)
	if blob["mimeType"] != "image/png" || !strings.HasPrefix(fmt.Sprint(blob["data"]), "iVBORw0KGgo") {
		t.Errorf("the inline image did not become an inlineData blob: %v", parts[1])
	}
	if note, _ := parts[2]["text"].(string); !strings.Contains(note, "NOT delivered to you") {
		t.Errorf("the URL image did not degrade to a note: %v", parts[2])
	}
	encoded, _ := json.Marshal(request["contents"])
	if strings.Contains(string(encoded), "https://example.com/a.png") {
		t.Errorf("a URL was sent as a media blob: %s", encoded)
	}
}

// A video's own settings go out in this wire's fields — fps as
// videoMetadata.fps, res = max as a per-part mediaResolution level. A field the
// part does not carry is omitted, so the API applies its own default, and a
// video that degrades to a note carries none. The rate is a number: a
// fractional one goes out as written (0.5 is one frame every two seconds).
func TestGoogleGenerateContentVideoSettings(t *testing.T) {
	const video = "data:video/mp4;base64,AAAAIGZ0eXA="
	request, _ := googleGenerateContentRequest(t, providers.BaseConfig{}, []chat.ContentPart{
		&chat.TextPart{Text: "watch", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.VideoPart{URI: video, FPS: 5, Res: 1, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.VideoPart{URI: video, Res: 1, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.VideoPart{URI: video, FPS: 8, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.VideoPart{URI: video, FPS: 0.5, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.VideoPart{URI: video, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
		&chat.VideoPart{URI: "https://example.com/a.mp4", FPS: 5, Res: 1, ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}, nil)
	parts := googleGenerateContentParts(t, googleGenerateContentMessages(t, request)[0])
	if len(parts) != 7 {
		t.Fatalf("parts = %v, want a text and six video parts", parts)
	}
	settings := func(p map[string]any) (fps any, level any) {
		vm, _ := p["videoMetadata"].(map[string]any)
		mr, _ := p["mediaResolution"].(map[string]any)
		return vm["fps"], mr["level"]
	}

	if fps, level := settings(parts[1]); fmt.Sprint(fps) != "5" || level != "MEDIA_RESOLUTION_HIGH" {
		t.Errorf("both settings = fps %v, level %v; want 5 and MEDIA_RESOLUTION_HIGH", fps, level)
	}
	if fps, level := settings(parts[2]); fps != nil || level != "MEDIA_RESOLUTION_HIGH" {
		t.Errorf("res alone = fps %v, level %v; want the level and no videoMetadata", fps, level)
	}
	if fps, level := settings(parts[3]); fmt.Sprint(fps) != "8" || level != nil {
		t.Errorf("fps alone = fps %v, level %v; want 8 and no mediaResolution", fps, level)
	}
	if fps, level := settings(parts[4]); fmt.Sprint(fps) != "0.5" || level != nil {
		t.Errorf("fractional fps = fps %v, level %v; want 0.5 and no mediaResolution", fps, level)
	}
	if fps, level := settings(parts[5]); fps != nil || level != nil {
		t.Errorf("unset video = fps %v, level %v; want both omitted", fps, level)
	}
	if note, _ := parts[6]["text"].(string); !strings.Contains(note, "NOT delivered to you") {
		t.Errorf("the URL video did not degrade to a note: %v", parts[6])
	}
	if _, ok := parts[6]["videoMetadata"]; ok {
		t.Errorf("a note carried video settings: %v", parts[6])
	}
}

// maxOutputTokens and the thinking config share generationConfig, so the user's
// reasoning_N merges into that object instead of replacing it.
func TestGoogleGenerateContentGenerationConfigMergesWithReasoning(t *testing.T) {
	level := 2
	request, _ := googleGenerateContentRequest(t, providers.BaseConfig{
		MaxTokens:      4096,
		ReasoningLevel: func() int { return level },
		ReasoningConfigs: map[int]json.RawMessage{
			2: json.RawMessage(`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH","includeThoughts":true}}}`),
		},
	}, testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), nil)

	encoded, _ := json.Marshal(request["generationConfig"])
	for _, want := range []string{`"maxOutputTokens":4096`, `"thinkingLevel":"HIGH"`, `"includeThoughts":true`} {
		if !strings.Contains(string(encoded), want) {
			t.Errorf("generationConfig = %s, want it to carry %s", encoded, want)
		}
	}
}

// The tool declarations are this protocol's shape: one tools entry carrying
// functionDeclarations.
func TestGoogleGenerateContentToolDeclarations(t *testing.T) {
	tools := []chat.ToolDefinition{{
		Name:        "read",
		Description: "read a file",
		Schema:      json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
	}}
	request, _ := googleGenerateContentRequest(t, providers.BaseConfig{}, testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), tools)
	encoded, _ := json.Marshal(request["tools"])
	if !strings.Contains(string(encoded), `"functionDeclarations":[{`) {
		t.Fatalf("tools = %s, want functionDeclarations", encoded)
	}
	if strings.Contains(string(encoded), `"parallel_tool_calls"`) {
		t.Errorf("a field this protocol does not define was sent: %s", encoded)
	}
}

// The task's record, assembled by chat.Loop from this provider's stream, for a
// step that ends in a tool call: the stop reason is the one chat.Loop reads as
// "the model asked for work", not a protocol-specific string.
func TestGoogleGenerateContentToolCallStopReason(t *testing.T) {
	server := newMockSSEServer(t, googleGenerateContentBody(
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read","id":"c1","args":{}}}],"role":"model"},"finishReason":"STOP"}]}`,
	))
	provider, err := providers.NewGoogleGenerateContent(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "gemini-test"})
	if err != nil {
		t.Fatal(err)
	}
	events, err := provider.StreamMessages(t.Context(), testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	all, streamErr := drain(events)
	if streamErr != nil {
		t.Fatalf("stream: %v", streamErr)
	}
	var stop string
	for _, e := range all {
		if sc, ok := e.(chat.StepCompleteEvent); ok {
			stop = sc.StopReason
		}
	}
	if stop != "tool_use" {
		t.Errorf("stop reason = %q, want tool_use", stop)
	}
}

// A functionCall without an id is legal on this wire, so the loop has to invent
// one (chat's streamAssembler owns tool-call identity; the provider passes the
// empty id along). The invented name is written into history, so it must be
// unique beyond one stream: two steps of one task (and a session reloaded with
// ids an earlier process invented) must not meet an id that is already there.
// The id also has to be made of the characters every wire accepts, which the
// model name is not.
func TestGoogleGenerateContentInventedCallIDsAreUniqueAcrossSteps(t *testing.T) {
	server := newMockSSEServer(t, googleGenerateContentBody(
		`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"read","args":{}}}],"role":"model"},"finishReason":"STOP"}]}`,
	))
	provider, err := providers.NewGoogleGenerateContent(providers.BaseConfig{APIKey: "k", BaseURL: server.URL, Model: "gemini-test"})
	if err != nil {
		t.Fatal(err)
	}

	runStep := func() string {
		var started, completed string
		loop := chat.NewLoop(chat.LoopConfig{MaxSteps: 1})
		_, err := loop.Run(context.Background(), chat.Model{Provider: provider}, testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}), func(ev chat.Event) error {
			switch e := ev.(type) {
			case chat.BlockOpen:
				if e.Kind == chat.BlockToolInput {
					started = e.CallID
				}
			case chat.BlockClose:
				if e.Kind == chat.BlockToolInput {
					completed = e.CallID
				}
			}
			return nil
		}, nil)
		if err != nil && !errors.Is(err, chat.ErrMaxStepsExceeded) {
			t.Fatalf("loop step over this stream failed: %v", err)
		}
		if started == "" || started != completed {
			t.Fatalf("invented call id start=%q complete=%q, want one non-empty id", started, completed)
		}
		return started
	}

	first := runStep()
	second := runStep()
	if first == second {
		t.Fatalf("two steps invented the same call id %q", first)
	}
	safe := regexp.MustCompile(`^call_[0-9a-f]+_[0-9]+$`)
	for _, id := range []string{first, second} {
		if !safe.MatchString(id) {
			t.Errorf("invented call id %q is not [A-Za-z0-9_]-safe with the call_ prefix", id)
		}
	}
}
