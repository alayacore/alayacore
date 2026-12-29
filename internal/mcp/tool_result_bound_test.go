package mcp

// What one MCP tool call may put into the conversation.
//
// The text is chosen by the remote server and resent on every later turn, so an
// unbounded result is a server deciding how much context the session spends. The
// budget is the one read applies to a file; media is bounded separately,
// because it cannot be truncated meaningfully.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/tools"
)

// managerForResult serves one tools/call response and returns the manager that
// will route to it.
func managerForResult(t *testing.T, result string) *Manager {
	t.Helper()

	msg, err := json.Marshal(jsonrpcResponse{
		JSONRPC: "2.0", ID: requestID("1"), Result: json.RawMessage(result),
	})
	if err != nil {
		t.Fatal(err)
	}

	c := NewClient(ServerConfig{Name: "db"})
	c.adapter = NewAdapterV20260728()
	c.state.Store(int32(StateReady))
	c.storeTransport(newMockTransport([]json.RawMessage{msg}))

	m := &Manager{}
	m.clients.Store([]*Client{c})
	return m
}

// TestToolResultTextIsBounded: a server answering with more than the budget gets
// what fits, and the cut is named in the result rather than left to look like the
// whole answer.
func TestToolResultTextIsBounded(t *testing.T) {
	huge := strings.Repeat("x", 3*maxToolResultText)
	m := managerForResult(t, fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, huge))

	parts, err := executeMCPTool(context.Background(), m, "db", "query", nil)
	if err != nil {
		t.Fatalf("executeMCPTool: %v", err)
	}

	var total int
	var text string
	for _, p := range parts {
		tp, ok := p.(*chat.TextPart)
		if !ok {
			t.Fatalf("part = %T, want text", p)
		}
		total += len(tp.Text)
		text += tp.Text
	}

	if total > maxToolResultText+256 {
		t.Errorf("result is %d bytes, want it bounded near %d", total, maxToolResultText)
	}
	if !strings.Contains(text, "truncated") {
		t.Errorf("result = %q…, want the cut named", text[:120])
	}
}

// TestToolResultMediaIsBoundedRatherThanAttached: media cannot be truncated, so a
// payload over the ceiling is described instead of being put in the request.
func TestToolResultMediaIsBoundedRatherThanAttached(t *testing.T) {
	huge := strings.Repeat("A", tools.MaxMediaBytes+1)
	m := managerForResult(t, fmt.Sprintf(
		`{"content":[{"type":"image","data":%q,"mimeType":"image/png"}]}`, huge))

	parts, err := executeMCPTool(context.Background(), m, "db", "shot", nil)
	if err != nil {
		t.Fatalf("executeMCPTool: %v", err)
	}

	if len(parts) != 1 {
		t.Fatalf("got %d parts, want the report", len(parts))
	}
	text, ok := parts[0].(*chat.TextPart)
	if !ok {
		t.Fatalf("part = %T, want text describing the omission", parts[0])
	}
	for _, want := range []string{"media limit", "NOT delivered"} {
		if !strings.Contains(text.Text, want) {
			t.Errorf("report = %q, want it to mention %q", text.Text, want)
		}
	}
}

// TestToolResultWithinBudgetIsUntouched: the cap is a ceiling, not a filter.
func TestToolResultWithinBudgetIsUntouched(t *testing.T) {
	m := managerForResult(t, `{"content":[{"type":"text","text":"SELECT 1 → 1"}]}`)

	parts, err := executeMCPTool(context.Background(), m, "db", "query", nil)
	if err != nil {
		t.Fatalf("executeMCPTool: %v", err)
	}
	if len(parts) != 1 {
		t.Fatalf("got %d parts, want 1", len(parts))
	}
	text, ok := parts[0].(*chat.TextPart)
	if !ok || text.Text != "SELECT 1 → 1" {
		t.Errorf("part = %#v, want the server's text unchanged", parts[0])
	}
}
