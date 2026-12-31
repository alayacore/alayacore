package mcp

// The transport is not the only thing that sends requests to an MCP endpoint.
// An HTTP adapter sends two of its own — the reply to a server request, and the
// session DELETE on close — and builds those requests itself, so the credential
// every other request carries has to be handed to it. Both went out bare: a ping
// the server refused was reported as a status the server "answered", and the
// session outlived the client because the DELETE was refused.
//
// Pinned per revision rather than once, because each adapter keeps its own copy
// of the path (see mcp-version-strategy.md): a fix in one is not a fix in the
// others, and nothing but this test compares them.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/alayacore/alayacore/internal/mcp/auth"
)

// adapterRequest is one request the test's server saw.
type adapterRequest struct {
	method        string
	authorization string
}

type adapterRequestServer struct {
	*httptest.Server
	mu   sync.Mutex
	seen []adapterRequest
}

func newAdapterRequestServer(t *testing.T) *adapterRequestServer {
	t.Helper()
	s := &adapterRequestServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seen = append(s.seen, adapterRequest{method: r.Method, authorization: r.Header.Get("Authorization")})
		s.mu.Unlock()

		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
		case http.MethodPost:
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *adapterRequestServer) requests() []adapterRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]adapterRequest(nil), s.seen...)
}

func TestHTTPAdapterOwnRequestsCarryTheCredential(t *testing.T) {
	for _, tc := range []struct {
		version string
		make    func() HTTPAdapter
	}{
		{"2025-03-26", func() HTTPAdapter { return NewAdapterV20250326() }},
		{"2025-06-18", func() HTTPAdapter { return NewAdapterV20250618() }},
		{"2025-11-25", func() HTTPAdapter { return NewAdapterV20251125() }},
	} {
		t.Run(tc.version, func(t *testing.T) {
			srv := newAdapterRequestServer(t)

			tr, err := NewHTTPTransport(srv.URL, nil)
			if err != nil {
				t.Fatalf("NewHTTPTransport: %v", err)
			}
			tr.SetAuthProvider(auth.NewCached(&auth.StaticProvider{
				TokenValue: &auth.Token{AccessToken: "adapter-token", TokenType: "Bearer"},
			}))

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			a := tc.make()
			tr.SetHTTPAdapter(a)
			if err := a.OnTransportReady(ctx, tr); err != nil {
				t.Fatalf("OnTransportReady: %v", err)
			}
			// A session has to exist before the DELETE is sent at all.
			a.HandleResponseHeaders(&http.Response{
				Header: http.Header{"Mcp-Session-Id": []string{"sess-1"}},
			})

			if err := a.ServerRequestHandler(ctx, requestID("srv-1"), methodPing); err != nil {
				t.Fatalf("ServerRequestHandler: %v", err)
			}
			deleter, ok := a.(interface{ sendSessionDelete(context.Context) })
			if !ok {
				t.Fatalf("%s: no sendSessionDelete to check", tc.version)
			}
			deleter.sendSessionDelete(ctx)

			var posts, deletes int
			for _, req := range srv.requests() {
				if req.method == http.MethodGet {
					continue // the transport's own stream, covered elsewhere
				}
				switch req.method {
				case http.MethodPost:
					posts++
				case http.MethodDelete:
					deletes++
				}
				if req.authorization != "Bearer adapter-token" {
					t.Errorf("%s %s carried %q, want the connection's credential", req.method, tc.version, req.authorization)
				}
			}
			if posts != 1 || deletes != 1 {
				t.Errorf("saw %d POSTs and %d DELETEs, want one of each — the assertions above checked nothing otherwise", posts, deletes)
			}
		})
	}
}
