package llm

// What a panic inside a tool means.
//
// A tool call is the one part of a step that runs on a goroutine of its own (in
// the default mode), so the recover in streamEvents — which exists precisely so a
// bug cannot take the content the user watched — cannot see it. These tests pin
// the answer: the step ends and reports it, the process and the conversation
// survive, and the history keeps what the step had already recorded.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// panickingProvider asks for one call of "boom" after saying something, so the
// step has both text to salvage and a call that never gets a result.
func panickingProvider() *mockProviderWithTextAndTools {
	return &mockProviderWithTextAndTools{responses: []mockResponse{
		{text: "thinking out loud", toolCalls: []ToolInputPart{
			{ID: "call_1", Name: "boom", Input: []byte("{}")},
		}},
		{text: "never reached"},
	}}
}

func boomTool() []Tool {
	return []Tool{{
		Definition: ToolDefinition{Name: "boom", Schema: json.RawMessage(`{"type":"object","properties":{}}`)},
		Execute: func(context.Context, json.RawMessage) ([]ContentPart, error) {
			panic("kaboom")
		},
	}}
}

// The bug this covers: the panic used to reach the runtime from a tool
// goroutine, and the runtime answers that by ending the process — taking the
// conversation with it, which is the one thing the agent's own recover refuses to
// allow.
//
// The panic must not become a tool result either: a result is model-visible text
// that history keeps and every later request re-sends. The frame asserted below
// is not one — it is the step's settlement of a window it leaves without a
// result, so it carries one sentence and no stack, and history stays free of it.
func TestToolPanicEndsTheStepNotTheProcess(t *testing.T) {
	t.Run("parallel", func(t *testing.T) {
		var (
			finished []ContentPart
			settled  []string
		)
		agent := NewAgent(AgentConfig{
			Provider: panickingProvider(),
			Tools:    boomTool(),
			MaxSteps: 3,
		})

		_, err := agent.Stream(context.Background(), userText(), StreamCallbacks{
			OnStepFinish: func(contents []ContentPart, _ Usage) error {
				finished = contents
				return nil
			},
			OnToolOutput: func(_ string, contents []ContentPart, _ error, _ uint64, _ time.Time) error {
				var text strings.Builder
				for _, p := range contents {
					if tp, ok := p.(*TextPart); ok {
						text.WriteString(tp.Text)
					}
				}
				settled = append(settled, text.String())
				return nil
			},
		})

		if err == nil {
			t.Fatal("Stream error = nil, want the panic reported as the step's failure")
		}
		// The name and the value are what a reader needs to find the bug; the
		// stack is there because recovering is what hides it.
		for _, want := range []string{`panic in tool "boom"`, "kaboom", "goroutine"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to contain %q", err, want)
			}
		}
		// The window must not be left spinning, and what it is told must be the
		// settlement sentence — a stack would be re-sent by every later request
		// if it ever reached history.
		if len(settled) != 1 || settled[0] != errToolCallIncomplete.Error() {
			t.Errorf("tool frames = %q, want exactly the settlement sentence %q", settled, errToolCallIncomplete.Error())
		}

		// The step's other content is not the panic's to take: the text that
		// streamed before the call is in the history the step finished on.
		if countText(finished, "thinking out loud") != 1 {
			t.Errorf("finished history = %v, want the streamed text kept", finished)
		}
		// The call is in the record, paired with a result that says it did not
		// complete. What must not be replayed is the call WITHOUT one, and what
		// must not enter history at all is the stack: the result carries the
		// settlement sentence, so a later request re-sends that and never the
		// panic. Dropping the call instead would leave the screen showing a tool
		// call the reopened session has never heard of.
		paired := map[string]bool{}
		for _, p := range finished {
			switch v := p.(type) {
			case *ToolInputPart:
				paired[v.ID] = true
			case *ToolOutputPart:
				if !paired[v.ID] {
					t.Errorf("result %q in history with no call before it", v.ID)
				}
				if v.IsError {
					got := ""
					if len(v.Output) > 0 {
						if tp, ok := v.Output[0].(*TextPart); ok {
							got = tp.Text
						}
					}
					if got != errToolCallIncomplete.Error() {
						t.Errorf("settled result text = %q, want the settlement sentence — a stack in it would be re-sent by every later request", got)
					}
				}
			}
		}
		if len(paired) == 0 {
			t.Errorf("finished history = %v, want the panicked call recorded", finished)
		}
	})
}
