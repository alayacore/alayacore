package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// listenServer is a 2026-07-28 server that advertises listChanged for tools and
// answers a subscriptions/listen request with a stream carrying one change.
type listenServer struct {
	*httptest.Server
	listenRequests int
	acked          bool
	// endStream closes the response stream after the acknowledgement, standing
	// in for a proxy or a server that stops notifying.
	endStream bool
}

func (s *listenServer) listens() int {
	return s.listenRequests
}

func newListenServer(t *testing.T) *listenServer {
	t.Helper()

	ls := &listenServer{}
	ls.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonrpcRequest
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil || json.Unmarshal(body, &req) != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}

		switch req.Method {
		case methodDiscover:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": jsonrpcVersion,
				"id":      req.ID,
				"result": map[string]any{
					"resultType":        "complete",
					"supportedVersions": []string{protocolVersion20260728},
					"capabilities":      map[string]any{"tools": map[string]any{"listChanged": true}},
				},
			})

		case methodSubscriptionsListen:
			ls.listenRequests++
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("the test server cannot flush")
				return
			}
			flusher.Flush()

			// What the spec makes the server send first, then the change.
			ack := `{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged",` +
				`"params":{"notifications":{"toolsListChanged":true}}}`
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", ack)
			flusher.Flush()
			ls.acked = true

			if ls.endStream {
				// The stream is over: no more notifications, ever.
				return
			}

			changed := `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", changed)
			flusher.Flush()

			<-r.Context().Done()

		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	t.Cleanup(ls.Close)
	return ls
}

// TestSubscriptionsListenReportsAChange is the whole detector: the handshake
// advertises listChanged, the client subscribes, the server announces a change,
// and the session learns that this server is out of service until a restart.
func TestSubscriptionsListenReportsAChange(t *testing.T) {
	srv := newListenServer(t)

	c := NewClient(ServerConfig{
		Name:         "srv",
		URL:          srv.URL,
		ProtoVersion: protocolVersion20260728,
	})
	notices := collectNotices(c)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	// The initializer subscribes once the lists are read; this client has none
	// to read, so it asks directly.
	if err := c.StartPush(ctx); err != nil {
		t.Fatalf("StartPush: %v", err)
	}

	n := waitNotice(t, notices)
	if n.Server != "srv" {
		t.Errorf("notice.Server = %q, want srv", n.Server)
	}
	if !strings.Contains(n.Text, "tool list changed") {
		t.Errorf("notice.Text = %q, want the tool list reason", n.Text)
	}
	if srv.listens() != 1 {
		t.Errorf("subscriptions/listen sent %d times, want 1", srv.listens())
	}
	if !srv.acked {
		t.Error("the server never acknowledged the subscription")
	}

	// Out of service from here: the frozen tool list is what the reason says.
	if c.State() != StateStale {
		t.Errorf("state = %v, want stale", c.State())
	}
}

// TestStartPushSkipsOlderRevisions: 2025-11-25 and earlier have the GET stream or
// the shared stdio channel, and no such request exists there. Each revision says
// so for itself.
func TestStartPushSkipsOlderRevisions(t *testing.T) {
	for _, version := range []string{protocolVersion20241105, protocolVersion20250326, protocolVersion20250618, protocolVersion20251125} {
		t.Run(version, func(t *testing.T) {
			adapter, err := newAdapter(version)
			if err != nil {
				t.Fatal(err)
			}
			c := NewClient(ServerConfig{Name: "srv", ProtoVersion: version})
			c.adapter = adapter
			tp := newMockTransport(nil)
			c.storeTransport(tp)

			if err := adapter.StartPush(context.Background(), c); err != nil {
				t.Fatalf("StartPush: %v", err)
			}
			if len(tp.requests) != 0 {
				t.Errorf("sent %d requests on %s, want none", len(tp.requests), version)
			}
		})
	}
}

// TestListenFilterFollowsTheServer: the filter is built from what the server
// advertised, and covers the one list whose change invalidates the frozen view.
// Prompt and resource catalogs are fetched on demand, so being told they changed
// would be a notification this client has decided to ignore.
func TestListenFilterFollowsTheServer(t *testing.T) {
	tests := []struct {
		name string
		caps ServerCapabilities
		want SubscriptionFilter
	}{
		{
			name: "nothing",
			caps: ServerCapabilities{},
			want: SubscriptionFilter{},
		},
		{
			name: "tools only",
			caps: ServerCapabilities{Tools: &ServerToolCapabilities{ListChanged: true}},
			want: SubscriptionFilter{ToolsListChanged: true},
		},
		{
			name: "tools without listChanged",
			caps: ServerCapabilities{Tools: &ServerToolCapabilities{}},
			want: SubscriptionFilter{},
		},
		{
			name: "catalogs that change are not subscribed to",
			caps: ServerCapabilities{
				Tools:     &ServerToolCapabilities{ListChanged: true},
				Prompts:   &ServerPromptCapabilities{ListChanged: true},
				Resources: &ServerResourceCapabilities{ListChanged: true},
			},
			want: SubscriptionFilter{ToolsListChanged: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewClient(ServerConfig{Name: "srv"})
			c.capabilities = tt.caps
			if got := NewAdapterV20260728().listenFilter(c); got != tt.want {
				t.Errorf("filter = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestStartPushDoesNothingWithoutAFilter: no listChanged anywhere means nothing
// to hear, so no stream is opened.
func TestStartPushDoesNothingWithoutAFilter(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv", ProtoVersion: protocolVersion20260728})
	adapter := NewAdapterV20260728()
	c.adapter = adapter
	tp := newMockTransport(nil)
	c.storeTransport(tp)

	if err := adapter.StartPush(context.Background(), c); err != nil {
		t.Fatalf("StartPush: %v", err)
	}

	if len(tp.requests) != 0 {
		t.Errorf("sent %d requests, want none", len(tp.requests))
	}
}

// TestStdioListenDoesNotWaitForTheResponse: on stdio the subscription's response
// only arrives when the server closes it, so the send must not wait for one.
func TestStdioListenDoesNotWaitForTheResponse(t *testing.T) {
	tr, read := newPipeTransport(t)

	done := make(chan error, 1)
	go func() {
		done <- tr.Listen(context.Background(), jsonrpcRequest{
			JSONRPC: jsonrpcVersion,
			ID:      requestID("listen-1"),
			Method:  methodSubscriptionsListen,
		}, nil)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Listen waited for a response that only comes at close")
	}

	if err := tr.stdin.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	data, err := io.ReadAll(read)
	if err != nil {
		t.Fatalf("read request: %v", err)
	}
	if !strings.Contains(string(data), methodSubscriptionsListen) {
		t.Errorf("wrote %q, want the listen request", string(data))
	}
}

// newEndingListenServer is the same fake, except that its subscription stream
// ends immediately — the shape of a proxy timing out or a server restarting.
func newEndingListenServer(t *testing.T) *listenServer {
	t.Helper()
	ls := newListenServer(t)
	ls.endStream = true
	return ls
}

// TestListenStreamEndingIsReported: the stream ending on its own means the
// notifications stopped. Nothing else in the system would ever say so, and the
// session would go on believing it would be told about changes.
func TestListenStreamEndingIsReported(t *testing.T) {
	srv := newEndingListenServer(t)

	c := NewClient(ServerConfig{
		Name:         "srv",
		URL:          srv.URL,
		ProtoVersion: protocolVersion20260728,
	})
	notices := collectNotices(c)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if err := c.StartPush(ctx); err != nil {
		t.Fatalf("StartPush: %v", err)
	}

	n := waitNotice(t, notices)
	if !strings.Contains(n.Text, "change notifications stopped") {
		t.Errorf("notice = %+v, want the lost alarm", n)
	}
	// Losing the alarm is not losing the server: the frozen view is as true as
	// it was, and taking the server out of service would cost more than the
	// alarm did.
	if n.Stale {
		t.Error("notice marked the server stale, want the server left in service")
	}
	if c.State() != StateReady {
		t.Errorf("state = %v, want ready", c.State())
	}
}

// TestListenStreamEndingOnCloseIsSilent: a stream that ends because we are
// shutting down is us, not the server.
func TestListenStreamEndingOnCloseIsSilent(t *testing.T) {
	srv := newListenServer(t)

	c := NewClient(ServerConfig{
		Name:         "srv",
		URL:          srv.URL,
		ProtoVersion: protocolVersion20260728,
	})
	notices := collectNotices(c)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := c.StartPush(ctx); err != nil {
		t.Fatalf("StartPush: %v", err)
	}

	// The first notice is the change the server sends; drain it, then close.
	_ = waitNotice(t, notices)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	time.Sleep(100 * time.Millisecond) // let the stream goroutine finish
	expectNoNotice(t, notices)
}
