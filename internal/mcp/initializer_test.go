package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// TestInitDoneNotDroppedWhenChannelFull is a regression test for the
// lossy sendEvent path: when the events channel was full, the terminal
// InitDone event could be dropped, making the session treat a successful
// init as aborted (MCP tools never loaded, misleading "canceled" error).
// deliverEvent must block until the session receives the event instead.
func TestInitDoneNotDroppedWhenChannelFull(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	in := NewInitializer(nil) // no servers: InitDone is the only event run() sends

	// Fill the events channel past capacity so the lossy send path would
	// drop the terminal event.
	for i := 0; i < cap(in.events); i++ {
		in.events <- InitEvent{Type: InitConnecting, Server: "filler"}
	}

	in.Start(ctx)

	// Wait for run() to reach the send while the channel is still full:
	// with the lossy path it completes immediately (Done closes, InitDone
	// dropped); with deliverEvent it blocks on the full channel until we
	// drain below.
	select {
	case <-in.Done():
	case <-time.After(200 * time.Millisecond):
	}

	// Drain everything; the terminal InitDone must still arrive.
	gotDone := false
	for !gotDone {
		select {
		case evt, ok := <-in.events:
			if !ok {
				t.Fatal("events channel closed before InitDone was received")
			}
			if evt.Type == InitDone {
				gotDone = true
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out draining events")
		}
	}
}

// TestDeliverEventUnblocksOnCancel verifies that a blocked deliverEvent
// does not hang run() forever: once the init context is canceled (which
// the session does on shutdown), the blocked send is aborted and run()
// exits cleanly.
func TestDeliverEventUnblocksOnCancel(t *testing.T) {
	in := NewInitializer(nil)

	// Fill the channel so deliverEvent blocks on the send.
	for i := 0; i < cap(in.events); i++ {
		in.events <- InitEvent{Type: InitConnecting, Server: "filler"}
	}

	ctx, cancel := context.WithCancel(context.Background())
	in.Start(ctx)

	// Give run() a chance to reach the blocked deliverEvent, then cancel.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-in.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("run() did not exit after cancel — deliverEvent blocked forever")
	}
}

// A per-server failure frame is not about the server when the initialization is
// being torn down: the error is the cancellation, which InitCanceled reports,
// and "failed: context canceled" names the user's own action as a connection
// error. The same guard covers the three discovery failures.
func TestFailServerIsSilentDuringCancellation(t *testing.T) {
	newInitializer := func() *Initializer {
		return &Initializer{events: make(chan InitEvent, 4)}
	}
	client := &Client{config: ServerConfig{Name: "github"}}

	live := newInitializer()
	live.failServer(context.Background(), client, errors.New("connection refused"))
	select {
	case evt := <-live.events:
		if evt.Type != InitFailed || evt.Server != "github" || evt.Error == "" {
			t.Errorf("event = %+v, want a failed event naming the server", evt)
		}
	default:
		t.Fatal("a live failure should be reported")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	dead := newInitializer()
	dead.failServer(canceled, client, context.Canceled)
	select {
	case evt := <-dead.events:
		t.Errorf("a canceled initialization reported %+v; InitCanceled already says so", evt)
	default:
	}
}

// A server that connects but whose tools/list fails is a failed server: it is
// reported as failed once, never followed by connected, and the resource and
// prompt tools its capabilities advertised are not registered. "Connected"
// means ready — the tool list is what the frozen view is built from — and a
// failed discovery has not read it.
func TestInitializer_ListToolsFailureIsNotConnected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case methodDiscover:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": jsonrpcVersion,
				"id":      req.ID,
				"result": map[string]any{
					"resultType":        "complete",
					"supportedVersions": []string{protocolVersion20260728},
					"capabilities": map[string]any{
						"tools":     map[string]any{},
						"resources": map[string]any{},
						"prompts":   map[string]any{},
					},
				},
			})
		case methodListTools:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": jsonrpcVersion,
				"id":      req.ID,
				"error":   map[string]any{"code": -32603, "message": "tools/list exploded"},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": jsonrpcVersion,
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "Method not found"},
			})
		}
	}))
	t.Cleanup(srv.Close)

	in := NewInitializer([]ServerConfig{{
		Name:         "srv",
		URL:          srv.URL,
		ProtoVersion: protocolVersion20260728,
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	in.Start(ctx)

	var failed, connected, done bool
	for evt := range in.Events() {
		switch evt.Type {
		case InitFailed:
			failed = true
		case InitConnected:
			connected = true
		case InitDone:
			done = true
			if len(evt.Tools) != 0 {
				t.Errorf("a server whose tools/list failed contributed %d tools: %v", len(evt.Tools), evt.Tools)
			}
		}
	}
	if !failed {
		t.Error("the tools/list failure was not reported as failed")
	}
	if connected {
		t.Error("a server whose tools/list failed was reported connected")
	}
	if !done {
		t.Error("initialization did not finish with done")
	}
}

// Cancel is documented as safe from any goroutine and Start records the cancel
// function inside its Once; the two touched the field without a shared lock.
// Cancel before Start is a no-op (not a nil dereference), and a Start and a
// Cancel racing under -race must not race.
func TestCancelIsSafeBeforeAndDuringStart(t *testing.T) {
	in := NewInitializer(nil)
	in.Cancel() // before Start: a no-op

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); in.Start(ctx) }()
	go func() { defer wg.Done(); in.Cancel() }()
	wg.Wait()

	select {
	case <-in.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("initialization did not settle after a concurrent Start/Cancel")
	}
}
