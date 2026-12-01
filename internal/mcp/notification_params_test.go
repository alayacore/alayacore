package mcp

// What a notification's body is for.
//
// The handler used to receive only the method name, which made every
// notification whose meaning is in its body unreachable: the subscription
// acknowledgement says which change notifications the server will actually
// send, and a session that cannot read it goes on waiting for a report that
// will never come.

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// TestNotificationsCarryTheirParams: the dispatcher hands the body through,
// which is what the acknowledgement needs.
func TestNotificationsCarryTheirParams(t *testing.T) {
	var mu sync.Mutex
	var got string

	err := parseAndDispatchJSONRPC(
		t.Context(),
		[]byte(`{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"uri":"file:///a"}}`),
		nil, &sync.Mutex{}, nil, nil,
		func(method string, params json.RawMessage) {
			mu.Lock()
			defer mu.Unlock()
			got = method + " " + string(params)
		},
	)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(got, methodNotificationsSubscriptionsAcknowledged) {
		t.Errorf("handler saw %q, want the method", got)
	}
	if !strings.Contains(got, `"file:///a"`) {
		t.Errorf("handler saw %q, want the params", got)
	}
}

// TestAckGrantingEverythingIsQuiet: no news is the good case, and a message per
// server start would be noise.
func TestAckGrantingEverythingIsQuiet(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv"})
	notices := collectNotices(c)

	c.setRequestedFilter(SubscriptionFilter{ToolsListChanged: true, PromptsListChanged: true})
	c.handleNotification(methodNotificationsSubscriptionsAcknowledged,
		json.RawMessage(`{"notifications":{"toolsListChanged":true,"promptsListChanged":true}}`))

	expectNoNotice(t, notices)
}

// TestAckGrantingLessThanAskedIsReported: a type the server declined is a
// notification that will never arrive, and the session has no other way to know.
func TestAckGrantingLessThanAskedIsReported(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv"})
	notices := collectNotices(c)

	c.setRequestedFilter(SubscriptionFilter{ToolsListChanged: true, PromptsListChanged: true})
	c.handleNotification(methodNotificationsSubscriptionsAcknowledged,
		json.RawMessage(`{"notifications":{"toolsListChanged":true}}`))

	n := waitNotice(t, notices)
	if !strings.Contains(n.Text, "prompts") {
		t.Errorf("notice = %+v, want it to name the declined type", n)
	}
	if strings.Contains(n.Text, "tools") {
		t.Errorf("notice = %+v, want only the declined type named", n)
	}
	// The server works; what was lost is a report, not the view.
	if n.Stale {
		t.Error("notice marked the server stale, want it left in service")
	}
	expectNoNotice(t, notices)
}

// TestAckWithoutARequestIsIgnored: an acknowledgement for something this client
// never asked for has nothing to compare against, and must not panic.
func TestAckWithoutARequestIsIgnored(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv"})
	notices := collectNotices(c)

	c.handleNotification(methodNotificationsSubscriptionsAcknowledged,
		json.RawMessage(`{"notifications":{"toolsListChanged":true}}`))

	expectNoNotice(t, notices)
}

// TestUnreadableAckIsNotFatal: the body is the peer's JSON. A shape the schema
// does not describe is a line in the log, not a panic and not a message to the
// user.
func TestUnreadableAckIsNotFatal(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv"})
	notices := collectNotices(c)
	c.setRequestedFilter(SubscriptionFilter{ToolsListChanged: true})

	for _, body := range []string{`"not an object"`, `{"notifications":"nope"}`, `null`, `{`} {
		c.handleNotification(methodNotificationsSubscriptionsAcknowledged, json.RawMessage(body))
	}

	expectNoNotice(t, notices)
}
