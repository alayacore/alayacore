package mcp

// A client that starts over must not carry the previous life's "already said"
// flags into the next one.
//
// The reports are once-only by design — a server that keeps changing is said
// once, and a subscription that ends is said once — and a subscription
// acknowledgement is held against the filter the current stream asked for. Those
// are properties of one connection, and resetState is the seam where a client
// begins another.

import (
	"encoding/json"
	"testing"
)

// TestResetStateForgetsWhatItReported: after starting over, the same news is news
// again. Without this, a second connection would be silent for the rest of the
// process.
func TestResetStateForgetsWhatItReported(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv"})
	notices := collectNotices(c)

	c.state.Store(int32(StateReady))
	c.MarkStale("server tool list changed, restart required")
	_ = waitNotice(t, notices)

	c.resetState()

	c.state.Store(int32(StateReady))
	c.MarkStale("server tool list changed, restart required")
	n := waitNotice(t, notices)
	if n.Server != "srv" {
		t.Errorf("notice = %+v, want the report from the second connection", n)
	}
}

// TestResetStateForgetsTheSubscription: the acknowledgement of the next stream is
// compared with the filter that stream asked for, not the previous one.
func TestResetStateForgetsTheSubscription(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv"})
	notices := collectNotices(c)

	c.setRequestedFilter(SubscriptionFilter{ToolsListChanged: true})
	c.setListenRequest(requestID("listen-1"))
	c.reportSubscriptionEnded("")
	_ = waitNotice(t, notices)

	c.resetState()

	// A cancellation naming the old request is not this connection's, and an
	// acknowledgement has nothing to be compared with yet.
	c.handleNotification(methodNotificationsCanceled,
		json.RawMessage(`{"requestId":"listen-1"}`))
	c.handleNotification(methodNotificationsSubscriptionsAcknowledged,
		json.RawMessage(`{"notifications":{}}`))
	expectNoNotice(t, notices)

	if c.requestedFilter.Load() != nil {
		t.Error("the requested filter survived the reset")
	}
	if c.listenRequest.Load() != nil {
		t.Error("the listen request id survived the reset")
	}
}
