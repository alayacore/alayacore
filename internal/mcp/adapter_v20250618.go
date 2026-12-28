//nolint:dupl // intentional: each protocol revision is its own adapter — see Adapter in protocol_adapter.go
package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alayacore/alayacore/internal/version"
)

// AdapterV20250618 implements the MCP 2025-06-18 protocol.
//
// This version removed JSON-RPC batch support, added structured tool output,
// elicitation, resource links, required MCP-Protocol-Version header on HTTP,
// and introduced security best practices.
//
// TRANSPORT
//
//	stdio:  ✅ fully supported
//	HTTP:   ✅ Streamable HTTP (POST with optional SSE streaming response;
//	        GET stream for server-to-client messages; MCP-Session-Id header
//	        for session management; HTTP DELETE to terminate session)
//
// FEATURES IMPLEMENTED
//
//	✅ initialize / initialized handshake
//	✅ capabilities in handshake request (roots: nil, sampling: nil)
//	✅ version negotiation (strict match required)
//	✅ MCP-Protocol-Version header on all HTTP requests (required by this spec)
//	✅ MCP-Session-Id header (receive from server, echo on requests)
//	✅ GET SSE stream for server-to-client messages (ping, listChanged)
//	✅ ping response on SSE stream
//	✅ session termination via HTTP DELETE on close
//	✅ request cancel via cancel notification
//	✅ audio content type (handled by tool_adapter.go convertToolContent)
//	✅ resource_link content type (handled by tool_adapter.go convertToolContent)
//	✅ tool annotations (handled by tool_adapter.go formatAnnotations)
//	✅ ping response on stdio (handled by StdioTransport internally)
//
// FEATURES NOT IMPLEMENTED (relative to 2025-06-18 spec)
//
//	❌ roots list — ClientCapabilities.roots is nil (intentional)
//	❌ sampling — ClientCapabilities.sampling is nil (intentional)
//	❌ experimental capabilities — not declared
//	❌ elicitation — ClientCapabilities.elicitation is nil; servers
//	   should not send elicit requests (intentional)
//	❌ completions capability — not declared
//	❌ logging — server may send logging notifications; silently discarded
//	❌ structured tool output — the `structuredContent` field is parsed into
//	   the result and never read: a tool result's content comes from its
//	   `content` blocks alone, so a server that returns only structured
//	   content gives the agent an empty result
//	❌ SSE stream resumability / Last-Event-ID — GET stream is not
//	   resumed on disconnection; client re-establishes on reconnect
//	❌ progress notifications — progressToken is never set; incoming
//	   progress notifications are silently discarded
//
// SHARED FEATURES (not in adapter, handled at other layers)
//
//	✅ OAuth 2.1 authorization + security best practices — handled by
//	   internal/mcp/auth, same for all Streamable HTTP versions
//	   (2025-03-26 and later)
//
// REMOVED FROM SPEC (relative to 2025-03-26)
//
//	⚠️ JSON-RPC batch — existed in 2025-03-26, removed in this version
//	   (PR #416). Not supported by the transport layer; each JSON-RPC
//	   message is sent as a separate HTTP POST.
type AdapterV20250618 struct {
	// sessionID is the Mcp-Session-Id received from the server during
	// initialization. It is sent on all subsequent requests. An atomic pointer
	// because a response can assign it on a request goroutine while the GET
	// stream's ping reply or Close reads it on another.
	sessionID atomic.Pointer[string]

	// httpClient and endpointURL are used to send session termination
	// DELETE and to respond to server-to-client requests (ping).
	httpClient  *http.Client
	endpointURL string

	// auth presents this connection's credential on the two requests the
	// adapter sends itself — the reply to a server request, and the session
	// DELETE on close. They go to the same protected endpoint as everything the
	// transport sends, so they carry the same credential; installed by
	// OnTransportReady, nil when there is no provider to ask.
	auth func(context.Context, *http.Request) error

	// getSSECancel cancels the GET SSE stream context.
	getSSECancel context.CancelFunc
	// getSSEClose terminates the GET SSE stream by closing its response body.
	getSSEClose func()
	// getSSEClosed is closed when the GET SSE goroutine exits.
	getSSEClosed chan struct{}
	getSSEMu     sync.Mutex
}

// NewAdapterV20250618 creates a new adapter for the 2025-06-18 protocol.
func NewAdapterV20250618() *AdapterV20250618 {
	return &AdapterV20250618{
		getSSEClosed: make(chan struct{}),
	}
}

// sessionIDValue reads the session id assigned by the server, or "".
func (a *AdapterV20250618) sessionIDValue() string {
	if p := a.sessionID.Load(); p != nil {
		return *p
	}
	return ""
}

// ProtocolVersion returns "2025-06-18".
func (a *AdapterV20250618) ProtocolVersion() string {
	return protocolVersion20250618
}

// Handshake performs the 2025-06-18 initialize/initialized handshake.
func (a *AdapterV20250618) Handshake(ctx context.Context, c *Client) (string, error) {
	initResult, err := c.sendRequest(ctx, methodInitialize, InitializeRequest{
		ProtocolVersion: a.ProtocolVersion(),
		Capabilities: ClientCapabilities{
			Roots:    nil,
			Sampling: nil,
		},
		ClientInfo: ImplementationInfo{
			Name:    "alayacore",
			Version: version.Version,
		},
	})
	if err != nil {
		return "", err
	}

	var result InitializeResult
	if err := json.Unmarshal(initResult, &result); err != nil {
		return "", fmt.Errorf("parse initialize result: %w", err)
	}

	if result.ProtocolVersion != a.ProtocolVersion() {
		return "", fmt.Errorf("protocol version mismatch: server returned %q, configured %q",
			result.ProtocolVersion, a.ProtocolVersion())
	}

	c.capabilities = result.Capabilities
	c.serverInfo = result.ServerInfo
	c.instructions = result.Instructions

	if err := c.sendNotification(ctx, methodNotificationsInitialized, nil); err != nil {
		// Not fatal: Send fails both when the notification could not be
		// delivered and when the server answered it with a status the
		// transport does not expect (202). A connection that really broke
		// reports itself on the tools/list that follows, with this server's
		// name — this line is what keeps the reason from being lost.
		c.debugf("MCP: %q: initialized notification not delivered: %v", c.Name(), err)
	}

	return result.ProtocolVersion, nil
}

// BuildRequestMeta returns nil — 2025-06-18 does not require structured _meta.
func (a *AdapterV20250618) BuildRequestMeta(_ *Client) any {
	return nil
}

// ValidateResult returns nil — 2025-06-18 has no resultType field requirement.
func (a *AdapterV20250618) ValidateResult(_ string, _ json.RawMessage) error {
	return nil
}

// CancelByNotification returns true — 2025-06-18 uses cancellation notification.
func (a *AdapterV20250618) CancelByNotification(Transport) bool { return true }

// ServerRequestHandler handles a server-to-client request on an SSE stream
// (ping in 2025-06-18). Responds to ping, rejects unknown methods.
// Uses the provided ctx (tied to transport lifetime) for the outbound HTTP POST.
func (a *AdapterV20250618) ServerRequestHandler(ctx context.Context, id requestID, method string) error {
	if a.httpClient == nil || a.endpointURL == "" {
		return nil // no HTTP configuration: nothing to reply with, nothing to report
	}

	// Cap to 10s but respect transport shutdown via ctx.
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	resp := jsonrpcResponse{
		JSONRPC: jsonrpcVersion,
		ID:      id,
		Error:   &jsonrpcError{Code: -32601, Message: "Method not found: " + method},
	}
	if method == methodPing {
		resp.Error = nil
		resp.Result = json.RawMessage(`{}`)
	}

	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}

	httpReq, err := http.NewRequestWithContext(reqCtx, "POST", a.endpointURL, strings.NewReader(string(data)))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	httpReq.Header.Set("MCP-Protocol-Version", a.ProtocolVersion())
	if sid := a.sessionIDValue(); sid != "" {
		httpReq.Header.Set("MCP-Session-Id", sid)
	}
	if a.auth != nil {
		if authErr := a.auth(reqCtx, httpReq); authErr != nil {
			return authErr
		}
	}

	r, err := a.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	// Drain before closing, as the transport's Send does, so the connection can
	// be reused. Anything but a 2xx means the reply may not have landed: the
	// spec asks for 202, and reporting it here is the only trace it leaves.
	_, _ = io.Copy(io.Discard, r.Body)
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		return fmt.Errorf("server answered a reply with status %d", r.StatusCode)
	}
	return nil
}

// EnrichRequest adds MCP-Protocol-Version and (if assigned) MCP-Session-Id
// headers to the outgoing HTTP request.
func (a *AdapterV20250618) EnrichRequest(req *http.Request, _ string, _ json.RawMessage) {
	req.Header.Set("MCP-Protocol-Version", a.ProtocolVersion())
	if sid := a.sessionIDValue(); sid != "" {
		req.Header.Set("MCP-Session-Id", sid)
	}
}

// SetToolHeaderMappings is a no-op — 2025-06-18 does not use Mcp-Param headers.
func (a *AdapterV20250618) SetToolHeaderMappings(_ []Tool) {}

// HandleResponseHeaders extracts MCP-Session-Id from the response headers.
func (a *AdapterV20250618) HandleResponseHeaders(resp *http.Response) {
	if sid := resp.Header.Get("MCP-Session-Id"); sid != "" {
		a.sessionID.Store(&sid)
	}
}

// OnTransportReady starts the GET SSE stream for server-to-client messages.
func (a *AdapterV20250618) OnTransportReady(ctx context.Context, transport *HTTPTransport) error {
	a.getSSEMu.Lock()
	defer a.getSSEMu.Unlock()

	select {
	case <-a.getSSEClosed:
		a.getSSEClosed = make(chan struct{})
	default:
	}

	select {
	case <-transport.Done():
		return io.ErrClosedPipe
	default:
	}

	getCtx, cancel := context.WithCancel(ctx)
	a.getSSECancel = cancel

	a.httpClient = transport.httpClient
	a.endpointURL = transport.endpointURL
	a.auth = transport.setAuthHeader

	closeFn, err := transport.StartGETStream(getCtx)
	if err != nil {
		cancel()
		a.getSSECancel = nil
		return err
	}
	a.getSSEClose = closeFn

	return nil
}

// OnClose terminates the session and cleans up the GET stream.
func (a *AdapterV20250618) OnClose(ctx context.Context) {
	a.getSSEMu.Lock()
	defer a.getSSEMu.Unlock()

	if a.getSSECancel != nil {
		a.getSSECancel()
		a.getSSECancel = nil
	}
	if a.getSSEClose != nil {
		a.getSSEClose()
		a.getSSEClose = nil
	}
	close(a.getSSEClosed)

	a.sendSessionDelete(ctx)
}

// sendSessionDelete sends an HTTP DELETE to terminate the session.
func (a *AdapterV20250618) sendSessionDelete(ctx context.Context) {
	sid := a.sessionIDValue()
	if sid == "" || a.httpClient == nil {
		return
	}

	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodDelete, a.endpointURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("MCP-Protocol-Version", a.ProtocolVersion())
	req.Header.Set("MCP-Session-Id", sid)
	if a.auth != nil {
		if authErr := a.auth(reqCtx, req); authErr != nil {
			return
		}
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return
	}
	resp.Body.Close()
}

// ValidateConfig accepts both transports this revision defines.
func (a *AdapterV20250618) ValidateConfig(*ServerConfig) error { return nil }

// AnswersServerRequests: this revision still has server-to-client requests
// (ping), and the client answers them.
func (a *AdapterV20250618) AnswersServerRequests() bool { return true }

// ResourceIndicator returns "" — RFC 8707 resource indicators arrived with
// 2026-07-28, and a server on this revision does not expect the parameter.
func (a *AdapterV20250618) ResourceIndicator(string) string { return "" }

// PrepareTools passes the tools through: this revision mirrors no parameter
// into a header, so there is nothing to parse or reject.
func (a *AdapterV20250618) PrepareTools(_ *Client, tools []Tool) []Tool { return tools }

// StartPush does nothing: notifications arrive without being asked for at this
// revision — on the shared stdio channel, or on the HTTP GET stream this
// adapter opens itself in OnTransportReady.
func (a *AdapterV20250618) StartPush(context.Context, *Client) error { return nil }
