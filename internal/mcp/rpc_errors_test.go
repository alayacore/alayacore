package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func newExplainingClient() *Client {
	return NewClient(ServerConfig{
		Name:         "srv",
		URL:          "https://example.com/mcp",
		ProtoVersion: protocolVersion20260728,
	})
}

func rpcErrorWithData(code int, message string, data any) error {
	return &RPCError{Code: code, Message: message, Data: data}
}

// TestExplainServerError_UnsupportedProtocolVersion: the server's list is the
// only useful part of a version refusal, and the fix is a mcp.conf edit, so the
// message has to say both.
func TestExplainServerError_UnsupportedProtocolVersion(t *testing.T) {
	c := newExplainingClient()
	err := rpcErrorWithData(codeUnsupportedProtocolVersion, "Unsupported protocol version", map[string]any{
		"supported": []any{"2025-11-25", "2025-06-18"},
		"requested": "2026-07-28",
	})

	msg := c.explainServerError(err).Error()
	for _, want := range []string{"Unsupported protocol version", "2025-11-25", "2025-06-18", "proto-version in mcp.conf"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message = %q, want it to contain %q", msg, want)
		}
	}

	// The code must survive for anything that inspects it.
	var rpcErr *RPCError
	if !errors.As(c.explainServerError(err), &rpcErr) || rpcErr.Code != codeUnsupportedProtocolVersion {
		t.Errorf("explained error lost its RPCError code")
	}
}

// TestExplainServerError_UnsupportedProtocolVersionWithoutList: with no list
// there is no remedy to add, so the server's own message stands.
func TestExplainServerError_UnsupportedProtocolVersionWithoutList(t *testing.T) {
	c := newExplainingClient()
	err := &RPCError{Code: codeUnsupportedProtocolVersion, Message: "nope"}

	if got := c.explainServerError(err).Error(); got != err.Error() {
		t.Errorf("message = %q, want the server's own %q", got, err.Error())
	}
}

// TestExplainServerError_MissingVersionFallsBackToConfigured: a server that
// omits `requested` still gets an actionable message, naming what we sent.
func TestExplainServerError_MissingVersionFallsBackToConfigured(t *testing.T) {
	c := newExplainingClient()
	err := rpcErrorWithData(codeUnsupportedProtocolVersion, "Unsupported protocol version",
		map[string]any{"supported": []any{"2025-11-25"}})

	msg := c.explainServerError(err).Error()
	if !strings.Contains(msg, protocolVersion20260728) {
		t.Errorf("message = %q, want it to name the configured version", msg)
	}
}

// TestExplainServerError_MissingCapability: the capability names are what the
// user can act on, and they must not depend on map order.
func TestExplainServerError_MissingCapability(t *testing.T) {
	c := newExplainingClient()
	err := rpcErrorWithData(codeMissingRequiredCapability, "Missing capability", map[string]any{
		"requiredCapabilities": map[string]any{"sampling": map[string]any{}, "elicitation": map[string]any{}},
	})

	for range 5 {
		msg := c.explainServerError(err).Error()
		if !strings.Contains(msg, "elicitation, sampling") {
			t.Fatalf("message = %q, want the capabilities in a stable order", msg)
		}
	}
}

// TestExplainServerError_LeavesOtherErrorsAlone: only the codes this revision
// defines have a known remedy. Everything else is the server's message, not
// ours to rewrite.
func TestExplainServerError_LeavesOtherErrorsAlone(t *testing.T) {
	c := newExplainingClient()

	tests := []error{
		&RPCError{Code: -32601, Message: "Method not found"},
		&RPCError{Code: -32000, Message: "whatever"},
		errors.New("connection refused"),
	}
	for _, err := range tests {
		if got := c.explainServerError(err).Error(); got != err.Error() {
			t.Errorf("explainServerError(%v) = %q, want it unchanged", err, got)
		}
	}
}

// TestSendRequestExplainsVersionRefusal is the whole path: a 400 carrying
// -32022 reaches the caller as an error that says what to do about it.
func TestSendRequestExplainsVersionRefusal(t *testing.T) {
	body := `{"jsonrpc":"2.0","id":1,"error":{"code":-32022,` +
		`"message":"Unsupported protocol version","data":{"supported":["2025-11-25"],"requested":"2026-07-28"}}}`
	srv := errorStatusTransport(t, http.StatusBadRequest, "application/json", body)

	c := NewClient(ServerConfig{Name: "srv", URL: "http://example.invalid", ProtoVersion: protocolVersion20260728})
	c.storeTransport(srv)

	_, err := c.sendRequest(context.Background(), methodListTools, nil)
	if err == nil {
		t.Fatal("sendRequest returned no error for a version refusal")
	}
	msg := err.Error()
	if !strings.Contains(msg, "2025-11-25") || !strings.Contains(msg, "proto-version in mcp.conf") {
		t.Errorf("error = %q, want the supported version and the remedy", msg)
	}

	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != codeUnsupportedProtocolVersion {
		t.Errorf("error does not carry the server's code: %v", err)
	}
}

// TestExplainServerError_ToleratesUnexpectedDataShape: `data` is the peer's
// JSON, so a shape the schema does not describe must not panic or invent a
// message.
func TestExplainServerError_ToleratesUnexpectedDataShape(t *testing.T) {
	c := newExplainingClient()

	bodies := []string{
		`"just a string"`,
		`{"supported":"not-a-list"}`,
		`{"supported":[1,2,3]}`,
		`{"requiredCapabilities":[]}`,
		`null`,
	}
	for _, body := range bodies {
		var data any
		if err := json.Unmarshal([]byte(body), &data); err != nil {
			t.Fatalf("bad fixture %s: %v", body, err)
		}
		err := &RPCError{Code: codeUnsupportedProtocolVersion, Message: "m", Data: data}
		if got := c.explainServerError(err).Error(); got != err.Error() {
			t.Errorf("data %s: message = %q, want the server's own %q", body, got, err.Error())
		}
	}
}
