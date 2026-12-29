package providers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/providers"
)

// captureRawMessages returns the wire messages exactly as bytes, in order.
// Byte-level rather than decoded: the properties under test are about
// serialization stability, and a decoded round-trip would hide key ordering.
func captureRawMessages(t *testing.T, contents []chat.ContentPart) []json.RawMessage {
	t.Helper()

	var captured []json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		captured = body.Messages
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)

	p, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{APIKey: "test-key", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	// fps/media_resolution are embedded in every video block, so they must be a
	// pure function of the record. They live on the VideoPart (below,
	// non-default on purpose) rather than on the provider — the exact property
	// that keeps an earlier message from being rewritten when a later setting
	// changes.

	events, err := p.StreamMessages(context.Background(), contents, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	drain(events)
	return captured
}

// mediaRound builds one assistant tool_call plus a tool result carrying both an
// image and a video, so the round produces a promoted user message. The video
// carries non-default fps/resolution so the promoted bytes exercise them.
func mediaRound(id string) []chat.ContentPart {
	out := &chat.ToolOutputPart{ID: id, Output: []chat.ContentPart{
		&chat.TextPart{Text: "Read " + id},
		&chat.ImagePart{URI: mustPNGDataURI(1, 1)},
		&chat.VideoPart{URI: "data:video/mp4;base64,BBBB", FPS: 4, Res: 0},
	}}
	out.SetRole(chat.RoleTool)
	contents := testMsg(chat.RoleAssistant,
		&chat.ToolInputPart{ID: id, Name: "read", Input: json.RawMessage(`{"path":"x"}`)})
	return append(contents, out)
}

// TestOpenAIChatCompletionsPromotionIsDeterministicAndPrefixStable locks the property asserted
// in docs/providers.md → "Tool results": promoted media sits in the MIDDLE of
// the conversation (a user message after the tool messages), so it must be a
// pure function of history. If it were not, every task would rewrite the prefix
// from that point and destroy provider-side prompt caching.
//
// This is the rare case where a regression is invisible in behavior: requests
// still succeed, answers stay correct — only cache hit rates (and the bill)
// move. A future "optimization" that memoizes, reorders, or lets request state
// leak into the promoted message would break it silently.
func TestOpenAIChatCompletionsPromotionIsDeterministicAndPrefixStable(t *testing.T) {
	// Built as independent groups so neither history can alias the other's
	// backing array.
	concat := func(groups ...[]chat.ContentPart) []chat.ContentPart {
		var out []chat.ContentPart
		for _, g := range groups {
			out = append(out, g...)
		}
		return out
	}
	start := testMsg(chat.RoleUser, &chat.TextPart{Text: "start"})
	turn1 := concat(start, mediaRound("call-1"))
	turn2 := concat(start, mediaRound("call-1"),
		testMsg(chat.RoleAssistant, &chat.TextPart{Text: "and again"}),
		mediaRound("call-2"))

	first := captureRawMessages(t, turn1)
	again := captureRawMessages(t, turn1)

	if len(first) != len(again) {
		t.Fatalf("same history serialized to %d then %d messages — not deterministic", len(first), len(again))
	}
	for i := range first {
		if string(first[i]) != string(again[i]) {
			t.Fatalf("message %d differs across identical requests:\n %s\n %s", i, first[i], again[i])
		}
	}

	// Non-vacuity: the property must be exercised on a promoted message, not
	// merely on a conversation that happens to have none.
	if len(first) != 4 {
		t.Fatalf("got %d messages, want 4 (user, assistant, tool, promoted user):\n%s", len(first), first)
	}
	promoted := string(first[3])
	if !strings.Contains(promoted, "Media returned by tool result") {
		t.Fatalf("message 3 is not the promoted media message, so the prefix claim below proves nothing: %s", promoted)
	}

	grown := captureRawMessages(t, turn2)
	if len(grown) <= len(first) {
		t.Fatalf("task 2 produced %d messages, expected more than task 1's %d", len(grown), len(first))
	}
	for i := range first {
		if string(first[i]) != string(grown[i]) {
			t.Fatalf("task 1 is no longer an exact prefix of task 2 at message %d — every provider cache from this point on would miss:\n turn1: %s\n turn2: %s",
				i, first[i], grown[i])
		}
	}
}
