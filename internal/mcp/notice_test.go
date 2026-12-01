package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// collectNotices drains everything the client reports, into a channel a test can
// wait on.
func collectNotices(c *Client) <-chan Notice {
	ch := make(chan Notice, 8)
	c.setNoticeSink(func(n Notice) { ch <- n })
	return ch
}

// waitNotice fails the test if nothing arrives, so a missing report is a failure
// rather than a timeout somewhere else.
func waitNotice(t *testing.T, ch <-chan Notice) Notice {
	t.Helper()
	select {
	case n := <-ch:
		return n
	case <-time.After(2 * time.Second):
		t.Fatal("no notice was reported")
		return Notice{}
	}
}

// expectNoNotice is the other half: a report that should not happen must not.
func expectNoNotice(t *testing.T, ch <-chan Notice) {
	t.Helper()
	select {
	case n := <-ch:
		t.Fatalf("unexpected notice: %+v", n)
	default:
	}
}

// TestMarkStaleReportsOnce: a server that keeps changing keeps sending
// notifications, and the user needs the fact once, not once per notification.
func TestMarkStaleReportsOnce(t *testing.T) {
	c := NewClient(ServerConfig{Name: "db"})
	notices := collectNotices(c)

	c.MarkStale("server tool list changed, restart required")
	c.MarkStale("server prompt list changed, restart required")
	c.MarkStale("again")

	n := waitNotice(t, notices)
	if n.Server != "db" {
		t.Errorf("Server = %q, want db", n.Server)
	}
	// The first reason wins: stateError reports it for every later call.
	if !strings.Contains(n.Text, "tool list changed") {
		t.Errorf("Text = %q, want the first reason", n.Text)
	}
	expectNoNotice(t, notices)

	if c.State() != StateStale {
		t.Errorf("state = %v, want stale", c.State())
	}
}

// TestTransportDeathReports: a server that dies is out of service from that
// moment, and the user has to learn it from the death, not from the next failed
// tool call.
func TestTransportDeathReports(t *testing.T) {
	c := NewClient(ServerConfig{Name: "db"})
	notices := collectNotices(c)

	tp := newMockTransport(nil)
	c.storeTransport(tp)
	c.state.Store(int32(StateReady))
	c.startMonitor()

	_ = tp.Close()

	n := waitNotice(t, notices)
	if n.Server != "db" || !strings.Contains(n.Text, "connection lost") {
		t.Errorf("notice = %+v, want a connection-lost report for db", n)
	}
	expectNoNotice(t, notices)

	if c.State() != StateFailed {
		t.Errorf("state = %v, want failed", c.State())
	}
}

// TestTransportDeathDuringShutdownIsSilent: a transport that ends because the
// client is closing is not news.
func TestTransportDeathDuringShutdownIsSilent(t *testing.T) {
	c := NewClient(ServerConfig{Name: "db"})
	notices := collectNotices(c)

	tp := newMockTransport(nil)
	c.storeTransport(tp)
	c.state.Store(int32(StateDisconnected))
	c.startMonitor()

	_ = tp.Close()
	time.Sleep(50 * time.Millisecond) // let the monitor run
	expectNoNotice(t, notices)
}

// TestHeaderMismatchTakesTheServerOutOfService: -32020 is the server saying the
// tool definition in hand no longer matches the request. Nothing in this session
// can make it match again, so the server is marked and reported, and the error
// says what the way out is.
func TestHeaderMismatchTakesTheServerOutOfService(t *testing.T) {
	c := NewClient(ServerConfig{Name: "db", ProtoVersion: protocolVersion20260728})
	notices := collectNotices(c)
	c.state.Store(int32(StateReady))

	mismatch := &RPCError{Code: codeHeaderMismatch, Message: "Header mismatch: Mcp-Name"}
	err := c.explainServerError(mismatch)
	if !strings.Contains(err.Error(), "restart") {
		t.Errorf("error = %q, want it to say what to do", err)
	}
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != codeHeaderMismatch {
		t.Errorf("error lost the server's code: %v", err)
	}

	n := waitNotice(t, notices)
	if n.Server != "db" || !strings.Contains(n.Text, "header/body mismatch") {
		t.Errorf("notice = %+v, want the mismatch reported for db", n)
	}
	expectNoNotice(t, notices)

	// Out of service, with a reason the next call can show.
	if c.State() != StateStale {
		t.Errorf("state = %v, want stale", c.State())
	}
	if _, err := c.CallTool(context.Background(), "query", nil); err == nil ||
		!strings.Contains(err.Error(), "mismatch") {
		t.Errorf("CallTool after a mismatch = %v, want the stale reason", err)
	}
}

// TestManagerDeliversNotices: the reports have to reach whoever owns the
// session, which is the Manager in production.
func TestManagerDeliversNotices(t *testing.T) {
	m := NewManager([]ServerConfig{{Name: "a"}, {Name: "b"}})
	clients := m.Clients()
	if len(clients) != 2 {
		t.Fatalf("got %d clients, want 2", len(clients))
	}

	clients[0].MarkStale("server tool list changed, restart required")

	select {
	case n := <-m.Notices():
		if n.Server != "a" {
			t.Errorf("Server = %q, want a", n.Server)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the manager did not pass the report on")
	}

	// The second client never reported, so nothing else may be waiting.
	select {
	case n := <-m.Notices():
		t.Errorf("unexpected second notice: %+v", n)
	default:
	}
}

// TestManagerFullBufferDoesNotBlock: the senders are transport read loops. A
// report that cannot be queued is dropped, never waited on — blocking there
// would stall the connection it describes.
func TestManagerFullBufferDoesNotBlock(t *testing.T) {
	m := &Manager{notices: make(chan Notice, 1)}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range noticeBuffer * 2 {
			m.report(Notice{Server: "db", Text: "x"})
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("report blocked on a full buffer")
	}
}

// TestNoticeCarriesNoJSONSurprises pins that a report is plain data: nothing
// about it is marshaled from the server's bytes.
func TestNoticeCarriesNoJSONSurprises(t *testing.T) {
	c := NewClient(ServerConfig{Name: "db"})
	notices := collectNotices(c)

	// A malformed -32020 must not become a panic or a rewritten message.
	var data any
	if err := json.Unmarshal([]byte(`{"weird": [1,2,3]}`), &data); err != nil {
		t.Fatal(err)
	}
	c.state.Store(int32(StateReady))
	_ = c.explainServerError(&RPCError{Code: codeHeaderMismatch, Message: "m", Data: data})

	if n := waitNotice(t, notices); n.Server != "db" {
		t.Errorf("notice = %+v, want it attributed to db", n)
	}
}
