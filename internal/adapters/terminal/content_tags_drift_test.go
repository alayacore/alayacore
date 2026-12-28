package terminal

import (
	"testing"

	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// The two planes are drawn by different things, so each has its own drift check.
//
// The assistant plane still picks a renderer per kind, so a kind the protocol
// admits must have a display tag here or its frame is dropped at ingest. The user
// plane has no per-kind tag left (content_tags.go says why): every admitted kind
// becomes one window, and what a media kind must have is a name to draw.

// TestContentDisplayCoversEveryAdmittedKind ties the assistant plane's rendering
// to the protocol's table. Every kind the protocol admits there must have a
// display tag, and the mapping must round-trip through displayTagFrame. Adding a
// kind to the protocol therefore fails this test until the adapter is taught to
// draw it, instead of the frame being silently dropped.
func TestContentDisplayCoversEveryAdmittedKind(t *testing.T) {
	for _, kind := range protocol.PlaneKinds(protocol.PlaneAssistant) {
		displayTag, ok := contentDisplayTag(wire.TagAssistantX, kind)
		if !ok {
			t.Errorf("contentDisplayTag(%q, %q) has no display tag, but the protocol admits %q", wire.TagAssistantX, kind, kind)
			continue
		}
		gotTag, gotKind, ok := displayTagFrame(displayTag)
		if !ok || gotTag != wire.TagAssistantX || gotKind != kind {
			t.Errorf("displayTagFrame(%q) = (%q, %q, %v), want (%q, %q, true)", displayTag, gotTag, gotKind, ok, wire.TagAssistantX, kind)
		}
	}
}

// TestEveryAdmittedUserKindIsDrawn is the user plane's version of that check. A
// kind the protocol admits either is text or is named by the wire's media
// vocabulary; a kind that is neither would reach the window as a badge with
// nothing on it — drawn, and blank, which is worse than not drawn because
// nothing says it went missing.
func TestEveryAdmittedUserKindIsDrawn(t *testing.T) {
	for _, kind := range protocol.PlaneKinds(protocol.PlaneUser) {
		if kind == protocol.TypeText {
			continue // text is the message's body, not a badge
		}
		if got := mediaBadgeFor(protocol.ContentItem{Type: kind}).Label; got == "" {
			t.Errorf("the protocol admits %q on the user plane and wire.MediaLabel names it nothing, so its badge would draw blank", kind)
		}
	}
}
