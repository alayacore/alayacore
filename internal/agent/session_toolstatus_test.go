package agent

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// A tool result reaches the adapter as one UF frame carrying the call's id, its
// parts and whether it failed.
//
// It drives Session.writeToolResult rather than a local closure of the same
// shape, because the frame's contents are the session's to build: the id, the
// time and the error flag all come off the event, and a test that assembles them
// itself would pass whatever the session did.
func TestWriteToolResultFrame(t *testing.T) {
	output := &mockOutput{}
	session := &Session{
		sessionConfig: sessionConfig{
			SessionConfig: SessionConfig{Output: output},
		},
	}

	if err := session.writeToolResult(llm.ToolResult{
		CallID: "call1",
		Parts:  []llm.ContentPart{&llm.TextPart{Text: "success output"}},
	}); err != nil {
		t.Fatalf("writeToolResult: %v", err)
	}

	tag, value := parseFrameFromBytes(output.data)
	if tag != wire.TagUserF {
		t.Fatalf("tag = %s, want %s", tag, wire.TagUserF)
	}
	var got protocol.ToolOutputData
	if err := json.Unmarshal([]byte(value), &got); err != nil {
		t.Fatalf("parsing the UF frame: %v", err)
	}
	if got.CallID != "call1" {
		t.Errorf("CallID = %q, want call1", got.CallID)
	}
	if got.IsError {
		t.Error("a result with no error is marked as failed")
	}

	output.data = nil
	failed := errors.New("something failed")
	if err := session.writeToolResult(llm.ToolResult{
		CallID:  "call2",
		Parts:   []llm.ContentPart{&llm.TextPart{Text: "something failed"}},
		IsError: true,
		Cause:   failed,
	}); err != nil {
		t.Fatalf("writeToolResult: %v", err)
	}

	tag, value = parseFrameFromBytes(output.data)
	if tag != wire.TagUserF {
		t.Fatalf("tag = %s, want %s", tag, wire.TagUserF)
	}
	if err := json.Unmarshal([]byte(value), &got); err != nil {
		t.Fatalf("parsing the UF frame: %v", err)
	}
	if got.CallID != "call2" || !got.IsError {
		t.Errorf("got {%s, %t}, want {call2, true}", got.CallID, got.IsError)
	}
}

// parseFrameFromBytes decodes one frame from what a writer captured.
func parseFrameFromBytes(data []byte) (string, string) {
	tag, value, err := wire.Decode(data)
	if err != nil {
		return "", ""
	}
	return tag, value
}
