package session

import (
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
)

// TestLoadSessionLargeToolResultFrame is a regression guard for the bug where
// a session that saved successfully could not be loaded back: a tool result
// whose serialized frame exceeds the old private 10MiB cap (for example
// read returning an 8-9MB image as a base64 data URI) was rejected by the
// persistence reader with "invalid length", even though wire.Encode happily
// wrote it (MaxFrameSize is 64MB).
//
// The persistence reader must not impose a tighter bound than the writer.
func TestLoadSessionLargeToolResultFrame(t *testing.T) {
	// ~11MiB payload → a UF frame larger than the old 10MiB cap.
	const cap10MiB = 10 * 1024 * 1024
	big := strings.Repeat("A", 11*1024*1024)

	contents := []chat.ContentPart{
		// The call is part of the fixture because the loader requires its
		// result: a body with a tool result and no call is not a conversation
		// (invalidToolPair refuses it), and this test is about the frame's size,
		// not about the pairing rule.
		&chat.ToolInputPart{
			ID:              "call_big",
			Name:            "read",
			Input:           []byte("{}"),
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant},
		},
		&chat.ToolOutputPart{
			ID: "call_big",
			Output: []chat.ContentPart{
				&chat.ImagePart{URI: "data:image/png;base64," + big},
			},
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool},
		},
	}

	data := &sessionData{
		sessionMeta: sessionMeta{MessageVersion: protocol.MessageVersion, UpdatedAt: time.Now()},
		Contents:    contents,
	}

	raw, err := formatSessionMarkdown(data)
	if err != nil {
		t.Fatalf("formatSessionMarkdown: %v", err)
	}

	// Precondition: the payload must actually exceed the old cap, otherwise
	// this test would silently stop guarding the regression.
	if len(raw) <= cap10MiB {
		t.Fatalf("test payload too small: encoded session is %d bytes, want > %d", len(raw), cap10MiB)
	}

	loaded, err := parseSessionData(raw)
	if err != nil {
		t.Fatalf("parseSessionData rejected a valid >10MiB frame: %v", err)
	}
	if len(loaded.Contents) != 2 {
		t.Fatalf("got %d content parts, want the call and its result", len(loaded.Contents))
	}

	tr, ok := loaded.Contents[1].(*chat.ToolOutputPart)
	if !ok {
		t.Fatalf("content part is %T, want *chat.ToolOutputPart", loaded.Contents[1])
	}
	if len(tr.Output) != 1 {
		t.Fatalf("tool output has %d parts, want 1", len(tr.Output))
	}
	img, ok := tr.Output[0].(*chat.ImagePart)
	if !ok {
		t.Fatalf("tool output[0] is %T, want *chat.ImagePart", tr.Output[0])
	}
	if img.URI != "data:image/png;base64,"+big {
		t.Fatal("large image URI was not preserved through the round trip")
	}
}
