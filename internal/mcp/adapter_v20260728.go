package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/alayacore/alayacore/internal/version"
)

// AdapterV20260728 implements the MCP 2026-07-28 protocol (RC).
//
// This version is stateless — no initialize/initialized handshake, no session,
// no GET stream. Version identity, client info, and capabilities are carried
// in the _meta field of every request.
//
// TRANSPORT
//
//	stdio:  ✅ fully supported
//	HTTP:   ✅ Streamable HTTP (POST with optional SSE streaming response;
//	        Mcp-Method, Mcp-Name, Mcp-Param-{Name} headers on HTTP POST;
//	        no session, no GET stream, no HTTP DELETE)
//
// FEATURES IMPLEMENTED
//
//	✅ server/discover handshake (advertise supported versions)
//	✅ version negotiation via server/discover response
//	✅ _meta on every request (io.modelcontextprotocol/protocolVersion,
//	   io.modelcontextprotocol/clientInfo,
//	   io.modelcontextprotocol/clientCapabilities)
//	✅ resultType validation ("complete", and "input_required" where the spec
//	   defines it — tools/call, resources/read, prompts/get)
//	✅ MCP-Protocol-Version header on all HTTP requests
//	✅ Mcp-Method header (mirrors JSON-RPC method name)
//	✅ Mcp-Name header (mirrors resource/tool/prompt name for
//	   tools/call, resources/read, prompts/get)
//	✅ Mcp-Param-{Name} headers (from x-mcp-header tool annotations)
//	✅ request cancel via cancel notification — fallback for stdio;
//	   HTTP uses transport-level cancellation
//	✅ audio content type (handled by tool_adapter.go convertToolContent)
//	✅ resource_link content type (handled by tool_adapter.go convertToolContent)
//	✅ tool annotations (handled by tool_adapter.go formatAnnotations)
//	✅ -32022 / -32021 — the versions a server accepts and the capability
//	   it requires are named in the error the user sees (rpc_errors.go)
//	✅ -32020 is reported as the server's refusal, without a recovery
//	   attempt (see below)
//
// FEATURES NOT IMPLEMENTED (relative to 2026-07-28 spec)
//
//	❌ ping — removed from the 2026-07-28 spec entirely. alayacore keeps
//	   the stdio transport's ping responder for legacy protocol versions
//	   (2024-11-05 … 2025-11-25) where ping is still a valid method; it is
//	   never used for 2026-07-28 connections.
//
// FEATURES NOT IMPLEMENTED (relative to 2026-07-28-RC spec)
//
//	❌ MRTR input requests — an InputRequiredResult that asks for elicitation,
//	   sampling, or roots is refused: this client declares none of those
//	   capabilities, so a conforming server cannot ask. The state-only form
//	   (replay the request carrying the requestState handed back) is
//	   implemented in Client.CallTool.
//	✅ subscriptions/listen — opened after the handshake for the list types
//	   the server declared listChanged for (subscriptions.go). Subscribed to
//	   for change detection only: a notification marks the server stale and is
//	   reported as an error, because the lists were frozen at startup
//	✅ notifications/subscriptions/acknowledged — the granted subset is compared
//	   with what was asked for, and a type the server declined is reported: the
//	   session would otherwise wait for a change notification that cannot come
//	❌ caching (ttlMs, cacheScope) — list results are not cached;
//	   ttlMs and cacheScope fields in responses are ignored
//	❌ Extensions — ClientCapabilities.extensions is nil; optional
//	   extensions beyond core protocol are not declared
//	❌ OpenTelemetry trace context (traceparent, tracestate,
//	   baggage in _meta) — not propagated
//	❌ -32020 HeaderMismatch recovery — the refusal reaches the caller,
//	   but the tools/list re-read the spec asks for before retrying is
//	   not done
//	❌ tasks extension — moved out of core protocol; not implemented
//	❌ elicitation — merged into MRTR; not implemented
//	❌ progress notifications — progressToken is never set; incoming
//	   progress notifications are silently discarded
//
// DEPRECATED FEATURES (spec-deprecated, intentionally not implemented)
//
//	⚠️ roots — deprecated in 2026-07-28 spec; not implemented
//	⚠️ sampling — deprecated in 2026-07-28 spec; not implemented
//	⚠️ logging — deprecated in 2026-07-28 spec; server notifications
//	   are silently discarded
//
// SHARED FEATURES (not in adapter, handled at other layers)
//
//	✅ OAuth 2.1 authorization — handled by internal/mcp/auth, same for
//	   all Streamable HTTP versions
type AdapterV20260728 struct {
	// toolHeaderMappings caches x-mcp-header annotations from the last
	// ListTools response, keyed by tool name. Used in EnrichRequest to
	// inject Mcp-Param-{Name} headers.
	toolHeaderMappings map[string][]HeaderMapping
}

// NewAdapterV20260728 creates a new adapter for the 2026-07-28 protocol.
func NewAdapterV20260728() *AdapterV20260728 {
	return &AdapterV20260728{
		toolHeaderMappings: make(map[string][]HeaderMapping),
	}
}

// ProtocolVersion returns "2026-07-28".
func (a *AdapterV20260728) ProtocolVersion() string {
	return protocolVersion20260728
}

// Handshake performs the 2026-07-28 server/discover handshake.
func (a *AdapterV20260728) Handshake(ctx context.Context, c *Client) (string, error) {
	result, err := c.sendRequest(ctx, methodDiscover, nil)
	if err != nil {
		return "", err
	}

	var discover DiscoverResult
	if err := json.Unmarshal(result, &discover); err != nil {
		return "", fmt.Errorf("parse server/discover result: %w", err)
	}

	c.capabilities = discover.Capabilities
	c.instructions = discover.Instructions

	// Per the 2026-07-28 spec, the server identity is carried in
	// result._meta.io.modelcontextprotocol/serverInfo (SHOULD) — there is
	// no top-level serverInfo field in DiscoverResult. Parse it when
	// present.
	c.serverInfo = discover.ServerInfo // legacy servers may still send it top-level
	if raw, ok := discover.Meta["io.modelcontextprotocol/serverInfo"]; ok {
		var si ImplementationInfo
		if err := json.Unmarshal(raw, &si); err == nil {
			c.serverInfo = si
		}
	}

	preferred := a.ProtocolVersion()
	for _, v := range discover.SupportedVersions {
		if v == preferred {
			return v, nil
		}
	}
	return "", fmt.Errorf("protocol version mismatch: %s",
		versionMismatchAdvice(preferred, discover.SupportedVersions))
}

// BuildRequestMeta returns a structured RequestMetaObject for the
// 2026-07-28+ protocol. Every request must carry _meta with the
// protocol version, client identity, and capabilities.
func (a *AdapterV20260728) BuildRequestMeta(_ *Client) any {
	return &RequestMetaObject{
		ProtocolVersion: a.ProtocolVersion(),
		ClientInfo: &ImplementationInfo{
			Name:    "alayacore",
			Version: version.Version,
		},
		ClientCapabilities: &ClientCapabilities{
			Roots:       nil,
			Sampling:    nil,
			Elicitation: nil,
			Extensions:  nil,
		},
	}
}

// ValidateResult checks the resultType field required by 2026-07-28+.
// resultType must be "complete" or absent (for backward compat with
// 2025-11-25 servers). "input_required" is only defined for the three methods
// MRTR names, and the caller of each decides whether it can act on it.
func (a *AdapterV20260728) ValidateResult(method string, result json.RawMessage) error {
	var rt struct {
		ResultType string `json:"resultType"`
	}
	if err := json.Unmarshal(result, &rt); err != nil || rt.ResultType == "" {
		return nil // absent = "complete" (backward compat)
	}

	switch rt.ResultType {
	case resultTypeComplete:
		return nil
	case resultTypeInputRequired:
		switch method {
		case methodCallTool, methodReadResource, methodGetPrompt:
			return nil
		}
		return fmt.Errorf("%s: server returned resultType %q, which this method does not define",
			method, rt.ResultType)
	default:
		return fmt.Errorf("%s: unrecognized resultType %q", method, rt.ResultType)
	}
}

// SetToolHeaderMappings caches tool header mappings for Mcp-Param-{Name}
// injection. Called by Client.ListTools after fetching tool definitions.
func (a *AdapterV20260728) SetToolHeaderMappings(tools []Tool) {
	a.toolHeaderMappings = make(map[string][]HeaderMapping, len(tools))
	for i := range tools {
		if len(tools[i].HeaderMappings) > 0 {
			m := make([]HeaderMapping, len(tools[i].HeaderMappings))
			copy(m, tools[i].HeaderMappings)
			a.toolHeaderMappings[tools[i].Name] = m
		}
	}
}

// EnrichRequest adds version-specific HTTP headers required by 2026-07-28:
//   - MCP-Protocol-Version (required on all requests)
//   - Mcp-Method (required on all POST requests)
//   - Mcp-Name (required for tools/call, resources/read, prompts/get)
//   - Mcp-Param-{Name} (required when tool has x-mcp-header annotations)
func (a *AdapterV20260728) EnrichRequest(req *http.Request, method string, params json.RawMessage) {
	req.Header.Set("MCP-Protocol-Version", a.ProtocolVersion())

	if method == "" {
		// GET request (2025-11-25 GET stream adapter compatibility).
		return
	}

	// Mcp-Method: mirror the JSON-RPC method.
	req.Header.Set("Mcp-Method", method)

	// Mcp-Name: mirror the resource/tool/prompt name for specific methods.
	// Values that cannot be safely represented as a plain ASCII header
	// value MUST use the Base64 sentinel format (=?base64?...?=).
	if name := extractMcpName(method, params); name != "" {
		encoded, _, _ := encodeHeaderValue(name, schemaTypeString)
		req.Header.Set("Mcp-Name", encoded)
	}

	// Mcp-Param-{Name}: mirror x-mcp-header annotated parameters.
	if method == methodCallTool && len(a.toolHeaderMappings) > 0 {
		a.injectParamHeaders(req, params)
	}
}

// injectParamHeaders reads the tool name and arguments from a tools/call
// params body and injects Mcp-Param-{Name} headers for any annotated
// parameters that have values in the arguments.
func (a *AdapterV20260728) injectParamHeaders(req *http.Request, params json.RawMessage) {
	var callReq struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &callReq); err != nil || callReq.Name == "" {
		return
	}

	mappings, ok := a.toolHeaderMappings[callReq.Name]
	if !ok || len(mappings) == 0 {
		return
	}

	headers := buildToolHeadersFromMappings(mappings, callReq.Arguments)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
}

// extractMcpName extracts the resource or tool name from JSON-RPC params
// for the Mcp-Name header. Only applies to tools/call, resources/read,
// and prompts/get methods.
func extractMcpName(method string, params json.RawMessage) string {
	switch method {
	case methodCallTool, methodReadResource, methodGetPrompt:
	default:
		return ""
	}

	var fields struct {
		Name string `json:"name"`
		URI  string `json:"uri"`
	}
	if err := json.Unmarshal(params, &fields); err != nil {
		return ""
	}
	if fields.Name != "" {
		return fields.Name
	}
	return fields.URI
}

// buildToolHeadersFromMappings constructs Mcp-Param-{Name} headers from
// tool header mappings and call arguments.
func buildToolHeadersFromMappings(mappings []HeaderMapping, args json.RawMessage) map[string]string {
	if len(args) == 0 || len(mappings) == 0 {
		return nil
	}

	var argsMap map[string]any
	if err := json.Unmarshal(args, &argsMap); err != nil {
		return nil
	}

	headers := make(map[string]string, len(mappings))
	for _, m := range mappings {
		value, found := resolveNestedValue(argsMap, m.ParamPath)
		if !found || value == nil {
			continue
		}
		// mirrored, not "encoded != """ — an empty string is a value the
		// server must see, or it rejects the request for a missing header.
		encoded, _, mirrored := encodeHeaderValue(value, m.ParamType)
		if !mirrored {
			continue
		}
		headers["Mcp-Param-"+m.HeaderName] = encoded
	}

	if len(headers) == 0 {
		return nil
	}
	return headers
}

// HandleResponseHeaders is a no-op — 2026-07-28 has no session concept.
func (a *AdapterV20260728) HandleResponseHeaders(_ *http.Response) {}

// CancelByNotification: on HTTP this revision cancels by closing the response
// stream, and no message is sent; on stdio there is no stream to close, so the
// notification is still the mechanism.
func (a *AdapterV20260728) CancelByNotification(tp Transport) bool {
	_, onHTTP := tp.(*HTTPTransport)
	return !onHTTP
}

// ServerRequestHandler is a no-op — 2026-07-28 has no server-to-client
// requests on SSE streams (MRTR replaces them).
func (a *AdapterV20260728) ServerRequestHandler(_ context.Context, _ requestID, _ string) error {
	return nil
}

// OnTransportReady is a no-op — 2026-07-28 has no GET stream.
func (a *AdapterV20260728) OnTransportReady(_ context.Context, _ *HTTPTransport) error {
	return nil
}

// OnClose is a no-op — 2026-07-28 has no session to terminate.
func (a *AdapterV20260728) OnClose(_ context.Context) {}

// ValidateConfig accepts both transports this revision defines.
func (a *AdapterV20260728) ValidateConfig(*ServerConfig) error { return nil }

// AnswersServerRequests returns false: this revision removed server-to-client
// requests, and the client must not write a JSON-RPC response on it.
func (a *AdapterV20260728) AnswersServerRequests() bool { return false }

// ResourceIndicator returns the canonical MCP server URL, which RFC 8707 makes
// a MUST on both the authorization and the token request for this revision.
func (a *AdapterV20260728) ResourceIndicator(serverURL string) string { return serverURL }

// PrepareTools mirrors x-mcp-header annotated parameters and drops the tool
// definitions whose annotations break the rules.
//
// Which rules apply is the transport's business as much as the revision's: the
// headers only exist on Streamable HTTP, and the spec lets other transports
// ignore the annotations entirely. So this is where the two halves meet, and
// why it is a method on this revision rather than a helper in the client.
func (a *AdapterV20260728) PrepareTools(c *Client, tools []Tool) []Tool {
	if _, onHTTP := c.loadTransport().(*HTTPTransport); !onHTTP {
		return tools
	}

	valid := make([]Tool, 0, len(tools))
	for i := range tools {
		t := &tools[i]
		t.HeaderMappings = parseHeaderMappings(t.InputSchema)
		if err := validateXMcpHeaderAnnotations(t.InputSchema); err != nil {
			// A single malformed definition must not cost the working ones, and
			// the reason has to survive somewhere: the tool is dropped from the
			// result, so the log is the only place left to say why.
			c.debugf("MCP: rejecting tool %q: %v", t.Name, err)
			continue
		}
		valid = append(valid, *t)
	}

	a.SetToolHeaderMappings(valid)
	return valid
}

// StartPush opens the notification stream this revision requires the client to
// ask for. A server here MUST NOT send a type the client did not subscribe to,
// so without this request a session holds the view it froze at startup and can
// never learn it went stale.
//
// The stream is only a change detector: a notification marks the server stale
// and is reported as an error, because the lists are frozen into the prompt and
// the tool array for the life of the session.
func (a *AdapterV20260728) StartPush(ctx context.Context, c *Client) error {
	filter := a.listenFilter(c)
	if !filter.any() {
		return nil
	}

	lt, ok := c.loadTransport().(listenTransport)
	if !ok {
		return fmt.Errorf("transport cannot carry subscriptions/listen")
	}

	c.setRequestedFilter(filter)

	req, err := c.buildRequest(requestID(fmt.Sprintf("listen-%d", c.reqID.Add(1))),
		methodSubscriptionsListen, subscriptionListenParams{Notifications: filter})
	if err != nil {
		return fmt.Errorf("subscriptions/listen request: %w", err)
	}

	// The id matters after the send: on stdio the server ends this subscription
	// by canceling it, and that is how the end is recognized.
	c.setListenRequest(req.ID)

	return lt.Listen(ctx, req, func() {
		// HTTP: the stream itself ended. On stdio the same news arrives as a
		// cancellation, which noteSubscriptionCancelled handles; whichever
		// arrives first is the one that reports.
		c.reportSubscriptionEnded("")
	})
}

// listenFilter builds what to subscribe to from what the server advertised. A
// server that does not declare listChanged for a list will never send that
// notification, so asking for it would only invite a refusal.
func (a *AdapterV20260728) listenFilter(c *Client) SubscriptionFilter {
	return SubscriptionFilter{
		ToolsListChanged:     c.capabilities.Tools != nil && c.capabilities.Tools.ListChanged,
		PromptsListChanged:   c.capabilities.Prompts != nil && c.capabilities.Prompts.ListChanged,
		ResourcesListChanged: c.capabilities.Resources != nil && c.capabilities.Resources.ListChanged,
	}
}

// ---- subscriptions/listen (2026-07-28) ----
//
// This revision replaced the HTTP GET endpoint and resources/subscribe with one
// long-lived request whose response stream carries the change notifications the
// client opts in to. It also made opting in a condition: a server MUST NOT send
// a notification type the client did not ask for, which is why StartPush exists
// at all.
//
// The request shape lives here rather than in a shared file because only this
// revision has it. A later revision that keeps it will copy these declarations
// into its own file — duplication is the accepted cost of every revision
// stating its own protocol.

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

// methodNotificationsSubscriptionsAcknowledged is the first notification on a
// subscription stream: what the server agreed to report.
const methodNotificationsSubscriptionsAcknowledged = "notifications/subscriptions/acknowledged"

// subscriptionAck is the body of that notification.
type subscriptionAck struct {
	Notifications SubscriptionFilter `json:"notifications"`
}

// subscriptionListenParams is the body of a subscriptions/listen request.
type subscriptionListenParams struct {
	Notifications SubscriptionFilter `json:"notifications"`
}

// listenTransport is implemented by transports that can carry a server-pushed
// stream. Listen returns once the stream is open (or fails to open); whatever
// arrives on it is dispatched like any other server message.
//
// onEnd, when not nil, is called once if the stream ends while the transport is
// still open — the notifications stopped, and nothing else will say so. A stream
// that ends because the transport is closing is not reported: that is us.
//
// Stated here, next to the only revision that asks for one, rather than as a
// general transport capability.
type listenTransport interface {
	Listen(ctx context.Context, req jsonrpcRequest, onEnd func()) error
}
