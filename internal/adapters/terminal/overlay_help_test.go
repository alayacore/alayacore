package terminal

// Every overlay closes with a one-line help bar drawn by renderHelpBar: the box's
// bottom rule with the hints inset, in the two registers the box already uses (keys
// bold, their actions muted, the rule dim). What this test holds is that each state's
// list FITS at the width it is given, that only rule follows it, and that the row
// closes the box exactly.
//
// The expected bars are spelled out here rather than read back from the
// components, on the same reasoning as the example census in
// markdown_docs_test.go: an assertion derived from the code under test lets
// whoever edits the code also delete the hint and stay green.

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
)

func TestOverlayHelpBarsFit(t *testing.T) {
	s := DefaultStyles()
	for _, st := range []struct {
		name     string
		boxWidth int
		render   func() string
		hints    string // the hint pairs, in the order the state lists them
	}{
		{
			name: "attachment, path input", boxWidth: 60,
			render: func() string {
				aw := NewAttachmentOverlay(s).Open()
				aw.FilterInputFocused = true
				return aw.View().Content
			},
			hints: "tab list - ctrl+w up a level - ctrl+a url",
		},
		{
			name: "attachment, path input armed", boxWidth: 60,
			render: func() string {
				aw := NewAttachmentOverlay(s).Open()
				aw.FilterInputFocused = true
				aw.SelectionArmed = true
				return aw.View().Content
			},
			hints: "enter pick - tab list - ctrl+w up a level - ctrl+a url",
		},
		{
			name: "attachment, file list", boxWidth: 60,
			render: func() string {
				aw := NewAttachmentOverlay(s).Open()
				aw.FilterInputFocused = false
				return aw.View().Content
			},
			hints: "j/k navigate - enter pick - tab search - esc close",
		},
		{
			name:     "attachment, URL mode",
			boxWidth: 60,
			render:   func() string { return NewAttachmentOverlay(s).Open().switchToURL().View().Content },
			hints:    "enter add URL - ctrl+a switch to local - esc close",
		},
		{
			name: "model, filter", boxWidth: 60,
			render: func() string {
				ms := NewModelSelector(s).Open()
				ms.FilterInputFocused = true
				return ms.View().Content
			},
			hints: "tab list - esc close - ctrl+r reload",
		},
		{
			name: "model, filter armed", boxWidth: 60,
			render: func() string {
				ms := NewModelSelector(s).Open()
				ms.FilterInputFocused = true
				ms.SelectionArmed = true
				return ms.View().Content
			},
			hints: "tab list - enter select - esc close - ctrl+r reload",
		},
		{
			name: "model, list", boxWidth: 60,
			render: func() string {
				ms := NewModelSelector(s).Open()
				ms.FilterInputFocused = false
				return ms.View().Content
			},
			hints: "j/k navigate - tab search - enter select - esc close",
		},
		{
			name: "theme, filter", boxWidth: 60,
			render: func() string {
				ts := NewThemeSelector(s).Open([]ThemeEntry{{Name: "dark"}}, "dark")
				ts.FilterInputFocused = true
				return ts.View().Content
			},
			hints: "tab list - esc close",
		},
		{
			name: "theme, filter armed", boxWidth: 60,
			render: func() string {
				ts := NewThemeSelector(s).Open([]ThemeEntry{{Name: "dark"}}, "dark")
				ts.FilterInputFocused = true
				ts.SelectionArmed = true
				return ts.View().Content
			},
			hints: "tab list - enter select - esc close",
		},
		{
			name: "theme, list", boxWidth: 60,
			render: func() string {
				ts := NewThemeSelector(s).Open([]ThemeEntry{{Name: "dark"}}, "dark")
				ts.FilterInputFocused = false
				return ts.View().Content
			},
			hints: "j/k navigate - tab search - enter select - esc close",
		},
		{
			name:     "help, filter",
			boxWidth: 72,
			render: func() string {
				hw := NewHelpOverlay(s).Open()
				hw.FilterInputFocused = true
				return hw.View().Content
			},
			hints: "tab list - esc close",
		},
		{
			name:     "help, list",
			boxWidth: 72,
			render: func() string {
				hw := NewHelpOverlay(s).Open()
				hw.FilterInputFocused = false
				return hw.View().Content
			},
			hints: "tab filter - j/k navigate - enter copy to input - esc close",
		},
	} {
		t.Run(st.name, func(t *testing.T) {
			lines := strings.Split(stripANSI(st.render()), "\n")
			row := lines[len(lines)-1]

			// The bar opens with one rule cell and a space, then the hints, then a
			// space and rule to the box's edge.
			prefix := "─ " + st.hints + " "
			if !strings.HasPrefix(row, prefix) {
				t.Errorf("the bar that renders is %q, want it to open with %q", row, prefix)
			}
			if rest := strings.TrimPrefix(row, prefix); strings.Trim(rest, "─") != "" {
				t.Errorf("the row carries %q after the hints, want rule only: %q", rest, row)
			}
			if w := cellwidth.Width(row); w != st.boxWidth {
				t.Errorf("the bar is %d cells, want the box's %d: %q", w, st.boxWidth, row)
			}
		})
	}
}

// TestOverlayHelpBarCutsWithTheMarker holds the other end: a box too narrow for its
// hints ends them in the marker and then rule. The marker is the instruction — a
// terminal is a resizable window, and the row cannot make itself room — and it takes
// the register every truncation marker in this UI takes, on the page with no fill
// under it.
func TestOverlayHelpBarCutsWithTheMarker(t *testing.T) {
	styles := DefaultStyles()
	ts := NewThemeSelector(styles).Open([]ThemeEntry{{Name: "dark"}}, "dark").WithSize(32, 10)
	ts.FilterInputFocused = false

	rows := strings.Split(ts.View().Content, "\n")
	styled := rows[len(rows)-1]
	plain := stripANSI(styled)

	if !strings.Contains(plain, "…") {
		t.Fatalf("a bar too narrow for its hints should end them with the marker: %q", plain)
	}
	if !strings.HasSuffix(plain, "─") {
		t.Errorf("the rule should still close the row after the marker: %q", plain)
	}
	if w := cellwidth.Width(plain); w != 32 {
		t.Errorf("the bar is %d cells, want the box's 32: %q", w, plain)
	}
	if dim, total := countEllipsisStyles(styled, styles); dim != total || total == 0 {
		t.Errorf("%d of the bar's %d markers are dim, want all of them: %q", dim, total, styled)
	}
}
