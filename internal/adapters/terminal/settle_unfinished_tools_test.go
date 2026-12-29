package terminal

// Tests for the task-completion safety net: when the task completion
// frame arrives (in-progress true→false), tool windows that never
// received a UF result frame — left behind by abnormal paths (canceled
// confirmation, malformed/dropped frames) — are settled to the error
// state (✗) instead of spinning forever.

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/alayacore/alayacore/internal/protocol"
)

// TestUpdateTaskCompletionEdge locks the edge detection that drives the
// settlement: only the in-progress true→false transition reports the
// completion edge; start edges and no-op updates do not.
func TestUpdateTaskCompletionEdge(t *testing.T) {
	st := &sessionState{mu: &sync.Mutex{}}

	// Start edge: false→true — not a completion.
	if st.updateTask(true, 1, 5, 0, 0, 0) {
		t.Error("start edge must not report completion")
	}
	// In-progress update: true→true — not a completion.
	if st.updateTask(true, 2, 5, 10, 12.5, 800) {
		t.Error("in-progress update must not report completion")
	}
	// Completion edge: true→false.
	if !st.updateTask(false, 0, 5, 10, 12.5, 800) {
		t.Error("completion edge must report completion")
	}
	// Idle update: false→false — not a completion.
	if st.updateTask(false, 0, 5, 0, 0, 0) {
		t.Error("idle update must not report completion")
	}
}

// TestSettleUnfinishedTools: only tool windows still in the running
// states (args streaming / executing) are settled; finished tools, text
// windows, and windows with partial output keep their state/content.
//
// Settling changes the status and writes no text: the ✗ is this package's to
// draw, and what a missing result means is the core's to say.
func TestSettleUnfinishedTools(t *testing.T) {
	wb := NewWindowBuffer(60, DefaultStyles())
	// Executing tool with no output yet — the straggler case.
	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "pending",
		Name:   "shell",
		Input:  json.RawMessage("sleep 60"),
	}, 0)
	// Executing tool with partial output — output must be preserved.
	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "partial",
		Name:   "read",
		Input:  json.RawMessage("x"),
	}, 0)
	wb.HandleToolOutputDelta("partial", "50%", 0)
	// Args-streaming window: the call started, its arguments never completed.
	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "streaming",
		Name:   "write",
	}, 0)
	wb.HandleToolInputDelta("streaming", `{"path":"/tmp/`, 0)
	// Finished tools and a text window — untouched.
	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "done",
		Name:   "read",
		Input:  json.RawMessage("x"),
	}, 0)
	wb.HandleToolOutput("done", textRows("content"), false, 0)
	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "failed",
		Name:   "shell",
		Input:  json.RawMessage("boom"),
	}, 0)
	wb.HandleToolOutput("failed", textRows("err"), true, 0)
	wb.AppendOrUpdate(tagAssistantText, "w1", "hello")
	wb.GetAll(-1, false) // populate the render cache so invalidate is observable

	settled := wb.SettleUnfinishedTools()
	if settled != 3 {
		t.Fatalf("settled = %d, want 3 (pending + partial + streaming)", settled)
	}
	if !wb.IsDirty() {
		t.Error("settling must mark the buffer dirty")
	}

	tr := func(id string) *toolRenderer {
		t.Helper()
		idx, ok := wb.LookupID(id)
		if !ok {
			t.Fatalf("window %q missing", id)
		}
		r, ok := wb.WindowAt(idx).renderer.(*toolRenderer)
		if !ok {
			t.Fatalf("window %q is not a tool window", id)
		}
		return r
	}

	if got := tr("pending").status; got != ToolStatusError {
		t.Errorf("pending status = %v, want ToolStatusError", got)
	}
	if got := tr("pending").outputText(); got != "" {
		t.Errorf("pending output = %q, want empty — explaining a missing result is the core's sentence to write, not this package's to invent", got)
	}
	if got := tr("partial").status; got != ToolStatusError {
		t.Errorf("partial status = %v, want ToolStatusError", got)
	}
	if got := tr("partial").outputText(); got != "50%" {
		t.Errorf("partial output must be preserved, got %q", got)
	}
	if got := tr("streaming").status; got != ToolStatusError {
		t.Errorf("streaming status = %v, want ToolStatusError", got)
	}
	if got := tr("done").status; got != ToolStatusSuccess {
		t.Errorf("done status = %v, want ToolStatusSuccess (untouched)", got)
	}
	if got := tr("failed").status; got != ToolStatusError {
		t.Errorf("failed status = %v, want ToolStatusError (already settled)", got)
	}

	// Idle after settling: nothing left to settle.
	if again := wb.SettleUnfinishedTools(); again != 0 {
		t.Errorf("second settle returned %d, want 0", again)
	}
}

// TestTaskCompletionSettlesPendingTools is the end-to-end integration:
// a task frame with in-progress:false settles a tool window left pending,
// and the rendered header shows ✗ instead of a spinner.
func TestTaskCompletionSettlesPendingTools(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	out.WindowBuffer().HandleToolInputEvent(protocol.ToolInputData{
		CallID: "t1",
		Name:   "shell",
		Input:  json.RawMessage("sleep 60"),
	}, 0)

	// Task runs, then completes — no UF frame ever arrives for t1.
	out.handleSystemFrame(`{"type":"task","data":{"in-progress":true,"current-step":1,"max-steps":1,"context-tokens":0}}`)
	out.handleSystemFrame(`{"type":"task","data":{"in-progress":false,"current-step":0,"max-steps":1,"context-tokens":0}}`)

	rendered := stripANSI(out.WindowBuffer().GetAll(-1, false))
	if !containsToolLabel(rendered, "TOOL CALL ✗") {
		t.Errorf("pending tool must settle to TOOL CALL ✗, got %q", rendered)
	}
	if containsToolLabel(rendered, "⠋") {
		t.Errorf("pending tool must no longer show a spinner frame, got %q", rendered)
	}
}

// TestTaskCompletionDoesNotDisturbSettledTools: the safety net must only
// touch genuine stragglers — tools that already settled via their UF
// frames (✓ or ✗) are untouched when the task completion frame arrives.
func TestTaskCompletionDoesNotDisturbSettledTools(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	wb := out.WindowBuffer()
	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "ok",
		Name:   "read",
		Input:  json.RawMessage("x"),
	}, 0)
	wb.HandleToolOutput("ok", textRows("content"), false, 0)
	wb.HandleToolInputEvent(protocol.ToolInputData{
		CallID: "bad",
		Name:   "shell",
		Input:  json.RawMessage("boom"),
	}, 0)
	wb.HandleToolOutput("bad", textRows("err"), true, 0)

	out.handleSystemFrame(`{"type":"task","data":{"in-progress":true,"current-step":1,"max-steps":1,"context-tokens":0}}`)
	out.handleSystemFrame(`{"type":"task","data":{"in-progress":false,"current-step":0,"max-steps":1,"context-tokens":0}}`)

	rendered := stripANSI(wb.GetAll(-1, false))
	if !strings.Contains(rendered, "TOOL CALL ✓") {
		t.Errorf("successful tool must stay ✓ after task completion, got %q", rendered)
	}
	if !strings.Contains(rendered, "TOOL CALL ✗") {
		t.Errorf("failed tool must stay ✗ after task completion, got %q", rendered)
	}
	if strings.Contains(rendered, "did not complete") {
		t.Errorf("settled tools must not receive the settlement explanation, got %q", rendered)
	}
}

// containsToolLabel reports whether the plain content contains the given
// label sequence (e.g. "TOOL CALL ✗").
func containsToolLabel(content, label string) bool {
	return strings.Contains(content, label)
}

// TestUnansweredToolSettlesFromItsFrame is the mid-task counterpart of the safety
// net above: a call cut off mid-arguments never gets a result, so the step that
// opened it settles its window with an error frame as it ends
// (chat.settleUnansweredToolCalls).
//
// The adapter needs nothing of its own for that — the frame that answers a call is
// also the frame that settles it — and the window must reach the same ✗ as any
// other failure. That is also what stops the animation: the tick refresh only
// invalidates executing windows, so one left in Pending keeps the terminal
// repainting for the rest of the task.
func TestUnansweredToolSettlesFromItsFrame(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	wb := out.WindowBuffer()

	// The call started but its arguments never completed, so the window exists
	// without a complete tool input.
	wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "call_1", Name: "edit"}, 7)
	wb.HandleToolInputDelta("call_1", `{"path":"/tmp/x","old`, 7)
	if !wb.InvalidateRunningToolSpinners() {
		t.Fatal("a half-streamed call is animating; the tick refresh must see it")
	}

	// The settlement the step writes on its way out: a UF frame carrying an error
	// and no result behind it (the sentence is the core's; the adapter only draws
	// it).
	wb.HandleToolOutput("call_1", textRows("tool call did not complete"), true, 7)

	rendered := stripANSI(wb.GetAll(-1, false))
	if !containsToolLabel(rendered, "TOOL CALL ✗") {
		t.Errorf("settled call must show TOOL CALL ✗, got %q", rendered)
	}
	// The folded row keeps the arguments that did arrive, and the explanation is
	// the window's body (what unfolding shows).
	body := stripANSI(wb.RenderWindowContent(wb.WindowAt(0), 76))
	if !strings.Contains(body, `{"path":"/tmp/x","old`) {
		t.Errorf("settled window must keep the arguments that streamed, got %q", body)
	}
	if wb.InvalidateRunningToolSpinners() {
		t.Error("a settled call must not keep the spinner refresh alive")
	}
}
