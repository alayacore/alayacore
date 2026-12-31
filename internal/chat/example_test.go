package chat_test

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/alayacore/alayacore/internal/chat"
)

// scriptedProvider is a hermetic stand-in for a real provider. It yields a
// scripted event stream per step so the example below runs offline with stable
// output and an `// Output:` block that `go test` actually checks. A real
// deployment builds its provider with providers.NewOpenAIChatCompletions or
// providers.NewAnthropicMessages.
type scriptedProvider struct{ step int }

func (p *scriptedProvider) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	p.step++
	step := p.step
	if step == 1 {
		// The model says what it is doing and asks for the echo tool.
		return chat.Events(
			chat.TextDeltaEvent{Delta: "Calling echo...\n", Key: "text", Position: 1},
			chat.ToolInputStartEvent{ID: "call_1", Name: "echo", Key: "tool:0", Position: 2},
			chat.ToolInputDeltaEvent{ID: "call_1", Delta: `{"message":"hi"}`, Key: "tool:0", Position: 2},
			chat.ToolInputCompleteEvent{ID: "call_1", Key: "tool:0", Position: 2},
			chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 10, OutputTokens: 5}, StopReason: "tool_use"},
		), nil
	}
	// Second step: the model answers with the tool's result in hand.
	return chat.Events(
		chat.TextDeltaEvent{Delta: "Echo: hi\n", Key: "text", Position: 1},
		chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 8, OutputTokens: 3}, StopReason: "end_turn"},
	), nil
}

func (p *scriptedProvider) SetReasoningConfigs(map[int]json.RawMessage) {}

// Example_usage demonstrates the tool-calling loop end to end: the provider asks
// for the echo tool, the loop executes it, and the next step uses the result.
func Example_usage() {
	// The tool's input type. GenerateSchema turns it into the JSON Schema the
	// model is given, and RepairToolInput validates incoming arguments against
	// it before the tool runs.
	type EchoInput struct {
		Message string `json:"message" jsonschema:"required,description=Message to echo"`
	}

	tool := chat.NewTool("echo", "Echo back the input").
		WithSchema(chat.MustGenerateSchema(EchoInput{})).
		WithExecute(func(_ context.Context, input json.RawMessage) ([]chat.ContentPart, error) {
			var params EchoInput
			if err := json.Unmarshal(input, &params); err != nil {
				return nil, fmt.Errorf("invalid input: %w", err)
			}
			return []chat.ContentPart{&chat.TextPart{Text: "Echo: " + params.Message}}, nil
		}).
		Build()

	loop := chat.NewLoop(chat.LoopConfig{
		Tools: []chat.Tool{tool},
	})

	result, err := loop.Run(
		context.Background(),
		chat.Model{Provider: &scriptedProvider{}},
		[]chat.ContentPart{&chat.TextPart{
			Text:            "echo hi",
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser},
		}},
		func(ev chat.Event) error {
			if d, ok := ev.(chat.BlockDelta); ok && d.Kind == chat.BlockText {
				fmt.Print(d.Text)
			}
			if tr, ok := ev.(chat.ToolResult); ok {
				if tr.IsError {
					fmt.Println("[tool error] the call failed")
				}
				for _, part := range tr.Parts {
					if text, ok := part.(*chat.TextPart); ok {
						fmt.Println("[tool]", text.Text)
					}
				}
			}
			return nil
		}, nil)
	if err != nil {
		panic(err)
	}

	fmt.Printf("tokens: %d in, %d out\n", result.Usage.InputTokens, result.Usage.OutputTokens)

	// Output:
	// Calling echo...
	// [tool] Echo: hi
	// Echo: hi
	// tokens: 18 in, 8 out
}
