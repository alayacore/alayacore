package terminal

// A tool window's result draws every content item the result carries.
//
// A read on an image returns the image and nothing else (see
// docs/tool-execution.md → "What a Tool's Text May Say"), so the row has to
// have something to draw for it: the kind's own label, the one a user's
// attachment is drawn with. A result carrying several items — an MCP server can
// return a caption beside a screenshot — draws each of them, in order.

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// imageBadge is the badge a test result's image draws — the same one
// mediaBadgeFor builds for an image content item.
var imageBadge = mediaBadge{Label: wire.MediaLabel(wire.KindImage)}

// textRows is a tool result's rows as plain text rows — the fixture a test that
// is not about a badge needs, so those tests read as they read before the row
// carried a register of its own.
func textRows(texts ...string) []toolOutputRow {
	rows := make([]toolOutputRow, len(texts))
	for i, t := range texts {
		rows[i] = toolOutputRow{text: t}
	}
	return rows
}

// renderToolResult writes a read call and its result through the frame path the
// adapter uses, unfolds the window (a fresh tool window starts folded, and a
// folded row draws the call and never the result), and returns the drawn text
// with the ANSI stripped.
func renderToolResult(t *testing.T, items []protocol.ContentItem) string {
	t.Helper()
	out := NewTerminalOutput(DefaultStyles())
	frames := []struct{ tag, body string }{
		{wire.TagAssistantF, wiretest.ToolInput("1", "call-1", "read", []byte(`{"path":"/tmp/a.png"}`))},
		{wire.TagUserF, wiretest.ToolOutput("2", "call-1", items, false)},
	}
	for _, f := range frames {
		if err := wire.WriteFrame(out, f.tag, f.body); err != nil {
			t.Fatalf("write %s frame: %v", f.tag, err)
		}
	}
	wb := out.WindowBuffer()
	idx, ok := wb.LookupID("call-1")
	if !ok {
		t.Fatal("the read call opened no window")
	}
	wb.ToggleFold(idx)
	return stripANSI(wb.GetAll(-1, false))
}

// TestToolResultImageDrawsItsLabel is the row the user's request is about: a
// result holding one image draws "📷 Image", and nothing that repeats the path
// the call above it already names.
func TestToolResultImageDrawsItsLabel(t *testing.T) {
	plain := renderToolResult(t, []protocol.ContentItem{
		{Type: protocol.TypeImage, URI: "data:image/png;base64,iVBORw0KGgo="},
	})
	if !strings.Contains(plain, "📷 Image") {
		t.Errorf("result row:\n  got  %q\n  want it to contain %q", plain, "📷 Image")
	}
	if strings.Contains(plain, "/tmp/a.png\n") && strings.Count(plain, "/tmp/a.png") > 1 {
		t.Errorf("the path is drawn twice — the call names it, so the result must not: %q", plain)
	}
	if strings.Contains(plain, "iVBORw0KGgo") {
		t.Errorf("the result row echoed the media payload: %q", plain)
	}
}

// TestToolResultDrawsEveryItemKeepsOrder: a result carrying text and media
// draws both. Keeping only the text — what a "first text item" reading of the
// items would do — hides the image from a reader who never learns it came back.
func TestToolResultDrawsEveryItemKeepsOrder(t *testing.T) {
	plain := renderToolResult(t, []protocol.ContentItem{
		{Type: protocol.TypeText, Text: "screenshot of the dashboard"},
		{Type: protocol.TypeImage, URI: "data:image/png;base64,iVBORw0KGgo="},
		{Type: protocol.TypeText, Text: "taken at 02:16"},
	})
	for _, want := range []string{"screenshot of the dashboard", "📷 Image", "taken at 02:16"} {
		if !strings.Contains(plain, want) {
			t.Errorf("result row is missing %q:\n  %q", want, plain)
		}
	}
	first := strings.Index(plain, "screenshot of the dashboard")
	image := strings.Index(plain, "📷 Image")
	last := strings.Index(plain, "taken at 02:16")
	if !(first < image && image < last) {
		t.Errorf("items are not drawn in the order the tool produced them: %q", plain)
	}
}

// TestToolResultBadgeTakesTheAttachmentRegister: the badge is told from the
// body text by weight, the way a user message's attachment badges are — and a
// text row that happens to print the same words stays plain. That is the whole
// reason the badge is a field of the row rather than something looked for in
// its text, so both halves are pinned here.
func TestToolResultBadgeTakesTheAttachmentRegister(t *testing.T) {
	styles := DefaultStyles()
	wb := NewWindowBuffer(120, styles)
	wb.handleToolCall("t1", "read", ToolCallDisplay{Block: "read: /tmp/a.png\n"}, 0)
	wb.HandleToolOutput("t1", []toolOutputRow{
		{text: "the words 📷 Image appear in this output"},
		{badge: &imageBadge},
	}, false, 0)
	idx, ok := wb.LookupID("t1")
	if !ok {
		t.Fatal("the read call opened no window")
	}
	wb.ToggleFold(idx)

	var badgeRow, textRow string
	for _, line := range strings.Split(stripANSI(wb.GetAll(-1, false)), "\n") {
		switch line {
		case "📷 Image":
			badgeRow = line
		case "the words 📷 Image appear in this output":
			textRow = line
		}
	}
	// The rows above are the plain text; find their styled originals by looking
	// for the same content in the styled frame.
	styled := wb.GetAll(-1, false)
	if !strings.Contains(styled, styles.Attachment.Render("📷 Image")) {
		t.Errorf("the media row is not drawn in the attachment register:\n  got  %q\n  want %q",
			styled, styles.Attachment.Render("📷 Image"))
	}
	if strings.Contains(styled, styles.Attachment.Render("the words 📷 Image appear in this output")) {
		t.Error("a text row carrying the label's words was drawn as a badge — the register must come from the row, not from its text")
	}
	if badgeRow == "" || textRow == "" {
		t.Fatalf("the fixture did not draw both rows:\n  %q", stripANSI(styled))
	}
}

// TestToolResultVideoBadgeCarriesTheSettingsTheItemCarries: a video a tool read
// carries its own fps/res — applyVideoDefault fills the session's default into
// the part before the result is written — and the badge draws them, the way a
// video the user attached does. The two windows build their badge from the same
// mediaBadgeFor, so neither can grow a parenthesis the other lacks.
func TestToolResultVideoBadgeCarriesTheSettingsTheItemCarries(t *testing.T) {
	plain := renderToolResult(t, []protocol.ContentItem{
		{Type: protocol.TypeVideo, URI: "data:video/mp4;base64,AAAA", FPS: 5, Res: 1},
	})
	if !strings.Contains(plain, "🎬 Video (5 fps, max)") {
		t.Errorf("result row:\n  got  %q\n  want it to carry the video's own settings", plain)
	}
}

// TestToolResultVideoBadgeWithoutSettingsDrawsNoParenthesis: 0/0 is "the
// provider decides", and the badge says nothing rather than naming a fallback.
func TestToolResultVideoBadgeWithoutSettingsDrawsNoParenthesis(t *testing.T) {
	plain := renderToolResult(t, []protocol.ContentItem{
		{Type: protocol.TypeVideo, URI: "data:video/mp4;base64,AAAA"},
	})
	if !strings.Contains(plain, "🎬 Video") || strings.Contains(plain, "(") {
		t.Errorf("result row:\n  got  %q\n  want the bare label", plain)
	}
}

// TestToolResultAndUserWindowDrawTheSameBadgeForTheSameItem is the two windows
// agreeing, pinned rather than asserted in a comment: the same video content
// item, attached by the user and returned by a tool, draws the same badge. They
// build it from one mediaBadgeFor, so the day one grows a parenthesis the other
// lacks, this fails instead of the screen disagreeing.
func TestToolResultAndUserWindowDrawTheSameBadgeForTheSameItem(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	frames := []struct{ tag, body string }{
		{wire.TagAssistantF, wiretest.ToolInput("1", "call-1", "read", []byte(`{"path":"clip.mp4"}`))},
		{wire.TagUserF, wiretest.ToolOutput("2", "call-1", []protocol.ContentItem{
			{Type: protocol.TypeVideo, URI: "data:video/mp4;base64,AAAA", FPS: 5, Res: 1},
		}, false)},
		{wire.TagUserX, userVideoBody(t, "3", 5, 1)},
	}
	for _, f := range frames {
		if err := wire.WriteFrame(out, f.tag, f.body); err != nil {
			t.Fatalf("write %s frame: %v", f.tag, err)
		}
	}
	wb := out.WindowBuffer()
	if idx, ok := wb.LookupID("call-1"); ok {
		wb.ToggleFold(idx)
	}

	plain := stripANSI(wb.GetAll(-1, false))
	if got, want := strings.Count(plain, "🎬 Video (5 fps, max)"), 2; got != want {
		t.Errorf("the two windows drew the item's badge %d times, want %d:\n%s", got, want, plain)
	}
}

// TestToolResultGroupsConsecutiveMediaOntoOneLine: a run of media items shares
// one line the way a user message's attachments do, and a text item breaks the
// run. Order still reads — down the lines, and left to right inside a run.
func TestToolResultGroupsConsecutiveMediaOntoOneLine(t *testing.T) {
	plain := renderToolResult(t, []protocol.ContentItem{
		{Type: protocol.TypeText, Text: "caption first"},
		{Type: protocol.TypeImage, URI: "data:image/png;base64,AAAA"},
		{Type: protocol.TypeVideo, URI: "data:video/mp4;base64,AAAA", FPS: 5, Res: 1},
		{Type: protocol.TypeAudio, URI: "data:audio/mpeg;base64,AAAA"},
		{Type: protocol.TypeText, Text: "and a note after"},
	})
	const run = "📷 Image  🎬 Video (5 fps, max)  🎵 Audio"
	if !strings.Contains(plain, run) {
		t.Errorf("the media run is not on one line:\n  got  %q\n  want %q", plain, run)
	}
	if i := strings.Index(plain, "caption first"); i >= 0 {
		if before := plain[:i]; strings.Contains(before, "📷") {
			t.Errorf("a text item did not break the run before it:\n%s", plain)
		}
	}
	if i := strings.Index(plain, "and a note after"); i >= 0 {
		if after := plain[i:]; strings.Contains(after, "🎵") {
			t.Errorf("a text item did not break the run after it:\n%s", plain)
		}
	}
}

// TestToolResultSplitsAMediaRunThatDoesNotFit: the run wraps rather than
// overflows the window — wrapLabels, the prompt box's own, is what lays it out.
func TestToolResultSplitsAMediaRunThatDoesNotFit(t *testing.T) {
	items := make([]protocol.ContentItem, 0, 8)
	for range 8 {
		items = append(items, protocol.ContentItem{Type: protocol.TypeImage, URI: "data:image/png;base64,AAAA"})
	}
	out := NewTerminalOutput(DefaultStyles())
	frames := []struct{ tag, body string }{
		{wire.TagAssistantF, wiretest.ToolInput("1", "call-1", "read", []byte(`{"path":"a.png"}`))},
		{wire.TagUserF, wiretest.ToolOutput("2", "call-1", items, false)},
	}
	for _, f := range frames {
		if err := wire.WriteFrame(out, f.tag, f.body); err != nil {
			t.Fatalf("write %s frame: %v", f.tag, err)
		}
	}
	wb := out.WindowBuffer()
	wb.WithWidth(30)
	if idx, ok := wb.LookupID("call-1"); ok {
		wb.ToggleFold(idx)
	}
	plain := stripANSI(wb.GetAll(-1, false))
	if got := strings.Count(plain, "📷 Image"); got != 8 {
		t.Errorf("drew %d of the 8 images:\n%s", got, plain)
	}
	for _, line := range strings.Split(plain, "\n") {
		if w := cellwidth.Width(line); w > 30 {
			t.Errorf("row wider than the window (%d cells): %q", w, line)
		}
	}
}

// TestToolResultNamesAKindItDoesNotAdmit: a kind outside the tool-result
// vocabulary arrives from a frame this build does not admit. Naming it beats
// dropping the item, which would report a result holding less than it does.
func TestToolResultNamesAKindItDoesNotAdmit(t *testing.T) {
	plain := renderToolResult(t, []protocol.ContentItem{
		{Type: "hologram"},
	})
	if !strings.Contains(plain, "[hologram]") {
		t.Errorf("result row:\n  got  %q\n  want it to name the kind", plain)
	}
}
