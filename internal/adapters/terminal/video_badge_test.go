package terminal

// A video badge carries the settings its own part carries.
//
// fps/res belong to the video, not to the session: the core stamps them onto
// the part when the video enters the record (llm.VideoPart, applyVideoDefault),
// and they ride the content item the adapter is handed. So the badge is where
// they belong — beside the attachment they describe — and the parenthesis says
// what THIS video was read with. Two videos read with different settings sit in
// one message and say so apart; a later :video-config-set does not change what
// an earlier badge says, because it only sets the default for videos ingested
// after it.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
	"github.com/alayacore/alayacore/internal/wiretest"
)

// userVideoBody is a UX body for a video content item carrying the given
// settings — the shape the core echoes for a video part, and replays.
func userVideoBody(t *testing.T, id string, fps float64, res int) string {
	t.Helper()
	body, err := json.Marshal(protocol.ContentData{
		ContentMeta: protocol.ContentMeta{ID: id},
		ContentItem: protocol.ContentItem{
			Type: protocol.TypeVideo, URI: "data:video/mp4;base64,AAAA", FPS: fps, Res: res,
		},
	})
	if err != nil {
		t.Fatalf("marshal video content: %v", err)
	}
	return string(body)
}

// TestVideoBadgeShowsTheSettingsThePartCarries goes through the frame path the
// adapter actually uses: the two videos arrive as two content items of one
// message, each with its own fps/res, and each badge draws its own pair.
func TestVideoBadgeShowsTheSettingsThePartCarries(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	frames := []struct{ tag, body string }{
		{wire.TagUserX, userVideoBody(t, "3", 5, 1)},
		{wire.TagUserX, userVideoBody(t, "4", 8, 0)},
		{wire.TagUserX, wiretest.UserText("5", "compare these")},
		// A non-user frame flushes the accumulated message: the core writes no
		// UE on this plane, the next tag ends the block.
		{wire.TagAssistantX, wiretest.AssistantText("6", "ok")},
	}
	for _, f := range frames {
		if err := wire.WriteFrame(out, f.tag, f.body); err != nil {
			t.Fatalf("write %s frame: %v", f.tag, err)
		}
	}

	plain := stripANSI(out.WindowBuffer().GetAll(-1, false))
	want := "🎬 Video (5 fps, max)  🎬 Video (8 fps, default)"
	if !strings.Contains(plain, want) {
		t.Errorf("badge row:\n  got  %q\n  want it to contain %q", plain, want)
	}
	if !strings.Contains(plain, "compare these") {
		t.Errorf("the prompt text is missing from the window: %q", plain)
	}
}

// TestVideoBadgeDrawsNoParenthesisWhenThePartCarriesNone: a video the record
// holds no settings for is 0/0 — "the provider decides" — and the badge stays
// the plain label. The fallback rate is the provider's, not the video's, so the
// badge never speaks it.
func TestVideoBadgeDrawsNoParenthesisWhenThePartCarriesNone(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	if err := wire.WriteFrame(out, wire.TagUserX, userVideoBody(t, "3", 0, 0)); err != nil {
		t.Fatalf("write video frame: %v", err)
	}
	if err := wire.WriteFrame(out, wire.TagAssistantX, wiretest.AssistantText("4", "ok")); err != nil {
		t.Fatalf("write assistant frame: %v", err)
	}

	plain := stripANSI(out.WindowBuffer().GetAll(-1, false))
	if !strings.Contains(plain, "🎬 Video") {
		t.Errorf("the badge is missing: %q", plain)
	}
	if strings.Contains(plain, "fps") || strings.Contains(plain, "(") {
		t.Errorf("an unset video drew settings it does not carry: %q", plain)
	}
}

// TestMediaDetail pins what the parenthesis says, value by value. The
// resolution is named as the wire names it (media_resolution's "default"/"max"),
// never by its number; only a video has any; a part with neither value draws
// nothing.
func TestMediaDetail(t *testing.T) {
	tests := []struct {
		name string
		item protocol.ContentItem
		want string
	}{
		{"video with both", protocol.ContentItem{Type: protocol.TypeVideo, FPS: 5, Res: 1}, "5 fps, max"},
		{"video, default resolution", protocol.ContentItem{Type: protocol.TypeVideo, FPS: 5, Res: 0}, "5 fps, default"},
		{"video, fractional rate", protocol.ContentItem{Type: protocol.TypeVideo, FPS: 0.5, Res: 1}, "0.5 fps, max"},
		{"video, unset", protocol.ContentItem{Type: protocol.TypeVideo}, ""},
		{"video, resolution alone", protocol.ContentItem{Type: protocol.TypeVideo, Res: 1}, "max"},
		{"image", protocol.ContentItem{Type: protocol.TypeImage}, ""},
		{"audio", protocol.ContentItem{Type: protocol.TypeAudio}, ""},
		{"document", protocol.ContentItem{Type: protocol.TypeDocument}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := mediaDetail(tt.item); got != tt.want {
				t.Errorf("mediaDetail(%+v) = %q, want %q", tt.item, got, tt.want)
			}
		})
	}
}

// TestFoldedVideoBadgesCountByKind: the folded row counts kinds, not settings.
// Two videos read with different fps are still two videos — "🎬2", not a pair
// of one-off badges — because folding is where the window stops drawing the
// per-attachment detail.
func TestFoldedVideoBadgesCountByKind(t *testing.T) {
	ur := &userRenderer{
		textParts: []string{"compare these"},
		mediaParts: []mediaBadge{
			{Label: "🎬 Video", Detail: "5 fps, max"},
			{Label: "🎬 Video", Detail: "8 fps, default"},
		},
	}

	line, _ := ur.BuildFolded(100, DefaultStyles())
	if got := stripANSI(line); !strings.Contains(got, "🎬2") {
		t.Errorf("folded row = %q, want the two videos counted as 🎬2", got)
	}
	if strings.Contains(stripANSI(line), "fps") {
		t.Errorf("the folded row drew a video's settings: %q", stripANSI(line))
	}
}

// TestVideoBadgeKeepsTheAttachmentRegister: the parenthesis is part of the
// badge — the same bold, default-foreground run as its label — not a second,
// quieter annotation beside it.
func TestVideoBadgeKeepsTheAttachmentRegister(t *testing.T) {
	st := DefaultStyles()
	out := NewTerminalOutput(st)
	if err := wire.WriteFrame(out, wire.TagUserX, userVideoBody(t, "3", 5, 1)); err != nil {
		t.Fatalf("write video frame: %v", err)
	}
	if err := wire.WriteFrame(out, wire.TagAssistantX, wiretest.AssistantText("4", "ok")); err != nil {
		t.Fatalf("write assistant frame: %v", err)
	}

	plain := out.WindowBuffer().GetAll(-1, false)
	if want := st.Attachment.Render("🎬 Video (5 fps, max)"); !strings.Contains(plain, want) {
		t.Errorf("badge is not drawn whole in the attachment register:\n  got  %q\n  want it to contain %q", plain, want)
	}
}
