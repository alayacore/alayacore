package terminal

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/screen"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/theme"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// testFrame builds the frame a session sends for a content window.
//
// This package names windows by display tag (AT/AR/UT); the wire stopped carrying
// those when content frames folded to UX/AX, so a display tag is mapped back
// to the wire tag and the content kind it travels with now, and the history id
// goes in the item. A wire tag (AF/UF) means the content is already the JSON body
// the frame carries.
func testFrame(tag, id, content string) []byte {
	if wireTag, kind, ok := displayTagFrame(tag); ok {
		return encodeFrame(wireTag, contentItemBody(id, kind, content))
	}
	return encodeFrame(tag, content)
}

// contentBody is the JSON body of a content frame: the item plus its history id.
func contentItemBody(id, kind, text string) string {
	body, err := json.Marshal(protocol.ContentData{
		ContentMeta: protocol.ContentMeta{ID: id},
		ContentItem: protocol.ContentItem{Type: kind, Text: text},
	})
	if err != nil {
		panic("contentItemBody: " + err.Error())
	}
	return string(body)
}

// encodeFrame wraps an already-built JSON body in a frame.
func encodeFrame(tag, body string) []byte {
	frame, err := wire.Encode(tag, body)
	if err != nil {
		panic("encodeFrame: " + err.Error())
	}
	return frame
}

// TestRealAppWrappedLineContinuity drives the real Terminal with a tool
// AF frame whose parameter is long enough to wrap a word across two
// terminal rows, then a streaming update that changes the line. It
// verifies (1) the frame content keeps the wrapped line as ONE continuous
// base row, and (2) the Screen diff repaints it whole (one continuous
// write at the line's start row, no per-row CUP to the continuation rows)
// so the terminal's logical line — and the copy — stay intact.
func TestRealAppWrappedLineContinuity(t *testing.T) {
	const width = 60

	out := NewTerminalOutput(DefaultStyles())
	terminal := NewTerminal(Options{
		Out: out, Input: nopWriteCloser{},
		Width: width, Height: 24,
		Theme: theme.DefaultTheme(), ThemeName: "theme-dark",
	})
	terminal.out.SetScreenWidth(width)

	writeTool := func(command string, unfold bool) string {
		af := encodeFrame(wire.TagAssistantF, wiretest.ToolInput("t1", "t1", "execute-command",
			json.RawMessage(fmt.Sprintf(`{"command":%q}`, command))))
		uf := encodeFrame(wire.TagUserF, wiretest.ToolOutputLegacy("t1", `{"id":"t1","content":[],"is-error":false}`))
		terminal.out.Write(append(af, uf...))
		terminal.out.FlushPendingDeltas()
		if unfold {
			if wb := terminal.out.WindowBuffer(); wb.WindowCount() > 0 {
				wb.ToggleFold(0) // unfold: window starts folded
			}
		}
		terminal = terminal.handleDisplayRefresh()
		return terminal.View().Content
	}

	// A command long enough that the wrap splits a word across 2 rows.
	cmd := "cd /home/wallace/playground/alayacore && go test ./internal/adapters/terminal/ -run TestGenericHandler -v && gofmt -l internal/adapters/terminal/"
	frame1 := writeTool(cmd+" && echo short", true)
	frame2 := writeTool(cmd+" && echo done && staticcheck ./internal/adapters/terminal/...", false)

	// (1) In both frames the wrapped parameter must be ONE base row whose
	// terminal span > 1 — the fragment joins the wrapped rows without '\n'.
	for name, f := range map[string]string{"frame1": frame1, "frame2": frame2} {
		found := false
		for _, r := range screen.PositionedRows(f, width) {
			if r.Base && strings.Contains(r.FrameRow.Text, "internal/adapters/terminal/") {
				found = true
				if r.TerminalRows <= 1 {
					t.Errorf("%s: wrapped line is a single-terminal-row base row (len %d), want >1", name, len(r.FrameRow.Text))
				}
			}
		}
		if !found {
			t.Errorf("%s: wrapped line not found as a base row", name)
		}
	}

	// (2) The diff must repaint the wrapped line whole: one CUP to its
	// start row followed by the full line text — and NO CUP to any of its
	// continuation rows (that would split the terminal's logical line).
	diff := string(screen.DiffFrameRows(frame1, frame2, width))
	var line screen.PositionedRow
	for _, r := range screen.PositionedRows(frame2, width) {
		if r.Base && strings.Contains(r.FrameRow.Text, "internal/adapters/terminal/") {
			line = r
			break
		}
	}
	if line.TerminalRows <= 1 {
		t.Fatalf("test setup: wrapped line must span >1 terminal rows")
	}
	start := ansiCursorPosition(1, line.FrameRow.Row+1)
	if !strings.HasPrefix(diff, start) {
		t.Fatalf("diff should start with CUP to the wrapped line's start row %d, got %q", line.FrameRow.Row+1, diff[:min(len(diff), 40)])
	}
	if !strings.HasPrefix(diff, start+line.FrameRow.Text) {
		t.Errorf("diff must write the full wrapped line immediately after the start CUP (no per-row CUP between segments): %q", diff)
	}
	for r := line.FrameRow.Row + 1; r < line.FrameRow.Row+line.TerminalRows; r++ {
		if strings.Contains(diff, ansiCursorPosition(1, r+1)) {
			t.Errorf("diff must not CUP-write wrapped continuation row %d separately (splits the logical line): %q", r+1, diff)
		}
	}
}

// ansiCursorPosition builds the escape sequence for a 1-based (col,row).
func ansiCursorPosition(col, row int) string {
	return fmt.Sprintf("\x1b[%d;%dH", row, col)
}
