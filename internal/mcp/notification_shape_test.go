package mcp

// What a notification carries.
//
// A notification is built by the same assembly as a request, with no id. That is
// not a shortcut for tidiness: _meta is the adapter's contract, and a second
// copy of the code that applies it is a place where a future revision's change
// lands on requests and silently misses notifications.

import (
	"context"
	"encoding/json"
	"testing"
)

// sentNotification is the one request the client put on the wire.
func sentNotification(t *testing.T, tp *mockTransport) jsonrpcRequest {
	t.Helper()
	if len(tp.requests) != 1 {
		t.Fatalf("sent %d messages, want 1", len(tp.requests))
	}
	return tp.requests[0]
}

// TestNotificationCarriesTheAdaptersMeta: on a revision that injects _meta, a
// notification carries it too — and no id, which is what makes it one.
func TestNotificationCarriesTheAdaptersMeta(t *testing.T) {
	tp := newMockTransport(nil)
	c := NewClient(ServerConfig{Name: "srv", ProtoVersion: protocolVersion20260728})
	c.adapter = NewAdapterV20260728()
	c.storeTransport(tp)

	if err := c.sendNotification(context.Background(), methodNotificationsCanceled, nil); err != nil {
		t.Fatalf("sendNotification: %v", err)
	}

	req := sentNotification(t, tp)
	if req.ID != "" {
		t.Errorf("id = %q, want none — a notification has no id", req.ID)
	}
	if req.Method != methodNotificationsCanceled {
		t.Errorf("method = %q, want %q", req.Method, methodNotificationsCanceled)
	}

	var params struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		t.Fatalf("parse params %s: %v", req.Params, err)
	}
	if _, ok := params.Meta["io.modelcontextprotocol/protocolVersion"]; !ok {
		t.Errorf("params = %s, want the adapter's _meta", req.Params)
	}
}

// TestNotificationOnARevisionWithoutMeta: the assembly asks the adapter, so a
// revision that returns no _meta produces a notification without one.
func TestNotificationOnARevisionWithoutMeta(t *testing.T) {
	tp := newMockTransport(nil)
	c := NewClient(ServerConfig{Name: "srv", ProtoVersion: protocolVersion20251125})
	c.adapter = NewAdapterV20251125()
	c.storeTransport(tp)

	if err := c.sendNotification(context.Background(), methodNotificationsCanceled, nil); err != nil {
		t.Fatalf("sendNotification: %v", err)
	}

	req := sentNotification(t, tp)
	if req.ID != "" {
		t.Errorf("id = %q, want none", req.ID)
	}
	if len(req.Params) != 0 {
		t.Errorf("params = %s, want none — this revision injects no _meta", req.Params)
	}
}

// TestNotificationWithoutATransport: nothing to send on is an error, not a
// panic, and it is reported before anything is assembled.
func TestNotificationWithoutATransport(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv", ProtoVersion: protocolVersion20260728})
	c.adapter = NewAdapterV20260728()

	if err := c.sendNotification(context.Background(), methodNotificationsCanceled, nil); err == nil {
		t.Fatal("sendNotification without a transport returned no error")
	}
}
