package session

// ContentPart ↔ wire frame (frame tag + JSON body) serialization.
//
// This file is the single source of truth for turning a ContentPart into a
// frame and back. Two callers share it: the wire (echo / replay, which carry
// the history id) and the session file (which does not). The id travels as the
// top-level "id" field of a content frame's JSON body, so the serializer takes
// it as an argument — an empty id means "omit", which is what persistence uses
// so a live history id can never leak into a file.
//
// The frame's concrete kind lives inside the JSON ("type"), not in the tag: the
// tag names the plane (UX/AX content, AF/UF function), the content item names
// the kind. See internal/wire for the tag vocabulary and internal/protocol for
// the payload types.

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// malformedToolInputPrefix marks a tool-input field whose raw bytes are
// not valid JSON. The prefix is fixed ASCII so it can never collide with a
// real argument, and the raw bytes are preserved after it for diagnosis.
// It marks the RAW BYTES (the ToolInputData.Input field content) as
// damaged — not a parsed argument, which never came into existence.
const malformedToolInputPrefix = "malformed tool input: "

// ============================================================================
// Time helpers
// ============================================================================

// rfc3339 renders a part time for the wire, or "" when unset.
func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

// parseWireTime parses a wire time; "" or a malformed value yields the zero
// time (an older file carries no per-part time).
func parseWireTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// ============================================================================
// Protocol state
// ============================================================================

// protocolStateToWire mirrors the domain's protocol state into the wire shape.
// The two are the same JSON by construction; this is the boundary the protocol
// package's copy exists for.
func protocolStateToWire(s *chat.ProtocolState) *protocol.PartState {
	if s == nil {
		return nil
	}
	return &protocol.PartState{Protocol: s.Protocol, Data: s.Data}
}

// partStateFromWire reads a frame's protocol state onto the part it belongs to.
//
// Three shapes are refused rather than carried, and all three are refusals at
// the boundary because what survives this point is history: a protocol this
// build does not speak (a tag nothing can act on), a state with no payload, and
// a state on a part no protocol hands state out for. The last is the one a
// hand-edited file can reach — state is the model's, so a user part or a tool
// result carrying one has no reader and no meaning.
func partStateFromWire(st *protocol.PartState, part chat.ContentPart) (*chat.ProtocolState, error) {
	if st == nil {
		return nil, nil
	}
	if !protocol.KnownProtocolType(st.Protocol) {
		return nil, fmt.Errorf("protocol state names unknown protocol %q", st.Protocol)
	}
	if len(st.Data) == 0 {
		return nil, fmt.Errorf("protocol state for %q carries no data", st.Protocol)
	}
	if part.GetRole() != chat.RoleAssistant {
		return nil, fmt.Errorf("protocol state %q cannot be carried by %s content", st.Protocol, part.GetRole())
	}
	switch part.(type) {
	case *chat.TextPart, *chat.ReasoningPart, *chat.ToolInputPart:
	default:
		return nil, fmt.Errorf("protocol state %q cannot be carried by a %T", st.Protocol, part)
	}
	return &chat.ProtocolState{Protocol: st.Protocol, Data: st.Data}, nil
}

// ============================================================================
// Frame bodies
// ============================================================================

// marshalContentBody builds the JSON body of a content frame (UX/AX).
func marshalContentBody(meta protocol.ContentMeta, item protocol.ContentItem) (string, error) {
	b, err := json.Marshal(protocol.ContentData{ContentMeta: meta, ContentItem: item})
	if err != nil {
		return "", fmt.Errorf("failed to marshal content body: %w", err)
	}
	return string(b), nil
}

// marshalToolInputBody builds the JSON body of an AF frame.
func marshalToolInputBody(meta protocol.ContentMeta, callID, name string, input json.RawMessage) (string, error) {
	if len(input) > 0 && !json.Valid(input) {
		// json.Marshal(string), not %q: \xff is not valid JSON.
		encoded, _ := json.Marshal(malformedToolInputPrefix + string(input))
		input = encoded
	}
	b, err := json.Marshal(protocol.ToolInputData{CallID: callID, Name: name, Input: input, ContentMeta: meta})
	if err != nil {
		return "", fmt.Errorf("failed to marshal tool input body: %w", err)
	}
	return string(b), nil
}

// marshalToolOutputBody builds the JSON body of a UF frame. On a content-item
// serialization error the body carries a fallback text item, so the caller only
// sees errors from the outer JSON marshal.
func marshalToolOutputBody(meta protocol.ContentMeta, callID string, parts []chat.ContentPart, isError bool) (string, error) {
	items, itemsErr := contentItemsFromParts(parts)
	if itemsErr != nil {
		items = []protocol.ContentItem{{Type: protocol.TypeText, Text: "(serialization error)"}}
	}
	b, err := json.Marshal(protocol.ToolOutputData{CallID: callID, Output: items, IsError: isError, ContentMeta: meta})
	if err != nil {
		return "", fmt.Errorf("failed to marshal tool output body: %w", err)
	}
	return string(b), nil
}

// ============================================================================
// ContentPart ↔ frame
// ============================================================================

// contentPartJSON serializes a ContentPart as a frame tag and JSON body. id is
// the history id for a wire frame, or "" for the session file.
//
// The id argument is also what tells the two media apart, and each carries the
// half of the metadata that belongs to it: a live history id never reaches a
// file (loading re-issues those), and protocol state never reaches a frame (an
// adapter draws content and has no use for a signature).
func contentPartJSON(part chat.ContentPart, id string) (tag string, body string, err error) {
	meta := protocol.ContentMeta{ID: id, Time: rfc3339(part.GetTime())}
	if id == "" {
		meta.State = protocolStateToWire(part.GetState())
	}

	switch v := part.(type) {
	case *chat.TextPart:
		tag = wire.TagUserX
		if part.GetRole() == chat.RoleAssistant {
			tag = wire.TagAssistantX
		}
		body, err = marshalContentBody(meta, protocol.ContentItem{Type: protocol.TypeText, Text: v.Text})
	case *chat.ReasoningPart:
		body, err = marshalContentBody(meta, protocol.ContentItem{Type: protocol.TypeReasoning, Text: v.Text})
		tag = wire.TagAssistantX
	case *chat.ImagePart:
		body, err = marshalContentBody(meta, protocol.ContentItem{Type: protocol.TypeImage, URI: v.URI})
		tag = wire.TagUserX
	case *chat.VideoPart:
		body, err = marshalContentBody(meta, protocol.ContentItem{Type: protocol.TypeVideo, URI: v.URI, FPS: v.FPS, Res: v.Res})
		tag = wire.TagUserX
	case *chat.AudioPart:
		body, err = marshalContentBody(meta, protocol.ContentItem{Type: protocol.TypeAudio, URI: v.URI})
		tag = wire.TagUserX
	case *chat.DocumentPart:
		body, err = marshalContentBody(meta, protocol.ContentItem{Type: protocol.TypeDocument, URI: v.URI})
		tag = wire.TagUserX
	case *chat.ToolInputPart:
		body, err = marshalToolInputBody(meta, v.ID, v.Name, v.Input)
		tag = wire.TagAssistantF
	case *chat.ToolOutputPart:
		body, err = marshalToolOutputBody(meta, v.ID, v.Output, v.IsError)
		tag = wire.TagUserF
	default:
		return "", "", fmt.Errorf("unknown content part type: %T", part)
	}
	if err != nil {
		return "", "", err
	}
	return tag, body, nil
}

// contentPartFromJSON converts a frame tag + JSON body into a ContentPart with
// Role and Time set.
//
// Every frame that reaches a session file either becomes a part or is an
// error. The AF start/complete split of the live wire does not exist in a file:
// the writer emits one frame per ToolInputPart, carrying the call's name and its
// arguments (empty for a call with no arguments). A call frame with no name is
// therefore not a start frame — it is a call that cannot be replayed, refused
// here where the frame can be named, instead of being dropped and leaving its
// result to fail the whole file as an orphan ("tool result … answers no tool
// call").
func contentPartFromJSON(tag string, body []byte) (chat.ContentPart, error) {
	switch tag {
	case wire.TagUserX, wire.TagAssistantX:
		return contentPartFromContentFrame(tag, body)
	case wire.TagAssistantF:
		var fd protocol.ToolInputData
		if err := json.Unmarshal(body, &fd); err != nil {
			return nil, fmt.Errorf("failed to parse function data: %w", err)
		}
		if fd.Name == "" {
			return nil, fmt.Errorf("tool call frame %q carries no name", fd.CallID)
		}
		part := &chat.ToolInputPart{
			ID: fd.CallID, Name: fd.Name, Input: fd.Input,
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, Time: parseWireTime(fd.Time)},
		}
		state, err := partStateFromWire(fd.State, part)
		if err != nil {
			return nil, err
		}
		part.SetState(state)
		return part, nil
	case wire.TagUserF:
		var tr protocol.ToolOutputData
		if err := json.Unmarshal(body, &tr); err != nil {
			return nil, fmt.Errorf("failed to parse tool result: %w", err)
		}
		parts, err := partsFromContentItems(tr.Output)
		if err != nil {
			return nil, fmt.Errorf("failed to parse tool result content: %w", err)
		}
		if tr.State != nil {
			return nil, fmt.Errorf("protocol state %q cannot be carried by a tool result", tr.State.Protocol)
		}
		return &chat.ToolOutputPart{
			ID: tr.CallID, Output: parts, IsError: tr.IsError,
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool, Time: parseWireTime(tr.Time)},
		}, nil
	case wire.TagUserEnd, wire.TagInputEnd:
		// A delimiter, not content: it marks where a message ends on the stream. A
		// file has no message boundaries to mark — its messages are grouped by role
		// on load — so skipping one would silently merge the messages it was
		// written between, which is a change to the conversation that nobody asked
		// for. Say what the frame is instead.
		return nil, fmt.Errorf("%s frame is a stream delimiter, not conversation content: a session file has no message boundaries to mark", tag)
	default:
		// Says what is wrong with a frame in a file rather than calling a tag
		// unknown: SM, CI and CO are all tags this build knows, and none of them is
		// conversation content.
		return nil, fmt.Errorf("%s frame is not conversation content", tag)
	}
}

// contentPartFromContentFrame builds the part for a UX or AX frame. The tag names
// the side and the item names the kind, and a kind on the wrong side is a malformed
// frame; the check runs after partFromContentItem so that an unknown kind still
// reports itself as unknown.
func contentPartFromContentFrame(tag string, body []byte) (chat.ContentPart, error) {
	var d protocol.ContentData
	if err := json.Unmarshal(body, &d); err != nil {
		return nil, fmt.Errorf("failed to parse content: %w", err)
	}
	part, err := partFromContentItem(d.ContentItem)
	if err != nil {
		return nil, err
	}
	if tag == wire.TagUserX && !protocol.KindAllowed(protocol.PlaneUser, d.Type) {
		return nil, fmt.Errorf("content type %q cannot be user content", d.Type)
	}
	if tag == wire.TagAssistantX && !protocol.KindAllowed(protocol.PlaneAssistant, d.Type) {
		return nil, fmt.Errorf("content type %q cannot be assistant content", d.Type)
	}
	role := chat.RoleUser
	if tag == wire.TagAssistantX {
		role = chat.RoleAssistant
	}
	part.SetRole(role)
	part.SetTime(parseWireTime(d.Time))
	state, err := partStateFromWire(d.State, part)
	if err != nil {
		return nil, err
	}
	part.SetState(state)
	return part, nil
}

// wireID formats a history id for the wire "id" field.
func wireID(id uint64) string {
	return strconv.FormatUint(id, 10)
}

// wireMeta is the frame metadata for a wire frame carrying a history id,
// timestamped with the block's time: the value the block opened with (or, for a
// tool result, the moment the result was written), so the frame's time is the
// record's. at is passed in rather than read here — the caller already holds
// the block's time from the assembler or from newToolOutput — because sampling
// a clock again is how two frames of one block (or a frame and its part) would
// come to disagree.
func (s *Session) wireMeta(id uint64, at time.Time) protocol.ContentMeta {
	return protocol.ContentMeta{ID: wireID(id), Time: rfc3339(at)}
}
