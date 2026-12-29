package session

// ContentPart ↔ wire content-item conversion.
//
// A "content item" is the JSON payload shared by a UX/AX frame and by each
// element of a tool result's output (see protocol.ContentItem). It is the one
// shape that describes a piece of content; this file is the only place it is
// built from, and read back into, the domain ContentPart types.

import (
	"fmt"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
)

// contentItemFromPart maps a domain ContentPart to its wire content item.
func contentItemFromPart(part chat.ContentPart) (protocol.ContentItem, error) {
	switch v := part.(type) {
	case *chat.TextPart:
		return protocol.ContentItem{Type: protocol.TypeText, Text: v.Text}, nil
	case *chat.ImagePart:
		return protocol.ContentItem{Type: protocol.TypeImage, URI: v.URI}, nil
	case *chat.VideoPart:
		return protocol.ContentItem{Type: protocol.TypeVideo, URI: v.URI, FPS: v.FPS, Res: v.Res}, nil
	case *chat.AudioPart:
		return protocol.ContentItem{Type: protocol.TypeAudio, URI: v.URI}, nil
	case *chat.DocumentPart:
		return protocol.ContentItem{Type: protocol.TypeDocument, URI: v.URI}, nil
	}
	return protocol.ContentItem{}, fmt.Errorf("unsupported content part type: %T", part)
}

// partFromContentItem is the inverse of contentItemFromPart. The returned part
// has no role or time set; the caller sets those.
func partFromContentItem(item protocol.ContentItem) (chat.ContentPart, error) {
	if err := validateContentItem(item); err != nil {
		return nil, err
	}
	switch item.Type {
	case protocol.TypeText:
		return &chat.TextPart{Text: item.Text}, nil
	case protocol.TypeReasoning:
		return &chat.ReasoningPart{Text: item.Text}, nil
	case protocol.TypeImage:
		return &chat.ImagePart{URI: item.URI}, nil
	case protocol.TypeVideo:
		return &chat.VideoPart{URI: item.URI, FPS: item.FPS, Res: item.Res}, nil
	case protocol.TypeAudio:
		return &chat.AudioPart{URI: item.URI}, nil
	case protocol.TypeDocument:
		return &chat.DocumentPart{URI: item.URI}, nil
	}
	return nil, fmt.Errorf("unknown content item type: %s", item.Type)
}

// validateContentItem refuses a content item that carries a field its kind has
// no place for, or a video setting the model could not mean.
//
// A content item is one flat shape shared by every kind, so a field belonging
// to another kind would be accepted by the JSON and then dropped by the part
// the kind builds — the same silent loss the zero-pair rule in applyVideoDefault
// exists to prevent. Each kind therefore carries only its own payload: text for
// text and reasoning, uri for the media kinds, fps/res for video alone. A
// video's two values travel as given into the provider block (fps 0 = unset,
// the provider picks its own rate; res 1 = max, anything else = default), so a
// negative fps or a res other than 0/1 is likewise a setting nothing downstream
// can mean. Refusing them here reports the frame instead — frames, tool output
// and session files all read a content item through this function. An unknown
// kind carries no rule here; the kind switch reports it.
func validateContentItem(item protocol.ContentItem) error {
	switch item.Type {
	case protocol.TypeText, protocol.TypeReasoning:
		if item.URI != "" {
			return fmt.Errorf("content type %q cannot carry a uri", item.Type)
		}
		if item.FPS != 0 || item.Res != 0 {
			return fmt.Errorf("content type %q cannot carry video settings (fps/res)", item.Type)
		}
	case protocol.TypeImage, protocol.TypeAudio, protocol.TypeDocument:
		if item.Text != "" {
			return fmt.Errorf("content type %q cannot carry text", item.Type)
		}
		if item.FPS != 0 || item.Res != 0 {
			return fmt.Errorf("content type %q cannot carry video settings (fps/res)", item.Type)
		}
	case protocol.TypeVideo:
		if item.Text != "" {
			return fmt.Errorf("content type %q cannot carry text", item.Type)
		}
		if item.FPS < 0 {
			return fmt.Errorf("video fps %g is negative", item.FPS)
		}
		if item.Res != 0 && item.Res != 1 {
			return fmt.Errorf("video res %d is neither 0 (default) nor 1 (max)", item.Res)
		}
	}
	return nil
}

// contentItemsFromParts converts a list of parts to wire items.
func contentItemsFromParts(parts []chat.ContentPart) ([]protocol.ContentItem, error) {
	items := make([]protocol.ContentItem, 0, len(parts))
	for _, p := range parts {
		item, err := contentItemFromPart(p)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// partsFromContentItems converts wire items back to domain parts. Nested items
// are tool-result content, which is model *input*: a kind the protocol does not
// admit on the tool-result plane (reasoning, or anything unknown) is rejected
// here for the same reason contentPartFromJSON rejects it under UX — a tool
// result may not carry assistant-only content, and the writer cannot produce any
// (contentItemFromPart errors on a ReasoningPart).
func partsFromContentItems(items []protocol.ContentItem) ([]chat.ContentPart, error) {
	parts := make([]chat.ContentPart, 0, len(items))
	for _, item := range items {
		p, err := partFromContentItem(item)
		if err != nil {
			return nil, err
		}
		if !protocol.KindAllowed(protocol.PlaneToolResult, item.Type) {
			return nil, fmt.Errorf("content type %q cannot be tool-result content", item.Type)
		}
		parts = append(parts, p)
	}
	return parts, nil
}
