package mcp

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
)

// newPipeTransport builds the smallest StdioTransport that can answer a server
// request: stdin is a real pipe, so a reply that was written can be read back
// and one that was not stays absent. A pipe rather than a mock writer, because
// what matters is whether anything reaches the server.
func newPipeTransport(t *testing.T) (*StdioTransport, *os.File) {
	t.Helper()

	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = write.Close()
		_ = read.Close()
	})

	return &StdioTransport{stdin: write, done: make(chan struct{})}, read
}

// TestStdioAnswersServerRequestsByDefault: the revisions that have
// server-to-client requests outnumber the one that does not, so a transport
// that was never told which version it speaks keeps answering.
func TestStdioAnswersServerRequestsByDefault(t *testing.T) {
	tr, read := newPipeTransport(t)

	if err := tr.handleServerRequest(context.Background(), requestID("7"), methodPing); err != nil {
		t.Fatalf("handleServerRequest: %v", err)
	}
	if err := tr.stdin.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}

	data, err := io.ReadAll(read)
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	got := strings.TrimSpace(string(data))
	want := `{"jsonrpc":"2.0","id":"7","result":{}}`
	if got != want {
		t.Errorf("reply = %q, want %q", got, want)
	}
}

// TestStdioStaysSilentWhenTheRevisionHasNoServerRequests: 2026-07-28 removed
// server-to-client requests and forbids the client writing JSON-RPC responses,
// so a request that arrives anyway must go unanswered — including the
// "method not found" reply this used to send.
func TestStdioStaysSilentWhenTheRevisionHasNoServerRequests(t *testing.T) {
	for _, method := range []string{methodPing, "roots/list", "sampling/createMessage"} {
		t.Run(method, func(t *testing.T) {
			tr, read := newPipeTransport(t)
			tr.SetServerRequestsAllowed(false)

			if err := tr.handleServerRequest(context.Background(), requestID("7"), method); err != nil {
				t.Fatalf("handleServerRequest: %v", err)
			}
			if err := tr.stdin.Close(); err != nil {
				t.Fatalf("close stdin: %v", err)
			}

			data, err := io.ReadAll(read)
			if err != nil {
				t.Fatalf("read reply: %v", err)
			}
			if len(data) != 0 {
				t.Errorf("wrote %q to the server, want nothing", string(data))
			}
		})
	}
}
