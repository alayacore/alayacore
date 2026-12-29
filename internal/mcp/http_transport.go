package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/alayacore/alayacore/internal/debug"
	"github.com/alayacore/alayacore/internal/httpx"
	"github.com/alayacore/alayacore/internal/mcp/auth"
	"github.com/alayacore/alayacore/internal/sse"
)

// ============================================================================
// HTTP Transport
// ============================================================================
//
// HTTPTransport implements the MCP Streamable HTTP transport in a
// protocol-version-agnostic way. It handles:
//   - HTTP POST with JSON-RPC messages
//   - Response parsing (JSON or SSE stream)
//   - OAuth token injection
//   - Debug logging
//
// Protocol-version-specific behavior (session management, GET stream,
// header injection) is handled by the HTTPAdapter attached to this
// transport. The adapter's hooks are called before each request and after
// each response.

// Content types the transport has to tell apart. A request is answered with one
// of them, and which one decides how the body is read.
const (
	contentTypeJSON = "application/json"
	contentTypeSSE  = "text/event-stream"
	contentTypeText = "text/plain"
)

// HTTPTransport communicates with an MCP server via HTTP POST.
// It is protocol-version agnostic — version-specific behavior is
// delegated to the attached HTTPAdapter.
type HTTPTransport struct {
	endpointURL string
	httpClient  *http.Client

	// adapter provides version-specific hooks (session ID, headers, etc.).
	// Set after handshake negotiation. May be nil initially.
	adapter HTTPAdapter

	// authProvider provides OAuth tokens for Authorization header injection.
	authProvider auth.TokenProvider

	// SSE stream from a POST response that's still active.
	postSSEStream *sseReadCloser
	postSSEMu     sync.Mutex

	// listenStream is the response stream of the subscriptions/listen request,
	// which stays open for the life of the connection and carries the
	// notifications the client opted in to. Guarded by postSSEMu, which is the
	// one lock for "bodies this transport is holding open".
	listenStream *sseReadCloser

	// closing is set before Close tears anything down, so a stream that ends
	// because we ended it is not reported as a lost connection.
	closing atomic.Bool

	pending   map[requestID]chan<- jsonrpcResponse
	pendingMu sync.Mutex

	closeOnce sync.Once
	done      chan struct{}

	debugWriter io.WriteCloser

	// notificationHandler is published by SetNotificationHandler, which the
	// caller invokes after the transport may already be reading (a POST
	// response's SSE stream, or the GET stream). It is held in an atomic
	// pointer so that write and the reads are not a data race.
	notificationHandler atomic.Pointer[NotificationHandler]
}

// sseReadCloser wraps an io.ReadCloser (HTTP response body) with the reader that
// folds its events, and the closed flag that stops it.
//
// The folding is internal/sse — the same reader the providers use. What is here
// is what belongs to a transport: the body to close, and a Close that a reader
// parked on the stream has to see (hence a flag checked before each read, rather
// than only at Close).
type sseReadCloser struct {
	body     io.ReadCloser
	events   *sse.Reader
	closed   bool
	closedMu sync.Mutex
}

// newSSEReadCloser creates an sseReadCloser from an HTTP response body.
func newSSEReadCloser(body io.ReadCloser) *sseReadCloser {
	return &sseReadCloser{
		body:   body,
		events: sse.NewReader(body, maxMessageBytes),
	}
}

// readEvent reads the next complete SSE event. Returns the event type, data, and
// any error; io.EOF means the stream is over (closed by us, or ended by the
// server).
//
// An event past maxMessageBytes is reported in this package's terms rather than
// the reader's: see errEventTooLarge.
func (s *sseReadCloser) readEvent() (eventType, data string, err error) {
	s.closedMu.Lock()
	closed := s.closed
	s.closedMu.Unlock()
	if closed {
		return "", "", io.EOF
	}

	if !s.events.Next() {
		if err := s.events.Err(); err != nil {
			if errors.Is(err, sse.ErrTooLarge) {
				return "", "", errEventTooLarge()
			}
			return "", "", fmt.Errorf("SSE read: %w", err)
		}
		return "", "", io.EOF
	}

	ev := s.events.Event()
	return ev.Type, ev.Data, nil
}

// Close closes the underlying body.
func (s *sseReadCloser) Close() error {
	s.closedMu.Lock()
	s.closed = true
	s.closedMu.Unlock()
	return s.body.Close()
}

// NewHTTPTransport creates a new HTTP transport.
// debugDir "" = no debug logging; "." = write to CWD.
// It does NOT connect immediately; the first Send/SendReceive will POST
// to the endpoint.
func NewHTTPTransport(endpointURL string, debugDir string) (*HTTPTransport, error) {
	t := &HTTPTransport{
		endpointURL: endpointURL,
		httpClient: &http.Client{
			// No Timeout of the transport's own. What bounds a request is the
			// caller's context, and a second limit here would be one the
			// transport cannot attribute: a call cut by it is
			// indistinguishable, on the wire, from a server that stopped
			// answering. So a tool call is bounded only when --tool-timeout
			// arrives through that context, and a subscription stream runs
			// until the cancel that owns it. The transport itself is the
			// program's one HTTP policy (see internal/httpx): HTTP/1.1 only.
			Transport: httpx.NewTransport(),
		},
		pending: make(map[requestID]chan<- jsonrpcResponse),
		done:    make(chan struct{}),
	}

	if debugDir != "" {
		// Never fall back to os.Stderr (see debug.NewDebugWriter): this
		// transport closes the writer, which would kill the process's
		// stderr. A debug log that cannot be opened is reported instead.
		dw, err := debug.NewDebugWriter(debugDir, "alayacore-debug-mcp")
		if err != nil {
			return nil, err
		}
		t.debugWriter = dw
		fmt.Fprintf(dw, "MCP HTTP debug log started for: %s\n", endpointURL)
	}

	return t, nil
}

// SetHTTPAdapter attaches the HTTP adapter for version-specific request/response
// hooks (header injection, session ID extraction). Must be called before or
// during handshake, before any regular requests.
func (t *HTTPTransport) SetHTTPAdapter(a HTTPAdapter) {
	t.adapter = a
}

// ============================================================================
// Transport Interface
// ============================================================================

// Send sends a JSON-RPC notification (no response expected) via HTTP POST.
func (t *HTTPTransport) Send(ctx context.Context, req jsonrpcRequest) error {
	resp, err := t.doPOST(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("POST notification: unexpected status %d (expected 202)", resp.StatusCode)
	}

	return nil
}

// SendReceive sends a JSON-RPC request and waits for the matching response.
// The server may respond with either:
//   - Content-Type: application/json (immediate JSON response)
//   - Content-Type: text/event-stream (SSE stream containing the response)
func (t *HTTPTransport) SendReceive(ctx context.Context, req jsonrpcRequest) (json.RawMessage, error) {
	resp, err := t.doPOST(ctx, req)
	if err != nil {
		return nil, err
	}

	// The status is answered before the content type. This revision has servers
	// report -32020/-32021/-32022 with 400 Bad Request and an unknown method
	// with 404, and it lets an intermediary answer an error status with a body
	// that is not JSON-RPC at all. Decoding such a body as a response — which is
	// what happened before this check — turns a 400 into a success carrying an
	// empty result, and the refusal then surfaces one layer up as a parse error
	// that names nothing.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, readErrorResponse(resp)
	}

	contentType := resp.Header.Get("Content-Type")
	contentType = strings.SplitN(contentType, ";", 2)[0]
	contentType = strings.TrimSpace(contentType)

	switch contentType {
	case contentTypeJSON:
		defer resp.Body.Close()
		return t.readJSONResponse(resp.Body)

	case contentTypeSSE:
		return t.readSSEResponse(ctx, resp, req.ID)

	case contentTypeText:
		defer resp.Body.Close()
		return t.readTextResponse(resp.Body)

	default:
		resp.Body.Close()
		return nil, fmt.Errorf("POST: unexpected Content-Type %q", contentType)
	}
}

// maxErrorDetailBytes bounds the body excerpt quoted by readErrorResponse. The
// body itself is already capped; this only keeps an HTML error page out of a
// message that is shown to the user and fed to the model.
const maxErrorDetailBytes = 512

// readErrorResponse turns an error status into an error, keeping the server's
// own JSON-RPC error — code and data — when the body carries one: the -3202x
// codes are specified with a 400 status, and their data (the supported
// versions, the missing capabilities) is what makes them actionable.
func readErrorResponse(resp *http.Response) error {
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTextResponseBytes+1))
	if err != nil {
		return fmt.Errorf("POST: status %d: reading the response body: %w", resp.StatusCode, err)
	}
	if len(body) > maxTextResponseBytes {
		return fmt.Errorf("POST: status %d: response body exceeds %d bytes",
			resp.StatusCode, maxTextResponseBytes)
	}

	var rpc struct {
		Error *jsonrpcError `json:"error"`
	}
	if json.Unmarshal(body, &rpc) == nil && rpc.Error != nil {
		return &RPCError{Code: rpc.Error.Code, Message: rpc.Error.Message, Data: rpc.Error.Data}
	}

	// Not a JSON-RPC error: report the status, with a one-line excerpt of what
	// came with it so a gateway's own page is not mistaken for the server's.
	statusText := http.StatusText(resp.StatusCode)
	if detail := errorDetail(body); detail != "" {
		return fmt.Errorf("POST: status %d %s: %s", resp.StatusCode, statusText, detail)
	}
	return fmt.Errorf("POST: status %d %s", resp.StatusCode, statusText)
}

// errorDetail renders a response body as a bounded single-line excerpt: cut at
// maxErrorDetailBytes on a rune boundary, and with its whitespace collapsed so
// that a multi-line body stays one line of the error message.
func errorDetail(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > maxErrorDetailBytes {
		s = strings.ToValidUTF8(s[:maxErrorDetailBytes], "") + "…"
	}
	return strings.Join(strings.Fields(s), " ")
}

// Close shuts down the transport.
func (t *HTTPTransport) Close() error {
	t.closeOnce.Do(func() {
		t.closing.Store(true)
		t.postSSEMu.Lock()
		if t.postSSEStream != nil {
			t.postSSEStream.Close()
		}
		if t.listenStream != nil {
			// Closing the stream is the cancellation signal for a subscription
			// on this transport: the server treats the disconnect as the end of
			// the request, which is why no notification is sent for it.
			t.listenStream.Close()
		}
		t.postSSEMu.Unlock()

		if t.debugWriter != nil {
			t.debugWriter.Close()
		}

		close(t.done)
	})
	return nil
}

// Done returns a channel that closes when the transport is shut down.
func (t *HTTPTransport) Done() <-chan struct{} {
	return t.done
}

// SetNotificationHandler registers a handler for server-to-client notifications.
func (t *HTTPTransport) SetNotificationHandler(h NotificationHandler) {
	t.notificationHandler.Store(&h)
}

// notifHandler returns the registered notification handler, or nil.
func (t *HTTPTransport) notifHandler() NotificationHandler {
	if h := t.notificationHandler.Load(); h != nil {
		return *h
	}
	return nil
}

// SetAuthProvider sets the OAuth token provider for this transport.
func (t *HTTPTransport) SetAuthProvider(ap auth.TokenProvider) {
	t.authProvider = ap
}

// DebugWriter returns the debug log writer, or nil if debug is not enabled.
func (t *HTTPTransport) DebugWriter() io.Writer {
	return t.debugWriter
}

// ============================================================================
// GET SSE Stream (Server-to-Client Messages)
// ============================================================================
//
// Only used in protocol version 2025-11-25. The adapter manages this
// stream via the StartGETStream / StopGETStream methods.

// StartGETStream starts a long-lived GET SSE connection for receiving
// server-to-client messages. Only valid for 2025-11-25 protocol.
// Returns a close function that terminates the stream.
func (t *HTTPTransport) StartGETStream(ctx context.Context) (func(), error) {
	httpReq, err := http.NewRequestWithContext(ctx, "GET", t.endpointURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create GET request: %w", err)
	}
	httpReq.Header.Set("Accept", "text/event-stream")

	if t.adapter != nil {
		t.adapter.EnrichRequest(httpReq, "", nil)
	}

	// The stream is a request to the same protected endpoint, so it presents the
	// same credential.
	if authErr := t.setAuthHeader(ctx, httpReq); authErr != nil {
		return nil, authErr
	}

	resp, err := t.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("GET SSE: %w", err)
	}

	if resp.StatusCode == http.StatusMethodNotAllowed {
		resp.Body.Close()
		return nil, fmt.Errorf("GET SSE: server returned 405 Method Not Allowed")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET SSE: unexpected status %d", resp.StatusCode)
	}

	contentType := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	if contentType != contentTypeSSE {
		resp.Body.Close()
		return nil, fmt.Errorf("GET SSE: expected %s, got %q", contentTypeSSE, contentType)
	}

	sr := newSSEReadCloser(resp.Body)
	closed := make(chan struct{})
	go func() { //nolint:contextcheck // this stream outlives the request that opened it; Close()/t.done bounds it
		defer close(closed)
		defer sr.Close()

		// Context tied to transport lifetime: canceled when Close() is called.
		loopCtx, loopCancel := context.WithCancel(context.Background())
		defer loopCancel()
		go func() { <-t.done; loopCancel() }()

		var srh ServerRequestHandler
		if t.adapter != nil {
			srh = t.adapter.ServerRequestHandler
		}
		t.readSSELoop(loopCtx, sr, srh, t.notifHandler())
	}()

	return func() { sr.Close(); <-closed }, nil
}

// Listen opens a long-lived POST whose response stream carries server-initiated
// notifications, and returns once it is open. The request is not waited on: its
// response *is* the stream, and the only thing to do with it is read it until
// either end closes.
func (t *HTTPTransport) Listen(ctx context.Context, req jsonrpcRequest, onEnd func()) error {
	resp, err := t.doPOST(ctx, req)
	if err != nil {
		return err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return readErrorResponse(resp)
	}

	contentType := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	if contentType != contentTypeSSE {
		resp.Body.Close()
		return fmt.Errorf("%s: expected %s, got %q", req.Method, contentTypeSSE, contentType)
	}

	sr := newSSEReadCloser(resp.Body)

	t.postSSEMu.Lock()
	t.listenStream = sr
	t.postSSEMu.Unlock()

	go func() { //nolint:contextcheck // the stream outlives the request that opened it; Close()/t.done bounds it
		defer sr.Close()

		loopCtx, loopCancel := context.WithCancel(context.Background())
		defer loopCancel()
		go func() { <-t.done; loopCancel() }()

		var srh ServerRequestHandler
		if t.adapter != nil {
			srh = t.adapter.ServerRequestHandler
		}
		t.readSSELoop(loopCtx, sr, srh, t.notifHandler())

		// Drop the reference before reporting: Close() closes whatever is in the
		// slot, and a stream that has already ended is not something to close
		// again.
		t.postSSEMu.Lock()
		if t.listenStream == sr {
			t.listenStream = nil
		}
		t.postSSEMu.Unlock()

		// The stream ended. If this transport is still open, the notifications
		// stopped on their own and nothing else will say so.
		if onEnd != nil && !t.closing.Load() {
			onEnd()
		}
	}()

	return nil
}

// readSSELoop reads SSE events from a stream and dispatches them.
func (t *HTTPTransport) readSSELoop(ctx context.Context, sr *sseReadCloser, handler ServerRequestHandler, notifHandler NotificationHandler) {
	for {
		eventType, data, err := sr.readEvent()
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
				if t.debugWriter != nil {
					fmt.Fprintf(t.debugWriter, "SSE read error: %v\n", err)
				}
			}
			return
		}

		switch eventType {
		case "message":
			if err := parseAndDispatchJSONRPC(ctx, []byte(data), t.pending, &t.pendingMu, t.debugWriter, handler, notifHandler); err != nil {
				if t.debugWriter != nil {
					fmt.Fprintf(t.debugWriter, "MCP HTTP: malformed message: %v\n", err)
				}
			}
		default:
			// Unknown event type — ignore per spec.
		}
	}
}

// ============================================================================
// HTTP Request Helpers
// ============================================================================

// setAuthHeader presents this transport's credential on one request. Both kinds
// of request carry it — the POSTs and the GET notification stream — because the
// server judges each on its own Authorization header.
//
// A provider that cannot produce a token is a reason not to send: an
// unauthenticated request comes back 401, and the caller hears the server's
// refusal instead of the provider's, which is the only place the reason and the
// fix are named.
func (t *HTTPTransport) setAuthHeader(ctx context.Context, req *http.Request) error {
	if t.authProvider == nil {
		return nil
	}
	tok, err := t.authProvider.Token(ctx)
	if err != nil {
		return err
	}
	if tok != nil {
		req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	}
	return nil
}

// doPOST sends an HTTP POST with the JSON-RPC message.
func (t *HTTPTransport) doPOST(ctx context.Context, req jsonrpcRequest) (*http.Response, error) {
	resp, err := t.doPOSTOnce(ctx, req)
	if err != nil {
		return nil, err
	}

	// If 401 and we have an auth provider, get a credential that outlives the
	// refusal and send the request once more. Re-sending the same one is what
	// this used to do: the retry re-read the provider, which hands back its
	// cached token for as long as the local clock says it has not expired — so a
	// revoked credential went out twice and was refused twice.
	//
	// A provider with no refresh grant (a static token from config) gets the
	// plain retry: there is nothing newer to send, and a transient refusal is
	// all a second attempt can answer.
	//
	// A refresh the authorization server refuses ends the attempt instead of
	// re-sending. The credential has already been discarded by then, and the
	// error carries auth.ErrReauthorizationRequired: authorization is the only
	// way out, and it is not something a transport can retry.
	if resp.StatusCode == http.StatusUnauthorized && t.authProvider != nil {
		resp.Body.Close()
		if refresher, ok := t.authProvider.(auth.Refresher); ok {
			if refreshErr := refresher.ForceRefresh(ctx); refreshErr != nil {
				return nil, refreshErr
			}
		}
		resp, err = t.doPOSTOnce(ctx, req)
		if err != nil {
			return nil, err
		}
	}

	return resp, nil
}

// doPOSTOnce is the inner POST implementation without 401 retry.
func (t *HTTPTransport) doPOSTOnce(ctx context.Context, req jsonrpcRequest) (*http.Response, error) {
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	if t.debugWriter != nil {
		fmt.Fprintf(t.debugWriter, ">>> %s %s\n", req.Method, formatJSON(data))
	}

	httpReq, err := http.NewRequestWithContext(ctx, "POST", t.endpointURL, strings.NewReader(string(data)))
	if err != nil {
		return nil, fmt.Errorf("create POST request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")

	// Let the adapter add version-specific headers (e.g. MCP-Protocol-Version,
	// MCP-Session-Id for 2025-11-25, Mcp-Method/Mcp-Name for 2026-07-28).
	if t.adapter != nil {
		t.adapter.EnrichRequest(httpReq, req.Method, req.Params)
	}

	// Inject auth token if available.
	if authErr := t.setAuthHeader(ctx, httpReq); authErr != nil {
		return nil, authErr
	}

	resp, err := t.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}

	// Let the adapter process response headers (e.g. extract session ID).
	if t.adapter != nil {
		t.adapter.HandleResponseHeaders(resp)
	}

	return resp, nil
}

// readJSONResponse reads and parses a JSON-RPC response body.
func (t *HTTPTransport) readJSONResponse(body io.ReadCloser) (json.RawMessage, error) {
	var resp jsonrpcResponse
	if err := json.NewDecoder(body).Decode(&resp); err != nil {
		return nil, fmt.Errorf("decode JSON response: %w", err)
	}

	if resp.Error != nil {
		return nil, &RPCError{
			Code:    resp.Error.Code,
			Message: resp.Error.Message,
			Data:    resp.Error.Data,
		}
	}
	return resp.Result, nil
}

// readTextResponse reads a text/plain response body.
//
//nolint:unparam // signature matches readJSONResponse for switch consistency
func (t *HTTPTransport) readTextResponse(body io.ReadCloser) (json.RawMessage, error) {
	// Capped: the body becomes an error message shown to the user and fed to
	// the model, so a server cannot decide its size. Read one byte past the
	// cap so a longer body is named as too large rather than shown truncated.
	data, err := io.ReadAll(io.LimitReader(body, maxTextResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read text response: %w", err)
	}
	if len(data) > maxTextResponseBytes {
		return nil, &RPCError{
			Code:    -32000,
			Message: fmt.Sprintf("text/plain response exceeds %d bytes", maxTextResponseBytes),
		}
	}
	msg := strings.TrimSpace(string(data))
	if msg == "" {
		msg = "empty text/plain response"
	}
	return nil, &RPCError{Code: -32000, Message: msg}
}

// readSSEResponse reads an SSE stream from a POST response.
func (t *HTTPTransport) readSSEResponse(ctx context.Context, resp *http.Response, reqID requestID) (json.RawMessage, error) {
	sr := newSSEReadCloser(resp.Body)

	t.postSSEMu.Lock()
	t.postSSEStream = sr
	t.postSSEMu.Unlock()

	defer func() {
		t.postSSEMu.Lock()
		if t.postSSEStream == sr {
			t.postSSEStream = nil
		}
		t.postSSEMu.Unlock()
		sr.Close()
	}()

	respCh := make(chan jsonrpcResponse, 1)

	t.pendingMu.Lock()
	select {
	case <-t.done:
		t.pendingMu.Unlock()
		return nil, io.EOF
	default:
	}
	t.pending[reqID] = respCh
	t.pendingMu.Unlock()

	var success bool
	defer func() {
		if !success {
			t.pendingMu.Lock()
			delete(t.pending, reqID)
			t.pendingMu.Unlock()
		}
	}()

	go func() { //nolint:contextcheck // read loop bounds to transport lifetime (loopCancel on t.done), not to the request
		// Context tied to transport lifetime: canceled when Close() is called.
		loopCtx, loopCancel := context.WithCancel(context.Background())
		defer loopCancel()
		go func() { <-t.done; loopCancel() }()

		var srh ServerRequestHandler
		if t.adapter != nil {
			srh = t.adapter.ServerRequestHandler
		}
		t.readSSELoop(loopCtx, sr, srh, t.notifHandler())

		// The stream is over: the response for reqID can no longer
		// arrive. Say so on the channel that waits for it — see
		// closePendingResponse for why that is not a second signal.
		t.closePendingResponse(reqID)
	}()

	select {
	case respData, ok := <-respCh:
		if !ok {
			return nil, fmt.Errorf("SSE stream ended before response for %q was received", reqID)
		}
		if respData.Error != nil {
			return nil, &RPCError{
				Code:    respData.Error.Code,
				Message: respData.Error.Message,
				Data:    respData.Error.Data,
			}
		}
		success = true
		return respData.Result, nil

	// Cancellation and shutdown are decisions to stop waiting, not
	// outcomes of the request, so unlike a stream's end they are reported
	// as they are instead of being second-guessed against respCh.
	case <-ctx.Done():
		return nil, ctx.Err()

	case <-t.done:
		return nil, io.EOF
	}
}

// closePendingResponse tells whoever is waiting for the response to reqID
// that it can no longer arrive, by closing the channel it waits on. That
// channel carries the answer already: a response is buffered before any
// close and a receive returns the buffer first, so a delivered response is
// read before the end is, rather than the two being ready cases that a
// select picks between at random. Removal and close travel together, as
// they do in dispatchResponse, so the close has one owner.
func (t *HTTPTransport) closePendingResponse(reqID requestID) {
	t.pendingMu.Lock()
	respCh, ours := t.pending[reqID]
	delete(t.pending, reqID)
	t.pendingMu.Unlock()

	if ours {
		close(respCh)
	}
}
