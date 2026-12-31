package chat

// StepDone.Parts is the whole conversation, not the step's own slice. Two
// consumers in the session derive a step's new parts by slicing that history at
// an offset they keep themselves — the walk's publish baseline, and the summary
// path's own length of the history it passed in — so both rest on three
// properties that no other test in the tree states:
//
//   - the caller's history is the prefix, in order, element for element;
//   - the step's own parts follow that prefix;
//   - the prefix is stable across steps, so an offset taken at step N still
//     means the same thing at step N+1.
//
// The third is what makes an offset valid at all, and it is the one a local-looking
// change breaks silently: a step that trimmed, reordered or rebuilt the history
// between steps would leave every other test green while turning a consumer's
// baseline into a wrong offset. Pinning it here is cheaper than reasoning about
// it at each call site.
//
// The caller's own array is asserted untouched as well. Run copies the history
// before it owns it, and a step builds its report fresh rather than appending
// into the slice it was handed — a caller that keeps spare capacity is entitled
// to find it unchanged.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

func TestStepDonePartsIsTheWholeConversation(t *testing.T) {
	provider := &mockProviderWithTextAndTools{responses: []mockResponse{
		// A tool call, so there is a second step and the prefix can be compared
		// across one. A text-only reply ends the walk after a single step.
		{text: "Let me check.", toolCalls: []ToolInputPart{{ID: "c1", Name: "t", Input: []byte(`{}`)}}},
		{text: "done"},
	}}
	loop := NewLoop(LoopConfig{

		Tools: []Tool{{
			Definition: ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
			Execute: func(_ context.Context, _ json.RawMessage) ([]ContentPart, error) {
				return []ContentPart{&TextPart{Text: "the tool result"}}, nil
			},
		}},
		MaxSteps: 5,
	})

	question := &TextPart{Text: "the question", ContentPartMeta: ContentPartMeta{Role: RoleUser}}
	// Spare capacity on purpose: the loop has no right to write past what it was
	// given, and a caller that reuses its buffer is the case that would notice.
	history := make([]ContentPart, 1, 5)
	history[0] = question

	var reported [][]ContentPart
	if _, err := loop.Run(context.Background(), Model{Provider: provider}, history, func(ev Event) error {
		if d, ok := ev.(StepDone); ok {
			reported = append(reported, d.Parts)
		}
		return nil
	}, nil); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	if len(reported) != 2 {
		t.Fatalf("StepDone events = %d, want 2 (a tool step and the answer after it)", len(reported))
	}

	// The caller's history is the prefix, and the caller's own array is untouched.
	for i, parts := range reported {
		if len(parts) < 1 || parts[0] != ContentPart(question) {
			t.Errorf("step %d: Parts does not start with the history it was given: %v", i+1, partTextsFor(parts))
		}
	}
	if len(history) != 1 || history[0] != ContentPart(question) {
		t.Errorf("Run wrote into the caller's slice: len = %d, contents = %v", len(history), partTextsFor(history))
	}

	// The step's own parts follow the prefix. The tool's answer comes back as a
	// ToolOutputPart, not the TextPart the tool returned — the loop wraps it — so
	// this checks the step contributed something of its own rather than naming a
	// shape the loop does not produce.
	if !hasText(reported[0], "Let me check.") || len(reported[0]) <= 1 {
		t.Errorf("step 1 contributed nothing past the prefix: %v", partTextsFor(reported[0]))
	}
	if !hasToolOutput(reported[0]) {
		t.Errorf("step 1's tool result is missing from its own history: %v", partTextsFor(reported[0]))
	}
	if !hasText(reported[1], "done") {
		t.Errorf("step 2 lost its own output: %v", partTextsFor(reported[1]))
	}

	// The prefix is stable across steps, so an offset taken at step 1 still
	// selects the same parts at step 2.
	if len(reported[1]) < len(reported[0]) {
		t.Fatalf("step 2's history (%d parts) is shorter than step 1's (%d) — the prefix moved",
			len(reported[1]), len(reported[0]))
	}
	for i, part := range reported[0] {
		if reported[1][i] != part {
			t.Errorf("step 2 rebuilt the history: part %d was %v, is now %v",
				i, partTextsFor(reported[0][i:i+1]), partTextsFor(reported[1][i:i+1]))
		}
	}
}

// hasText reports whether parts carries a TextPart with exactly text.
func hasText(parts []ContentPart, text string) bool {
	for _, p := range parts {
		if tp, ok := p.(*TextPart); ok && tp.Text == text {
			return true
		}
	}
	return false
}

// hasToolOutput reports whether parts carries a tool's answer.
func hasToolOutput(parts []ContentPart) bool {
	for _, p := range parts {
		if _, ok := p.(*ToolOutputPart); ok {
			return true
		}
	}
	return false
}

// partTextsFor renders parts for a failure message: text inline, anything else
// by type, so a mismatch says what was there rather than only how many.
func partTextsFor(parts []ContentPart) []string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if tp, ok := p.(*TextPart); ok {
			out = append(out, string(tp.Role)+":"+tp.Text)
			continue
		}
		out = append(out, fmt.Sprintf("%T", p))
	}
	return out
}

// TestStepDoesNotWriteIntoTheCallersHistory pins the other half of the same
// comment: a step builds its report fresh rather than appending into the slice
// it was handed, because that slice belongs to the caller and may have spare
// capacity the step has no right to write into.
//
// Run cannot show this — it copies the history before owning it, so an in-place
// append inside Step lands in Run's own array and is overwritten by the same
// values a moment later. Harmless there, and a corrupted buffer for the caller
// that drives Step directly, which is what this exercises.
func TestStepDoesNotWriteIntoTheCallersHistory(t *testing.T) {
	provider := &mockProviderWithTextAndTools{responses: []mockResponse{{text: "done"}}}
	loop := NewLoop(LoopConfig{MaxSteps: 5})

	// Spare capacity filled with sentinels. A step that appended into the slice it
	// was handed would overwrite them, and the caller would get its buffer back
	// corrupted past the length it passed in.
	backing := make([]ContentPart, 4)
	backing[0] = &TextPart{Text: "the question", ContentPartMeta: ContentPartMeta{Role: RoleUser}}
	for i := 1; i < len(backing); i++ {
		backing[i] = &TextPart{Text: fmt.Sprintf("sentinel-%d", i)}
	}

	if _, err := loop.Step(context.Background(), Model{Provider: provider}, backing[:1], nil, 1); err != nil {
		t.Fatalf("Step failed: %v", err)
	}

	for i := 1; i < len(backing); i++ {
		want := fmt.Sprintf("sentinel-%d", i)
		tp, ok := backing[i].(*TextPart)
		if !ok || tp.Text != want {
			t.Errorf("Step wrote into the caller's spare capacity at %d: want %q, got %v",
				i, want, partTextsFor(backing[i:i+1]))
		}
	}
}
