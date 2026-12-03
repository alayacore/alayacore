package terminal

import (
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// The inverse mapping the tests need and the program does not.
//
// contentDisplayTag renders a kind; displayTagFrame names the frame that render
// came from, which is what a test feeds a window to drive it the way a session
// does. Nothing in the shipped adapter reads it, and the drift test that keeps
// the two directions honest is a test as well.

// displayTagFrame maps a display tag back to the wire tag and content kind it
// travels as: the inverse of contentDisplayTag, and the vocabulary's other
// direction. Tests name a window by the tag the renderer uses, so feeding one a
// frame the way a session would needs this mapping rather than a second copy of
// it.
func displayTagFrame(displayTag string) (wireTag, kind string, ok bool) {
	switch displayTag {
	case tagUserText:
		return wire.TagUserX, protocol.TypeText, true
	case tagUserImage:
		return wire.TagUserX, protocol.TypeImage, true
	case tagUserVideo:
		return wire.TagUserX, protocol.TypeVideo, true
	case tagUserAudio:
		return wire.TagUserX, protocol.TypeAudio, true
	case tagUserDoc:
		return wire.TagUserX, protocol.TypeDocument, true
	case tagAssistantText:
		return wire.TagAssistantX, protocol.TypeText, true
	case tagAssistantReasoning:
		return wire.TagAssistantX, protocol.TypeReasoning, true
	}
	return "", "", false
}
