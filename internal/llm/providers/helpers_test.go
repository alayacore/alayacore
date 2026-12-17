package providers_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alayacore/alayacore/internal/llm"
)

// testMsg builds the flat ContentParts a provider call takes from a role and
// the parts of one message. Shared by the unit tests and the integration
// tests, so it lives outside integration_test.go's build tag.
func testMsg(role llm.MessageRole, parts ...llm.ContentPart) []llm.ContentPart {
	for _, p := range parts {
		p.SetRole(role)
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
// its ToolInputDeltaEvent fragments. That is the same join llm.Agent's assembler
// performs, gathered here so a wire-decoding test can still assert on a call's
// assembled input.
//
// Blocks are tracked by their stream key, not by call ID, because the key is what
// the protocol guarantees to be unique and stable: a server that omits or repeats
// an ID would otherwise merge two calls into one.
func streamedToolParts(events iter.Seq2[llm.StreamEvent, error]) []llm.ToolInputPart {
	var order []string
	byKey := map[string]*llm.ToolInputPart{}
	for event := range events {
		switch e := event.(type) {
		case llm.ToolInputStartEvent:
			if _, seen := byKey[e.Key]; !seen {
				order = append(order, e.Key)
				byKey[e.Key] = &llm.ToolInputPart{}
			}
			part := byKey[e.Key]
			if e.ID != "" {
				part.ID = e.ID
			}
			if e.Name != "" {
				part.Name = e.Name
			}
		case llm.ToolInputDeltaEvent:
			part, seen := byKey[e.Key]
			if !seen {
				order = append(order, e.Key)
				part = &llm.ToolInputPart{}
				byKey[e.Key] = part
			}
			if e.ID != "" && part.ID == "" {
				part.ID = e.ID
			}
			part.Input = append(part.Input, e.Delta...)
		}
	}
	out := make([]llm.ToolInputPart, 0, len(order))
	for _, key := range order {
		out = append(out, *byKey[key])
	}
	return out
}

// stepRecord runs a provider's stream through a real agent step and returns the
// content parts that reached history. Tests asking "what did this task record"
// need this rather than an inspection of the events: the record is assembled by
// llm.Agent, so asserting on events alone would not notice a broken assembly, and
// asserting on a hand-built copy would test the test.
func stepRecord(t *testing.T, provider llm.Provider) []llm.ContentPart {
	return stepRecordWithTools(t, provider)
}

// stepRecordWithTools is stepRecord for streams whose tool calls must actually
// execute, which is the only way their results reach the record.
func stepRecordWithTools(t *testing.T, provider llm.Provider, tools ...llm.Tool) []llm.ContentPart {
	t.Helper()
	parts, err := recordOfStepWithTools(t, provider, tools...)
	if err != nil && !errors.Is(err, llm.ErrMaxStepsExceeded) {
		t.Fatalf("agent step over this stream failed: %v", err)
	}
	return parts
}

// recordOfStep is stepRecord without the verdict: it returns the record a step
// reached history alongside the error the caller saw, for tests whose subject is
// a step that ends in failure. A failed step still publishes, so ignoring the
// error here would hide exactly the thing those tests are about.
func recordOfStep(t *testing.T, provider llm.Provider) ([]llm.ContentPart, error) {
	return recordOfStepWithTools(t, provider)
}

func recordOfStepWithTools(t *testing.T, provider llm.Provider, tools ...llm.Tool) ([]llm.ContentPart, error) {
	t.Helper()
	next := uint64(1)
	var published []llm.ContentPart
	var failure error
	agent := llm.NewAgent(llm.AgentConfig{Provider: provider, Tools: tools, MaxSteps: 1})
	if _, err := agent.Stream(context.Background(),
		testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}),
		llm.StreamCallbacks{
			IDGen:               func() uint64 { n := next; next++; return n },
			OnReasoningDelta:    func(string, uint64) error { return nil },
			OnReasoningComplete: func(string, uint64) error { return nil },
			OnTextDelta:         func(string, uint64) error { return nil },
			OnTextComplete:      func(string, uint64) error { return nil },
			OnToolInputStart:    func(_, _ string, _ uint64) error { return nil },
			OnToolInputDelta:    func(_, _ string, _ uint64) error { return nil },
			OnToolInputComplete: func(string, json.RawMessage, uint64) error { return nil },
			OnStepFinish: func(c []llm.ContentPart, _ llm.Usage) error {
				published = append([]llm.ContentPart{}, c...)
				return nil
			},
		}); err != nil {
		failure = err
	}
	// OnStepFinish publishes the accumulated conversation, prompt included. A
	// test asking what *this task* recorded wants the assistant's parts only.
	var step []llm.ContentPart
	for _, p := range published {
		if p.GetRole() != llm.RoleUser {
			step = append(step, p)
		}
	}
	return step, failure
}

// stepEventOf streams the same response again and returns the step event, for a
// test that already consumed the first stream collecting tool calls.
func stepEventOf(t *testing.T, provider llm.Provider) *llm.StepCompleteEvent {
	t.Helper()
	events, err := provider.StreamMessages(context.Background(),
		testMsg(llm.RoleUser, &llm.TextPart{Text: "hi"}), nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for event := range events {
		if e, ok := event.(llm.StepCompleteEvent); ok {
			return &e
		}
	}
	return nil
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
