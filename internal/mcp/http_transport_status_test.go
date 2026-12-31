package mcp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

// errorStatusTransport starts a server that answers every POST with the given
// status, content type and body, and returns a transport pointing at it.
func errorStatusTransport(t *testing.T, status int, contentType, body string) *HTTPTransport {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })

	tr, err := NewHTTPTransport("http://"+listener.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func sendOne(t *testing.T, tr *HTTPTransport) ([]byte, error) {
	t.Helper()
	return tr.SendReceive(context.Background(), jsonrpcRequest{
		JSONRPC: jsonrpcVersion, ID: requestID("1"), Method: methodListTools,
	})
}

// TestSendReceiveKeepsTheServersJSONRPCError: the -3202x codes are specified
// with a 400 status, and their data is the part that says what to do about
// them, so an error status carrying a JSON-RPC error must arrive as that error
// — not as a status string, and not as a success.
func TestSendReceiveKeepsTheServersJSONRPCError(t *testing.T) {
	body := `{"jsonrpc":"2.0","id":1,"error":{"code":-32022,"message":"Unsupported protocol version",` +
		`"data":{"supported":["2025-11-25"],"requested":"2026-07-28"}}}`
	tr := errorStatusTransport(t, http.StatusBadRequest, "application/json", body)

	_, err := sendOne(t, tr)
	if err == nil {
		t.Fatal("SendReceive returned no error for a 400 JSON-RPC error")
	}

	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("error = %T %v, want *RPCError", err, err)
	}
	if rpcErr.Code != -32022 {
		t.Errorf("code = %d, want -32022", rpcErr.Code)
	}
	data, ok := rpcErr.Data.(map[string]any)
	if !ok {
		t.Fatalf("data = %T, want the server's data object", rpcErr.Data)
	}
	if got := data["requested"]; got != "2026-07-28" {
		t.Errorf("data.requested = %v, want 2026-07-28", got)
	}
}

// TestSendReceiveRejectsNonJSONRPCEntityBody: a body that is JSON but not a
// JSON-RPC error used to decode into an empty response and be reported as
// success. Intermediaries answer error statuses this way.
func TestSendReceiveRejectsNonJSONRPCEntityBody(t *testing.T) {
	for _, body := range []string{`{}`, `{"jsonrpc":"2.0","id":"1"}`, `{"detail":"upstream unavailable"}`} {
		t.Run(body, func(t *testing.T) {
			tr := errorStatusTransport(t, http.StatusBadRequest, "application/json", body)

			res, err := sendOne(t, tr)
			if err == nil {
				t.Fatalf("SendReceive accepted status 400 with body %s and returned %q", body, string(res))
			}
			if !strings.Contains(err.Error(), "400") {
				t.Errorf("error = %q, want it to name the status", err)
			}
		})
	}
}

// TestSendReceiveReportsErrorStatus: the status itself carries the diagnosis
// when the body does not, so it must survive into the message along with a
// one-line excerpt of a non-JSON-RPC body.
func TestSendReceiveReportsErrorStatus(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		want        []string
	}{
		{
			name:   "empty body",
			status: http.StatusInternalServerError,
			want:   []string{"500", "Internal Server Error"},
		},
		{
			name:        "plain text body",
			status:      http.StatusBadRequest,
			contentType: "text/plain",
			body:        "session required",
			want:        []string{"400", "session required"},
		},
		{
			name:        "html body is one line",
			status:      http.StatusForbidden,
			contentType: "text/html",
			body:        "<html>\n  <body>\n    <h1>Blocked</h1>\n  </body>\n</html>",
			want:        []string{"403", "<html>", "Blocked"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := errorStatusTransport(t, tt.status, tt.contentType, tt.body)

			_, err := sendOne(t, tr)
			if err == nil {
				t.Fatal("SendReceive returned no error")
			}
			msg := err.Error()
			for _, want := range tt.want {
				if !strings.Contains(msg, want) {
					t.Errorf("error = %q, want it to contain %q", msg, want)
				}
			}
			if strings.Contains(msg, "\n") {
				t.Errorf("error = %q, want a single line", msg)
			}
		})
	}
}

// TestSendReceiveBoundsErrorBodyExcerpt: the excerpt is bounded and cut on a
// rune boundary, so a large or exotic body cannot decide the size or the
// validity of a message that reaches the user and the model.
func TestSendReceiveBoundsErrorBodyExcerpt(t *testing.T) {
	tr := errorStatusTransport(t, http.StatusBadGateway, "text/html",
		"<html>"+strings.Repeat("界", maxErrorDetailBytes)+"</html>")

	_, err := sendOne(t, tr)
	if err == nil {
		t.Fatal("SendReceive returned no error")
	}
	msg := err.Error()
	if len(msg) > maxErrorDetailBytes+128 {
		t.Errorf("error message is %d bytes, want it bounded near %d", len(msg), maxErrorDetailBytes)
	}
	if !strings.HasSuffix(msg, "…") {
		t.Errorf("error = %q, want the cut marked", msg)
	}
	if !strings.ContainsRune(msg, '界') {
		t.Errorf("error = %q, want the excerpt to survive as valid text", msg)
	}
}

// TestSendReceiveRejectsOversizedErrorBody: a body past the cap is reported as
// too large rather than quoted.
func TestSendReceiveRejectsOversizedErrorBody(t *testing.T) {
	tr := errorStatusTransport(t, http.StatusBadRequest, "text/plain",
		strings.Repeat("a", maxTextResponseBytes+1))

	_, err := sendOne(t, tr)
	if err == nil {
		t.Fatal("SendReceive accepted an oversized error body")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("error = %q, want it to name the size limit", err)
	}
}

// TestSendReceiveAcceptsSuccessStatus pins the other side of the check: a 200
// with a JSON response is still decoded normally.
func TestSendReceiveAcceptsSuccessStatus(t *testing.T) {
	tr := errorStatusTransport(t, http.StatusOK, "application/json",
		`{"jsonrpc":"2.0","id":"1","result":{"tools":[]}}`)

	res, err := sendOne(t, tr)
	if err != nil {
		t.Fatalf("SendReceive: %v", err)
	}
	if string(res) != `{"tools":[]}` {
		t.Errorf("result = %s, want the response result", res)
	}
}
