package mcp

// Initializer manages the entire MCP initialization lifecycle end-to-end.
//
// Usage:
//
//	initializer := mcp.NewInitializer(configs)
//	initializer.Start(ctx)
//	for evt := range initializer.Events() { … }
//	<-initializer.Done()
//
// The session drives the flow by:
//  1. Reading events from Events() channel
//  2. For "auth-required" events: showing a dialog, sending result via mcp-authorize
//  3. For Ctrl+G: calling initializer.Cancel()
//  4. For "done"/"canceled" event: applying final results or cleaning up
//
// Each server runs in its own goroutine. After connecting, each server discovers
// its tools before sending "connected", so "connected" means ready: the tool
// definitions are read and frozen, and nothing else is read at all.
//
// Results are collected via a channel. After all servers complete,
// run() builds the final tools list and system prompt in the original
// config order (deterministic for provider caching) and sends "done".

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/mcp/auth"
	"github.com/alayacore/alayacore/internal/protocol"
)

var errSkipped = errors.New("skipped")

// ============================================================================
// OAuth Discovery Helpers
// ============================================================================

// resolveAuthConfig discovers authorization server metadata and resolves
// the OAuth client credentials for a server.
// client_id and client_secret must be configured by the user in mcp.conf
// via auth-client-id and auth-client-secret.
func resolveAuthConfig(ctx context.Context, cfg *AuthConfig, serverURL string) (*auth.ASMetadata, string, error) {
	meta, err := discoverASMetadata(ctx, cfg, serverURL)
	if err != nil {
		return nil, "", fmt.Errorf("discover AS: %w", err)
	}

	if cfg.ClientID == "" {
		return nil, "", fmt.Errorf("%s requires auth-client-id in mcp.conf. "+
			"Register an OAuth app with the service and set auth-client-id and "+
			"auth-client-secret (if needed). See docs/oauth.md for details", meta.Issuer)
	}

	return meta, cfg.ClientID, nil
}

// discoverASMetadata discovers the authorization server metadata for an
// MCP server. It follows the MCP OAuth discovery chain:
//  1. If token_endpoint is configured, derive issuer from it and try.
//  2. Try direct well-known discovery from the MCP server URL.
//  3. Discover Protected Resource Metadata (from well-known or 401).
//  4. Extract authorization_servers from resource metadata.
//  5. Try well-known discovery on each authorization server URL.
func discoverASMetadata(ctx context.Context, authCfg *AuthConfig, serverURL string) (*auth.ASMetadata, error) {
	// Step 1: If token_endpoint is configured, derive issuer from it and try.
	if authCfg != nil && authCfg.TokenEndpoint != "" {
		issuer := deriveIssuer(authCfg.TokenEndpoint)
		if meta, err := auth.DiscoverASMetadata(ctx, issuer); err == nil {
			return meta, nil
		}
	}

	// Step 2: Try direct well-known discovery from the server URL.
	if meta, err := auth.DiscoverASMetadata(ctx, serverURL); err == nil {
		return meta, nil
	}

	// Step 3: Discover Protected Resource Metadata.
	prm, err := auth.DiscoverProtectedResource(ctx, serverURL)
	if err != nil {
		return nil, fmt.Errorf("discover OAuth for %s: %w", serverURL, err)
	}

	// Step 4: Try each authorization server.
	for _, asURL := range prm.AuthorizationServers {
		if meta, err := auth.DiscoverASMetadata(ctx, asURL); err == nil {
			return meta, nil
		}
	}

	return nil, fmt.Errorf("no authorization server metadata found for %s (discovered servers: %v)",
		serverURL, prm.AuthorizationServers)
}

// deriveIssuer attempts to extract the issuer URL from a token endpoint URL.
// e.g. "https://auth.example.com/token" → "https://auth.example.com"
func deriveIssuer(tokenEndpoint string) string {
	for i := len(tokenEndpoint) - 1; i >= 0; i-- {
		if tokenEndpoint[i] == '/' {
			return tokenEndpoint[:i]
		}
	}
	return tokenEndpoint
}

// InitEvent covers everything that happens during MCP initialization.
// The session receives these from Events() and reacts accordingly.
type InitEventType string

// The values are protocol's, because an InitEventType goes onto the wire as the
// "mcp" system message's status, and a second spelling here would be a second
// home for the same word (and a status no adapter could match). InitCanceled is
// the exception, and it is why it is not declared in protocol: the session
// translates it to "done" (the client's reaction to both is to stop waiting), so
// "canceled" never reaches a frame.
const (
	InitConnecting  InitEventType = protocol.MCPStatusConnecting
	InitConnected   InitEventType = protocol.MCPStatusConnected
	InitFailed      InitEventType = protocol.MCPStatusFailed
	InitAuthConfirm InitEventType = protocol.MCPStatusAuthRequired
	InitAuthRunning InitEventType = protocol.MCPStatusAuthRunning
	InitDone        InitEventType = protocol.MCPStatusDone
	InitCanceled    InitEventType = "canceled"
)

// ServerCost is what one server's tools cost in the request prefix: how many
// were registered, and what their definitions serialize to.
//
// The session turns the bytes into a share of its context window, which is the
// number that matters — the definitions are resent on every request, so a server
// with hundreds of tools spends the window whether or not any of them is called.
type ServerCost struct {
	Name  string
	Tools int
	Bytes int
}

type InitEvent struct {
	Type   InitEventType
	Server string
	URL    string // set for "auth-required"
	Error  string // set for "failed"

	// Set for "done" — fully converted results
	Tools       []llm.Tool
	SysFragment string
	Manager     *Manager

	// Per-server tool cost, so the session can say when one of them is spending
	// its context window.
	ServerCosts []ServerCost
}

// serverResult holds all discovery data for one server.
type serverResult struct {
	name  string
	tools []Tool

	// What the server declared, which is all the session needs to decide which
	// utility tools to register. The catalogs themselves are asked for when
	// something wants them — see newListResourcesTool.
	hasResources bool
	hasPrompts   bool

	instrs string
}

// authCodeResult carries the authorization code, redirect URI, and the
// RFC 9207 issuer parameter from the adapter's callback server back to
// the init goroutine.
type authCodeResult struct {
	code        string
	redirectURI string
	iss         string
}

// Initializer orchestrates MCP initialization from start to finish.
// Thread-safe: all public methods are safe to call from any goroutine.
type Initializer struct {
	manager *Manager
	configs []ServerConfig

	events  chan InitEvent // session reads from this
	done    chan struct{}
	started sync.Once

	// Per-server channel for OAuth auth code results.
	authCodeChs map[string]chan authCodeResult

	mu           sync.Mutex // guards authCodeChs and eventsClosed
	eventsClosed bool

	// cancel aborts the initialization; set by Start(). The context itself is
	// deliberately NOT stored: every place that needs it is reached from run(ctx)
	// or Start(ctx), which hold it. See deliverEvent.
	//
	// cancel is its own mutex rather than in.mu: Cancel is called from the
	// session's run loop while run() may be blocked in deliverEvent holding
	// in.mu across a send, and a cancel must not wait for a channel read to
	// land before it can take effect.
	cancelMu sync.Mutex
	cancel   context.CancelFunc
}

// NewInitializer creates an Initializer from server configurations.
// Call Start() to begin initialization.
func NewInitializer(configs []ServerConfig) *Initializer {
	return &Initializer{
		manager:     NewManager(configs),
		configs:     configs,
		events:      make(chan InitEvent, 64),
		done:        make(chan struct{}),
		authCodeChs: make(map[string]chan authCodeResult),
	}
}

// Events returns a channel of initialization events.
// The session must read from this channel until it's closed.
func (in *Initializer) Events() <-chan InitEvent { return in.events }

// Done returns a channel that's closed when initialization is complete.
func (in *Initializer) Done() <-chan struct{} { return in.done }

// Manager returns the underlying MCP Manager.
// Valid before Done() — it holds the client objects even before connections.
func (in *Initializer) Manager() *Manager { return in.manager }

// Start begins initialization in a background goroutine.
// Idempotent — subsequent calls are no-ops.
func (in *Initializer) Start(ctx context.Context) {
	in.started.Do(func() {
		runCtx, cancel := context.WithCancel(ctx)
		in.cancelMu.Lock()
		in.cancel = cancel
		in.cancelMu.Unlock()
		go in.run(runCtx)
	})
}

// Cancel aborts the entire initialization.
// Safe to call concurrently — cancels the init context, causing run()
// to exit cleanly. Idempotent.
func (in *Initializer) Cancel() {
	in.cancelMu.Lock()
	cancel := in.cancel
	in.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// registerAuthCodeCh creates a buffered auth code channel for a server
// and registers it in the map. The channel must be created BEFORE sending
// the "auth-required" event so that SendAuthCodeResult() can never race
// with registration — the channel is findable the instant the adapter
// sees the event.
func (in *Initializer) registerAuthCodeCh(server string) chan authCodeResult {
	ch := make(chan authCodeResult, 1)
	in.mu.Lock()
	in.authCodeChs[server] = ch
	in.mu.Unlock()
	return ch
}

// unregisterAuthCodeCh removes the auth code channel for a server from
// the map. Idempotent — safe to call after the entry was already removed.
func (in *Initializer) unregisterAuthCodeCh(server string) {
	in.mu.Lock()
	delete(in.authCodeChs, server)
	in.mu.Unlock()
}

// SendAuthCodeResult delivers the authorization code from the adapter's
// callback server to the init goroutine waiting in runOAuthForServer.
// iss is the RFC 9207 issuer parameter from the authorization response,
// if the callback carried one (empty on the manual path).
// Returns false if no init goroutine is waiting for this server.
func (in *Initializer) SendAuthCodeResult(server string, code string, redirectURI string, iss string) bool {
	in.mu.Lock()
	ch, ok := in.authCodeChs[server]
	in.mu.Unlock()
	if !ok {
		return false
	}
	ch <- authCodeResult{code: code, redirectURI: redirectURI, iss: iss}
	return true
}

// ============================================================================
// Internal: run() — launches per-server goroutines, collects results via channel
// ============================================================================

func (in *Initializer) run(ctx context.Context) {
	defer close(in.done)
	defer func() {
		if ctx.Err() != nil {
			in.sendEvent(InitEvent{Type: InitCanceled})
		}
		in.mu.Lock()
		in.eventsClosed = true
		close(in.events)
		in.mu.Unlock()
	}()

	clients := in.manager.Clients()
	n := len(clients)
	resultCh := make(chan serverResult, n)

	for _, c := range clients {
		go func(client *Client) {
			resultCh <- in.collectServerResult(ctx, client)
		}(c)
	}

	results := make(map[string]serverResult, n)
	for i := 0; i < n; i++ {
		select {
		case r := <-resultCh:
			results[r.name] = r
		case <-ctx.Done():
			return
		}
	}

	if ctx.Err() != nil {
		return
	}

	var evt InitEvent
	in.buildFinalResults(results, &evt)
	// Deliver InitDone with guaranteed delivery: dropping it (as the lossy
	// sendEvent would when the channel is full) makes the session treat a
	// successful init as aborted — MCP tools never load.
	in.deliverEvent(ctx, evt)
}

// collectServerResult handles the full lifecycle of a single server:
// connect (with OAuth if needed), discover capabilities, and return results.
func (in *Initializer) collectServerResult(ctx context.Context, c *Client) serverResult {
	var r serverResult
	r.name = c.Name()

	in.sendEvent(InitEvent{Type: InitConnecting, Server: c.Name()})

	if err := in.connectServer(ctx, c); err != nil {
		in.failServer(ctx, c, err)
		return r
	}

	if !in.discoverCapabilities(ctx, c, &r) {
		// The failure was already reported; there is no connected frame to
		// send and nothing this server contributed reaches the tool list.
		return r
	}
	// A canceled discovery found nothing, and everything found is discarded
	// anyway (results are applied only when the init completes) — so "connected"
	// would claim a server is ready at the moment the whole init is ending.
	if ctx.Err() == nil {
		// The view is read and frozen; only now is "tell me if this changes"
		// a request with something to protect. See Client.StartPush.
		if err := c.StartPush(ctx); err != nil {
			// The connection works; the session just will not hear that the
			// server changed.
			c.debugf("MCP: %q: change notifications are off: %v", c.Name(), err)
		}
		in.sendEvent(InitEvent{Type: InitConnected, Server: c.Name()})
	}
	return r
}

// failServer reports one server's failure — unless the initialization is being
// torn down. Then the error is the cancellation itself, which InitCanceled
// already reports; a "failed" frame would name the user's own action as this
// server's connection error, with "context canceled" as the reason.
func (in *Initializer) failServer(ctx context.Context, c *Client, err error) {
	if ctx.Err() != nil {
		return
	}
	in.sendEvent(InitEvent{Type: InitFailed, Server: c.Name(), Error: err.Error()})
}

// connectServer connects to the server, authorizing first when the server
// needs it.
func (in *Initializer) connectServer(ctx context.Context, c *Client) error {
	if !c.usesAuthorizationCode() {
		return connectReady(ctx, c)
	}
	return in.connectOAuth(ctx, c)
}

// connectOAuth connects with the credentials this server's authorization
// server issued, running the interactive flow when those credentials are
// missing, do not belong to it, or are refused when the connection presents
// them.
//
// Metadata discovery happens even when a token sits on disk: the token belongs
// to the authorization server that issued it, and the server it is for may have
// moved. Asking is the only way to know, and the answer decides whether the
// cached token may be used at all.
func (in *Initializer) connectOAuth(ctx context.Context, c *Client) error {
	cfg := c.config.Auth

	// 1. Discover authorization server metadata.
	meta, clientID, err := resolveAuthConfig(ctx, cfg, c.config.URL)
	if err != nil {
		return fmt.Errorf("%q: %w", c.Name(), err)
	}

	// Which document won decides how the whole flow behaves — the client
	// authentication method comes from it — so it is recorded where a
	// misbehaving server can be diagnosed: the candidate URLs differ between
	// revisions, and "it used to work" is usually a different document.
	c.debugf("MCP: %q: authorization server %s from %s; issuer %s; client auth methods %s",
		c.Name(), meta.TokenEndpoint, meta.SourceURL, meta.Issuer,
		strings.Join(meta.TokenEndpointAuthMethodsSupported, ", "))

	// What discovery just said now outranks what an older token file recorded,
	// so a refresh goes to the endpoint that is current.
	cfg.TokenEndpoint = meta.TokenEndpoint
	cfg.ClientID = clientID

	// 2. Reuse the cached token only if this authorization server issued it.
	if c.loadPersistedToken(meta.Issuer) {
		err = connectReady(ctx, c)
		if err == nil || !errors.Is(err, auth.ErrReauthorizationRequired) {
			return err
		}
		// ForceRefresh is the only thing that discards a credential, and it has
		// already run: this client is in the state a server with no token is in,
		// and the flow below is the question that state is answered with.
		c.debugf("MCP: %q: the stored credential was refused (%v); authorizing again", c.Name(), err)
	}

	authMethod, err := auth.SelectAuthMethod(meta, cfg.ClientSecret != "")
	if err != nil {
		return fmt.Errorf("%q: %w", c.Name(), err)
	}
	cfg.ClientAuthMethod = authMethod

	// 3. Run the interactive OAuth flow.
	if err := in.runOAuthForServer(ctx, c, meta, clientID); err != nil {
		if errors.Is(err, errSkipped) {
			return fmt.Errorf("%q: skipped", c.Name())
		}
		return err
	}

	return nil
}

// connectReady connects a client whose credentials are already in hand, naming
// the server in any failure.
func connectReady(ctx context.Context, c *Client) error {
	if err := c.Connect(ctx); err != nil {
		return fmt.Errorf("%q: %w", c.Name(), err)
	}
	return nil
}

// runOAuthForServer runs the OAuth flow for a single server.
//
// It builds the authorization URL with {{redirect_uri}} and {{state}} placeholders
// and sends it to the adapter. The adapter starts a local callback server,
// fills in the placeholders, opens the browser, and sends the authorization
// code back via SendAuthCodeResult().
func (in *Initializer) runOAuthForServer(ctx context.Context, c *Client, meta *auth.ASMetadata, clientID string) error {
	cfg := c.config.Auth

	pkce, err := auth.NewPKCE()
	if err != nil {
		return fmt.Errorf("%q: pkce: %w", c.Name(), err)
	}

	// The tokens are the wire's, declared once in protocol: the adapter that
	// fills them in (platform.FillAuthURL) reads the same two constants, so a
	// third placeholder cannot be added on one side only.
	placeholderURI := protocol.MCPPlaceholderRedirectURI
	placeholderState := protocol.MCPPlaceholderState

	// RFC 8707 resource indicator — the canonical MCP server URL for the
	// revisions that define it. Asked of the adapter because this runs before
	// Connect has chosen one for the client.
	adapter, err := newAdapter(c.config.ProtoVersion)
	if err != nil {
		return fmt.Errorf("%q: %w", c.Name(), err)
	}
	resource := adapter.ResourceIndicator(c.config.URL)

	authURL, err := auth.BuildAuthorizationURL(meta, &auth.AuthCodeConfig{
		ClientID:     clientID,
		ClientSecret: cfg.ClientSecret,
		Scopes:       cfg.Scopes,
		Resource:     resource,
	}, pkce, placeholderURI, placeholderState)
	if err != nil {
		return fmt.Errorf("%q: build auth URL: %w", c.Name(), err)
	}

	// Register the auth code channel BEFORE sending the auth-required
	// event. Otherwise SendAuthCodeResult() could arrive before the
	// channel exists (adapter confirms instantly) and be rejected with
	// NOT_FOUND, while this goroutine blocks forever waiting for a
	// code that was already delivered.
	authCodeCh := in.registerAuthCodeCh(c.Name())

	in.sendEvent(InitEvent{
		Type:   InitAuthConfirm,
		Server: c.Name(),
		URL:    authURL,
	})

	var acr authCodeResult
	select {
	case acr = <-authCodeCh:
	case <-ctx.Done():
		in.unregisterAuthCodeCh(c.Name())
		return fmt.Errorf("%q: %w", c.Name(), ctx.Err())
	}

	in.unregisterAuthCodeCh(c.Name())

	if acr.code == "" {
		return errSkipped
	}

	// RFC 9207: validate the issuer before redeeming the authorization
	// code. A present `iss` must exactly match the recorded issuer; if the
	// AS advertises `authorization_response_iss_parameter_supported` and
	// `iss` is absent, the response is rejected.
	if issErr := auth.ValidateIssParam(meta, acr.iss); issErr != nil {
		return fmt.Errorf("%q: %w", c.Name(), issErr)
	}

	in.sendEvent(InitEvent{Type: InitAuthRunning, Server: c.Name()})

	oauthToken, err := auth.ExchangeCode(ctx, meta, &auth.AuthCodeConfig{
		ClientID:     clientID,
		ClientSecret: cfg.ClientSecret,
		Scopes:       cfg.Scopes,
		Resource:     resource,
	}, pkce, acr.redirectURI, acr.code)
	if err != nil {
		return fmt.Errorf("%q: exchange code: %w", c.Name(), err)
	}

	if oauthToken.AccessToken == "" {
		return fmt.Errorf("%q: OAuth returned empty access token", c.Name())
	}

	token := &auth.Token{
		AccessToken:      oauthToken.AccessToken,
		TokenType:        oauthToken.TokenType,
		RefreshToken:     oauthToken.RefreshToken,
		ExpiresAt:        oauthToken.ExpiresAt,
		Scopes:           oauthToken.Scopes,
		TokenEndpoint:    meta.TokenEndpoint,
		ClientID:         clientID,
		ClientAuthMethod: cfg.ClientAuthMethod,
		// Which authorization server issued this. Persisted so the next start
		// can tell whether the server still points at the same one, instead of
		// presenting these credentials to whoever answers now.
		Issuer: meta.Issuer,
	}
	return c.connectWithOAuthToken(ctx, token)
}

// discoverCapabilities reads what goes into the request prefix: the tool
// definitions, and the server's own instructions.
//
// The resource and prompt catalogs are deliberately not read here. They are
// data the model asks for when it needs it (newListResourcesTool, newListPromptsTool),
// so fetching them at startup would cost a request per server to learn something
// nobody is waiting for — and it would put them back in the frozen view, which is
// what made a catalog change require a restart.
//
// The bool reports whether the server is ready to be announced as connected: a
// tools/list failure is a failed server (reported by failServer), and nothing
// read here — the resource/prompt tools included — may be registered for it.
func (in *Initializer) discoverCapabilities(ctx context.Context, c *Client, r *serverResult) bool {
	if c.HasTools() {
		tools, err := c.ListTools(ctx)
		if err != nil {
			// A failed discovery is a failed server: it was reported by
			// failServer, and the caller must not announce it connected or
			// register the resource/prompt tools its capabilities advertised.
			in.failServer(ctx, c, err)
			return false
		}
		r.tools = tools
	}

	r.hasResources = c.HasResources()
	r.hasPrompts = c.HasPrompts()

	if instr := c.Instructions(); instr != "" {
		r.instrs = instr
	}
	return true
}

// buildFinalResults builds the tools list, system prompt fragment,
// and error list in config order (deterministic for provider caching),
// then writes them into evt.
func (in *Initializer) buildFinalResults(results map[string]serverResult, evt *InitEvent) {
	var allTools []llm.Tool
	var frag strings.Builder

	for _, cfg := range in.configs {
		r, ok := results[cfg.Name]
		if !ok {
			continue
		}

		if len(r.tools) > 0 {
			serverTools := ToolsToAgentTools(map[string][]Tool{cfg.Name: r.tools}, in.manager)
			allTools = append(allTools, serverTools...)
			evt.ServerCosts = append(evt.ServerCosts, ServerCost{
				Name:  cfg.Name,
				Tools: len(serverTools),
				Bytes: definitionsSize(serverTools),
			})
		}

		if r.hasResources {
			allTools = append(allTools,
				newReadResourceTool(cfg.Name, in.manager),
				newListResourcesTool(cfg.Name, in.manager))
		}
		if r.hasPrompts {
			allTools = append(allTools,
				newGetPromptTool(cfg.Name, in.manager),
				newListPromptsTool(cfg.Name, in.manager))
		}

		// The one thing a server says that has no tool-shaped home: how to use it,
		// across tools, before any of them is called.
		if r.instrs != "" {
			frag.WriteString(fmt.Sprintf("\n\nInstructions from MCP server %q:\n%s", cfg.Name, boundInstructions(r.instrs)))
		}
	}

	evt.Type = InitDone
	evt.Tools = dedupeToolNames(allTools)
	evt.SysFragment = frag.String()
	evt.Manager = in.manager
}

// maxInstrBytes bounds what a server's instructions may add to the request
// prefix. Instructions are the one MCP item with no tool-shaped home, and their
// length is still the server's choice.
const maxInstrBytes = 4 << 10

// definitionsSize is what a set of tool definitions costs once serialized, which
// is how the provider bills and bounds them: schema included.
func definitionsSize(tools []llm.Tool) int {
	total := 0
	for _, tool := range tools {
		total += len(tool.Definition.Name) + len(tool.Definition.Description) + len(tool.Definition.Schema)
	}
	return total
}

// boundInstructions caps a server's own guidance.
func boundInstructions(s string) string {
	if len(s) <= maxInstrBytes {
		return s
	}
	// Cut on a rune boundary: half a character in a prompt is corruption, not
	// truncation.
	return strings.ToValidUTF8(s[:maxInstrBytes], "") + "\n… (truncated)"
}

// ============================================================================
// Helper
// ============================================================================

func (in *Initializer) sendEvent(evt InitEvent) {
	in.mu.Lock()
	defer in.mu.Unlock()

	if in.eventsClosed {
		return
	}
	select {
	case in.events <- evt:
	default:
	}
}

// deliverEvent sends a terminal event (InitDone) to the session, blocking
// until it is received or the init context is canceled. Unlike sendEvent,
// it never drops the event: the lossy path is fine for progress updates
// but a dropped InitDone would leave the session in the wrong lifecycle
// state. Blocking is safe — the session's main loop reads events
// continuously, and if the session has exited, its cancellation has
// already propagated to the init context, so the send cannot block
// forever. Must only be called from run() after all per-server goroutines
// have finished, so holding mu across the send cannot stall them.
func (in *Initializer) deliverEvent(ctx context.Context, evt InitEvent) {
	in.mu.Lock()
	defer in.mu.Unlock()

	if in.eventsClosed {
		return
	}
	select {
	case in.events <- evt:
	case <-ctx.Done():
	}
}
