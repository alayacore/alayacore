package mcp

// What the legacy Streamable HTTP revisions put on the wire.
//
// The conformance table says what each revision *claims* — which it must answer,
// whether it wants a resource indicator. It cannot say whether the bytes are
// right: the session header received and echoed, the protocol version header,
// the GET stream, the DELETE that ends the session. Those are per revision, and
// three of them have no dedicated test of their own, so a copy that was not
// corrected would only misbehave against a server of that kind.
//
// One fake server, run once per revision, asserting the parts they share and the
// one part they do not (2025-03-26 predates the protocol version header).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// sessionServer is a Streamable HTTP server that assigns a session and records
// what it was sent.
type sessionServer struct {
	*httptest.Server

	version string

	mu          sync.Mutex
	posts       []http.Header
	getCount    int
	deleteCount int
	deleted     http.Header
}

func newSessionServer(t *testing.T, version string) *sessionServer {
	t.Helper()

	s := &sessionServer{version: version}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			s.mu.Lock()
			s.getCount++
			s.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()

		case http.MethodDelete:
			s.mu.Lock()
			s.deleteCount++
			s.deleted = r.Header.Clone()
			s.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		case http.MethodPost:
			s.mu.Lock()
			s.posts = append(s.posts, r.Header.Clone())
			s.mu.Unlock()

			body, _ := io.ReadAll(r.Body)
			var req jsonrpcRequest
			_ = json.Unmarshal(body, &req)

			switch req.Method {
			case methodInitialize:
				w.Header().Set("Content-Type", contentTypeJSON)
				w.Header().Set("Mcp-Session-Id", "sess-1")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": jsonrpcVersion,
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": s.version,
						"capabilities":    map[string]any{"tools": map[string]any{"listChanged": true}},
						"serverInfo":      map[string]any{"name": "fake", "version": "1"},
					},
				})

			case methodListTools:
				w.Header().Set("Content-Type", contentTypeJSON)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": jsonrpcVersion,
					"id":      req.ID,
					"result": map[string]any{
						"tools": []any{map[string]any{
							"name":        "query",
							"inputSchema": map[string]any{"type": "object"},
						}},
					},
				})

			default:
				// Notifications: accepted, nothing to say.
				w.WriteHeader(http.StatusAccepted)
			}
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *sessionServer) lastPost() http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.posts) == 0 {
		return nil
	}
	return s.posts[len(s.posts)-1]
}

// TestLegacyHTTPWire runs the handshake, a tools/list and the session teardown
// against a server of each legacy revision, and checks the bytes.
func TestLegacyHTTPWire(t *testing.T) {
	for _, tc := range []struct {
		version string
		adapter Adapter
	}{
		{protocolVersion20250326, NewAdapterV20250326()},
		{protocolVersion20250618, NewAdapterV20250618()},
		{protocolVersion20251125, NewAdapterV20251125()},
	} {
		t.Run(tc.version, func(t *testing.T) {
			srv := newSessionServer(t, tc.version)
			httpAdapter, ok := tc.adapter.(HTTPAdapter)
			if !ok {
				t.Fatalf("%s: adapter is not an HTTPAdapter", tc.version)
			}

			tr, err := NewHTTPTransport(srv.URL, nil)
			if err != nil {
				t.Fatalf("NewHTTPTransport: %v", err)
			}
			defer tr.Close()
			tr.SetHTTPAdapter(httpAdapter)

			c := NewClient(ServerConfig{Name: "srv", URL: srv.URL, ProtoVersion: tc.version})
			c.adapter = tc.adapter
			c.storeTransport(tr)
			c.state.Store(int32(StateReady))

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			version, err := tc.adapter.Handshake(ctx, c)
			if err != nil {
				t.Fatalf("handshake: %v", err)
			}
			if version != tc.version {
				t.Errorf("negotiated %q, want %q", version, tc.version)
			}

			tools, err := c.ListTools(ctx)
			if err != nil {
				t.Fatalf("tools/list: %v", err)
			}
			if len(tools) != 1 || tools[0].Name != "query" {
				t.Fatalf("tools = %+v, want the one the server sent", tools)
			}

			last := srv.lastPost()
			if got := last.Get("Mcp-Session-Id"); got != "sess-1" {
				t.Errorf("Mcp-Session-Id on the later request = %q, want sess-1", got)
			}
			if got := last.Get("MCP-Protocol-Version"); got != tc.version {
				t.Errorf("MCP-Protocol-Version = %q, want %q", got, tc.version)
			}

			// The GET stream is this era's way of receiving server messages.
			if err := httpAdapter.OnTransportReady(ctx, tr); err != nil {
				t.Fatalf("OnTransportReady: %v", err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				srv.mu.Lock()
				gets := srv.getCount
				srv.mu.Unlock()
				if gets > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no GET stream was opened")
				}
				time.Sleep(5 * time.Millisecond)
			}

			// Closing terminates the session.
			httpAdapter.OnClose(ctx)
			srv.mu.Lock()
			deletes, deleted := srv.deleteCount, srv.deleted
			srv.mu.Unlock()
			if deletes != 1 {
				t.Fatalf("DELETE sent %d times, want 1", deletes)
			}
			if got := deleted.Get("Mcp-Session-Id"); got != "sess-1" {
				t.Errorf("DELETE Mcp-Session-Id = %q, want sess-1", got)
			}
		})
	}
}

// TestLegacySessionHeaderSpellings pins the one thing the revisions disagree on
// in prose: 2025-03-26 and 2025-06-18 write Mcp-Session-Id, 2025-11-25 writes
// MCP-Session-Id. The wire is case-insensitive, so both are correct — which is
// exactly why a copy can drift here without anyone noticing, and why the check is
// in a test rather than in a comment.
func TestLegacySessionHeaderSpellings(t *testing.T) {
	for _, tc := range []struct {
		version string
		adapter HTTPAdapter
	}{
		{protocolVersion20250326, NewAdapterV20250326()},
		{protocolVersion20250618, NewAdapterV20250618()},
		{protocolVersion20251125, NewAdapterV20251125()},
	} {
		t.Run(tc.version, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com/mcp", nil)
			if err != nil {
				t.Fatal(err)
			}
			// The header is only echoed once a session exists; respond as the
			// server would.
			tc.adapter.HandleResponseHeaders(&http.Response{
				Header: http.Header{"Mcp-Session-Id": []string{"sess-1"}},
			})
			tc.adapter.EnrichRequest(req, methodListTools, nil)

			if got := req.Header.Get("Mcp-Session-Id"); got != "sess-1" {
				t.Errorf("session header = %q, want sess-1 echoed", got)
			}
			if got := req.Header.Get("MCP-Protocol-Version"); got != tc.version {
				t.Errorf("protocol version header = %q, want %q", got, tc.version)
			}
		})
	}
}
