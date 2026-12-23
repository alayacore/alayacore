package terminal

import (
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/protocol"
)

// foldedFixture is one folded window kind for the timestamp geometry tests
// below: how to build it and the label text its row must keep.
type foldedFixture struct {
	name  string
	label string
	build func(wb *WindowBuffer)
}

func foldedFixtures() []foldedFixture {
	const long = "the content is long enough to be cut at every one of these narrow widths"
	return []foldedFixture{
		{"assistant", "ASSISTANT", func(wb *WindowBuffer) {
			idx := wb.AppendOrUpdate(tagAssistantText, "a1", long)
			wb.ToggleFold(idx) // conversation arrives unfolded
		}},
		{"reasoning", "REASONING", func(wb *WindowBuffer) {
			wb.AppendOrUpdate(tagAssistantReasoning, "r1", long)
		}},
		{"user", "USER PROMPT", func(wb *WindowBuffer) {
			idx := wb.AppendOrUpdate(tagUserText, "u1", long)
			wb.ToggleFold(idx)
		}},
		{"system error", "SYS ERROR", func(wb *WindowBuffer) {
			wb.AppendOrUpdate(TagWindowSE, "e1", long)
		}},
		{"tool", "TOOL CALL", func(wb *WindowBuffer) {
			wb.HandleToolInputEvent(protocol.ToolInputData{
				CallID: "t1", Name: "shell", Input: []byte("shell: " + long),
			}, 0)
		}},
	}
}

// TestFoldedRowCarriesTheTimestamp pins the rule that brought the timestamp
// to folded rows: at minTimedRowWidth and wider a folded row ends with the
// timestamp right-aligned and fills the pane; below that width it cannot hold
// the label column and the timestamp together, so it degrades to the label
// column plus the truncation marker at the right edge — the instruction to
// widen the terminal — with neither the timestamp nor a summary.
func TestFoldedRowCarriesTheTimestamp(t *testing.T) {
	styles := DefaultStyles()
	timestamp := pinnedTime.Format(timestampLayout)

	for _, fx := range foldedFixtures() {
		for width := 1; width <= minTimedRowWidth+8; width++ {
			wb := NewWindowBuffer(width, styles)
			fx.build(wb)
			pinCreatedAt(wb)
			plain := stripANSI(firstRow(wb.GetAll(-1, false)))
			cells := cellwidth.Width(plain)
			if cells > width {
				t.Fatalf("%s: pane %d: row measures %d cells: %q", fx.name, width, cells, plain)
			}
			hasTimestamp := strings.HasSuffix(plain, timestamp)
			if width < minTimedRowWidth {
				if hasTimestamp {
					t.Errorf("%s: pane %d: no timestamp fits below %d: %q", fx.name, width, minTimedRowWidth, plain)
				}
				if width > foldedPrefixWidth && !strings.HasSuffix(plain, "…") {
					t.Errorf("%s: pane %d: the degraded row should end in the widen marker: %q",
						fx.name, width, plain)
				}
				continue
			}
			if !hasTimestamp {
				t.Errorf("%s: pane %d: the timestamp must be shown: %q", fx.name, width, plain)
			}
			if cells != width {
				t.Errorf("%s: pane %d: a row with a timestamp must fill the pane (%d cells): %q",
					fx.name, width, cells, plain)
			}
			// The label column survives beside the timestamp.
			if !strings.HasPrefix(plain, foldArrow+" "+fx.label) {
				t.Errorf("%s: pane %d: the label must survive beside the timestamp: %q",
					fx.name, width, plain)
			}
		}
	}
}

// TestFoldedRowSacrificesSummaryBeforeTimestamp pins the layout at the edges:
// the summary gets only the cells left after the fixed label column and the
// timestamp (so it starts at 32 for these rows, not earlier), and a pane one
// cell narrower than minTimedRowWidth shows the label column and the widen
// marker rather than a summary or a squeezed timestamp.
func TestFoldedRowSacrificesSummaryBeforeTimestamp(t *testing.T) {
	styles := DefaultStyles()
	timestamp := pinnedTime.Format(timestampLayout)
	content := strings.Repeat("x", 100)

	foldAssistant := func(width int, text string) string {
		wb := NewWindowBuffer(width, styles)
		idx := wb.AppendOrUpdate(tagAssistantText, "a1", text)
		wb.ToggleFold(idx)
		pinCreatedAt(wb)
		return stripANSI(firstRow(wb.GetAll(-1, false)))
	}

	// Width 30: too narrow for the label column plus the timestamp — the
	// widen marker, with neither the timestamp nor a summary.
	got := foldAssistant(minTimedRowWidth-1, content)
	if strings.HasSuffix(got, timestamp) {
		t.Errorf("pane %d: no timestamp fits: %q", minTimedRowWidth-1, got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("pane %d: the degraded row should end in the widen marker: %q", minTimedRowWidth-1, got)
	}
	if strings.Contains(got, "x") {
		t.Errorf("pane %d: no summary may appear in the degraded row: %q", minTimedRowWidth-1, got)
	}
	if cells := cellwidth.Width(got); cells != minTimedRowWidth-1 {
		t.Errorf("pane %d: row measures %d cells, want %d: %q", minTimedRowWidth-1, cells, minTimedRowWidth-1, got)
	}

	// Width 31: the fixed label column, one gap cell, the timestamp — no
	// summary is left.
	wantRow := foldArrow + " " + padLabel("ASSISTANT") + " " + timestamp
	if got, want := foldAssistant(minTimedRowWidth, content), wantRow; got != want {
		t.Errorf("pane %d:\n  got:  %q\n  want: %q", minTimedRowWidth, got, want)
	}

	// Width 32: one cell past the column and timestamp — the summary marker.
	if got := foldAssistant(minTimedRowWidth+1, content); !strings.Contains(got, "…") || !strings.HasSuffix(got, timestamp) {
		t.Errorf("pane %d: the summary should start with the marker: %q", minTimedRowWidth+1, got)
	}
	// Width 33: two cells — the head and the marker ("x…").
	if got := foldAssistant(minTimedRowWidth+2, content); !strings.Contains(got, "x…") || !strings.HasSuffix(got, timestamp) {
		t.Errorf("pane %d: the summary should be x…: %q", minTimedRowWidth+2, got)
	}

	// A folded tool row: the label column carries the status indicator, the
	// tool name is the payload after it.
	foldTool := func(width int) string {
		wb := NewWindowBuffer(width, styles)
		wb.HandleToolInputEvent(protocol.ToolInputData{
			CallID: "t1", Name: "shell", Input: []byte("shell: " + content),
		}, 0)
		pinCreatedAt(wb)
		return stripANSI(firstRow(wb.GetAll(-1, false)))
	}
	// Width 30: degraded row — label column + widen marker, no name, no time.
	got = foldTool(minTimedRowWidth - 1)
	if strings.Contains(got, "shell") || strings.HasSuffix(got, timestamp) || !strings.HasSuffix(got, "…") {
		t.Errorf("pane %d: tool row should degrade to the label column + widen marker: %q", minTimedRowWidth-1, got)
	}
	// Width 31: label column + timestamp, name and arguments gone, and no
	// truncation marker (no payload had a cell to be cut from).
	got = foldTool(minTimedRowWidth)
	if !strings.HasPrefix(got, foldArrow+" TOOL CALL ") || strings.Contains(got, "shell") || !strings.HasSuffix(got, timestamp) {
		t.Errorf("pane %d: tool row should keep the label column and timestamp only: %q", minTimedRowWidth, got)
	}
	if strings.Contains(got, "…") {
		t.Errorf("pane %d: nothing is cut at the column boundary, so no marker belongs on the row: %q", minTimedRowWidth, got)
	}
	if cells := cellwidth.Width(got); cells != minTimedRowWidth {
		t.Errorf("pane %d: row measures %d cells, want %d: %q", minTimedRowWidth, cells, minTimedRowWidth, got)
	}
	// Width 35: four cells past the column and timestamp — the cut name "she…".
	got = foldTool(minTimedRowWidth + 4)
	if strings.Contains(got, "shell") || !strings.Contains(got, "she…") || !strings.HasSuffix(got, timestamp) {
		t.Errorf("pane %d: the tool name should be cut to the remaining cells: %q", minTimedRowWidth+4, got)
	}
	// Width 37: six cells — the whole name plus the cut marker.
	got = foldTool(minTimedRowWidth + 6)
	if !strings.Contains(got, "shell") || !strings.HasSuffix(got, timestamp) {
		t.Errorf("pane %d: the tool name should fit with the marker: %q", minTimedRowWidth+6, got)
	}
}

// TestFoldedRowWithoutATime: a folded window whose time is unknown has no
// timestamp and keeps its ordinary summary at every width.
func TestFoldedRowWithoutATime(t *testing.T) {
	styles := DefaultStyles()
	wb := NewWindowBuffer(60, styles)
	idx := wb.AppendOrUpdate(tagAssistantText, "a1", "hello")
	wb.ToggleFold(idx)
	wb.WindowAt(idx).CreatedAt = time.Time{}

	got := stripANSI(firstRow(wb.GetAll(-1, false)))
	if !strings.HasPrefix(got, foldArrow+" ASSISTANT     hello") {
		t.Errorf("folded row without a time should keep its summary: %q", got)
	}
	if strings.Contains(got, pinnedTime.Format(timestampLayout)) {
		t.Errorf("folded row without a time must carry no timestamp: %q", got)
	}
}

// TestWindowTimestampRendersTheSameInstantInLocalTime: the header renders the
// reader's local clock, no zone suffix, so the same instant carried in two
// zones (a session written in UTC and one written with an offset) reads
// identically on this machine.
func TestWindowTimestampRendersTheSameInstantInLocalTime(t *testing.T) {
	instant := time.Date(2026, 12, 22, 5, 5, 13, 0, time.UTC)
	styles := DefaultStyles()
	utc := NewWindow("a", tagAssistantText, styles)
	utc.CreatedAt = instant
	local := NewWindow("b", tagAssistantText, styles)
	local.CreatedAt = instant.In(time.Local)

	want := instant.Local().Format(timestampLayout)
	if got := utc.timestamp(); got != want {
		t.Errorf("UTC instant rendered %q, want the local clock %q", got, want)
	}
	if got := local.timestamp(); got != want {
		t.Errorf("local instant rendered %q, want %q", got, want)
	}
	if cellwidth.Width(want) != timestampWidth {
		t.Errorf("timestamp %q measures %d cells, want %d", want, cellwidth.Width(want), timestampWidth)
	}
}
