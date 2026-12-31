package mcp

// Every request to a protected MCP endpoint carries the credential, and the
// notification stream is a request like any other: the server decides whether to
// open it from the Authorization header.
//
// It is a stream opened by a different path than the POSTs — StartGETStream
// builds its own request — which is how it came to be the one request that
// presented nothing. The failure is quiet in the worst way: the tools still work
// over POST, so the connection looks healthy, and what is lost is the stream that
// says the server changed.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/alayacore/alayacore/internal/mcp/auth"
)

// headerRecordingServer answers a GET with an empty event stream and keeps the
// Authorization header it was sent.
type headerRecordingServer struct {
	*httptest.Server
	mu   sync.Mutex
	seen []string
}

func newHeaderRecordingServer(t *testing.T) *headerRecordingServer {
	t.Helper()
	s := &headerRecordingServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seen = append(s.seen, r.Header.Get("Authorization"))
		s.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *headerRecordingServer) authorizations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

// TestStartGETStreamPresentsTheCredential: the stream is opened with the same
// credential the POSTs carry. Without it a server that requires one refuses the
// stream, and the session silently stops hearing about changes.
func TestStartGETStreamPresentsTheCredential(t *testing.T) {
	srv := newHeaderRecordingServer(t)

	tr, err := NewHTTPTransport(srv.URL, nil)
	if err != nil {
		t.Fatalf("NewHTTPTransport: %v", err)
	}
	tr.SetAuthProvider(auth.NewCached(&auth.StaticProvider{
		TokenValue: &auth.Token{AccessToken: "stream-token", TokenType: "Bearer"},
	}))

	closeStream, err := tr.StartGETStream(context.Background())
	if err != nil {
		t.Fatalf("StartGETStream: %v", err)
	}
	closeStream()

	seen := srv.authorizations()
	if len(seen) != 1 {
		t.Fatalf("requests = %v, want one", seen)
	}
	if seen[0] != "Bearer stream-token" {
		t.Errorf("GET carried %q, want %q — the stream is a request to the same protected endpoint", seen[0], "Bearer stream-token")
	}
}
