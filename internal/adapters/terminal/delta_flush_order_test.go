package terminal

import (
	"testing"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/theme"
	"github.com/alayacore/alayacore/internal/wire"
)

// Regression test for a REASONING window appearing below the ASSISTANT window
// it preceded, while the session file recorded them in the correct order.
//
// A window's position is fixed at creation (WindowBuffer only appends), and a
// content window is created by the block's opening AX — the empty start frame
// — in the order the stream opens its blocks. The fragments that follow are
// coalesced into pendingTextDeltas (keyed by historyID, a Go map with
// randomized iteration order) and flushed into the window each one names, so
// the flush can no longer decide where a window sits: the start frame did, and
// every fragment lands in the window of its own history id.
//
// This pins both halves: the windows come out in the order the start frames
// arrived, and interleaved fragments for both blocks end up in their own
// window whatever order the flush drains the map in.
//
// The randomized map order is per-iteration, so a single pass would not detect
// a regression; iterate enough times that it fails with overwhelming
// probability.
func TestFlushPendingDeltasFillsWindowsInHistoryIDOrder(t *testing.T) {
	const iterations = 200

	arStart := frameBytes(wire.TagAssistantX, wiretest.AssistantReasoning("1", ""))
	atStart := frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", ""))
	arDelta := frameBytes(wire.TagAssistantXDelta, wiretest.AssistantReasoningDelta("1", "The user said hello?"))
	atDelta := frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("2", "Hello! How can I help?"))
	arFrame := frameBytes(wire.TagAssistantX, wiretest.AssistantReasoning("1", ""))
	atFrame := frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", ""))

	tests := []struct {
		name   string
		frames [][]byte
	}{
		{"reasoning complete frame first", [][]byte{arStart, atStart, arDelta, atDelta, arFrame, atFrame}},
		{"text complete frame first", [][]byte{arStart, atStart, arDelta, atDelta, atFrame, arFrame}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i := range iterations {
				out := NewTerminalOutput(NewStyles(theme.DefaultTheme()))
				out.SetScreenWidth(80)

				var buf []byte
				for _, f := range tt.frames {
					buf = append(buf, f...)
				}
				if _, err := out.Write(buf); err != nil {
					t.Fatalf("iteration %d: Write failed: %v", i, err)
				}

				wb := out.WindowBuffer()
				if wb.WindowCount() != 2 {
					t.Fatalf("iteration %d: expected 2 windows, got %d", i, wb.WindowCount())
				}
				if got := wb.WindowAt(0).Tag(); got != tagAssistantReasoning {
					t.Fatalf("iteration %d: window 0 must be reasoning (AR), got %s — "+
						"the start frames decide the display order", i, got)
				}
				if got := wb.WindowAt(1).Tag(); got != tagAssistantText {
					t.Fatalf("iteration %d: window 1 must be assistant text (AT), got %s", i, got)
				}
				if got := wb.WindowAt(0).RawContent(); got != "The user said hello?" {
					t.Errorf("iteration %d: reasoning content = %q, want %q", i, got, "The user said hello?")
				}
				if got := wb.WindowAt(1).RawContent(); got != "Hello! How can I help?" {
					t.Errorf("iteration %d: text content = %q, want %q", i, got, "Hello! How can I help?")
				}
			}
		})
	}
}
