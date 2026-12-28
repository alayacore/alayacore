package llm

import (
	"strings"
	"testing"
	"time"
)

// toolInputHelper builds a ToolInputPart with the given ID and role.
func toolInputHelper(id string) *ToolInputPart {
	return &ToolInputPart{
		ID:              id,
		Name:            "read",
		ContentPartMeta: ContentPartMeta{Role: RoleAssistant},
	}
}

// toolResultHelper builds a ToolOutputPart with the given ID and role.
func toolResultHelper(id string) *ToolOutputPart {
	return &ToolOutputPart{
		ID:              id,
		Output:          []ContentPart{&TextPart{Text: "result " + id}},
		ContentPartMeta: ContentPartMeta{Role: RoleTool},
	}
}

// resultsIn lists the tool IDs of the ToolOutputParts in out, in order.
func resultsIn(parts []ContentPart) []string {
	var ids []string
	for _, p := range parts {
		if tr, ok := p.(*ToolOutputPart); ok {
			ids = append(ids, tr.ID)
		}
	}
	return ids
}

// Results are appended in call order, not execution order: the record has to
// read as the model wrote it, since a result is matched to its call by ID and
// the conversation is replayed in this order.
func TestAttachToolResultsOrdersByCallNotExecution(t *testing.T) {
	record := []ContentPart{toolInputHelper("a"), toolInputHelper("b"), toolInputHelper("c")}
	results := []ContentPart{toolResultHelper("c"), toolResultHelper("a"), toolResultHelper("b")}

	out, incomplete := attachToolResults(record, results, time.Time{}, errToolCallIncomplete)
	if len(incomplete) != 0 {
		t.Errorf("incomplete = %v, want none — every call was answered", incomplete)
	}
	if len(out) != 6 {
		t.Fatalf("len(out) = %d, want 6", len(out))
	}
	for i, want := range []string{"a", "b", "c"} {
		if got := out[i].(*ToolInputPart).ID; got != want {
			t.Errorf("input[%d].ID = %q, want %q", i, got, want)
		}
	}
	if got := strings.Join(resultsIn(out), ","); got != "a,b,c" {
		t.Errorf("results in order %q, want a,b,c", got)
	}
}

// A result answering no recorded call is discarded: attaching it would describe a
// call the model never made.
func TestAttachToolResultsDropsUnmatchedResult(t *testing.T) {
	record := []ContentPart{toolInputHelper("a")}
	results := []ContentPart{toolResultHelper("a"), toolResultHelper("ghost")}

	out, incomplete := attachToolResults(record, results, time.Time{}, errToolCallIncomplete)
	if len(incomplete) != 0 {
		t.Errorf("incomplete = %v, want none", incomplete)
	}
	if len(out) != 2 {
		t.Fatalf("len(out) = %d, want 2 (input + matched result)", len(out))
	}
}

// A call with no result is settled and reported. Settling it keeps the record
// agreeing with the window that was closed with the same sentence; reporting it
// leaves the judgment to the caller, which is the only one that knows whether a
// step was supposed to answer every call.
func TestAttachToolResultsSettlesAndReportsAnUnansweredCall(t *testing.T) {
	record := []ContentPart{
		&TextPart{Text: "answer", ContentPartMeta: ContentPartMeta{Role: RoleAssistant}},
		toolInputHelper("a"),
		toolInputHelper("never-answered"),
	}
	results := []ContentPart{toolResultHelper("a")}

	out, incomplete := attachToolResults(record, results, time.Time{}, errToolCallIncomplete)
	if len(incomplete) != 1 || incomplete[0] != "never-answered" {
		t.Fatalf("incomplete = %v, want [never-answered]", incomplete)
	}
	// Text, both calls, then both results.
	if len(out) != 5 {
		t.Fatalf("len(out) = %d, want 5 (text, call a, call b, result a, result b): %#v", len(out), out)
	}
	if call, ok := out[2].(*ToolInputPart); !ok || call.ID != "never-answered" {
		t.Errorf("out[2] = %#v, want the unanswered call kept — it is paired now", out[2])
	}
	settled, ok := out[4].(*ToolOutputPart)
	if !ok {
		t.Fatalf("out[4] = %T, want the settled result", out[4])
	}
	if settled.ID != "never-answered" || !settled.IsError {
		t.Errorf("settled = %+v, want an error result for never-answered", settled)
	}
	if len(settled.Output) == 0 {
		t.Fatal("the settled result carries no text; the record would not say why")
	}
}

// Two calls sharing an ID cannot be told apart, so neither is recorded and the
// ID is reported. Settling one of them would mean guessing which result is whose.
func TestAttachToolResultsAmbiguousID(t *testing.T) {
	record := []ContentPart{toolInputHelper("dup"), toolInputHelper("dup")}
	results := []ContentPart{toolResultHelper("dup"), toolResultHelper("dup")}

	out, incomplete := attachToolResults(record, results, time.Time{}, errToolCallIncomplete)
	if len(out) != 0 {
		t.Errorf("kept %d parts, want 0 — no safe pairing exists", len(out))
	}
	if len(incomplete) == 0 {
		t.Error("incomplete is empty; the ambiguity must be reported, not swallowed")
	}
}

// A record with no calls passes through untouched — the ordinary text-only task.
func TestAttachToolResultsNoCalls(t *testing.T) {
	record := []ContentPart{&TextPart{Text: "hi", ContentPartMeta: ContentPartMeta{Role: RoleAssistant}}}

	out, incomplete := attachToolResults(record, nil, time.Time{}, errToolCallIncomplete)
	if len(incomplete) != 0 {
		t.Errorf("incomplete = %v, want none", incomplete)
	}
	if len(out) != 1 {
		t.Fatalf("len(out) = %d, want 1", len(out))
	}
}

// collectResults is what lets the forgiving policy see a result that arrived
// after the stream was already abandoned.
func TestCollectResultsDrainsQueueOnce(t *testing.T) {
	queue := make(chan ContentPart, 2)
	queue <- toolResultHelper("a")
	queue <- toolResultHelper("b")

	got := collectResults([]ContentPart{toolResultHelper("already")}, queue)
	if len(got) != 3 {
		t.Fatalf("collected %d results, want 3", len(got))
	}
	if len(queue) != 0 {
		t.Errorf("queue still holds %d results", len(queue))
	}
	// A second call on an empty queue must return, not block.
	if again := collectResults(got, queue); len(again) != 3 {
		t.Errorf("draining an empty queue changed the count to %d", len(again))
	}
}
