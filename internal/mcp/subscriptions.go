package mcp

import (
	"context"
	"fmt"
)

// subscriptions/listen (2026-07-28).
//
// The revision replaced the HTTP GET endpoint and resources/subscribe with one
// long-lived request whose response stream carries the change notifications the
// client opts in to. It also made opting in a condition: a server MUST NOT send
// a notification type the client did not ask for. Without a subscription, a
// 2026-07-28 server can never tell us its tool list changed, so a session would
// hold the view it froze at startup and never learn it went stale.
//
// This client subscribes only to learn that something changed — it does not
// re-read the lists. MCP content is frozen into the system prompt and the tool
// list at startup, and rewriting that prefix mid-session would invalidate the
// provider's cache for the whole conversation. A change therefore means "this
// server is out of service until a restart", which Client.MarkStale reports.

// methodSubscriptionsListen is the RPC that opens a notification stream.
const methodSubscriptionsListen = "subscriptions/listen"

// SubscriptionFilter is what the client opts in to on a subscriptions/listen
// stream. Omitted fields are types the client did not ask for, which the server
// must not send.
type SubscriptionFilter struct {
	ToolsListChanged     bool `json:"toolsListChanged,omitempty"`
	PromptsListChanged   bool `json:"promptsListChanged,omitempty"`
	ResourcesListChanged bool `json:"resourcesListChanged,omitempty"`
}

// any reports whether anything was asked for. An empty filter would open a
// stream that can never deliver anything.
func (f SubscriptionFilter) any() bool {
	return f.ToolsListChanged || f.PromptsListChanged || f.ResourcesListChanged
}

// subscriptionListenParams is the body of a subscriptions/listen request.
type subscriptionListenParams struct {
	Notifications SubscriptionFilter `json:"notifications"`
}

// listenTransport is implemented by transports that can carry a server-pushed
// stream. Listen returns once the stream is open (or fails to open); whatever
// arrives on it is dispatched like any other server message.
type listenTransport interface {
	Listen(ctx context.Context, req jsonrpcRequest) error
}

// listenFilter builds what to subscribe to from what the server advertised. A
// server that does not declare listChanged for a list is never going to send
// that notification, so subscribing would only ask for something it must
// refuse.
func (c *Client) listenFilter() SubscriptionFilter {
	return SubscriptionFilter{
		ToolsListChanged:     c.capabilities.Tools != nil && c.capabilities.Tools.ListChanged,
		PromptsListChanged:   c.capabilities.Prompts != nil && c.capabilities.Prompts.ListChanged,
		ResourcesListChanged: c.capabilities.Resources != nil && c.capabilities.Resources.ListChanged,
	}
}

// startSubscriptions opens the change-notification stream for the revisions
// that require asking. It is called once, after the handshake, and never
// retried: a stream that cannot be opened means changes go unreported, which is
// a diagnostic rather than a reason to fail the connection — the server works,
// the session just will not hear that it changed.
func (c *Client) startSubscriptions(ctx context.Context) {
	if c.adapter == nil || c.adapter.ProtocolVersion() != protocolVersion20260728 {
		return
	}

	filter := c.listenFilter()
	if !filter.any() {
		return
	}

	lt, ok := c.loadTransport().(listenTransport)
	if !ok {
		c.debugf("MCP: %q: transport cannot carry subscriptions/listen", c.Name())
		return
	}

	req, err := c.buildRequest(requestID(fmt.Sprintf("listen-%d", c.reqID.Add(1))),
		methodSubscriptionsListen, subscriptionListenParams{Notifications: filter})
	if err != nil {
		c.debugf("MCP: %q: subscriptions/listen request: %v", c.Name(), err)
		return
	}

	if err := lt.Listen(ctx, req); err != nil {
		c.debugf("MCP: %q: subscriptions/listen failed, changes will not be reported: %v", c.Name(), err)
	}
}
