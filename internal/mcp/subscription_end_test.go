package mcp

// How a subscription ends on stdio.
//
// HTTP closes the response stream; stdio has no per-request stream to close, so
// the server cancels the subscriptions/listen request by id instead. That is the
// only signal the transport carries, and it arrives as an ordinary notification —
// which is why the handler had to start reading bodies before this could be
// noticed at all.

import (
	"encoding/json"
	"strings"
	"testing"
)

// cancelledParams builds the body a server sends to end a subscription.
func cancelledParams(t *testing.T, requestID string, reason string) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(map[string]any{"requestId": requestID, "reason": reason})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// subscriptionClient is a client that has subscribed, as far as the bookkeeping
// the handler reads is concerned.
func subscriptionClient(t *testing.T, listenID string) (*Client, <-chan Notice) {
	t.Helper()
	c := NewClient(ServerConfig{Name: "srv"})
	c.setListenRequest(requestID(listenID))
	return c, collectNotices(c)
}

// TestSubscriptionCancelledOnStdioIsReported: the server ending the subscription
// is the stdio form of the stream ending, and it has the same consequence — no
// more reports, ever.
func TestSubscriptionCancelledOnStdioIsReported(t *testing.T) {
	c, notices := subscriptionClient(t, "listen-7")

	c.handleNotification(methodNotificationsCanceled, cancelledParams(t, "listen-7", "shutting down"))

	n := waitNotice(t, notices)
	if !strings.Contains(n.Text, "change notifications stopped") {
		t.Errorf("notice = %+v, want the lost alarm", n)
	}
	if !strings.Contains(n.Text, "shutting down") {
		t.Errorf("notice = %+v, want the server's reason in it", n)
	}
	if n.Stale {
		t.Error("notice marked the server stale, want it left in service")
	}
	expectNoNotice(t, notices)
}

// TestCancellationOfSomethingElseIsIgnored: this client sends cancellations too,
// and a server may name a request that is not the subscription. Acting on one
// would report a lost alarm that did not happen.
func TestCancellationOfSomethingElseIsIgnored(t *testing.T) {
	for _, id := range []string{"1", "listen-6", ""} {
		t.Run(id, func(t *testing.T) {
			c, notices := subscriptionClient(t, "listen-7")
			c.handleNotification(methodNotificationsCanceled, cancelledParams(t, id, ""))
			expectNoNotice(t, notices)
		})
	}
}

// TestCancellationWithoutASubscriptionIsIgnored: a client that never subscribed
// has no listen id, and nothing to end.
func TestCancellationWithoutASubscriptionIsIgnored(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv"})
	notices := collectNotices(c)

	c.handleNotification(methodNotificationsCanceled, cancelledParams(t, "listen-7", ""))
	expectNoNotice(t, notices)
}

// TestSubscriptionEndIsReportedOnce: the same end can be discovered twice — a
// cancellation and a stream closing — and the user needs it once.
func TestSubscriptionEndIsReportedOnce(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv"})
	c.setListenRequest(requestID("listen-7"))
	notices := collectNotices(c)

	c.reportSubscriptionEnded("")
	c.handleNotification(methodNotificationsCanceled, cancelledParams(t, "listen-7", ""))

	_ = waitNotice(t, notices)
	expectNoNotice(t, notices)
}

// TestUnreadableCancellationIsIgnored: the body is the peer's JSON.
func TestUnreadableCancellationIsIgnored(t *testing.T) {
	c, notices := subscriptionClient(t, "listen-7")

	for _, body := range []string{`{`, `"not an object"`, `{"requestId":{}}`} {
		c.handleNotification(methodNotificationsCanceled, json.RawMessage(body))
	}

	expectNoNotice(t, notices)
}
