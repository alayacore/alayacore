package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/tools"
)

// newHangingManager returns a manager whose one server answers the handshake
// and then goes quiet on every request after it — a server that stops
// answering, which is the case a tool timeout exists for.
func newHangingManager(t *testing.T) *Manager {
	t.Helper()
	m := NewManager([]ServerConfig{{
		Name:         "hangy",
		ProtoVersion: protocolVersion20250326,
		Command:      os.Args[0],
		Args:         []string{"-test.run=^TestMCPToolsHonorTheToolTimeout$"},
		Env: map[string]string{
			"MCP_TEST_SERVER":                 "1",
			"MCP_TEST_SERVER_HANG_ON_REQUEST": "1",
		},
	}})
	t.Cleanup(m.CloseAll)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, c := range m.Clients() {
		if err := c.Connect(ctx); err != nil {
			t.Fatalf("connect: %v", err)
		}
	}
	return m
}

// TestMCPToolsHonorTheToolTimeout covers every way alayacore turns an MCP
// server into something a model can call: the server's own tools, and the four
// catalog tools this client injects on top of it.
//
// The catalog ones are the point. They reached the model through a different
// wiring than tools/call, and for a while no deadline reached them at all — a
// server that stopped answering a read-resource was waited on for as long as
// the session lives, however --tool-timeout was set.
func TestMCPToolsHonorTheToolTimeout(t *testing.T) {
	m := newHangingManager(t)

	orig := tools.ToolTimeout
	defer func() { tools.ToolTimeout = orig }()
	tools.ToolTimeout = 300 * time.Millisecond

	calls := []struct {
		name string
		run  func(context.Context) error
	}{
		{
			name: "the server's own tool",
			run: func(ctx context.Context) error {
				_, err := executeMCPTool(ctx, m, "hangy", "anything", json.RawMessage(`{}`))
				return err
			},
		},
		{
			name: "the injected read-resource",
			run: func(ctx context.Context) error {
				_, err := executeReadResource(ctx, m, "hangy", "file://x")
				return err
			},
		},
		{
			name: "the injected get-prompt",
			run: func(ctx context.Context) error {
				_, err := executeGetPrompt(ctx, m, "hangy", "greet", nil)
				return err
			},
		},
		{
			name: "the injected list-resources",
			run: func(ctx context.Context) error {
				_, err := executeListResources(ctx, m, "hangy")
				return err
			},
		},
		{
			name: "the injected list-prompts",
			run: func(ctx context.Context) error {
				_, err := executeListPrompts(ctx, m, "hangy")
				return err
			},
		},
	}

	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			done := make(chan error, 1)
			go func() { done <- tc.run(context.Background()) }()

			select {
			case err := <-done:
				if elapsed := time.Since(start); elapsed > 3*time.Second {
					t.Errorf("call took %v; the limit was 300ms", elapsed.Round(10*time.Millisecond))
				}
				if err == nil {
					t.Fatal("call returned no error although the limit ended it")
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("error = %v, want it to still be a deadline", err)
				}
				if !strings.Contains(err.Error(), "(limit 300ms)") {
					t.Errorf("error %q does not name the limit that fired", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the limit did not end the call")
			}
		})
	}
}

// TestMCPToolsWaitWithoutALimit is the other half: with no limit configured
// nothing is cut, which is the deliberate default.
func TestMCPToolsWaitWithoutALimit(t *testing.T) {
	m := newHangingManager(t)

	// The call runs on a context this test owns, so the test — not the
	// configured limit, which is the thing under test — is what ends it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	orig := tools.ToolTimeout
	defer func() { tools.ToolTimeout = orig }()
	tools.ToolTimeout = 0

	done := make(chan error, 1)
	go func() {
		_, err := executeMCPTool(ctx, m, "hangy", "anything", json.RawMessage(`{}`))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("call ended with %v although no limit is configured", err)
	case <-time.After(500 * time.Millisecond):
		// Still waiting: the default imposes nothing.
	}

	// The call is in flight, and it read the limit above as it started; the
	// restore deferred here writes the same var. Joining before returning is
	// what puts an edge between the read and that write: without it the two
	// are unsynchronized and -race reports a data race on ToolTimeout — which
	// is exactly what it reported while this test simply walked away from a
	// call it had left hanging.
	//
	// Cancellation is the only end available here. No limit is configured, so
	// there is no deadline, and the server has stopped answering; waiting for
	// the cleanup to close the client would end the call too, but on a budget
	// this test does not control.
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled context did not end the call")
	}
}
