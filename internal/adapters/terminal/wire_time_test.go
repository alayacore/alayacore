package terminal

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// TestWireTimestampsTheWindow pins the adapter half of the message time: the
// "time" on the frame that opens a window becomes its CreatedAt — the mirror
// of the record's part time — so a window shows when its message was sent.
func TestWireTimestampsTheWindow(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	out.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("7", "hello")))

	ws := out.windowBuffer.AllWindows()
	if len(ws) != 1 {
		t.Fatalf("windows = %d, want 1", len(ws))
	}
	if !ws[0].CreatedAt.Equal(wiretest.Timestamp) {
		t.Errorf("CreatedAt = %v, want the wire time %v", ws[0].CreatedAt, wiretest.Timestamp)
	}
}

// TestWireTimestampsAUserEcho checks the same for a user echo, whose window is
// keyed by the first content item's id.
func TestWireTimestampsAUserEcho(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	out.Write(frameBytes(wire.TagUserX, wiretest.UserText("3", "hi")))
	out.FlushPendingDeltas()

	ws := out.windowBuffer.AllWindows()
	if len(ws) != 1 {
		t.Fatalf("windows = %d, want 1", len(ws))
	}
	if !ws[0].CreatedAt.Equal(wiretest.Timestamp) {
		t.Errorf("CreatedAt = %v, want the wire time %v", ws[0].CreatedAt, wiretest.Timestamp)
	}
}

// TestDeltaDoesNotCreateAWindow: a fragment carries no time and draws nothing
// on its own. The block's window comes from its axis frame — the empty AX that
// opens the block (the start frame) — which is also where its time comes from;
// the terminator AX at the block's close carries the same time, so the row's
// timestamp never moves once the row exists.
func TestDeltaDoesNotCreateAWindow(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())

	// A fragment with no start frame: no window, and no fabricated time.
	out.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("7", "he")))
	out.FlushPendingDeltas()
	if ws := out.windowBuffer.AllWindows(); len(ws) != 0 {
		t.Fatalf("windows = %d after a lone fragment, want 0", len(ws))
	}

	// The block opens: an empty AX carrying the id, the kind and the time.
	out.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("7", "")))
	out.FlushPendingDeltas()

	ws := out.windowBuffer.AllWindows()
	if len(ws) != 1 {
		t.Fatalf("windows = %d after the start frame, want 1", len(ws))
	}
	w := ws[0]
	if !w.CreatedAt.Equal(wiretest.Timestamp) {
		t.Errorf("CreatedAt = %v, want the wire time %v", w.CreatedAt, wiretest.Timestamp)
	}

	// Fragments fill the window; the closing frame carries the same time and
	// is the same timestamp — the timestamp stays put.
	out.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("7", "he")))
	out.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("7", "llo")))
	out.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("7", "")))
	out.FlushPendingDeltas()

	if w.RawContent() != "hello" {
		t.Errorf("content = %q, want %q", w.RawContent(), "hello")
	}
	if !w.CreatedAt.Equal(wiretest.Timestamp) {
		t.Errorf("CreatedAt moved to %v on the closing frame, want %v", w.CreatedAt, wiretest.Timestamp)
	}
}

// TestNoDeltaBlockFillsTheWindowItsStartFrameOpened: --no-delta sends the empty
// start AX (which opens the window and holds the message time) and then the
// completion AX carrying the block's full text — the text fills the window the
// start opened, and the timestamp is the one both frames carry.
func TestNoDeltaBlockFillsTheWindowItsStartFrameOpened(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	out.SetScreenWidth(80)

	out.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantReasoning("7", "")))
	out.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantReasoning("7", "thinking it through")))

	ws := out.windowBuffer.AllWindows()
	if len(ws) != 1 {
		t.Fatalf("windows = %d, want 1", len(ws))
	}
	w := ws[0]
	if w.Tag() != tagAssistantReasoning {
		t.Errorf("tag = %q, want %q", w.Tag(), tagAssistantReasoning)
	}
	if w.RawContent() != "thinking it through" {
		t.Errorf("content = %q, want %q", w.RawContent(), "thinking it through")
	}
	if !w.Visible {
		t.Error("the window should be visible once its content landed")
	}
	if !w.CreatedAt.Equal(wiretest.Timestamp) {
		t.Errorf("CreatedAt = %v, want the wire time %v", w.CreatedAt, wiretest.Timestamp)
	}
}

// TestWindowWithoutWireTimeHasNoTimestamp: a frame with no "time" (a part from
// an older file, a system notice) leaves CreatedAt zero and the row draws no
// timestamp. The adapter has no clock of its own to fill the gap with.
func TestWindowWithoutWireTimeHasNoTimestamp(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	out.SetScreenWidth(80)

	body, err := json.Marshal(protocol.ContentData{
		ContentMeta: protocol.ContentMeta{ID: "9"},
		ContentItem: protocol.ContentItem{Type: protocol.TypeText, Text: "from an older file"},
	})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	out.Write(frameBytes(wire.TagAssistantX, string(body)))

	ws := out.windowBuffer.AllWindows()
	if len(ws) != 1 {
		t.Fatalf("windows = %d, want 1", len(ws))
	}
	if !ws[0].CreatedAt.IsZero() {
		t.Errorf("CreatedAt = %v, want zero for a frame with no time", ws[0].CreatedAt)
	}
	row := firstRow(stripANSI(out.windowBuffer.GetAll(-1, false)))
	if strings.HasSuffix(strings.TrimRight(row, " "), timestampLayout) ||
		strings.Contains(row, pinnedTime.Format(timestampLayout)) {
		t.Errorf("a window with no known time must draw no timestamp: %q", row)
	}
}

// TestToolResultDoesNotMoveTheCallWindowTime: the AF start opens a tool window
// with the call's time; the UF carries the moment the tool ended — later,
// and its own part's time in the record. The window's timestamp stays the
// call's: a row's time is fixed the moment the row appears.
func TestToolResultDoesNotMoveTheCallWindowTime(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	callAt := wiretest.Timestamp
	resultAt := callAt.Add(90 * time.Second)

	afStart, err := json.Marshal(protocol.ToolInputData{
		CallID:      "t1",
		Name:        "shell",
		ContentMeta: protocol.ContentMeta{ID: "8", Time: callAt.Format(time.RFC3339)},
	})
	if err != nil {
		t.Fatalf("marshal AF: %v", err)
	}
	out.Write(frameBytes(wire.TagAssistantF, string(afStart)))

	uf, err := json.Marshal(protocol.ToolOutputData{
		CallID:      "t1",
		Output:      []protocol.ContentItem{{Type: protocol.TypeText, Text: "done"}},
		ContentMeta: protocol.ContentMeta{ID: "9", Time: resultAt.Format(time.RFC3339)},
	})
	if err != nil {
		t.Fatalf("marshal UF: %v", err)
	}
	out.Write(frameBytes(wire.TagUserF, string(uf)))

	ws := out.windowBuffer.AllWindows()
	if len(ws) != 1 {
		t.Fatalf("windows = %d, want 1", len(ws))
	}
	if !ws[0].CreatedAt.Equal(callAt) {
		t.Errorf("tool window CreatedAt = %v, want the call's time %v (a result's later time must not move it)",
			ws[0].CreatedAt, callAt)
	}
}
