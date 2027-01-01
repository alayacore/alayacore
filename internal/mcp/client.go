package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alayacore/alayacore/internal/debug"
	"github.com/alayacore/alayacore/internal/mcp/auth"
)

// ClientState represents the state of an MCP client connection.
type ClientState int

const (
	StateDisconnected ClientState = iota
	StateConnecting
	StateInitializing
	StateReady
	StateFailed
	StateStale // a cached list (tools/resources/prompts) changed, needs restart
)

// Client manages a connection to a single MCP server.
//
// CONCURRENCY MODEL:
//   - transport: guarded by transportMu, read by every request and replaced by
//     a reconnect — see the field
//   - closeDone: atomic.Bool — Close() and monitor atomically claim the right
//     to close closedCh via Swap(true). Only one succeeds, no mutex needed.
//   - state: atomic.Int32 — CAS for safe state transitions
//   - staleReason: atomic.Pointer[string] — written by MarkStale on the
//     transport's read-loop goroutine, read by stateError on request
//     goroutines; a plain field here would be a data race.
//
// A dedicated monitor goroutine watches transport.Done(). If the transport
// dies unexpectedly (process crash, connection drop), it transitions the
// client to StateFailed and signals it via closedCh.
//
// There is no Reconnect — if a server dies, the client stays failed.
// The caller should create a new Client if it needs to reconnect.
//
// The closed channel (closedCh) is NOT replaced after creation — it is
// closed once, either by Close() or by the monitor on unexpected death.
type Client struct {
	config     ServerConfig
	tokenStore auth.TokenStore

	// transportMu guards transport, which every request reads and a reconnect
	// replaces — including with nil. It is not an atomic.Value: that cannot
	// hold the nil that clearing the slot needs (storing it panics) and it
	// demands one concrete type for the life of the value.
	transportMu sync.RWMutex
	transport   Transport // nil before the first Connect and after resetState

	// debugWriter is this server's log, and it outlives any one transport: a
	// reconnect builds a new transport, and the log is the server's conversation
	// across the whole run rather than one connection's. Opened by debugLog.
	debugWriter io.WriteCloser

	state atomic.Int32 // stores ClientState as int32

	// adapter handles protocol-version-specific behavior
	// (handshake, _meta injection, and HTTP transport hooks).
	adapter Adapter

	// Server capabilities reported during initialization.
	capabilities ServerCapabilities
	serverInfo   ImplementationInfo
	instructions string

	// staleReason is the reason the server was marked stale. It is written by
	// MarkStale, which runs on the transport's read-loop goroutine when a
	// *_list_changed notification arrives, and read by stateError from whatever
	// goroutine is making a request — so it is held in an atomic pointer rather
	// than a plain field.
	staleReason atomic.Pointer[string]

	// staleReported is set by the first MarkStale, so the user is told once
	// however many notifications follow.
	staleReported atomic.Bool

	// noticeSink carries reports to the session. Written once by the Manager
	// before the client connects, read from the transport's goroutines.
	noticeSink func(Notice)

	// requestedFilter is what StartPush asked the server to report, so the
	// acknowledgement can be held against it. Written once before the stream
	// opens, read from the transport's read loop.
	requestedFilter atomic.Pointer[SubscriptionFilter]

	// listenRequest is the id of the subscriptions/listen request. On stdio the
	// server ends the subscription by canceling that request, which is the only
	// way the stream's end is signaled there — there is no response stream to
	// close.
	listenRequest atomic.Pointer[requestID]

	// subscriptionEnded is set by whichever path notices first, so the end of
	// the alarm is reported once however it was discovered.
	subscriptionEnded atomic.Bool

	// Request ID counter.
	reqID atomic.Int32

	// closeDone is set to true when the client is shut down.
	closeDone atomic.Bool
	closedCh  chan struct{}
}

// NewClient creates a new MCP client. Call Connect() to establish the connection.
func NewClient(config ServerConfig) *Client {
	return &Client{
		config:     config,
		tokenStore: config.TokenStore,
		closedCh:   make(chan struct{}),
	}
}

// Name returns the human-readable name of this server.
func (c *Client) Name() string {
	return c.config.Name
}

// State returns the current connection state.
func (c *Client) State() ClientState {
	return ClientState(c.state.Load())
}

// ServerInfo returns the server's implementation info from initialization.
func (c *Client) ServerInfo() ImplementationInfo {
	return c.serverInfo
}

// Instructions returns the server's instructions from initialization, if any.
func (c *Client) Instructions() string {
	return c.instructions
}

// Notice is a report about a server, made after initialization.
//
// Two things reach the user this way, and they are not the same severity. A
// stale view means the server is out of service for the rest of the session —
// what the agent froze no longer describes it, and only a restart re-reads it.
// Losing the change-notification stream means the opposite: the server still
// works, the session has just stopped being told whether it changed.
type Notice struct {
	// Server is the configuration name of the server it happened to.
	Server string

	// Text says what happened and what the way out is.
	Text string

	// Stale reports that the frozen view is no longer known to describe the
	// server, which takes it out of service. False means the server is still
	// usable and something the user should know about was lost.
	Stale bool
}

// setNoticeSink installs where post-initialization reports go. The Manager sets
// it when it builds the client; a client built on its own (tests) has no sink
// and reports nowhere, which is what having no session means.
func (c *Client) setNoticeSink(sink func(Notice)) {
	c.noticeSink = sink
}

// notify hands a report to the sink, if there is one.
func (c *Client) notify(n Notice) {
	if c.noticeSink != nil {
		c.noticeSink(n)
	}
}

// StartPush asks the server to report changes, for revisions that require
// asking.
//
// It is called once the session has read everything it will show — not when the
// connection is established — because a notification is meaningful only against
// a view that exists. Subscribing earlier opens a window where the server can
// announce a change while initialization is still fetching the lists: the
// announcement would then mark the client stale, and the fetch that follows
// would be refused by its own stale check, dropping a working server.
func (c *Client) StartPush(ctx context.Context) error {
	if c.adapter == nil {
		return nil
	}
	return c.adapter.StartPush(ctx, c)
}

// MarkStale marks the server as stale: a list the client caches (tools,
// resources, or prompts) changed, so it needs a restart. Called from the
// notification handler with the specific reason.
//
// The report goes out once. A server that keeps changing keeps sending
// notifications, and repeating the same error for each of them would bury the
// one fact the user needs: this server has to be re-read by a restart.
func (c *Client) MarkStale(reason string) {
	c.staleReason.Store(&reason)
	c.state.Store(int32(StateStale))
	if c.staleReported.CompareAndSwap(false, true) {
		c.notify(Notice{Server: c.config.Name, Text: reason, Stale: true})
	}
}

// Connect establishes the transport and performs MCP initialization.
//
//nolint:gocyclo // transport setup branches over adapter versions and init status
func (c *Client) Connect(ctx context.Context) error {
	if !c.state.CompareAndSwap(int32(StateDisconnected), int32(StateConnecting)) {
		return fmt.Errorf("already connecting")
	}
	defer func() {
		c.state.CompareAndSwap(int32(StateConnecting), int32(StateFailed))
		c.state.CompareAndSwap(int32(StateInitializing), int32(StateFailed))
	}()

	// proto-version is required — no default, and no fallback: the revisions
	// differ too much for a guess to be safe.
	adapter, err := newAdapter(c.config.ProtoVersion)
	if err != nil {
		return err
	}
	if verr := adapter.ValidateConfig(&c.config); verr != nil {
		return verr
	}
	c.adapter = adapter

	// The transport deliberately does not inherit Connect's context. It owns its
	// own process lifetime: a monitor goroutine is the sole caller of
	// cmd.Wait() (os/exec forbids concurrent Wait), and Close() performs the
	// ordered shutdown — stdin EOF, then SIGTERM, then SIGKILL. Making this
	// exec.CommandContext would add a second killer racing that sequence, and
	// exec would reap the child behind the monitor's back.
	transport, err := c.createTransport() //nolint:contextcheck // transport lifetime ≠ request lifetime; stdio_transport.go owns the process
	if err != nil {
		return err
	}

	// The revision decides whether the server may send requests at all.
	if st, ok := transport.(*StdioTransport); ok {
		st.SetServerRequestsAllowed(c.adapter.AnswersServerRequests())
	}

	// For authorization_code, try loading persisted token before skipping.
	if c.needsPersistedAuth() {
		transport.Close()
		return ErrNeedsAuth
	}

	c.setupAuth(transport)

	c.storeTransport(transport)
	c.setupNotificationHandler(transport)
	c.state.Store(int32(StateInitializing))

	// Negotiate protocol version using the configured adapter.
	// Attach adapter to HTTP transport before handshake so version headers
	// (MCP-Protocol-Version, etc.) are included on all requests.
	if ht, ok := transport.(*HTTPTransport); ok {
		if ha, ok := c.adapter.(HTTPAdapter); ok {
			ht.SetHTTPAdapter(ha)
		}
	}

	_, err = c.negotiateAndHandshake(ctx)
	if err != nil {
		// Close before reading the stderr tail: Close waits for the process
		// to exit, and cmd.Wait only returns once the child's stderr has
		// been fully copied, so the diagnostic is complete by then. Without
		// this a server that dies at startup reports only "EOF".
		transport.Close()
		return withStderrDetail(err, transport)
	}

	c.state.Store(int32(StateReady))

	// Let the adapter start version-specific resources (e.g. GET stream)
	// after the transport is ready. Only for HTTP transport; stdio doesn't
	// use OnTransportReady.
	if ht, ok := transport.(*HTTPTransport); ok {
		if ha, ok := c.adapter.(HTTPAdapter); ok {
			if err := ha.OnTransportReady(ctx, ht); err != nil {
				// Non-fatal — the client still works for tool calls via POST.
				c.debugf("MCP: OnTransportReady failed for %q: %v", c.config.Name, err)
			}
		}
	}

	c.startMonitor()
	return nil
}

// listAllPages is a generic pagination helper for MCP list methods.
func listAllPages[T any, P any](ctx context.Context, c *Client, op string, method string, extract func(*P) ([]T, string)) ([]T, error) {
	if c.State() != StateReady {
		return nil, fmt.Errorf("%q: %s: %w", c.config.Name, op, c.stateError(op))
	}

	type listParams struct {
		Cursor string `json:"cursor,omitempty"`
	}

	var all []T
	var cursor string

	for {
		var params any
		if cursor != "" {
			params = listParams{Cursor: cursor}
		}

		result, err := c.sendRequest(ctx, method, params)
		if err != nil {
			return nil, fmt.Errorf("%q: %s: %w", c.config.Name, op, err)
		}

		var page P
		if err := json.Unmarshal(result, &page); err != nil {
			return nil, fmt.Errorf("%q: %s: parse: %w", c.config.Name, op, err)
		}

		items, nextCursor := extract(&page)
		all = append(all, items...)

		if nextCursor == "" {
			break
		}
		cursor = nextCursor
	}

	return all, nil
}

// ListTools fetches the list of available tools from the server.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	tools, err := listAllPages(ctx, c, "list tools", methodListTools,
		func(p *ListToolsResult) ([]Tool, string) { return p.Tools, p.NextCursor })
	if err != nil {
		return nil, err
	}

	// What this revision, on this transport, requires of a tool definition.
	if c.adapter != nil {
		tools = c.adapter.PrepareTools(c, tools)
	}

	return tools, nil
}

// CallTool invokes a tool on the server and returns the result.
//
// A server using MRTR (2026-07-28) may answer with an InputRequiredResult
// instead of a result. When it carries no input requests, it is asking for the
// request to be replayed with the state it handed back, which this does once;
// when it carries input requests, it wants elicitation or sampling, which this
// client does not declare and cannot answer.
func (c *Client) CallTool(ctx context.Context, name string, arguments json.RawMessage) (*CallToolResult, error) {
	if c.State() != StateReady {
		return nil, fmt.Errorf("%q: call %s: %w", c.config.Name, name, c.stateError(name))
	}

	callResult, err := c.callToolOnce(ctx, name, arguments, "")
	if err != nil {
		return nil, fmt.Errorf("call %s on %q: %w", name, c.config.Name, err)
	}
	if callResult.ResultType != resultTypeInputRequired {
		return callResult, nil
	}

	if methods := callResult.requestedInputMethods(); len(methods) > 0 {
		return nil, fmt.Errorf("%q: call %s: server requested input this client cannot provide (%s): "+
			"alayacore declares no elicitation, sampling, or roots capability",
			c.config.Name, name, strings.Join(methods, ", "))
	}
	if callResult.RequestState == "" {
		// The spec requires at least one of the two fields; without either
		// there is nothing to replay and nothing to answer.
		return nil, fmt.Errorf("%q: call %s: server returned resultType %q with neither input requests nor request state",
			c.config.Name, name, resultTypeInputRequired)
	}

	// The retry is a new request with a new id, carrying the opaque state
	// verbatim: the client must not inspect or alter it.
	retried, err := c.callToolOnce(ctx, name, arguments, callResult.RequestState)
	if err != nil {
		return nil, fmt.Errorf("call %s on %q (retry with request state): %w", name, c.config.Name, err)
	}
	if retried.ResultType == resultTypeInputRequired {
		return nil, fmt.Errorf("%q: call %s: server asked for input again after the request state was replayed",
			c.config.Name, name)
	}
	return retried, nil
}

// callToolOnce sends one tools/call with the given request state (empty for the
// first attempt) and parses the result.
func (c *Client) callToolOnce(ctx context.Context, name string, arguments json.RawMessage, requestState string) (*CallToolResult, error) {
	result, err := c.sendRequest(ctx, methodCallTool, CallToolRequest{
		Name:         name,
		Arguments:    arguments,
		RequestState: requestState,
	})
	if err != nil {
		return nil, err
	}

	var callResult CallToolResult
	if err := json.Unmarshal(result, &callResult); err != nil {
		return nil, fmt.Errorf("parse tools/call result: %w", err)
	}
	return &callResult, nil
}

// HasTools returns true if the server advertised tool support.
func (c *Client) HasTools() bool {
	return c.capabilities.Tools != nil
}

// HasResources returns true if the server advertised resource support.
func (c *Client) HasResources() bool {
	return c.capabilities.Resources != nil
}

// ListResources fetches the list of available resources from the server.
func (c *Client) ListResources(ctx context.Context) ([]Resource, error) {
	return listAllPages(ctx, c, "list resources", methodListResources,
		func(p *ListResourcesResult) ([]Resource, string) { return p.Resources, p.NextCursor })
}

// ListResourceTemplates fetches the parameterized resources the server offers.
func (c *Client) ListResourceTemplates(ctx context.Context) ([]ResourceTemplate, error) {
	return listAllPages(ctx, c, "list resource templates", methodListResourceTemplates,
		func(p *ListResourceTemplatesResult) ([]ResourceTemplate, string) {
			return p.ResourceTemplates, p.NextCursor
		})
}

// ReadResource reads a resource by URI from the server.
func (c *Client) ReadResource(ctx context.Context, uri string) (*ReadResourceResult, error) {
	if c.State() != StateReady {
		return nil, fmt.Errorf("%q: read resource: %w", c.config.Name, c.stateError("read resource"))
	}

	result, err := c.sendRequest(ctx, methodReadResource, ReadResourceRequest{URI: uri})
	if err != nil {
		return nil, fmt.Errorf("read resource %q on %q: %w", uri, c.config.Name, err)
	}

	var readResult ReadResourceResult
	if err := json.Unmarshal(result, &readResult); err != nil {
		return nil, fmt.Errorf("parse resources/read result: %w", err)
	}
	// An InputRequiredResult carries no contents; returning it as an empty read
	// would look like a resource that is empty rather than one not yet served.
	if readResult.ResultType == resultTypeInputRequired {
		return nil, fmt.Errorf("%q: read resource %q: server requested additional input, "+
			"which this client cannot provide", c.config.Name, uri)
	}

	return &readResult, nil
}

// HasPrompts returns true if the server advertised prompt support.
func (c *Client) HasPrompts() bool {
	return c.capabilities.Prompts != nil
}

// ListPrompts fetches the list of available prompts from the server.
func (c *Client) ListPrompts(ctx context.Context) ([]Prompt, error) {
	return listAllPages(ctx, c, "list prompts", methodListPrompts,
		func(p *ListPromptsResult) ([]Prompt, string) { return p.Prompts, p.NextCursor })
}

// GetPrompt fetches a prompt by name with optional arguments.
func (c *Client) GetPrompt(ctx context.Context, name string, args map[string]string) (*GetPromptResult, error) {
	if c.State() != StateReady {
		return nil, fmt.Errorf("%q: get prompt: %w", c.config.Name, c.stateError("get prompt"))
	}

	result, err := c.sendRequest(ctx, methodGetPrompt, GetPromptRequest{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		return nil, fmt.Errorf("get prompt %q on %q: %w", name, c.config.Name, err)
	}

	var promptResult GetPromptResult
	if err := json.Unmarshal(result, &promptResult); err != nil {
		return nil, fmt.Errorf("parse prompts/get result: %w", err)
	}
	// Same as resources/read: an empty prompt is not what the server meant.
	if promptResult.ResultType == resultTypeInputRequired {
		return nil, fmt.Errorf("%q: get prompt %q: server requested additional input, "+
			"which this client cannot provide", c.config.Name, name)
	}

	return &promptResult, nil
}

// Close shuts down the client and its transport.
func (c *Client) Close() error {
	if !c.closeDone.Swap(true) {
		ch := c.closedCh
		close(ch)

		// Best effort: a short timeout for cleanup (e.g. session DELETE).
		if c.adapter != nil {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			c.adapter.OnClose(cleanupCtx)
		}

		var err error
		if tp := c.loadTransport(); tp != nil {
			err = tp.Close()
		}
		c.state.Store(int32(StateDisconnected))

		// After the transport, never before: a stdio server tees the child's
		// stderr into this log, and the child is gone by the time Close returns.
		if c.debugWriter != nil {
			if cerr := c.debugWriter.Close(); err == nil {
				err = cerr
			}
			c.debugWriter = nil
		}
		return err
	}
	return nil
}

// Done returns a channel that closes when the client is shut down.
func (c *Client) Done() <-chan struct{} {
	return c.closedCh
}

// createTransport creates a Transport based on the server config.
//
// The debug log is handed in rather than opened here: a reconnect builds a new
// transport, and a transport that opened its own log would open a second one for
// the same server — which is what an authorization_code server does, since it
// connects once to learn it needs auth and again once it has it.
func (c *Client) createTransport() (Transport, error) {
	log, err := c.debugLog()
	if err != nil {
		return nil, err
	}

	switch {
	case c.config.Command != "":
		t, err := NewStdioTransport(c.config.Command, c.config.Args, c.config.Env, log)
		if err != nil {
			return nil, fmt.Errorf("%w", err)
		}
		return t, nil
	case c.config.URL != "":
		return NewHTTPTransport(c.config.URL, log)
	default:
		return nil, fmt.Errorf("no command or URL specified")
	}
}

// debugLog opens this server's debug log, once, and returns it — nil when
// --debug-log is off.
//
// The client owns it and Close closes it: the log is one server's conversation
// for the life of the run, and a transport is one connection's. Never falling
// back to os.Stderr is debug.NewDebugWriter's rule — a caller that closed what it
// was handed would close the process's stderr.
func (c *Client) debugLog() (io.Writer, error) {
	if c.debugWriter != nil {
		return c.debugWriter, nil
	}
	if c.config.DebugDir == "" {
		return nil, nil
	}
	dw, err := debug.NewDebugWriter(c.config.DebugDir, "alayacore-debug-mcp")
	if err != nil {
		return nil, err
	}
	c.debugWriter = dw
	fmt.Fprintf(dw, "MCP debug log started for: %s\n", c.target())
	return c.debugWriter, nil
}

// target names what this server is, for the log's opening line: the command it
// runs or the endpoint it reaches.
func (c *Client) target() string {
	if c.config.Command != "" {
		return strings.Join(append([]string{c.config.Command}, c.config.Args...), " ")
	}
	return c.config.URL
}

// usesAuthorizationCode reports whether this server authorizes through an OAuth
// authorization code flow, i.e. whether connecting may require the user.
func (c *Client) usesAuthorizationCode() bool {
	return c.config.Auth != nil && c.config.Auth.Type == AuthTypeAuthorizationCode
}

// loadPersistedToken loads the token cached for this server, provided it was
// issued by the authorization server this server currently points at.
//
// The issuer is part of the check, not a refinement of it: credentials belong
// to the authorization server that issued them, so a token — and the client id
// stored beside it — must not be presented to a different one, nor to one it
// cannot be shown to belong to.
//
// Returns true only when a usable token was loaded into the config.
func (c *Client) loadPersistedToken(issuer string) bool {
	if !c.usesAuthorizationCode() || c.tokenStore == nil {
		return false
	}

	loaded, err := c.tokenStore.LoadToken(c.config.Name)
	if err != nil {
		// Treated as "no token": the interactive flow that follows is the only
		// way back, and it recovers. It recovers by asking the user to
		// authorize again though, and every start from now on, so the reason
		// belongs where that prompt will be investigated.
		c.debugf("MCP: %q: token cache unreadable, re-authorizing: %v", c.Name(), err)
		return false
	}
	if loaded == nil {
		return false
	}

	if loaded.Issuer != issuer {
		// Deleted, not merely ignored: a token file that can never be used again
		// would otherwise be re-read and re-rejected on every start, and the
		// user would never learn why they keep being asked to authorize.
		if delErr := c.tokenStore.DeleteToken(c.config.Name); delErr != nil {
			c.debugf("MCP: %q: could not discard the token from issuer %q: %v", c.Name(), loaded.Issuer, delErr)
		}
		return false
	}

	if !loaded.Valid() && loaded.RefreshToken == "" {
		return false
	}

	c.config.Auth.obtainedToken = loaded
	return true
}

// needsPersistedAuth reports whether this server authorizes through OAuth and
// no usable credential has been obtained yet — the state Connect refuses to
// proceed from, and the one the initializer answers by running the flow.
func (c *Client) needsPersistedAuth() bool {
	if !c.usesAuthorizationCode() || c.config.Auth.obtainedToken != nil {
		return false
	}
	if c.tokenStore == nil {
		return true
	}
	loaded, err := c.tokenStore.LoadToken(c.config.Name)
	if err != nil {
		c.debugf("MCP: %q: token cache unreadable, re-authorizing: %v", c.Name(), err)
		return true
	}
	return loaded == nil || (!loaded.Valid() && loaded.RefreshToken == "")
}

// setupAuth creates an auth provider for the transport, if configured.
func (c *Client) setupAuth(transport Transport) {
	if c.config.Auth == nil {
		return
	}

	// RFC 8707 resource indicator for token refresh, if this revision has one.
	resource := c.adapter.ResourceIndicator(c.config.URL)

	provider := newAuthProvider(c.config.Auth, c.tokenStore, c.config.Name, resource)
	if provider == nil {
		return
	}

	if ht, ok := transport.(*HTTPTransport); ok {
		ht.SetAuthProvider(provider)
	}
}

// ============================================================================
// Transport Death Monitor
// ============================================================================

// startMonitor launches a goroutine that watches for transport death.
func (c *Client) startMonitor() {
	tp := c.loadTransport()
	if tp == nil {
		return
	}

	go c.monitorTransport(tp)
}

// monitorTransport waits for the transport to finish and transitions the
// client to StateFailed if it dies unexpectedly.
func (c *Client) monitorTransport(tp Transport) {
	<-tp.Done()

	// Only a client that was serving is losing something. A transport that ends
	// while the client is connecting or already shut down is not news.
	if !c.state.CompareAndSwap(int32(StateReady), int32(StateFailed)) {
		return
	}

	c.notify(Notice{
		Server: c.config.Name,
		Text:   "connection lost; its tools are unavailable until restart",
		Stale:  true,
	})

	if !c.closeDone.Swap(true) {
		ch := c.closedCh
		close(ch)
	}
}

// setupNotificationHandler registers a notification handler on the transport.
func (c *Client) setupNotificationHandler(tp Transport) {
	h := NotificationHandler(c.handleNotification)

	// Both transport types support SetNotificationHandler via their
	// Transport interface or type-specific method.
	switch t := tp.(type) {
	case *StdioTransport:
		t.SetNotificationHandler(h)
	case *HTTPTransport:
		t.SetNotificationHandler(h)
	}
}

// handleNotification processes a server-to-client notification.
//
// The tool list notification carries no body: the fact that it changed is the
// whole message. The subscription acknowledgement is the one whose body matters —
// it says which change notifications the server will actually send.
func (c *Client) handleNotification(method string, params json.RawMessage) {
	switch method {
	case methodNotificationsToolsListChanged:
		// The only list whose change invalidates the frozen view. Resource and
		// prompt catalogs are fetched on demand, so their changes are news the
		// next call picks up — nothing to restart over, and nothing to report.
		c.MarkStale("server tool list changed, restart required")
	case methodNotificationsSubscriptionsAcknowledged:
		c.noteSubscriptionAck(params)
	case methodNotificationsCanceled:
		c.noteSubscriptionCancelled(params)
	}
}

// noteSubscriptionCancelled recognizes the server ending this client's
// subscription.
//
// On stdio that is the only signal there is: the two ends share one channel, so
// the server cannot close a stream to say the notifications are over — it sends
// a cancellation naming the subscriptions/listen request. Ignoring it leaves the
// session waiting for reports that will never come, which is the silence the
// subscription exists to break. A cancellation naming anything else is not ours
// to act on: this client sends those, and no other request of ours is a stream.
func (c *Client) noteSubscriptionCancelled(params json.RawMessage) {
	var note CanceledNotificationParams
	if err := json.Unmarshal(params, &note); err != nil {
		c.debugf("MCP: %q: unreadable cancellation: %v", c.Name(), err)
		return
	}

	listen := c.listenRequest.Load()
	if listen == nil || note.RequestID != *listen {
		return
	}

	c.reportSubscriptionEnded(note.Reason)
}

// noteSubscriptionAck records what the server agreed to report.
//
// A server may grant less than it was asked for, and the omissions are exactly
// the notifications that will never arrive. Nothing else would tell the session:
// it would go on waiting for a change that cannot be reported, which is the
// silence this whole mechanism exists to break.
func (c *Client) noteSubscriptionAck(params json.RawMessage) {
	// A pointer, so an explicit null body is "no acknowledgement" rather than a
	// zero value that reads as "nothing was granted" — which would report every
	// type as declined.
	var ack *subscriptionAck
	if err := json.Unmarshal(params, &ack); err != nil || ack == nil {
		c.debugf("MCP: %q: unreadable subscription acknowledgement: %v", c.Name(), err)
		return
	}
	c.debugf("MCP: %q: subscription granted %+v", c.Name(), ack.Notifications)

	asked := c.requestedFilter.Load()
	if asked == nil {
		return
	}

	var missing []string
	if asked.ToolsListChanged && !ack.Notifications.ToolsListChanged {
		missing = append(missing, "tools")
	}
	if asked.PromptsListChanged && !ack.Notifications.PromptsListChanged {
		missing = append(missing, "prompts")
	}
	if asked.ResourcesListChanged && !ack.Notifications.ResourcesListChanged {
		missing = append(missing, "resources")
	}
	if len(missing) == 0 {
		return
	}

	// A notification, not an error: the server works and the frozen view is
	// still true — the session just will not be told when that stops being so.
	c.notify(Notice{
		Server: c.config.Name,
		Text: "the server will not report changes to " + strings.Join(missing, ", ") +
			"; this session will not hear about them",
	})
}

// setRequestedFilter records what was asked for, so an acknowledgement can be
// compared with it.
func (c *Client) setRequestedFilter(f SubscriptionFilter) {
	c.requestedFilter.Store(&f)
}

// setListenRequest records the subscriptions/listen request's id, so a
// cancellation naming it can be recognized as this subscription ending.
func (c *Client) setListenRequest(id requestID) {
	c.listenRequest.Store(&id)
}

// reportSubscriptionEnded says, once, that the session stopped being told about
// changes. detail, when present, is the server's own reason.
//
// Not stale: the server works and the frozen view is as true as it was. What
// ended is the alarm, which is a notification — in the terse adapter an error
// here would withhold an answer the server had nothing to do with.
func (c *Client) reportSubscriptionEnded(detail string) {
	if !c.subscriptionEnded.CompareAndSwap(false, true) {
		return
	}
	text := "change notifications stopped; this session can no longer tell whether the server changed"
	if detail != "" {
		text += " (" + detail + ")"
	}
	c.notify(Notice{Server: c.config.Name, Text: text})
}

// resetState resets the client to StateDisconnected for reconnection.
func (c *Client) resetState() {
	if tp := c.loadTransport(); tp != nil {
		tp.Close()
		c.storeTransport(nil)
	}
	c.state.Store(int32(StateDisconnected))

	// Everything the previous life learned goes with it. These are "reported
	// once" flags and one-life identifiers: carrying them into a second
	// connection would keep every later report silent — a stale view or a
	// subscription that ended would be swallowed as already said.
	c.staleReason.Store(nil)
	c.staleReported.Store(false)
	c.subscriptionEnded.Store(false)
	c.requestedFilter.Store(nil)
	c.listenRequest.Store(nil)
}

// connectWithOAuthToken persists the obtained OAuth token and reconnects.
func (c *Client) connectWithOAuthToken(ctx context.Context, token *auth.Token) error {
	c.config.Auth.obtainedToken = token
	if c.tokenStore != nil {
		if err := c.tokenStore.SaveToken(c.Name(), token); err != nil {
			// This run is authorized either way; without the file, so is no
			// other — the next start authorizes again.
			c.debugf("MCP: %q: could not persist the token: %v", c.Name(), err)
		}
	}
	c.resetState()
	if err := c.Connect(ctx); err != nil {
		c.config.Auth.obtainedToken = nil
		return fmt.Errorf("%q: connect after auth: %w", c.Name(), err)
	}
	return nil
}

// ============================================================================
// Transport access helpers
// ============================================================================

// loadTransport returns the current transport, or nil.
func (c *Client) loadTransport() Transport {
	c.transportMu.RLock()
	defer c.transportMu.RUnlock()
	return c.transport
}

// debugf records a transport-level problem that is not fatal, when a debug log
// is configured. The newline is added. It has nowhere else to go: the MCP event
// stream carries what happened to a server's initialization — connecting,
// connected, failed — and everything recorded here is "it worked, but for a
// reason worth knowing".
func (c *Client) debugf(format string, args ...any) {
	if c.debugWriter == nil {
		return
	}
	fmt.Fprintf(c.debugWriter, format+"\n", args...)
}

// storeTransport sets the current transport; nil clears the slot.
func (c *Client) storeTransport(t Transport) {
	c.transportMu.Lock()
	defer c.transportMu.Unlock()
	c.transport = t
}

// stateError returns a descriptive error for the current client state.
// It does NOT include the server name — callers wrap with %q instead.
func (c *Client) stateError(string) error {
	st := c.State()
	switch st {
	case StateFailed:
		return fmt.Errorf("server connection lost")
	case StateStale:
		if r := c.staleReason.Load(); r != nil {
			return fmt.Errorf("%s", *r)
		}
		return fmt.Errorf("server is stale")
	default:
		return fmt.Errorf("not ready (state=%d)", st)
	}
}

// ============================================================================
// Protocol Negotiation
// ============================================================================

// negotiateAndHandshake performs the handshake and verifies the server
// supports the configured proto-version.
func (c *Client) negotiateAndHandshake(ctx context.Context) (string, error) {
	version, err := c.adapter.Handshake(ctx, c)
	if err != nil {
		return "", fmt.Errorf("handshake: %w", err)
	}
	if version != c.config.ProtoVersion {
		return "", fmt.Errorf("protocol version mismatch: server returned %q, configured %q",
			version, c.config.ProtoVersion)
	}
	return version, nil
}

// isHandshakeMethod returns true if the method is a handshake method.
func isHandshakeMethod(method string) bool {
	return method == methodInitialize || method == methodDiscover
}

// ============================================================================
// JSON-RPC Request/Response
// ============================================================================

// buildRequest assembles one request, with the adapter's _meta injected where
// the revision requires it. Shared by the sending paths so there is one place
// that decides what a request carries.
func (c *Client) buildRequest(id requestID, method string, params any) (jsonrpcRequest, error) {
	var paramsData json.RawMessage
	if params != nil {
		data, err := json.Marshal(params)
		if err != nil {
			return jsonrpcRequest{}, fmt.Errorf("marshal params: %w", err)
		}
		paramsData = data
	}

	if c.adapter != nil {
		meta := c.adapter.BuildRequestMeta(c)
		if meta != nil {
			var err error
			paramsData, err = injectMeta(paramsData, meta)
			if err != nil {
				return jsonrpcRequest{}, fmt.Errorf("inject _meta: %w", err)
			}
		}
	}

	return jsonrpcRequest{
		JSONRPC: jsonrpcVersion,
		ID:      id,
		Method:  method,
		Params:  paramsData,
	}, nil
}

// sendRequest sends a JSON-RPC request and returns the response result.
func (c *Client) sendRequest(ctx context.Context, method string, params any) (json.RawMessage, error) {
	tp := c.loadTransport()
	if tp == nil {
		return nil, fmt.Errorf("no transport")
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	id := requestID(fmt.Sprintf("%d", c.reqID.Add(1)))
	req, err := c.buildRequest(id, method, params)
	if err != nil {
		return nil, err
	}

	result, err := tp.SendReceive(ctx, req)
	if err != nil {
		if !isHandshakeMethod(method) && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			if c.adapter.CancelByNotification(tp) {
				// Use a fresh context with timeout: the request ctx is already
				// canceled (that's why we're here), so we need a live context.
				notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer notifyCancel()
				c.sendCanceledNotification(notifyCtx, id, err) //nolint:contextcheck // ctx is canceled by definition here; a live one is required to deliver
			}
		}
		return nil, c.explainServerError(err)
	}

	// Validate result via adapter.
	if err := c.validateResult(method, result); err != nil {
		return nil, err
	}

	return result, nil
}

// validateResult delegates to the adapter's ValidateResult. No-ops if no
// adapter is set (e.g. before Connect).
func (c *Client) validateResult(method string, result json.RawMessage) error {
	if c.adapter == nil {
		return nil
	}
	return c.adapter.ValidateResult(method, result)
}

// sendCanceledNotification sends a cancellation notification to the server.
// Uses the provided ctx (typically the client's request context) for timeout
// and cancellation. The ctx should NOT be the canceled request context itself
// (which triggered this call) — the caller passes a context with a short
// timeout derived from the client's lifecycle.
func (c *Client) sendCanceledNotification(ctx context.Context, id requestID, cause error) {
	reason := "request canceled"
	if errors.Is(cause, context.DeadlineExceeded) {
		reason = "timeout"
	}

	_ = c.sendNotification(ctx, methodNotificationsCanceled, CanceledNotificationParams{
		RequestID: id,
		Reason:    reason,
	})
}

// sendNotification sends a JSON-RPC notification (no response expected).
func (c *Client) sendNotification(ctx context.Context, method string, params any) error {
	tp := c.loadTransport()
	if tp == nil {
		return fmt.Errorf("no transport")
	}

	// The same assembly as a request, with no id: buildRequest omits an empty
	// one, which is what makes the message a notification. One place decides
	// what a message carries, so a revision that changes _meta cannot change it
	// for requests and miss notifications.
	req, err := c.buildRequest(requestID(""), method, params)
	if err != nil {
		return err
	}

	return tp.Send(ctx, req)
}

// compile-time interface checks.
var _ error = (*RPCError)(nil)

// newAuthProvider creates an auth.TokenProvider from the given AuthConfig.
// resource is the RFC 8707 resource indicator (MCP server URL) sent on
// token refresh; empty for protocol versions that do not require it.
func newAuthProvider(cfg *AuthConfig, tokenStore auth.TokenStore, serverName, resource string) auth.TokenProvider {
	if cfg == nil {
		return nil
	}

	switch cfg.Type {
	case AuthTypeStatic:
		if cfg.Token == "" {
			return nil
		}
		return auth.NewCached(&auth.StaticProvider{
			TokenValue: &auth.Token{
				AccessToken: cfg.Token,
				TokenType:   "Bearer",
			},
		})

	case AuthTypeAuthorizationCode:
		if cfg.obtainedToken != nil {
			base := auth.NewCached(&auth.StaticProvider{
				TokenValue: cfg.obtainedToken,
			})
			if tokenStore == nil {
				return base
			}
			refreshCfg := &auth.RefreshConfig{
				TokenEndpoint:    cfg.TokenEndpoint,
				ClientID:         cfg.ClientID,
				ClientSecret:     cfg.ClientSecret,
				ClientAuthMethod: cfg.ClientAuthMethod,
				Resource:         resource,
			}
			return auth.NewPersistentTokenProvider(base, tokenStore, serverName, refreshCfg)
		}
		if tokenStore != nil {
			refreshCfg := &auth.RefreshConfig{
				TokenEndpoint:    cfg.TokenEndpoint,
				ClientID:         cfg.ClientID,
				ClientSecret:     cfg.ClientSecret,
				ClientAuthMethod: cfg.ClientAuthMethod,
				Resource:         resource,
			}
			return auth.NewPersistentTokenProvider(nil, tokenStore, serverName, refreshCfg)
		}
		return nil

	default:
		return nil
	}
}
