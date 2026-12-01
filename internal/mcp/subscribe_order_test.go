package mcp

// When the client subscribes, and why the order is not negotiable.
//
// Asking a server to report changes before the session has read the lists opens
// a window with a sharp edge: a notification that arrives in it marks the client
// stale, and the fetch that follows is then refused by the client's own stale
// check — so a server that announced a change at exactly the wrong moment is
// dropped for the life of the session. Subscribing after the read closes the
// window, and is also the only order in which "tell me if this changes" has a
// this to protect.

import (
	"context"
	"testing"
	"time"
)

// TestStartPushIsNotPartOfConnecting pins the order: connecting a client does
// not subscribe on its own, so nothing can be announced before the lists exist.
func TestStartPushIsNotPartOfConnecting(t *testing.T) {
	srv := newListenServer(t)

	c := NewClient(ServerConfig{
		Name:         "srv",
		URL:          srv.URL,
		ProtoVersion: protocolVersion20260728,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if n := srv.listens(); n != 0 {
		t.Errorf("Connect sent %d subscriptions/listen requests, want none", n)
	}
	if c.State() != StateReady {
		t.Errorf("state = %v, want ready", c.State())
	}
}

// TestStartPushAfterConnectIsTheOneThatSubscribes: the explicit call is what
// asks, once.
func TestStartPushAfterConnectIsTheOneThatSubscribes(t *testing.T) {
	srv := newListenServer(t)

	c := NewClient(ServerConfig{
		Name:         "srv",
		URL:          srv.URL,
		ProtoVersion: protocolVersion20260728,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer c.Close()

	if err := c.StartPush(ctx); err != nil {
		t.Fatalf("StartPush: %v", err)
	}
	if n := srv.listens(); n != 1 {
		t.Errorf("sent %d subscriptions/listen requests, want 1", n)
	}
}

// TestStartPushWithoutAnAdapterIsQuiet: a client that never chose a revision
// has nothing to ask, and must not panic.
func TestStartPushWithoutAnAdapterIsQuiet(t *testing.T) {
	c := NewClient(ServerConfig{Name: "srv"})
	if err := c.StartPush(context.Background()); err != nil {
		t.Errorf("StartPush without an adapter = %v, want nil", err)
	}
}
