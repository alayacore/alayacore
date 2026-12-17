package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/alayacore/alayacore/internal/debug"
	"github.com/alayacore/alayacore/internal/lines"
)

// StdioTransport communicates with an MCP server via stdin/stdout.
// JSON-RPC messages are newline-delimited JSON (NDJSON).
//
// A single background goroutine (readLoop) reads all response lines from
// the lines.Reader and dispatches them to waiting callers by request ID.
// This eliminates per-call goroutine leaks and prevents response
// desynchronization on context cancellation.
//
// Writes go the other way and are the one goroutine taken per send: a frame is
// handed to its own goroutine so the caller keeps its context, and a write that
// cannot complete ends by closing stdin rather than by waiting there (see write).
type StdioTransport struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	reader    *lines.Reader
	closeOnce sync.Once // guards the Close() cleanup sequence
	doneOnce  sync.Once // guards close(done) — shared with the monitor goroutine
	done      chan struct{}
	mu        sync.Mutex // serializes frames written to stdin (write, reply)

	// processExited is closed by the monitor goroutine when the child
	// process exits (cmd.Wait returns). Close() waits on it instead of
	// calling cmd.Wait() itself — os/exec.Cmd.Wait is NOT safe to call
	// concurrently from multiple goroutines (it mutates internal state).
	processExited chan struct{}

	// readLoop dispatches responses here by request ID.
	pending   map[requestID]chan<- jsonrpcResponse
	pendingMu sync.Mutex

	// readErr records why the response reader stopped. A request whose
	// channel is closed by readLoop reports this instead of a bare EOF, so a
	// line longer than maxMessageBytes reads as "line too long" rather than
	// as the server vanishing. Written and read under pendingMu: a waiter on
	// the <-t.done path (process exit) has no closed pending channel to
	// order the write behind it.
	readErr  error
	readerWg sync.WaitGroup

	debugWriter io.WriteCloser // non-nil when --debug-log is enabled; logs raw JSON-RPC

	// stderrTail holds the last bytes the server wrote to stderr, so a
	// connection failure can report the real cause instead of a bare EOF.
	stderrTail *boundedTail

	// notificationHandler is published by SetNotificationHandler, which the
	// caller invokes after NewStdioTransport has already started readLoop.
	// readLoop reads it on every line, so it is held in an atomic pointer:
	// as a plain field the write and the read would be a data race.
	notificationHandler atomic.Pointer[NotificationHandler]

	// noServerRequests says the revision in use has no server-to-client
	// requests, so one that arrives anyway must not be answered. Stated
	// negatively so that the zero value answers: four of the five supported
	// revisions have them, and silence has to be asked for. Written once by the
	// client after the transport is built, read by readLoop.
	noServerRequests atomic.Bool
}

// newStdioReader builds the reader for an MCP server's NDJSON stdout.
//
// It is bounded by maxMessageBytes, which the HTTP transport shares: a line over
// that is reported rather than buffered, so a server that never terminates one
// cannot grow this in memory. A stream that ends without a terminator hands its
// last line over as a line, which is what bufio.Scanner did and what servers in
// the wild rely on.
func newStdioReader(r io.Reader) *lines.Reader {
	return lines.NewReader(r, maxMessageBytes)
}

// NewStdioTransport creates a stdio transport that spawns the given command.
// debugDir "" = no debug logging; "." = write to CWD.
func NewStdioTransport(command string, args []string, env map[string]string, debugDir string) (*StdioTransport, error) {
	cmd := exec.Command(command, args...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}

	if len(env) > 0 {
		cmd.Env = append(cmd.Environ(), mapToEnvSlice(env)...)
	}

	// Initialize the debug writer before spawning anything: a debug log the
	// user asked for but cannot be opened is a startup configuration error,
	// reported rather than silently connecting without logs. Creating it here
	// also means the failure path needs no process cleanup.
	var debugWriter io.WriteCloser
	if debugDir != "" {
		dw, err := debug.NewDebugWriter(debugDir, "alayacore-debug-mcp")
		if err != nil {
			stdin.Close()
			stdout.Close()
			return nil, err
		}
		debugWriter = dw
	}

	// Capture the server's stderr. With cmd.Stderr left nil, os/exec connects
	// the child's stderr to the null device, so every startup diagnostic
	// (missing module, unhandled rejection, Python ImportError) is discarded
	// and the user is left with a bare EOF/timeout error. Keep a bounded tail
	// of it to append to connection failures; do NOT pass it through to
	// os.Stderr, which would scribble over the TUI. When --debug-log is on,
	// also tee it to the transport log so a post-mortem has the full stream
	// rather than only the surviving tail.
	stderrTail := &boundedTail{max: maxStderrTail}
	var stderrSink io.Writer = stderrTail
	if debugWriter != nil {
		// No lock needed: os/exec copies a given stream from one goroutine,
		// so the two destinations are never written concurrently.
		stderrSink = io.MultiWriter(stderrTail, debugWriter)
	}
	cmd.Stderr = stderrSink

	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		if debugWriter != nil {
			debugWriter.Close()
		}
		return nil, fmt.Errorf("start command: %w", err)
	}

	t := &StdioTransport{
		cmd:           cmd,
		stdin:         stdin,
		reader:        newStdioReader(stdout),
		done:          make(chan struct{}),
		processExited: make(chan struct{}),
		pending:       make(map[requestID]chan<- jsonrpcResponse),
		stderrTail:    stderrTail,
		debugWriter:   debugWriter,
	}

	if debugWriter != nil {
		fmt.Fprintf(debugWriter, "MCP debug log started for: %s %v\n", command, args)
	}

	t.readerWg.Add(1)
	go t.readLoop()

	// Monitor goroutine — the SOLE owner of cmd.Wait().
	// os/exec.Cmd.Wait is not safe to call concurrently: Close() waits on
	// processExited instead of calling Wait itself. On unexpected process
	// exit (Close() never called), doneOnce also closes done so callers
	// waiting on Done() are unblocked. doneOnce makes this race-free with
	// Close()'s own close(done).
	go func() {
		_ = cmd.Wait() // process exit detected via close(processExited)
		close(t.processExited)
		t.doneOnce.Do(func() { close(t.done) })
	}()

	return t, nil
}

// readLoop is the dedicated background goroutine that reads all JSON-RPC
// response lines from the line reader and dispatches them by request ID.
// Server-to-client requests (e.g. ping) are handled inline.
func (t *StdioTransport) readLoop() {
	defer t.readerWg.Done()

	// Context tied to transport lifetime: canceled when Close() is called.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-t.done; cancel() }()

	for {
		data, err := t.reader.ReadLine()
		if err != nil {
			// EOF is the server closing its end; anything else is why it stopped.
			// Record it first: a closed pending channel alone reports only EOF, and
			// a line over maxMessageBytes is the failure most worth naming. The
			// write takes pendingMu, the lock readError holds: the waiter can be
			// on the <-t.done path (process exit), which has no close of a pending
			// channel to order this write behind it.
			if !errors.Is(err, io.EOF) {
				t.pendingMu.Lock()
				t.readErr = fmt.Errorf("read MCP response: %w", err)
				t.pendingMu.Unlock()
				if t.debugWriter != nil {
					fmt.Fprintf(t.debugWriter, "MCP: response reader stopped: %v\n", err)
				}
			}
			break
		}
		if err := parseAndDispatchJSONRPC(ctx, data, t.pending, &t.pendingMu, t.debugWriter, t.handleServerRequest, t.notifHandler()); err != nil {
			if t.debugWriter != nil {
				fmt.Fprintf(t.debugWriter, "MCP: malformed response line (len=%d): %v\n",
					len(data), err)
			}
		}
	}

	// Reader finished — close all remaining pending channels.
	t.pendingMu.Lock()
	for id, ch := range t.pending {
		close(ch)
		delete(t.pending, id)
	}
	t.pendingMu.Unlock()
}

// readError returns the error that stopped the response reader, if any.
func (t *StdioTransport) readError() error {
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	return t.readErr
}

// handleServerRequest handles a JSON-RPC request from the server (e.g. ping).
// Responses are sent back through the transport; the error is the reply's own
// failure, which parseAndDispatchJSONRPC records.
func (t *StdioTransport) handleServerRequest(_ context.Context, id requestID, method string) error {
	if !t.serverRequestsAllowed() {
		// The revision in use has no server-to-client requests and forbids the
		// client writing JSON-RPC responses, so there is nothing to send. A
		// server that sent one anyway is not answered; the log is the only
		// place left to say so.
		if t.debugWriter != nil {
			fmt.Fprintf(t.debugWriter, "MCP: ignoring server request %q: not a method in this protocol version\n", method)
		}
		return nil
	}

	switch method {
	case methodPing:
		// Respond with empty result.
		resp := jsonrpcResponse{
			JSONRPC: jsonrpcVersion,
			ID:      id,
			Result:  json.RawMessage(`{}`),
		}
		data, _ := json.Marshal(resp) // static struct, cannot fail
		return t.reply(data)

	default:
		// Method not found — respond with error.
		resp := jsonrpcResponse{
			JSONRPC: jsonrpcVersion,
			ID:      id,
			Error: &jsonrpcError{
				Code:    -32601, // METHOD_NOT_FOUND
				Message: "Method not found: " + method,
			},
		}
		data, _ := json.Marshal(resp) // static struct, cannot fail
		return t.reply(data)
	}
}

// SetServerRequestsAllowed records whether the protocol version in use still has
// server-to-client requests. It defaults to true, so a transport that is never
// told keeps answering for the revisions that do have them; 2026-07-28 removed
// them and forbids the client writing JSON-RPC responses, so it is turned off
// for that revision alone.
func (t *StdioTransport) SetServerRequestsAllowed(allow bool) {
	t.noServerRequests.Store(!allow)
}

// serverRequestsAllowed reports whether server-to-client requests may be
// answered on this connection.
func (t *StdioTransport) serverRequestsAllowed() bool {
	return !t.noServerRequests.Load()
}

// reply writes a response to the server's stdin. The error is returned rather
// than logged here, so that both transports report a failed reply the same way
// — from the one place that dispatches the server's request.
func (t *StdioTransport) reply(data []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := t.stdin.Write(append(data, '\n'))
	return err
}

// Listen sends a request whose response is not waited for. On stdio a
// subscriptions/listen stream *is* that request's response: the notifications
// arrive on the shared channel like any other server message, and the response
// itself only comes when the server closes the subscription — by which point
// there is no waiter, and it is discarded.
func (t *StdioTransport) Listen(ctx context.Context, req jsonrpcRequest, _ func()) error {
	return t.Send(ctx, req)
}

// SetNotificationHandler registers a handler for server-to-client notifications.
func (t *StdioTransport) SetNotificationHandler(h NotificationHandler) {
	t.notificationHandler.Store(&h)
}

// notifHandler returns the registered notification handler, or nil.
func (t *StdioTransport) notifHandler() NotificationHandler {
	if h := t.notificationHandler.Load(); h != nil {
		return *h
	}
	return nil
}

func (t *StdioTransport) Send(ctx context.Context, req jsonrpcRequest) error {
	data, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}

	data = append(data, '\n')

	if t.debugWriter != nil {
		fmt.Fprintf(t.debugWriter, ">>> %s %s\n", req.Method, formatJSON(data[:len(data)-1]))
	}

	return t.write(ctx, data)
}

// write hands one frame to the server's stdin.
//
// The write runs in its own goroutine because a pipe nobody reads blocks with no
// deadline, and that is a reachable state: a server busy in a tool handler is not
// reading its stdin, so a frame larger than the pipe's buffer waits there until
// it is. The lock is taken inside that goroutine, so reply() still queues behind
// the frame and two of them can never interleave.
//
// A completed write is checked first, without blocking. A write that landed is
// not a cancel: the request did reach the server, and turning it into one would
// tear down a transport that is working.
//
// A canceled write closes stdin rather than leaving the frame half-sent. Half a
// frame desynchronizes the JSON-RPC stream — the server would read the tail of
// one request as the head of the next — and closing stdin is how a stdio server
// is told to stop in this protocol (EOF, then its own exit). The request is lost,
// which it already was; the server goes with it.
func (t *StdioTransport) write(ctx context.Context, data []byte) error {
	written := make(chan error, 1)
	go func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		_, err := t.stdin.Write(data)
		written <- err
	}()

	var err error
	select {
	case err = <-written:
	default:
		select {
		case err = <-written:
		case <-ctx.Done():
			// Unblocks the write above, and tells the server the stream is over.
			_ = t.stdin.Close()
			return ctx.Err()
		}
	}
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// SendReceive sends a JSON-RPC request and waits for the matching response
// by request ID. On context cancellation, the pending request is unregistered
// and the response is discarded when it arrives — no transport disruption.
func (t *StdioTransport) SendReceive(ctx context.Context, req jsonrpcRequest) (json.RawMessage, error) {
	respCh := make(chan jsonrpcResponse, 1)

	// Registered before sending, so a fast response cannot arrive first.
	t.pendingMu.Lock()
	select {
	case <-t.done:
		t.pendingMu.Unlock()
		return nil, io.EOF
	default:
	}
	t.pending[req.ID] = respCh
	t.pendingMu.Unlock()

	// Double-check: done may have been closed between the first check and
	// registration (readLoop exit → monitor closing done).  If so,
	// clean up immediately — don't leave an orphaned pending entry.
	select {
	case <-t.done:
		t.pendingMu.Lock()
		delete(t.pending, req.ID)
		t.pendingMu.Unlock()
		return nil, io.EOF
	default:
	}

	var success bool
	defer func() {
		if !success {
			t.pendingMu.Lock()
			delete(t.pending, req.ID)
			t.pendingMu.Unlock()
		}
	}()

	if err := t.Send(ctx, req); err != nil {
		return nil, fmt.Errorf("send: %w", err)
	}

	select {
	case resp, ok := <-respCh:
		if !ok {
			if err := t.readError(); err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		if resp.Error != nil {
			return nil, &RPCError{
				Code:    resp.Error.Code,
				Message: resp.Error.Message,
				Data:    resp.Error.Data,
			}
		}
		success = true
		return resp.Result, nil

	case <-ctx.Done():
		// Context canceled — unregister (defer handles cleanup).
		// The response will arrive and be discarded by readLoop.
		return nil, ctx.Err()

	case <-t.done:
		if err := t.readError(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
}

// Close terminates the MCP server process gracefully per the MCP spec:
//  1. Close stdin to signal EOF to the server
//  2. Wait for the server to exit (with timeout)
//  3. SIGTERM if still running
//  4. SIGKILL if still running after another timeout
//
// cmd.Wait() is owned exclusively by the monitor goroutine (see
// NewStdioTransport) — this method waits on processExited instead of
// calling Wait itself, avoiding the concurrent-Wait data race.
func (t *StdioTransport) Close() error {
	t.closeOnce.Do(func() {
		// Step 1: Close stdin to signal EOF.
		t.stdin.Close()

		// Step 2: Wait for the process to exit on its own.
		select {
		case <-t.processExited:
			// Process exited cleanly.
		case <-time.After(2 * time.Second):
			// Step 3: SIGTERM.
			if t.cmd != nil && t.cmd.Process != nil {
				_ = t.cmd.Process.Signal(os.Signal(syscall.SIGTERM)) // best-effort
			}
			select {
			case <-t.processExited:
				// Process exited after SIGTERM.
			case <-time.After(3 * time.Second):
				// Step 4: SIGKILL.
				if t.cmd != nil && t.cmd.Process != nil {
					_ = t.cmd.Process.Kill() // SIGKILL always succeeds on Unix
				}
				<-t.processExited
			}
		}

		t.readerWg.Wait()

		if t.debugWriter != nil {
			t.debugWriter.Close()
		}

		// Signal that transport is done. If the process died unexpectedly
		// (monitor closed done first), this is a no-op.
		t.doneOnce.Do(func() { close(t.done) })
	})
	return nil
}

// Done returns a channel that closes when the process exits.
func (t *StdioTransport) Done() <-chan struct{} {
	return t.done
}

// DebugWriter returns the debug log, or nil when debug logging is off.
func (t *StdioTransport) DebugWriter() io.Writer { return t.debugWriter }

// StderrTail returns the last bytes the server wrote to stderr, satisfying
// stderrDiagnostician so connection failures can name their real cause.
// Returns "" when the server printed nothing.
func (t *StdioTransport) StderrTail() string {
	if t.stderrTail == nil {
		return ""
	}
	return t.stderrTail.tail()
}
