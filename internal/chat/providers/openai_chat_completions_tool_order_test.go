package providers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/chat/providers"
)

// A server may stream tool_call chunks out of index order — index 1 before
// index 0. The protocol's index is the model's declared order for parallel
// calls, and it is what the request must be rebuilt in (openAIConvertToolInputs
// emits tool_calls in array order, and openAIConvertToolOutputs emits one
// role:"tool" message per input in array order), so the array keeps index order
// regardless of arrival: closedToolCalls() sorts by it, and attachToolResults()
// sequences results by that same call order.
//
// Block keys are "tool:<index>", i.e. taken from the same protocol value, so
// identity and order agree by construction. Do not switch either to
// first-appearance order: that would number and lay out calls by streaming
// luck instead of by what the model asked for.
func TestOpenAIChatCompletionsKeepsToolOrderFromProtocolIndexNotArrival(t *testing.T) {
	server := newMockSSEServer(t, func(w io.Writer) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"working\"}}]}\n\n")
		// index 1 is streamed first on purpose.
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"call_second\",\"function\":{\"name\":\"noop\",\"arguments\":\"{}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_first\",\"function\":{\"name\":\"noop\",\"arguments\":\"{}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	provider, err := providers.NewOpenAIChatCompletions(providers.BaseConfig{APIKey: "test", BaseURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	noop := chat.Tool{
		Definition: chat.ToolDefinition{Name: "noop"},
		Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return []chat.ContentPart{&chat.TextPart{Text: "ok"}}, nil
		},
	}

	var nextID uint64
	loop := chat.NewLoop(chat.LoopConfig{
		IDs:   func() uint64 { nextID++; return nextID },
		Tools: []chat.Tool{noop}, MaxSteps: 1})
	_, err = loop.Run(context.Background(), chat.Model{Provider: provider},
		testMsg(chat.RoleUser, &chat.TextPart{Text: "hi"}),
		func(ev chat.Event) error {
			d, ok := ev.(chat.StepDone)
			if !ok {
				return nil
			}
			contents := d.Parts
			var inputs, outputs []string
			seenID := map[uint64]bool{}
			checkID := func(p chat.ContentPart, label string) {
				t.Helper()
				id := p.GetHistoryID()
				if id == 0 {
					t.Errorf("%s persisted with no history ID", label)
				}
				if seenID[id] {
					t.Errorf("duplicate history ID %d on %s", id, label)
				}
				seenID[id] = true
			}
			for _, p := range contents {
				switch v := p.(type) {
				case *chat.ToolInputPart:
					inputs = append(inputs, v.ID)
					checkID(p, "tool call "+v.ID)
				case *chat.ToolOutputPart:
					outputs = append(outputs, v.ID)
					checkID(p, "tool result "+v.ID)
				}
			}
			want := []string{"call_first", "call_second"} // protocol index order
			if len(inputs) != 2 || inputs[0] != want[0] || inputs[1] != want[1] {
				t.Errorf("tool call order = %v, want %v (protocol index, not arrival)", inputs, want)
			}
			if len(outputs) != 2 || outputs[0] != want[0] || outputs[1] != want[1] {
				t.Errorf("tool result order = %v, want %v (results follow call order)", outputs, want)
			}
			return fmt.Errorf("stop")
		}, nil)
	if err == nil {
		t.Fatal("probe expected the loop to stop via StepDone")
	}
}
