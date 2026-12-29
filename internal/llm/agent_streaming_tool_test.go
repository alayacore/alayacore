package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// TestExecuteToolStreamingVariant verifies that a tool with an
// ExecuteStreaming implementation is dispatched to it, that onDelta
// preview snapshots are forwarded to ToolPreview, and that the
// authoritative result comes from the returned []ContentPart.
func TestExecuteToolStreamingVariant(t *testing.T) {
	var gotDeltas []string
	a := NewAgent(AgentConfig{
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "stream_tool"},
			ExecuteStreaming: func(_ context.Context, _ json.RawMessage, onDelta func(string)) ([]ContentPart, error) {
				onDelta("preview1")
				onDelta("preview2")
				return []ContentPart{&TextPart{Text: "final"}}, nil
			},
		}},
	})

	callbacks := func(ev Event) error {
		p, ok := ev.(ToolPreview)
		if !ok {
			return nil
		}
		if p.CallID != "c1" {
			t.Errorf("CallID = %q, want %q", p.CallID, "c1")
		}
		if p.ID != 7 {
			t.Errorf("historyID = %d, want 7", p.ID)
		}
		gotDeltas = append(gotDeltas, p.Text)
		return nil
	}

	part := a.executeTool(context.Background(), &ToolInputPart{ID: "c1", Name: "stream_tool"}, newToolEmitter(callbacks), 7)

	top, ok := part.(*ToolOutputPart)
	if !ok {
		t.Fatalf("expected *ToolOutputPart, got %T", part)
	}
	if top.IsError {
		t.Error("expected success")
	}
	tp, ok := top.Output[0].(*TextPart)
	if !ok || tp.Text != "final" {
		t.Errorf("authoritative output = %v, want TextPart(\"final\")", top.Output)
	}

	if len(gotDeltas) != 2 || gotDeltas[0] != "preview1" || gotDeltas[1] != "preview2" {
		t.Errorf("deltas = %v, want [preview1 preview2]", gotDeltas)
	}
}

// TestExecuteToolFallsBackToExecute verifies that tools without
// ExecuteStreaming keep using the plain Execute path and never fire
// ToolPreview.
func TestExecuteToolFallsBackToExecute(t *testing.T) {
	deltaCalls := 0
	a := NewAgent(AgentConfig{
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "plain_tool"},
			Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
				return []ContentPart{&TextPart{Text: "ok"}}, nil
			},
		}},
	})

	callbacks := func(ev Event) error {
		if _, ok := ev.(ToolPreview); ok {
			deltaCalls++
		}
		return nil
	}

	part := a.executeTool(context.Background(), &ToolInputPart{ID: "c1", Name: "plain_tool"}, newToolEmitter(callbacks), 1)
	if top, ok := part.(*ToolOutputPart); !ok || top.IsError {
		t.Fatalf("expected successful ToolOutputPart, got %v", part)
	}
	if deltaCalls != 0 {
		t.Errorf("ToolPreview raised %d times, want 0", deltaCalls)
	}
}

// A tool that fails with nothing else to say is understood through its error
// string: the result text becomes err.Error(). This is the rule every tool that
// returns (nil, err) is written against — a stop classified by a sentinel
// (ErrTimeout, ErrCanceled) reaches the model this way — so it is pinned here
// rather than left implicit in the tools that depend on it.
//
// The rule cannot cover a tool that produces output of its own: this fallback
// only fires on an empty result, and nothing here can tell which part of a
// non-empty one is output and which is the reason. shell therefore
// states its own reason inside its output (see its commandHeader).
func TestExecuteToolErrorOnlyBecomesTheModelVisibleText(t *testing.T) {
	a := NewAgent(AgentConfig{Tools: []Tool{{
		Definition: ToolDefinition{Name: "failing_tool"},
		Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
			return nil, errors.New("disk is on fire")
		},
	}}})

	part := a.executeTool(context.Background(), &ToolInputPart{ID: "c1", Name: "failing_tool"}, newToolEmitter(nil), 3)
	top, ok := part.(*ToolOutputPart)
	if !ok {
		t.Fatalf("got %T, want *ToolOutputPart", part)
	}
	if !top.IsError {
		t.Error("a failing tool produced a success result")
	}
	if len(top.Output) != 1 {
		t.Fatalf("result has %d parts, want the error text alone: %v", len(top.Output), top.Output)
	}
	tp, ok := top.Output[0].(*TextPart)
	if !ok {
		t.Fatalf("result part is %T, want a TextPart: %v", top.Output[0], top.Output)
	}
	if tp.Text != "disk is on fire" {
		t.Errorf("result text = %q, want the error text — the model has no other channel", tp.Text)
	}
}

// A model can name a tool that does not exist — a typo, a tool from another
// model's config, an MCP server that has not finished initializing. The call has
// to come back with an error the model can read, and it must be treated as an
// answered call: the model asked, alayacore replies "no such tool". Returning it
// as unanswered would drop the pair, and a step that recorded a tool_use with no
// tool_result is the conversation the next request cannot build (gotcha 3).
func TestExecuteToolUnknownToolAnswersTheCall(t *testing.T) {
	a := NewAgent(AgentConfig{
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "known_tool"},
			Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
				return []ContentPart{&TextPart{Text: "ok"}}, nil
			},
		}},
	})

	var sawError bool
	callbacks := func(ev Event) error {
		if tr, ok := ev.(ToolResult); ok {
			sawError = tr.IsError
		}
		return nil
	}
	call := &ToolInputPart{ID: "c1", Name: "no_such_tool"}

	part := a.executeTool(context.Background(), call, newToolEmitter(callbacks), 7)
	top, ok := part.(*ToolOutputPart)
	if !ok {
		t.Fatalf("got %T, want *ToolOutputPart", part)
	}
	if !top.IsError {
		t.Error("an unknown tool produced a success result")
	}
	// The result was raised from the call itself, through the reporter.
	sawError = false
	newToolEmitter(callbacks).result(ToolResult{CallID: top.ID, ID: top.GetHistoryID(), IsError: top.IsError})
	if !sawError {
		t.Error("the part does not say the call failed")
	}
	text := ""
	if len(top.Output) > 0 {
		if tp, isText := top.Output[0].(*TextPart); isText {
			text = tp.Text
		}
	}
	if !strings.Contains(text, "no_such_tool") {
		t.Errorf("the result does not name the missing tool, so the model cannot correct it: %q", text)
	}

	// And through the shared lifecycle, which is what decides history.
	result, ran := a.runToolCall(context.Background(), call, 7, newToolEmitter(nil))
	if !ran {
		t.Error("runToolCall reported the call as never-executed; its result would be dropped from history")
	}
	if out, isResult := result.(*ToolOutputPart); !isResult || !out.IsError {
		t.Errorf("runToolCall returned %v, want an error result", result)
	}
}

// A preview has to reach the caller through the path a task actually takes, not
// only through the function that raises it.
//
// This test exists because the other three above all call executeTool directly,
// and the production path did not: the sink reached the tool lifecycle twice —
// once inside the emitter, once as its own argument — and the argument was never
// set on the runner, so a streaming tool's live output was dropped on every real
// run while every test passed. Calling the leaf directly cannot catch that; only
// composing a step can.
func TestToolPreviewReachesTheCallerThroughAWholeStep(t *testing.T) {
	var previews []string
	prov := &mockProviderWithTextAndTools{responses: []mockResponse{
		{toolCalls: []ToolInputPart{{ID: "c1", Name: "stream_tool", Input: json.RawMessage(`{}`)}}},
		{text: "done"},
	}}
	a := NewAgent(AgentConfig{
		Provider: prov,
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "stream_tool", Schema: json.RawMessage(`{"type":"object"}`)},
			ExecuteStreaming: func(_ context.Context, _ json.RawMessage, onDelta func(string)) ([]ContentPart, error) {
				onDelta("preview-live")
				return []ContentPart{&TextPart{Text: "final"}}, nil
			},
		}},
	})
	if _, err := a.Run(context.Background(), nil, func(ev Event) error {
		if p, ok := ev.(ToolPreview); ok {
			previews = append(previews, p.Text)
		}
		return nil
	}, nil); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if len(previews) != 1 || previews[0] != "preview-live" {
		t.Errorf("previews = %v, want [preview-live]: the caller saw none of the tool's live output", previews)
	}
}
