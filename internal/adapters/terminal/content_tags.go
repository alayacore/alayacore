package terminal

import (
	"fmt"

	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// Display tags — the terminal's internal window vocabulary.
//
// The wire folded the per-kind content tags into UX/AX (content) with the
// concrete kind carried as a content item's "type" field. The renderers,
// windows and buffers below still dispatch on a single string per window kind;
// this is that vocabulary. The frame parser maps (wire tag, type) → display tag
// once, at ingest, so nothing below the parser deals in wire tags for content.
//
// Only the assistant plane still has one per kind. A user message is one window
// whatever it carries — its text and its media are two halves of one frameValue
// (window.go), so the retired UI/UV/UA/UD had nothing left to select and are
// gone; a media item is drawn from the item that carried it.
//
// The surviving spellings are the retired wire tags on purpose: they are opaque
// keys here, and keeping them means every comparison below reads as it did
// before.
const (
	tagUserText = "UT"

	tagAssistantText      = "AT"
	tagAssistantReasoning = "AR"
)

// contentDisplayTag maps a content frame (wire tag + content item kind) to the
// terminal's display tag. ok is false for a plane this adapter does not ingest
// or a kind that plane does not admit.
//
// Which kinds a plane admits is the protocol's call (protocol.KindAllowed), not
// this adapter's; the table below only names how each admitted kind is drawn. A
// kind admitted there but absent here would be a silent drop at ingest, so
// content_tags_drift_test.go pins the two together.
func contentDisplayTag(wireTag, kind string) (string, bool) {
	plane, ok := contentPlane(wireTag)
	if !ok || !protocol.KindAllowed(plane, kind) {
		return "", false
	}
	tag, ok := contentDisplayTagFor[plane][kind]
	return tag, ok
}

// contentPlane maps a content frame's wire tag to the plane it carries.
func contentPlane(wireTag string) (protocol.Plane, bool) {
	switch wireTag {
	case wire.TagUserX:
		return protocol.PlaneUser, true
	case wire.TagAssistantX:
		return protocol.PlaneAssistant, true
	}
	return "", false
}

// contentDisplayTagFor is this adapter's rendering vocabulary: for each plane it
// draws, the display tag each admitted kind renders as. Kept as data so that
// contentDisplayTag and its inverse displayTagFrame cannot disagree about a
// kind.
var contentDisplayTagFor = map[protocol.Plane]map[string]string{
	protocol.PlaneAssistant: {
		protocol.TypeText:      tagAssistantText,
		protocol.TypeReasoning: tagAssistantReasoning,
	},
}

// mediaBadge is one piece of media as a window draws it: the kind label every
// media item carries ("🎬 Video"), and the settings the item itself carries
// ("5 fps, max") when it carries any. Two windows draw badges and this is the
// shape they share — a user message's attachments, and the media inside a tool
// result.
//
// The detail is the item's own. A video's fps/res are set on it when the
// video enters the record (chat.VideoPart, and applyVideoDefault for one a tool
// read), so two videos in one message can carry different ones and a later
// :video-config-set never changes what an earlier badge says — it only sets the
// default for videos ingested after it. Detail is "" for an item that carries
// none (0/0, "the provider decides"): the parenthesis is absent then, never
// filled with the fallback the provider would apply.
type mediaBadge struct {
	Label  string // the kind label, wire.MediaLabel(kind)
	Detail string // "5 fps, max"; "" when the item carries no settings of its own
}

// Text is the badge as drawn: the label, and the detail in parentheses.
func (b mediaBadge) Text() string {
	if b.Detail == "" {
		return b.Label
	}
	return b.Label + " (" + b.Detail + ")"
}

// mediaBadgeFor is the badge a media content item draws, from the item alone.
func mediaBadgeFor(item protocol.ContentItem) mediaBadge {
	return mediaBadge{Label: wire.MediaLabel(item.Type), Detail: mediaDetail(item)}
}

// mediaDetail is the parenthesis a media badge draws after its label: the
// settings the content item carries of its own. Only a video carries any, and
// the resolution is named as the wire names it (media_resolution's
// "default"/"max"), not by its number. Why the parenthesis is the video's own
// and why 0/0 draws none is mediaBadge's, above.
func mediaDetail(item protocol.ContentItem) string {
	if item.Type != protocol.TypeVideo {
		return ""
	}
	res := "default"
	if item.Res == 1 {
		res = "max"
	}
	switch {
	case item.FPS > 0:
		return fmt.Sprintf("%g fps, %s", item.FPS, res)
	case item.Res != 0:
		// A resolution with no fps beside it: the one setting the part carries.
		return res
	}
	return ""
}
