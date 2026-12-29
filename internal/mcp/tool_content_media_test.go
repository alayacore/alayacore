package mcp

// A tool result's blocks all reach the model as something.
//
// A block the adapter cannot turn into content still comes back as something: a
// nil would be skipped, and a result with a hole in it and no account of the hole
// is indistinguishable from a server that said nothing. A block carrying media
// arrives as the media its own MIME type names rather than as the label it was
// sent under.

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

// TestMediaBlockBecomesThePartItsMimeTypeNames: the MIME type decides the part,
// not the block's label. A server carrying video — a type this protocol does not
// define, and one servers carry anyway — gets a video, because every layer below
// this one already handles one; and a block labeled something else still arrives
// as what its MIME type says it is.
func TestMediaBlockBecomesThePartItsMimeTypeNames(t *testing.T) {
	cases := []struct {
		kind string
		mime string
		want func(chat.ContentPart) bool
	}{
		{"video", "video/mp4", func(p chat.ContentPart) bool {
			_, ok := p.(*chat.VideoPart)
			return ok
		}},
		{"image", "image/png", func(p chat.ContentPart) bool {
			_, ok := p.(*chat.ImagePart)
			return ok
		}},
		{"audio", "audio/mpeg", func(p chat.ContentPart) bool {
			_, ok := p.(*chat.AudioPart)
			return ok
		}},
		{"image", "application/pdf", func(p chat.ContentPart) bool {
			_, ok := p.(*chat.DocumentPart)
			return ok
		}},
	}
	for _, tc := range cases {
		part := convertToolContent(ToolContent{
			Type: tc.kind, MIMEType: tc.mime, Data: "AAAA",
		}, "srv")
		if !tc.want(part) {
			t.Errorf("%s block with %s became %T, want the part its MIME type names", tc.kind, tc.mime, part)
		}
	}
}

// TestNoBlockIsSkippedSilently: every block a server sends comes back as a part,
// so the model is never left watching a result with a hole in it and no account
// of the hole.
func TestNoBlockIsSkippedSilently(t *testing.T) {
	blocks := []struct {
		what  string
		block ToolContent
	}{
		{"a video with no MIME type", ToolContent{Type: "video", Data: "AAAA"}},
		{"a type no spec defines", ToolContent{Type: "hologram", Data: "AAAA", MIMEType: "image/png"}},
		{"an empty image block", ToolContent{Type: "image"}},
		{"a resource block with no resource", ToolContent{Type: "resource"}},
		{"an empty resource", ToolContent{Type: "resource", Resource: &ResourceContents{}}},
		{"a resource link with no URI", ToolContent{Type: "resource_link", Name: "big.png"}},
		{"a block with no type", ToolContent{Data: "AAAA", MIMEType: "image/png"}},
	}
	for _, tc := range blocks {
		if part := convertToolContent(tc.block, "srv"); part == nil {
			t.Errorf("%s was skipped: the model would see a hole with no account of it", tc.what)
		}
	}
}

// TestABlockWithNothingInItSaysSo: a block carrying no payload is reported as
// empty rather than turned into media by a MIME type that arrived with nothing to
// go beside it.
func TestABlockWithNothingInItSaysSo(t *testing.T) {
	for _, block := range []ToolContent{
		{Type: "image"},
		{Type: "resource", Resource: &ResourceContents{}},
	} {
		part := convertToolContent(block, "srv")
		text, ok := part.(*chat.TextPart)
		if !ok {
			t.Errorf("block %+v became %T, want a note", block, part)
			continue
		}
		if !strings.Contains(text.Text, "carried no content") {
			t.Errorf("note = %q, want it to say the block was empty", text.Text)
		}
	}
}

// TestAnUnknownLabelKeepsItsText: a block carrying words under a type this build
// does not know keeps them — the words arrived, and dropping them because the
// label is unfamiliar would lose content the server did send.
func TestAnUnknownLabelKeepsItsText(t *testing.T) {
	part := convertToolContent(ToolContent{Type: "structured", Text: "the answer"}, "srv")
	text, ok := part.(*chat.TextPart)
	if !ok {
		t.Fatalf("part = %T, want the block's text", part)
	}
	if text.Text != "the answer" {
		t.Errorf("text = %q, want the block's own", text.Text)
	}
}

// TestUnconvertibleBlockSaysItWasNotDelivered: the note is not a label. A terse
// "[image from srv: 4096 bytes]" reads to a model as "an image came back", and it
// will describe content it never received.
func TestUnconvertibleBlockSaysItWasNotDelivered(t *testing.T) {
	part := convertToolContent(ToolContent{Type: "image", Data: "AAAA"}, "srv")
	text, ok := part.(*chat.TextPart)
	if !ok {
		t.Fatalf("part = %T, want a note", part)
	}
	for _, want := range []string{"NOT delivered", "Do not describe or quote it"} {
		if !strings.Contains(text.Text, want) {
			t.Errorf("note = %q, want it to say %q", text.Text, want)
		}
	}
}
