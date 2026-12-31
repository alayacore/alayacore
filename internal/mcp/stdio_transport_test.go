package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/lines"
)

// ============================================================================
// Test Helper Process
// ============================================================================
//
// StdioTransport tests use the Go test helper process pattern:
// The test binary itself runs as the MCP server subprocess when
// MCP_TEST_SERVER=1 is set. This avoids needing to compile a
// separate binary and gives us full control over server behavior.
//
// The test server reads NDJSON from stdin and writes responses to
// stdout. It supports commands via environment variables:
//
//	MCP_TEST_SERVER_DELAY_MS  — delay before responding (ms)
//	MCP_TEST_SERVER_ECHO_RAW  — if set, echoes raw input back (no JSON-RPC parsing)
//	MCP_TEST_SERVER_WAIT_EOF  — if set, waits for stdin EOF before exiting
//
// The server responds to each request with a result containing the
// original method and params echoed back. Error responses are triggered
// when the method starts with "error/".

// TestMain handles the test helper subprocess pattern:
//   - If MCP_TEST_SERVER=1, run as the MCP server subprocess and exit.
//   - Otherwise, run tests normally.
func TestMain(m *testing.M) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		runMCPServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runMCPServer implements a minimal MCP stdio server for testing.
// It reads NDJSON lines from stdin and writes responses to stdout.
//
// Supported method prefixes for special behaviors:
//
//	error/<name>   — respond with a JSON-RPC error
//	error/custom   — respond with error code -32000
//	s2c/<name>     — send a server-to-client ping before responding
//	batch/<name>   — respond with a JSON-RPC batch array (two responses)
//	malformed/<n>  — respond with invalid JSON bytes
func runMCPServer() {
	// A server that never reads its stdin: the pipe fills, so a frame larger than
	// its buffer blocks in the writer, where nothing would ever bound it. Used to
	// pin that a canceled write ends instead of waiting there.
	if ms := os.Getenv("MCP_TEST_SERVER_NO_READ_MS"); ms != "" {
		if d, err := time.ParseDuration(ms + "ms"); err == nil {
			time.Sleep(d)
		}
		return
	}

	scanner := bufio.NewScanner(os.Stdin)
	// Use a larger buffer for potentially large messages.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	delayStr := os.Getenv("MCP_TEST_SERVER_DELAY_MS")
	echoRaw := os.Getenv("MCP_TEST_SERVER_ECHO_RAW") != ""
	waitEOF := os.Getenv("MCP_TEST_SERVER_WAIT_EOF") != ""

	// Die-with-diagnostic mode: print to stderr and exit nonzero without ever
	// speaking the protocol. Models a real-world MCP server that fails at
	// startup ("Cannot find module …"), which is what the transport's stderr
	// tail exists to surface.
	if diag := os.Getenv("MCP_TEST_SERVER_DIE_WITH"); diag != "" {
		fmt.Fprintln(os.Stderr, diag)
		os.Exit(1)
	}

	for scanner.Scan() {
		data := scanner.Bytes()

		// Echo raw mode — just send back exactly what was received
		// as a JSON-RPC response.
		if echoRaw {
			os.Stdout.Write(data)
			os.Stdout.Write([]byte("\n"))
			continue
		}

		var msg struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      requestID       `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			// Malformed input — skip.
			continue
		}

		// Delay if requested.
		if delayStr != "" {
			// strconv.Atoi, not fmt.Sscanf: Sscanf("%d") stops at the first
			// non-digit and reports success, so "5s" yields 5 with a nil error —
			// meaning "delay 5 seconds" would have silently become "delay 5
			// milliseconds" under a check that looked like it was validating the
			// value. Atoi rejects the whole string or accepts none of it.
			//
			// The helper has no *testing.T to fail, so a bad value has to be
			// reported some other way. Exiting beats what it replaces:
			// leaving ms at zero tasks "respond after N ms" into "respond at
			// once", and the delay-dependent test then fails as a *missing
			// context cancellation* — a shape that reads as flaky and gets
			// re-run. Measured, not assumed: the failure text for that test is
			// the same either way, because its assertion is about behavior and
			// never sees a transport error. The message does reach a developer on
			// the paths the transport already wires — a child that dies during
			// connect gets its stderr appended by withStderrDetail (pinned by
			// TestConnectErrorNamesTheServerDiagnostics), and --debug-log captures
			// it regardless.
			ms, err := strconv.Atoi(delayStr)
			if err != nil {
				fmt.Fprintf(os.Stderr, "test server: cannot parse MCP_TEST_SERVER_DELAY_MS=%q: %v\n", delayStr, err)
				os.Exit(1)
			}
			time.Sleep(time.Duration(ms) * time.Millisecond)
		}

		// Notifications (empty ID) get no response.
		if msg.ID == "" {
			continue
		}

		// Hang mode: never answer a request. A server that stops replying is the
		// case a tool timeout exists for, and the only way to reach it is a
		// server that accepts the request and goes quiet. The handshake is
		// answered so the client can reach StateReady and a call can be attempted.
		if os.Getenv("MCP_TEST_SERVER_HANG_ON_REQUEST") != "" && msg.Method != methodInitialize {
			select {}
		}

		// ------------------------------------------------------------------
		// Special behavior based on method prefix
		// ------------------------------------------------------------------

		// Initialize: answer the handshake with the requested protocol version
		// so a full Client can connect to the test server and its transport can
		// be exercised end to end.
		if msg.Method == methodInitialize {
			var req struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(msg.Params, &req)
			result, _ := json.Marshal(map[string]any{
				"protocolVersion": req.ProtocolVersion,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]any{"name": "test-server", "version": "0"},
			})
			resp := jsonrpcResponse{JSONRPC: "2.0", ID: msg.ID, Result: result}
			data, _ := json.Marshal(resp)
			os.Stdout.Write(data)
			os.Stdout.Write([]byte("\n"))
			continue
		}

		// Error mode: method starting with "error/" triggers an error response.
		if strings.HasPrefix(msg.Method, "error/") {
			code := -32601
			msgText := "Method not found: " + msg.Method
			if strings.Contains(msg.Method, "custom") {
				code = -32000
				msgText = "Custom error"
			}
			resp := jsonrpcResponse{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Error: &jsonrpcError{
					Code:    code,
					Message: msgText,
				},
			}
			data, _ := json.Marshal(resp)
			os.Stdout.Write(data)
			os.Stdout.Write([]byte("\n"))
			continue
		}

		// Malformed mode: respond with non-JSON garbage.
		if strings.HasPrefix(msg.Method, "malformed/") {
			os.Stdout.Write([]byte("this is not json\n"))
			continue
		}

		// Ping from client → respond with empty result.
		if msg.Method == "ping" {
			resp := jsonrpcResponse{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Result:  json.RawMessage(`{}`),
			}
			data, _ := json.Marshal(resp)
			os.Stdout.Write(data)
			os.Stdout.Write([]byte("\n"))
			continue
		}

		// Server-to-client request simulation.
		// If method starts with "s2c/", the server sends a request to the
		// client before responding to the original request.
		if strings.HasPrefix(msg.Method, "s2c/") {
			serverReq := jsonrpcRequest{
				JSONRPC: "2.0",
				ID:      requestID("srv-ping"),
				Method:  "ping",
			}
			srvData, _ := json.Marshal(serverReq)
			os.Stdout.Write(srvData)
			os.Stdout.Write([]byte("\n"))
			// The server should read the client's response but we ignore it.
			// We need to consume the response from stdin to keep things in sync.
			if scanner.Scan() {
				// Client response consumed.
				_ = scanner.Bytes()
			}
		}

		// Big-response mode: "big/<n>" returns a single-line result
		// carrying n bytes of payload, modeling an MCP tool result (for
		// example a file's contents) that exceeds a reader's line buffer.
		if strings.HasPrefix(msg.Method, "big/") {
			n, err := strconv.Atoi(strings.TrimPrefix(msg.Method, "big/"))
			if err != nil || n <= 0 {
				n = 256 * 1024
			}
			resp := jsonrpcResponse{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Result:  mustMarshal(map[string]any{"data": strings.Repeat("x", n)}),
			}
			data, _ := json.Marshal(resp)
			os.Stdout.Write(data)
			os.Stdout.Write([]byte("\n"))
			continue
		}

		// Normal response — echo method and params back in result.
		result := map[string]any{
			"echo_method": msg.Method,
		}
		if msg.Params != nil {
			result["echo_params"] = msg.Params
		}
		resp := jsonrpcResponse{
			JSONRPC: "2.0",
			ID:      msg.ID,
			Result:  mustMarshal(result),
		}
		data, _ = json.Marshal(resp)
		os.Stdout.Write(data)
		os.Stdout.Write([]byte("\n"))
	}

	// If waitEOF is set, hang until stdin is actually closed.
	if waitEOF {
		// Read from stdin until EOF (after close).
		buf := make([]byte, 1)
		for {
			_, err := os.Stdin.Read(buf)
			if err != nil {
				break
			}
		}
	}

	// Slow-exit mode: linger this long before exiting so that transport
	// shutdown duration is observable. Reached only after stdin closes (the
	// read loop above) or the scan loop breaks, so it never delays the server
	// from serving requests.
	if s := os.Getenv("MCP_TEST_SERVER_EXIT_DELAY_MS"); s != "" {
		ms, err := strconv.Atoi(s)
		if err != nil {
			// Same reasoning as the request delay, with one difference worth
			// stating: no test currently notices this value at all. Feeding it
			// garbage leaves TestManagerCloseAllIsConcurrent passing both before
			// and after this check, because the delay only has to be long enough
			// for CloseAll to return first. So this line guards the value against
			// a future assertion, not a present one.
			fmt.Fprintf(os.Stderr, "test server: cannot parse MCP_TEST_SERVER_EXIT_DELAY_MS=%q: %v\n", s, err)
			os.Exit(1)
		}
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
}

// ============================================================================
// Test Helpers
// ============================================================================

// newStdioTestTransport creates a StdioTransport backed by the test binary
// itself as the subprocess. Additional environment variables can be passed
// to configure the test server behavior.
func newStdioTestTransport(t *testing.T, extraEnv map[string]string, debug io.Writer) *StdioTransport {
	t.Helper()

	env := map[string]string{
		"MCP_TEST_SERVER": "1",
	}
	for k, v := range extraEnv {
		env[k] = v
	}

	transport, err := NewStdioTransport(
		os.Args[0],
		[]string{"-test.run=^TestStdioTransport$"},
		env,
		debug,
	)
	if err != nil {
		t.Fatalf("NewStdioTransport() error = %v", err)
	}

	// A failing stdio test usually failed in the child, and the child's stderr
	// goes to a bounded tail rather than the terminal (NewStdioTransport keeps it
	// so a dead server can be diagnosed at all). Only transport-level errors get
	// that tail attached, via withStderrDetail; a behavioral assertion that fails
	// produces no such error, and the reason stays unseen. Measured both ways:
	// without this hook, a bad MCP_TEST_SERVER_DELAY_MS fails the test as
	// "expected context cancellation error, got nil" — which reads as a flaky
	// timeout; with it, the run also prints "cannot parse ... invalid syntax".
	//
	// Registered above the Close cleanup, so LIFO ordering runs it last: Close()
	// waits for the child's stderr copy to finish, which guarantees the tail holds
	// everything it said, including output produced while dying.
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		if tail := transport.StderrTail(); tail != "" {
			t.Logf("test server stderr:\n%s", tail)
		}
	})

	// Register cleanup to ensure the subprocess is terminated.
	t.Cleanup(func() {
		transport.Close()
	})

	return transport
}

// waitForReady waits for the transport to be ready (not done).
// StdioTransport is ready immediately after construction, but we need
// to give the subprocess a moment to start.
func waitForReady(t *testing.T, transport *StdioTransport) {
	t.Helper()

	// The stdio transport is ready immediately after NewStdioTransport
	// returns (the subprocess is already started). Just verify Done
	// isn't closed.
	select {
	case <-transport.Done():
		t.Fatal("transport done channel is already closed")
	default:
	}
}

// ============================================================================
// Stdio Transport Tests
// ============================================================================

func TestStdioTransport_SendReceive(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return // skip when running as test server
	}

	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	ctx := context.Background()
	resp, err := transport.SendReceive(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("1"),
		Method:  "test/method",
		Params:  json.RawMessage(`{"foo":"bar"}`),
	})
	if err != nil {
		t.Fatalf("SendReceive() error = %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(resp, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	if result["echo_method"] != "test/method" {
		t.Errorf("echo_method = %v, want %q", result["echo_method"], "test/method")
	}
}

func TestStdioTransport_SendReceive_Error(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	ctx := context.Background()
	_, err := transport.SendReceive(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("1"),
		Method:  "error/unknown_method",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("expected RPCError, got %T: %v", err, err)
	}
	if rpcErr.Code != -32601 {
		t.Errorf("error code = %d, want %d", rpcErr.Code, -32601)
	}
	if !strings.Contains(rpcErr.Message, "unknown_method") {
		t.Errorf("error message = %q, want containing 'unknown_method'", rpcErr.Message)
	}
}

func TestStdioTransport_Send_Notification(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	err := transport.Send(context.Background(), jsonrpcRequest{
		JSONRPC: "2.0",
		Method:  "notifications/test",
	})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}

	// No response expected for notifications — just verify no error.
	// The server ignores notifications (empty ID).
}

func TestStdioTransport_SendReceive_WithNotification(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	// Mix notifications and requests — notifications should not interfere.
	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	ctx := context.Background()

	err := transport.Send(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	})
	if err != nil {
		t.Fatalf("Send notification error = %v", err)
	}

	// Then send a request — should still get a response.
	resp, err := transport.SendReceive(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("1"),
		Method:  "test/after_notification",
	})
	if err != nil {
		t.Fatalf("SendReceive() after notification error = %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(resp, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result["echo_method"] != "test/after_notification" {
		t.Errorf("echo_method = %v, want %q", result["echo_method"], "test/after_notification")
	}
}

func TestStdioTransport_Close(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	if err := transport.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}

	// Double close should be safe.
	if err := transport.Close(); err != nil {
		t.Errorf("Close() second call error = %v", err)
	}

	// Done should be closed.
	select {
	case <-transport.Done():
		// OK
	default:
		t.Error("Done() should be closed after Close()")
	}

	// SendReceive after close should return error.
	_, err := transport.SendReceive(context.Background(), jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("1"),
		Method:  "ping",
	})
	if err == nil {
		t.Error("expected error after close, got nil")
	}
}

func TestStdioTransport_ContextCancellation(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	transport := newStdioTestTransport(t, map[string]string{
		"MCP_TEST_SERVER_DELAY_MS": "5000", // Server delays 5s
	}, nil)
	waitForReady(t, transport)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := transport.SendReceive(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("1"),
		Method:  "test/slow",
	})
	if err == nil {
		t.Fatal("expected context cancellation error, got nil")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Errorf("expected context error, got: %v", err)
	}
}

func TestStdioTransport_ServerPing(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	// The s2c/ prefix tells the test server to send a server-to-client
	// ping request before responding to the original request.
	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	ctx := context.Background()
	resp, err := transport.SendReceive(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("1"),
		Method:  "s2c/ping_test",
	})
	if err != nil {
		t.Fatalf("SendReceive() error = %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(resp, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result["echo_method"] != "s2c/ping_test" {
		t.Errorf("echo_method = %v, want %q", result["echo_method"], "s2c/ping_test")
	}
}

func TestStdioTransport_MultipleConcurrentRequests(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	const numRequests = 5
	var wg sync.WaitGroup
	errs := make([]error, numRequests)
	results := make([]string, numRequests)

	for i := range numRequests {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			resp, err := transport.SendReceive(context.Background(), jsonrpcRequest{
				JSONRPC: "2.0",
				ID:      requestID(fmt.Sprintf("c%d", idx)),
				Method:  fmt.Sprintf("concurrent/test/%d", idx),
			})
			if err != nil {
				errs[idx] = err
				return
			}

			var result map[string]any
			if err := json.Unmarshal(resp, &result); err != nil {
				errs[idx] = err
				return
			}
			results[idx] = fmt.Sprintf("method=%v", result["echo_method"])
		}(i)
	}

	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("request %d: %v", i, err)
		}
		if results[i] != fmt.Sprintf("method=concurrent/test/%d", i) {
			t.Errorf("request %d result = %q, want %q", i, results[i], fmt.Sprintf("method=concurrent/test/%d", i))
		}
	}
}

func TestStdioTransport_DebugLogging(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	// Debug mode should not crash, and it should have logged what it sent.
	log := &syncBuffer{}
	transport := newStdioTestTransport(t, nil, log)
	waitForReady(t, transport)

	ctx := context.Background()
	resp, err := transport.SendReceive(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("1"),
		Method:  "test/debug",
	})
	if err != nil {
		t.Fatalf("SendReceive() error = %v", err)
	}

	var result map[string]any
	if err := json.Unmarshal(resp, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result["echo_method"] != "test/debug" {
		t.Errorf("echo_method = %v, want %q", result["echo_method"], "test/debug")
	}

	// Also test notification with debug logging.
	err = transport.Send(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		Method:  "notifications/debug_test",
	})
	if err != nil {
		t.Fatalf("Send() with debug error = %v", err)
	}
}

func TestStdioTransport_DoneOnClose(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	transport.Close()

	select {
	case <-transport.Done():
		// OK
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Done() after Close()")
	}
}

func TestStdioTransport_DoneOnProcessExit(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	transport := newStdioTestTransport(t, map[string]string{
		"MCP_TEST_SERVER_WAIT_EOF": "1",
	}, nil)
	waitForReady(t, transport)

	// Close stdin to trigger server exit → then readLoop should exit
	// and done should be signaled.
	transport.stdin.Close()

	select {
	case <-transport.Done():
		// OK
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Done() after stdin close")
	}
}

func TestStdioTransport_SendReceive_InvalidJSON(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	// The test server responds with malformed (non-JSON) data when the
	// method starts with "malformed/". The readLoop should log a warning
	// and continue without crashing. The pending channel should eventually
	// be cleaned up when the transport is closed.
	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	// Register a pending request.
	ch := make(chan jsonrpcResponse, 1)
	transport.pendingMu.Lock()
	transport.pending["bad"] = ch
	transport.pendingMu.Unlock()

	// Use a context with timeout so the test doesn't hang.
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_, err := transport.SendReceive(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("bad"),
		Method:  "malformed/test",
	})
	if err == nil {
		t.Fatal("expected error from malformed response, got nil")
	}
	// Expected: context deadline exceeded because the response was
	// malformed and never dispatched to the channel.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Logf("SendReceive error (expected deadline): %v", err)
	}

	// The pending entry should have been cleaned up by SendReceive's
	// defer (on context cancellation path).
	transport.pendingMu.Lock()
	_, ok := transport.pending["bad"]
	transport.pendingMu.Unlock()
	if ok {
		t.Error("pending entry 'bad' was not cleaned up after context cancel")
	}
}

func TestStdioTransport_ProcessExitDuringSendReceive(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	// Use wait-eof mode so the server doesn't exit until stdin is closed.
	transport := newStdioTestTransport(t, map[string]string{
		"MCP_TEST_SERVER_WAIT_EOF": "1",
	}, nil)
	waitForReady(t, transport)

	// Register a pending request.
	ch := make(chan jsonrpcResponse, 1)
	transport.pendingMu.Lock()
	transport.pending["orphan"] = ch
	transport.pendingMu.Unlock()

	// Close the transport — this closes stdin, which makes the server
	// exit, which closes readLoop, which cleans up all pending channels.
	transport.Close()

	// The orphan channel should be closed (readLoop cleans up).
	select {
	case _, ok := <-ch:
		if ok {
			t.Error("expected channel to be closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for channel cleanup")
	}
}

func TestStdioTransport_EnvironmentVariables(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	// Verify that environment variables are passed to the subprocess.
	transport := newStdioTestTransport(t, map[string]string{
		"MCP_TEST_CUSTOM_VAR": "custom_value",
	}, nil)
	waitForReady(t, transport)

	// The test server inherits the environment. We can verify by checking
	// the transport's cmd.Env includes our custom variable.
	found := false
	for _, env := range transport.cmd.Env {
		if env == "MCP_TEST_CUSTOM_VAR=custom_value" {
			found = true
			break
		}
	}
	if !found {
		t.Error("custom environment variable not found in subprocess env")
	}

	// Also verify the MCP_TEST_SERVER=1 is present.
	found = false
	for _, env := range transport.cmd.Env {
		if env == "MCP_TEST_SERVER=1" {
			found = true
			break
		}
	}
	if !found {
		t.Error("MCP_TEST_SERVER=1 not found in subprocess env")
	}
}

func TestStdioTransport_SendReceive_WithCustomError(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return
	}

	transport := newStdioTestTransport(t, nil, nil)
	waitForReady(t, transport)

	// "error/custom" triggers a custom error code -32000 in the test server.
	_, err := transport.SendReceive(context.Background(), jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("1"),
		Method:  "error/custom_error",
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("expected RPCError, got %T: %v", err, err)
	}
	if rpcErr.Code != -32000 {
		t.Errorf("error code = %d, want %d", rpcErr.Code, -32000)
	}
	if rpcErr.Message != "Custom error" {
		t.Errorf("error message = %q, want %q", rpcErr.Message, "Custom error")
	}
}

// TestStdioTransport_ResponseLargerThanScanBuffer guards against the reader
// imposing a smaller message limit than a peer can legitimately send. A tool
// result worth reading (a file fetched through an MCP filesystem server)
// arrives as one NDJSON line, and the scanner must not be left at
// bufio.Scanner's 64KB default, which drops the line and kills the transport.
func TestStdioTransport_ResponseLargerThanScanBuffer(t *testing.T) {
	transport := newStdioTestTransport(t, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const want = 256 * 1024 // well past bufio.Scanner's 64KB default token size
	resp, err := transport.SendReceive(ctx, jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      requestID("big"),
		Method:  "big/" + strconv.Itoa(want),
	})
	if err != nil {
		t.Fatalf("SendReceive() error = %v (a %d-byte response line must be readable)", err, want)
	}

	var got struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(resp, &got); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if len(got.Data) != want {
		t.Errorf("payload len = %d, want %d", len(got.Data), want)
	}
}

// TestStdioTransport_ScanErrorIsSurfaced covers the other half of a too-long
// line: when the reader does give up, the caller must learn why. A closed
// pending channel on its own reports EOF, which reads as "the server went
// away" and hides the real cause.
func TestStdioTransport_ScanErrorIsSurfaced(t *testing.T) {
	// A reader with a deliberately tiny bound stands in for a line over the real
	// maxMessageBytes; the real bound is 64MB, too large to exercise end to end.
	transport := &StdioTransport{
		reader:  lines.NewReader(strings.NewReader(strings.Repeat("x", 4096)+"\n"), 32),
		done:    make(chan struct{}),
		pending: make(map[requestID]chan<- jsonrpcResponse),
	}

	transport.readerWg.Add(1)
	transport.readLoop()
	transport.readerWg.Wait()

	err := transport.readError()
	if err == nil {
		t.Fatal("readError() = nil, want the scanner failure")
	}
	if !errors.Is(err, lines.ErrLineTooLong) {
		t.Errorf("readError() = %v, want it to wrap %v", err, lines.ErrLineTooLong)
	}
}

// The scan failure is recorded under the lock its readers take. A waiter can
// observe a dead transport through <-t.done (process exit) rather than a closed
// pending channel, and that path carries no happens-before edge for a plain
// write — under -race the reader and the loop raced, and the reader could miss
// the reason altogether.
func TestStdioTransport_ReadErrorIsWrittenAndReadUnderOneLock(t *testing.T) {
	transport := &StdioTransport{
		reader:  lines.NewReader(strings.NewReader(strings.Repeat("x", 4096)+"\n"), 32),
		done:    make(chan struct{}),
		pending: make(map[requestID]chan<- jsonrpcResponse),
	}
	finished := make(chan struct{})
	transport.readerWg.Add(1)
	go func() {
		defer close(finished)
		transport.readLoop()
	}()

	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-finished:
			if err := transport.readError(); err == nil {
				t.Fatal("readError() = nil, want the scanner failure")
			}
			return
		case <-deadline:
			t.Fatal("readLoop did not finish")
		default:
			_ = transport.readError()
		}
	}
}

// A write into a pipe nobody reads blocks with no deadline — a server busy in a
// tool handler is not reading its stdin — and that used to make the tool call
// uncancellable: `:cancel` aborted a context the transport had discarded, the
// task waited for the tool, and only a restart cleared it. The canceled write now
// ends with the caller's context, and closes the server's stdin with it: half a
// frame has desynchronized the stream, so there is nothing left to keep.
//
// The test server exits on its own after half a second, which is what keeps this
// test from hanging when the write is *not* bounded: against a server that stayed
// alive the old code blocked until the test timed out, which is the same failure
// reported the slow way.
func TestSendCancelEndsABlockedWrite(t *testing.T) {
	if os.Getenv("MCP_TEST_SERVER") == "1" {
		return // running as the test server subprocess
	}

	transport := newStdioTestTransport(t, map[string]string{
		"MCP_TEST_SERVER_NO_READ_MS": "500",
	}, nil)

	// Larger than a pipe's buffer (64KB on Linux), so it cannot be written while
	// the server is not reading.
	big := jsonrpcRequest{
		JSONRPC: "2.0",
		ID:      "1",
		Method:  "test/x",
		Params:  json.RawMessage(fmt.Sprintf(`{"pad":%q}`, strings.Repeat("x", 1<<20))),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := transport.Send(ctx, big); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send = %v, want the context error: a blocked write must end with its caller", err)
	}

	// The stream is finished, so the next send fails instead of waiting again.
	next, cancelNext := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelNext()
	if err := transport.Send(next, jsonrpcRequest{JSONRPC: "2.0", ID: "2", Method: "test/y"}); err == nil {
		t.Error("a send succeeded on a transport whose stdin was closed")
	}
}
