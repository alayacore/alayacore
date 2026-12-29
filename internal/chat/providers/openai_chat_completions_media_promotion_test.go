package providers_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

// These tests cover media promotion out of OpenAI tool results: a `tool`
// message can only carry a string, so media returned by a tool is moved onto a
// follow-up `user` message that accepts a content array. Promotion is the only
// way a model on this protocol can actually see a multimodal file it asked a
// tool to read.

// TestOpenAIChatCompletionsToolResultImageIsPromoted locks the core capability: an image
// returned by a tool reaches the model as pixels, on a user message that comes
// AFTER the tool message. The result carries the image and nothing else — which
// is what read returns — so the label the tool message is left with is the
// provider's own, not a copy of the tool's.
func TestOpenAIChatCompletionsToolResultImageIsPromoted(t *testing.T) {
	msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID:     "call-1",
		Output: []chat.ContentPart{&chat.ImagePart{URI: testImageURI}},
	}))

	if got, want := roles(msgs), []string{"user", "assistant", "tool", "user"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("roles = %v, want %v (media must be promoted after every tool message)", got, want)
	}

	// The tool message stays a plain string and points forward, so the model
	// does not read "[Image (image/png)]" as "pixels unavailable".
	toolContent, ok := msgs[2]["content"].(string)
	if !ok {
		t.Fatalf("tool content = %T, want string", msgs[2]["content"])
	}
	for _, want := range []string{"[Image (image/png)]", "attached to the next message"} {
		if !strings.Contains(toolContent, want) {
			t.Errorf("tool content missing %q: %s", want, toolContent)
		}
	}
	// Success is the unmarked form: the content is the tool's own text, with no
	// envelope and no failure marker, so nothing is spent on saying "fine".
	if strings.Contains(toolContent, `"status"`) || strings.HasPrefix(toolContent, "Error: ") {
		t.Errorf("a successful result must carry no wrapper and no marker: %s", toolContent)
	}

	promoted := contentBlocks(t, msgs[3])
	if got, want := blockTypes(promoted), []string{"text", "image_url"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("promoted block types = %v, want %v", got, want)
	}
	if !strings.Contains(promoted[0]["text"].(string), "call-1") {
		t.Errorf("promoted heading missing tool_call id: %s", promoted[0]["text"])
	}
	img, ok := promoted[1]["image_url"].(map[string]any)
	if !ok || img["url"] != testImageURI {
		t.Errorf("promoted image_url = %v, want url %s", promoted[1]["image_url"], testImageURI)
	}
}

// TestOpenAIChatCompletionsToolMediaAggregatedIntoOneMessage checks that a parallel batch
// produces exactly one promoted message, that each media-carrying result opens
// its own heading, and that a text-only result contributes nothing at all.
func TestOpenAIChatCompletionsToolMediaAggregatedIntoOneMessage(t *testing.T) {
	msgs := captureMessages(t, toolRound(
		&chat.ToolOutputPart{ID: "call-1", Output: []chat.ContentPart{&chat.ImagePart{URI: testImageURI}}},
		&chat.ToolOutputPart{ID: "call-2", Output: []chat.ContentPart{&chat.TextPart{Text: "plain result"}}},
		&chat.ToolOutputPart{ID: "call-3", Output: []chat.ContentPart{&chat.VideoPart{URI: testVideoURI}}},
	))

	if got, want := roles(msgs), []string{"user", "assistant", "tool", "tool", "tool", "user"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("roles = %v, want %v (one promoted message, after all tool messages)", got, want)
	}

	promoted := contentBlocks(t, msgs[5])
	if got, want := blockTypes(promoted), []string{"text", "image_url", "text", "video_url"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("promoted block types = %v, want %v (each result opens a section)", got, want)
	}
	if h := promoted[0]["text"].(string); !strings.Contains(h, "call-1") {
		t.Errorf("first heading should name call-1: %s", h)
	}
	if h := promoted[2]["text"].(string); !strings.Contains(h, "call-3") {
		t.Errorf("second heading should name call-3: %s", h)
	}
	body, _ := json.Marshal(promoted)
	if strings.Contains(string(body), "call-2") {
		t.Errorf("call-2 returned no media and must not appear in the promoted message: %s", body)
	}
}

// TestOpenAIChatCompletionsToolMediaGroupedPerResult locks the case a single global header
// could not express: one MCP call may return several items, so when call-1
// yields two visually identical PNGs and call-3 yields a third, the only thing
// that tells them apart is which heading they sit under. A header listing ids
// would leave the model to count items per id to find the boundary — and a
// miscount misattributes media without any error to show for it.
func TestOpenAIChatCompletionsToolMediaGroupedPerResult(t *testing.T) {
	msgs := captureMessages(t, toolRound(
		&chat.ToolOutputPart{ID: "call-1", Output: []chat.ContentPart{
			&chat.ImagePart{URI: mustPNGDataURI(1, 1)},
			&chat.ImagePart{URI: mustPNGDataURI(1, 2)},
		}},
		&chat.ToolOutputPart{ID: "call-3", Output: []chat.ContentPart{
			&chat.ImagePart{URI: mustPNGDataURI(2, 1)},
		}},
	))

	promoted := contentBlocks(t, msgs[4])
	want := []string{"text", "image_url", "image_url", "text", "image_url"}
	if got := blockTypes(promoted); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("promoted block types = %v, want %v", got, want)
	}
	// The second heading must land after call-1's two items, not before them.
	if h := promoted[0]["text"].(string); !strings.Contains(h, "call-1") {
		t.Errorf("heading 0 should name call-1: %s", h)
	}
	if h := promoted[3]["text"].(string); !strings.Contains(h, "call-3") {
		t.Errorf("heading 3 should name call-3: %s", h)
	}
	// One heading per result, not one per item.
	headings := 0
	for _, b := range promoted {
		if b["type"] == "text" {
			headings++
		}
	}
	if headings != 2 {
		t.Errorf("got %d headings, want 2 (one per media-carrying result)", headings)
	}
	// The tool message still reports both items as attached, so the counts agree
	// with the number of blocks delivered.
	content, ok := msgs[2]["content"].(string)
	if !ok {
		t.Fatalf("tool content = %T, want string", msgs[2]["content"])
	}
	if n := strings.Count(content, "attached to the next message"); n != 2 {
		t.Errorf("call-1 reported %d attached items, want 2: %s", n, content)
	}
}

// TestOpenAIChatCompletionsToolResultVideoPromotedWithConfig verifies video carries the
// fps/media_resolution settings (a non-standard extension the video-capable
// gateways expect).
func TestOpenAIChatCompletionsToolResultVideoPromotedWithConfig(t *testing.T) {
	msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID:     "call-1",
		Output: []chat.ContentPart{&chat.VideoPart{URI: testVideoURI, FPS: 8, Res: 1}},
	}))

	promoted := contentBlocks(t, msgs[3])
	v := promoted[1]
	if v["fps"] != float64(8) {
		t.Errorf("fps = %v, want 8", v["fps"])
	}
	if v["media_resolution"] != "max" {
		t.Errorf("media_resolution = %v, want max", v["media_resolution"])
	}
	if url := v["video_url"].(map[string]any)["url"]; url != testVideoURI {
		t.Errorf("video url = %v, want %s", url, testVideoURI)
	}
}

// TestOpenAIChatCompletionsToolResultVideoFractionalFPS: a video's rate is a
// number on this wire too, so a fraction goes out as written (0.5 = one frame
// every two seconds) instead of being rounded by the core on the way.
func TestOpenAIChatCompletionsToolResultVideoFractionalFPS(t *testing.T) {
	msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID:     "call-1",
		Output: []chat.ContentPart{&chat.VideoPart{URI: testVideoURI, FPS: 0.5, Res: 0}},
	}))

	v := contentBlocks(t, msgs[3])[1]
	if v["fps"] != 0.5 {
		t.Errorf("fps = %v, want 0.5", v["fps"])
	}
}

// TestOpenAIChatCompletionsToolResultAudioPromoted checks audio becomes input_audio with raw
// base64 plus a format derived from the MIME type.
func TestOpenAIChatCompletionsToolResultAudioPromoted(t *testing.T) {
	msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID:     "call-1",
		Output: []chat.ContentPart{&chat.AudioPart{URI: testWavURI}},
	}))

	promoted := contentBlocks(t, msgs[3])
	if got, want := blockTypes(promoted), []string{"text", "input_audio"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("promoted block types = %v, want %v", got, want)
	}
	audio := promoted[1]["input_audio"].(map[string]any)
	if audio["data"] != "UklGRiQ=" || audio["format"] != "wav" {
		t.Errorf("input_audio = %v, want base64 data + format wav", audio)
	}
}

// TestOpenAIChatCompletionsToolMediaNotPromoted covers the shapes Chat Completions cannot
// carry as blocks: documents (no block type) and audio behind a remote URL
// (server will not fetch it). These must keep being flattened to text and must
// not spawn a promoted message, or we would send a user message with nothing
// but a label in it.
func TestOpenAIChatCompletionsToolMediaNotPromoted(t *testing.T) {
	cases := []struct {
		name     string
		part     chat.ContentPart
		wantText string
	}{
		{"document", &chat.DocumentPart{URI: testPDFURI}, "[Document (application/pdf)]"},
		{"remote audio url", &chat.AudioPart{URI: "https://example.com/a.mp3"}, "[Audio: https://example.com/a.mp3]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
				ID:     "call-1",
				Output: []chat.ContentPart{tc.part},
			}))

			if len(msgs) != 3 {
				t.Fatalf("got %d messages %v, want 3 (nothing to promote)", len(msgs), roles(msgs))
			}
			content, ok := msgs[2]["content"].(string)
			if !ok {
				t.Fatalf("tool content = %T, want string", msgs[2]["content"])
			}
			if !strings.Contains(content, tc.wantText) {
				t.Errorf("tool content missing %q: %s", tc.wantText, content)
			}
			if strings.Contains(content, "attached to the next message") {
				t.Errorf("non-promotable media must not point forward: %s", content)
			}
		})
	}
}

// TestOpenAIChatCompletionsNoMediaAddsNoUserMessage is the regression guard: text-only tool
// results must produce exactly one tool message, as before promotion existed.
func TestOpenAIChatCompletionsNoMediaAddsNoUserMessage(t *testing.T) {
	msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID:     "call-1",
		Output: []chat.ContentPart{&chat.TextPart{Text: "Result A"}},
	}))

	if got, want := roles(msgs), []string{"user", "assistant", "tool"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("roles = %v, want %v", got, want)
	}
	if c := msgs[2]["content"].(string); !strings.Contains(c, "Result A") {
		t.Errorf("tool text lost: %s", c)
	}
}

// TestOpenAIChatCompletionsErrorToolResultMediaPromoted: screenshots and frames can come back
// on a failed run (a test harness returning the captured screen). The failure
// marker must survive and the media must still be visible.
func TestOpenAIChatCompletionsErrorToolResultMediaPromoted(t *testing.T) {
	msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID:      "call-1",
		IsError: true,
		Output:  []chat.ContentPart{&chat.ImagePart{URI: testImageURI}},
	}))

	// The marker is inline and at the very start, so it covers the whole
	// content rather than the first line: this protocol has no is_error field.
	if c := msgs[2]["content"].(string); !strings.HasPrefix(c, "Error: ") {
		t.Errorf("failed result lost its inline marker: %s", c)
	}
	if got, want := blockTypes(contentBlocks(t, msgs[3])), []string{"text", "image_url"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("promoted block types = %v, want %v", got, want)
	}
}

// TestOpenAIChatCompletionsToolTextIsSentVerbatim: a tool message's content is the tool's own
// text, unescaped and unwrapped. The form that carried the failure bit as
// {"status":...,"data":...} cost every single result 29 characters plus an
// escape pass over every newline, quote and backslash, and this is the
// regression guard for that.
func TestOpenAIChatCompletionsToolTextIsSentVerbatim(t *testing.T) {
	const text = "line one\nhe said \"hi\"\nC:\\tmp\\x"
	msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID: "call-1", Output: []chat.ContentPart{&chat.TextPart{Text: text}},
	}))

	got, ok := msgs[2]["content"].(string)
	if !ok {
		t.Fatalf("tool content = %T, want string", msgs[2]["content"])
	}
	if got != text {
		t.Errorf("tool text was rewritten:\n got %q\nwant %q", got, text)
	}
}

// TestOpenAIChatCompletionsToolErrorMarker pins the failure marker exactly: inline, at the very
// start, and the only addition to the text. A newline of its own, a different
// word, or a return of the JSON envelope must all fail here — the tool's own
// header lines ("Exit Code: 130") already open the text, so a separate marker
// line would stack two headers with the reason second.
func TestOpenAIChatCompletionsToolErrorMarker(t *testing.T) {
	msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID:      "call-1",
		IsError: true,
		Output:  []chat.ContentPart{&chat.TextPart{Text: "Exit Code: 130\nCommand canceled."}},
	}))

	if got, want := msgs[2]["content"].(string), "Error: Exit Code: 130\nCommand canceled."; got != want {
		t.Errorf("tool error content = %q, want %q", got, want)
	}
}

// TestOpenAIChatCompletionsSeparateRoundsPromoteSeparately checks each tool round gets its own
// promoted message right after its own tool messages — interleaving them all
// into one trailing message would detach media from the round that produced it.
func TestOpenAIChatCompletionsSeparateRoundsPromoteSeparately(t *testing.T) {
	contents := toolRound(&chat.ToolOutputPart{
		ID:     "call-1",
		Output: []chat.ContentPart{&chat.ImagePart{URI: testImageURI}},
	})
	contents = append(contents, testMsg(chat.RoleAssistant,
		&chat.TextPart{Text: "one more"},
		&chat.ToolInputPart{ID: "call-2", Name: "read", Input: json.RawMessage(`{}`)},
	)...)
	contents = append(contents, testMsg(chat.RoleTool,
		&chat.ToolOutputPart{ID: "call-2", Output: []chat.ContentPart{&chat.ImagePart{URI: testImageURI}}},
	)...)

	msgs := captureMessages(t, contents)
	wantRoles := []string{"user", "assistant", "tool", "user", "assistant", "tool", "user"}
	if got := roles(msgs); strings.Join(got, ",") != strings.Join(wantRoles, ",") {
		t.Fatalf("roles = %v, want %v", got, wantRoles)
	}
	for _, i := range []int{3, 6} {
		if got, want := blockTypes(contentBlocks(t, msgs[i])), []string{"text", "image_url"}; strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("message %d block types = %v, want %v", i, got, want)
		}
	}
}

// TestOpenAIChatCompletionsUserAttachedMediaUnchanged guards the refactor that made promotion
// share openAIMediaBlock with the regular content path: user-attached media
// must keep its exact wire shape.
func TestOpenAIChatCompletionsUserAttachedMediaUnchanged(t *testing.T) {
	contents := testMsg(chat.RoleUser,
		&chat.TextPart{Text: "look"},
		&chat.ImagePart{URI: testImageURI},
		&chat.AudioPart{URI: testWavURI},
		&chat.VideoPart{URI: testVideoURI},
		&chat.DocumentPart{URI: testPDFURI},
	)

	msgs := captureMessages(t, contents)
	blocks := contentBlocks(t, msgs[0])
	want := []string{"text", "image_url", "input_audio", "video_url", "text"}
	if got := blockTypes(blocks); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("block types = %v, want %v (PDF stays a text placeholder)", got, want)
	}
	doc, _ := blocks[4]["text"].(string)
	if !strings.Contains(doc, "no document block") || !strings.Contains(doc, "NOT delivered") {
		t.Errorf("document placeholder must say the content was not delivered: %s", doc)
	}
	if v := blocks[3]; v["fps"] != float64(2) || v["media_resolution"] != "default" {
		t.Errorf("video defaults = %v/%v, want 2/default", v["fps"], v["media_resolution"])
	}
}

// TestOpenAIChatCompletionsToolMediaWithUnfetchableURINotPromoted covers the trust boundary.
// Promotion forwards the URI verbatim, so a value the server cannot retrieve
// (bare filesystem path, file:// URI, empty string) would fail the whole
// request rather than one block. These must fall back to a text note saying
// the content was not delivered.
func TestOpenAIChatCompletionsToolMediaWithUnfetchableURINotPromoted(t *testing.T) {
	cases := []struct {
		name string
		part chat.ContentPart
	}{
		{"bare image path", &chat.ImagePart{URI: "/tmp/diagram.png"}},
		{"file uri", &chat.ImagePart{URI: "file:///tmp/diagram.png"}},
		{"empty uri", &chat.ImagePart{URI: ""}},
		{"bare video path", &chat.VideoPart{URI: "clip.mp4"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
				ID:     "call-1",
				Output: []chat.ContentPart{tc.part},
			}))

			if len(msgs) != 3 {
				t.Fatalf("got %d messages %v, want 3 — unfetchable URI must not spawn a promoted message", len(msgs), roles(msgs))
			}
			content, ok := msgs[2]["content"].(string)
			if !ok {
				t.Fatalf("tool content = %T, want string", msgs[2]["content"])
			}
			if strings.Contains(content, "attached to the next message") {
				t.Errorf("unfetchable URI pointed forward: %s", content)
			}
			if !strings.Contains(content, "NOT delivered") {
				t.Errorf("unfetchable media must say the content was not delivered: %s", content)
			}
			// Nothing on the wire may reference a media block.
			body, _ := json.Marshal(msgs)
			for _, bad := range []string{"image_url", "video_url", "input_audio"} {
				if strings.Contains(string(body), bad) {
					t.Errorf("request carries %s for unfetchable uri: %s", bad, content)
				}
			}
		})
	}
}

// TestOpenAIChatCompletionsDocumentPayloadNotEchoed guards the placeholder text itself. A
// document arrives as a data URI carrying the whole file, so a placeholder built
// from the URI puts the largest thing in the conversation into a text block no
// model can use — the mistake anthropicUnsupportedMediaBlock documents. Both
// paths that can flatten a document must name the media type and say it was not
// delivered.
func TestOpenAIChatCompletionsDocumentPayloadNotEchoed(t *testing.T) {
	// A distinctive body: if it turns up in the text, the payload leaked.
	payload := "JVBERi0xLjQKJcOkw7zDtsOfCjIgMCBvYmoK"
	uri := "data:application/pdf;base64," + payload

	userText := contentBlocks(t, captureMessages(t,
		testMsg(chat.RoleUser, &chat.DocumentPart{URI: uri}))[0])[0]["text"].(string)
	toolMsgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID: "c1", Output: []chat.ContentPart{&chat.DocumentPart{URI: uri}},
	}))
	toolText, _ := toolMsgs[2]["content"].(string)

	for name, text := range map[string]string{"user message": userText, "tool result": toolText} {
		if strings.Contains(text, payload) {
			t.Errorf("%s echoes the base64 payload: %s", name, text)
		}
		if !strings.Contains(text, "application/pdf") {
			t.Errorf("%s does not name the media type: %s", name, text)
		}
		if !strings.Contains(text, "NOT delivered") {
			t.Errorf("%s does not say the content was not delivered: %s", name, text)
		}
	}
}

// TestOpenAIChatCompletionsRemoteImageURLStillPromoted is the other side of the boundary: a
// remote http(s) URL is the server's to fetch, and promoting it is the feature.
func TestOpenAIChatCompletionsRemoteImageURLStillPromoted(t *testing.T) {
	msgs := captureMessages(t, toolRound(&chat.ToolOutputPart{
		ID:     "call-1",
		Output: []chat.ContentPart{&chat.ImagePart{URI: "https://example.com/a.png"}},
	}))

	if len(msgs) != 4 {
		t.Fatalf("got %d messages %v, want 4 (remote URL is promotable)", len(msgs), roles(msgs))
	}
	blocks := contentBlocks(t, msgs[3])
	if blocks[1]["type"] != "image_url" {
		t.Fatalf("promoted block type = %v, want image_url", blocks[1]["type"])
	}
	if url := blocks[1]["image_url"].(map[string]any)["url"]; url != "https://example.com/a.png" {
		t.Errorf("url = %v, want the remote URL unchanged", url)
	}
}
