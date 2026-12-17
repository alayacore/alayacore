package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alayacore/alayacore/internal/httpx"
)

// refreshRefusedError marks a refresh the authorization server answered and
// refused: a decision, which is final for this credential, as opposed to a
// timeout or a 503, which is the absence of one. Only the first kind means the
// credential is dead — the distinction is what keeps a network blip from costing
// the user an authorization.
type refreshRefusedError struct {
	Status int
	Body   string
}

func (e *refreshRefusedError) Error() string {
	return fmt.Sprintf("token endpoint refused the refresh with %d: %s", e.Status, e.Body)
}

// isRefused reports whether a refresh failed by the authorization server's
// decision rather than by its silence. The distinction is the one that decides
// whether a credential is dead: a 4xx is about the grant, a timeout or a 5xx is
// about the network.
func isRefused(err error) bool {
	var refused *refreshRefusedError
	return errors.As(err, &refused)
}

// RefreshConfig holds the parameters needed to refresh an access token.
type RefreshConfig struct {
	// TokenEndpoint is the OAuth token endpoint URL.
	TokenEndpoint string

	// ClientID is the OAuth client identifier.
	ClientID string

	// ClientSecret is the OAuth client secret (optional for public clients).
	ClientSecret string

	// ClientAuthMethod is the OAuth client authentication method to use.
	// Supported values: "none", "client_secret_basic", or "client_secret_post".
	// "none" means public client (no client authentication).
	// If empty, resolved by what this client can actually do: a secret-bearing
	// method when there is a secret, "none" when there is not.
	ClientAuthMethod string

	// Resource is the RFC 8707 resource indicator (the canonical MCP
	// server URL). Required by the 2026-07-28 protocol (MUST be included
	// in token requests); empty for legacy versions.
	Resource string
}

// PersistentTokenProvider wraps a TokenProvider with on-disk persistence
// and automatic refresh-token based renewal.
//
// Token lifecycle:
//  1. On first Token() call, try loading from disk via TokenStore.
//  2. If the cached token is expired and has a refresh_token, use the
//     refresh grant to obtain a new token automatically.
//  3. If the authorization server refuses that refresh, the credential is dead:
//     it is discarded (memory and disk), the refusal is recorded, and Token()
//     returns ErrReauthorizationRequired. Nothing here then offers that
//     credential again — not the cache, not the disk, and not the inner
//     provider, which for the authorization-code flow holds the same token.
//     Discarding is what brings the prompt back: a stored token reads as
//     "nothing to do", so keeping it is what would keep the question from being
//     asked at all.
//  4. A refresh that fails without an answer — a timeout, a 5xx — is not a
//     decision. The credential stays and the inner provider is tried.
//  5. After any successful token acquisition (refresh or inner provider),
//     persist the token to disk.
type PersistentTokenProvider struct {
	inner    TokenProvider
	store    TokenStore
	serverID string // identifier for this server's token on disk
	refresh  *RefreshConfig
	mu       sync.Mutex

	// cached is the token this provider last obtained or loaded.
	cached *Token

	// refused is the authorization server's decision about this credential,
	// kept for the life of the provider. The cache and the file can be cleared;
	// the inner provider holds a copy that cannot, so without this the next
	// Token() hands out the credential the server just refused. A provider is
	// built per connection (setupAuth), so a fresh authorization starts from one
	// that never heard the refusal.
	refused error
}

// NewPersistentTokenProvider creates a provider that caches in-memory,
// persists to disk, and automatically uses refresh tokens.
//
// Parameters:
//   - inner: the underlying provider (e.g. auth code flow, or nil for
//     providers that don't need a fallback)
//   - store: the TokenStore for persistence (may be nil to skip persistence)
//   - serverID: unique identifier for this server (used as the filename)
//   - refresh: configuration for token refresh (may be nil to disable refresh)
func NewPersistentTokenProvider(inner TokenProvider, store TokenStore, serverID string, refresh *RefreshConfig) *PersistentTokenProvider {
	return &PersistentTokenProvider{
		inner:    inner,
		store:    store,
		serverID: serverID,
		refresh:  refresh,
	}
}

// Token returns a valid access token, using refresh or fallback as needed.
func (p *PersistentTokenProvider) Token(ctx context.Context) (*Token, error) {
	// A refusal already ended this credential; nothing below is a way around it.
	if err := p.refusal(); err != nil {
		return nil, err
	}

	tok := p.getCached()

	// Fast path: cached token is still valid.
	if tok != nil && tok.Valid() {
		cp := *tok
		return &cp, nil
	}

	// Cached token expired or missing — try loading from disk.
	if tok == nil {
		tok = p.tryLoadFromDisk()
		if tok != nil && tok.Valid() {
			cp := *tok
			return &cp, nil
		}
	}

	// If we have a token that is expired but has a refresh token, try refreshing.
	if tok != nil && tok.RefreshToken != "" && !tok.Valid() && p.canRefresh() {
		if newTok, err := p.refreshToken(ctx, tok.RefreshToken); err == nil {
			p.setCached(newTok)
			p.persistToken(newTok)
			cp := *newTok
			return &cp, nil
		} else if isRefused(err) {
			// A refusal is the end of the sequence; only an unanswered refresh
			// falls through to the fallback.
			return nil, p.refuse(ctx, fmt.Sprintf("refresh failed: %v", err))
		}
	}

	// Try inner provider as fallback.
	if p.inner != nil {
		return p.tokenFromInner(ctx)
	}

	// Return expired token if we have one (caller may still try it).
	if tok != nil {
		cp := *tok
		return &cp, nil
	}

	return nil, fmt.Errorf("no token available for %s", p.serverID)
}

// getCached returns the cached token, or nil.
func (p *PersistentTokenProvider) getCached() *Token {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cached
}

// setCached stores a token in the cache.
func (p *PersistentTokenProvider) setCached(tok *Token) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cached = tok
}

// refusal returns the decision that ended this credential, or nil.
func (p *PersistentTokenProvider) refusal() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refused
}

// refuse acts on a refusal: the credential is discarded, memory and disk, the
// decision is recorded, and the caller gets the error that ends the attempt.
//
// All three parts are one act because they answer one fact. The discard is what
// makes the next start ask; the record is what stops this process from spending
// the grant again on every later request, since the inner provider still holds a
// copy that no discard here can reach.
func (p *PersistentTokenProvider) refuse(ctx context.Context, detail string) error {
	err := fmt.Errorf("%w (%s); re-authorize this server", ErrReauthorizationRequired, detail)
	if delErr := p.InvalidateToken(ctx); delErr != nil {
		err = fmt.Errorf("%w (%s; and the stored token could not be removed: %v); re-authorize this server",
			ErrReauthorizationRequired, detail, delErr)
	}
	p.mu.Lock()
	p.refused = err
	p.mu.Unlock()
	return err
}

// tryLoadFromDisk attempts to load a token from the TokenStore.
// Returns the loaded token (which may be expired) or nil.
func (p *PersistentTokenProvider) tryLoadFromDisk() *Token {
	if p.store == nil {
		return nil
	}
	loaded, err := p.store.LoadToken(p.serverID)
	if err != nil || loaded == nil {
		// Not the re-authorization path: this provider only exists once a
		// token has been obtained (Client.loadPersistedToken loads it, after
		// checking it belongs to the authorization server in use, before
		// setupAuth builds the provider), so the fallback is the in-memory
		// token. Said here because the silence looks like the one in
		// needsPersistedAuth, which does decide whether the user authorizes
		// again — that one reports through the client's debug log.
		return nil
	}
	p.setCached(loaded)

	// If the loaded token has refresh metadata (token_endpoint, client_id)
	// but the provider's refresh config is empty, populate it from the
	// token so that automatic refresh works across restarts.
	if loaded.TokenEndpoint != "" && loaded.ClientID != "" {
		p.mu.Lock()
		if p.refresh == nil {
			p.refresh = &RefreshConfig{}
		}
		if p.refresh.TokenEndpoint == "" {
			p.refresh.TokenEndpoint = loaded.TokenEndpoint
		}
		if p.refresh.ClientID == "" {
			p.refresh.ClientID = loaded.ClientID
		}
		if p.refresh.ClientAuthMethod == "" {
			p.refresh.ClientAuthMethod = loaded.ClientAuthMethod
		}
		p.mu.Unlock()
	}

	return loaded
}

// refreshSnapshot returns a copy of the refresh configuration, or nil when
// there is none. A copy taken under the lock: tryLoadFromDisk fills the fields
// from a disk token on the first load, possibly while another goroutine asks
// for a token, and refreshToken used to read the pointer's fields without it.
func (p *PersistentTokenProvider) refreshSnapshot() *RefreshConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refresh == nil {
		return nil
	}
	cp := *p.refresh
	return &cp
}

// canRefresh returns true if refresh configuration is available.
func (p *PersistentTokenProvider) canRefresh() bool {
	return p.refreshSnapshot() != nil
}

// tokenFromInner calls the inner provider and persists the result.
// If the inner provider returns an expired token with a refresh token,
// it attempts to refresh first.
func (p *PersistentTokenProvider) tokenFromInner(ctx context.Context) (*Token, error) {
	newTok, err := p.inner.Token(ctx)
	if err != nil {
		return nil, err
	}
	if newTok == nil || newTok.AccessToken == "" {
		return nil, fmt.Errorf("token provider returned empty token")
	}

	// If inner returned an expired token that has a refresh token, try refreshing.
	if !newTok.Valid() && newTok.RefreshToken != "" && p.canRefresh() {
		refreshed, refreshErr := p.refreshToken(ctx, newTok.RefreshToken)
		if refreshErr == nil {
			p.setCached(refreshed)
			p.persistToken(refreshed)
			cp := *refreshed
			return &cp, nil
		}
		if isRefused(refreshErr) {
			// The fallback is the same credential, not a second chance at it.
			return nil, p.refuse(ctx, fmt.Sprintf("refresh failed: %v", refreshErr))
		}
	}

	p.setCached(newTok)
	p.persistToken(newTok)
	cp := *newTok
	return &cp, nil
}

// refreshToken uses the refresh grant to obtain a new access token.
func (p *PersistentTokenProvider) refreshToken(ctx context.Context, refreshToken string) (*Token, error) {
	cfg := p.refreshSnapshot()
	if cfg == nil {
		return nil, fmt.Errorf("refresh not configured")
	}

	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", refreshToken)
	data.Set("client_id", cfg.ClientID)

	if cfg.Resource != "" {
		data.Set("resource", cfg.Resource)
	}

	// An unrecorded method falls back to what this client can actually do: a
	// secret-bearing method when there is a secret to bear, and none when there
	// is not. Guessing client_secret_basic for a public client would fail the
	// refresh with a demand for a secret that does not exist.
	authMethod := cfg.ClientAuthMethod
	if authMethod == "" {
		if cfg.ClientSecret != "" {
			authMethod = AuthMethodClientSecretBasic
		} else {
			authMethod = AuthMethodNone
		}
	}

	// For confidential clients (basic/post), a client_secret is required.
	// Public clients (none) skip authentication entirely.
	if authMethod != AuthMethodNone && cfg.ClientSecret == "" {
		return nil, fmt.Errorf("client_secret is required when using %q authentication method for refresh", authMethod)
	}

	useBasic := authMethod == AuthMethodClientSecretBasic && cfg.ClientSecret != ""
	usePost := authMethod == AuthMethodClientSecretPost && cfg.ClientSecret != ""

	if usePost {
		data.Set("client_secret", cfg.ClientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", cfg.TokenEndpoint,
		strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("refresh request: %w", err)
	}

	if useBasic {
		auth := base64.StdEncoding.EncodeToString([]byte(cfg.ClientID + ":" + cfg.ClientSecret))
		req.Header.Set("Authorization", "Basic "+auth)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	token, err := p.doRefreshRequest(req, refreshToken)
	if err != nil {
		return nil, err
	}
	// Preserve the client auth method so it survives across refreshes.
	token.ClientAuthMethod = cfg.ClientAuthMethod
	return token, nil
}

// doRefreshRequest performs the HTTP request and parses the refresh token response.
func (p *PersistentTokenProvider) doRefreshRequest(req *http.Request, oldRefreshToken string) (*Token, error) {
	client := &http.Client{Timeout: 30 * time.Second, Transport: httpx.NewTransport()}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("refresh request: %w", err)
	}
	defer resp.Body.Close()

	body, err := readCapped(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read refresh response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		// 4xx is the server's decision about this refresh token; 5xx and 429 are
		// it saying nothing in particular about it.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return nil, &refreshRefusedError{Status: resp.StatusCode, Body: snippet(body)}
		}
		return nil, fmt.Errorf("token endpoint returned %d on refresh: %s",
			resp.StatusCode, snippet(body))
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
		Scope        string `json:"scope,omitempty"`
		RefreshToken string `json:"refresh_token,omitempty"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("parse refresh response: %w (body: %s)", err, snippet(body))
	}

	if tokenResp.AccessToken == "" {
		return nil, fmt.Errorf("refresh returned no access_token (body: %s)", snippet(body))
	}

	token := &Token{
		AccessToken: tokenResp.AccessToken,
		TokenType:   tokenResp.TokenType,
	}
	if tokenResp.ExpiresIn > 0 {
		token.ExpiresAt = time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
	}
	if tokenResp.RefreshToken != "" {
		token.RefreshToken = tokenResp.RefreshToken
	} else {
		// Keep the old refresh token if server didn't rotate it.
		token.RefreshToken = oldRefreshToken
	}
	if tokenResp.Scope != "" {
		token.Scopes = strings.Split(tokenResp.Scope, " ")
	}

	return token, nil
}

// ErrReauthorizationRequired marks the one authorization failure a retry cannot
// fix. The server refused the credential and no fresh one could be obtained, so
// re-sending the request would produce the same answer; only the flow that
// produced the credential can recover it.
var ErrReauthorizationRequired = errors.New("authorization is no longer valid")

// Refresher is the capability a TokenProvider may have: obtain a new credential
// on demand, because the server has just said the current one is no good.
//
// It is separate from TokenProvider on purpose. TokenProvider answers "give me a
// token", which a static credential answers fine; only a provider that holds a
// refresh grant can answer "give me a different one", and asking the others
// would be asking for something they do not have.
type Refresher interface {
	ForceRefresh(ctx context.Context) error
}

// ForceRefresh obtains a new access token without consulting the local clock.
//
// Token() refreshes only a token it believes has expired, and ExpiresAt is this
// process's opinion: a server that revoked the credential answers 401 while
// every local check still passes, so nothing in Token() ever notices. That is
// the case this exists for — the caller has an answer from the server and needs
// a credential that outlives it, or none.
//
// On success the new token is cached and persisted. When the authorization
// server refuses the refresh — or there is no refresh grant to spend — the
// credential is discarded and the refusal recorded (see refuse), and the error
// wraps ErrReauthorizationRequired. Discarding is the point: keeping a token the
// server refuses produces the same 401 on every later request including the next
// start, because needsPersistedAuth reads "a token with a refresh token" as "no
// authorization needed" and would never ask again.
//
// A refresh that fails without an answer — a timeout, a 503 — discards nothing.
// That is the absence of a decision about the credential, so the credential
// stays and the caller gets the transport's own error.
func (p *PersistentTokenProvider) ForceRefresh(ctx context.Context) error {
	if err := p.refusal(); err != nil {
		return err
	}

	tok := p.getCached()
	if tok == nil {
		tok = p.tryLoadFromDisk()
	}

	if tok != nil && tok.RefreshToken != "" && p.canRefresh() {
		newTok, refreshErr := p.refreshToken(ctx, tok.RefreshToken)
		if refreshErr == nil {
			p.setCached(newTok)
			p.persistToken(newTok)
			return nil
		}
		// The authorization server never answered, so it has said nothing about
		// this credential: keep it and report the failure as what it is. The next
		// request tries again, and a restart still has a token to start from.
		if !isRefused(refreshErr) {
			return refreshErr
		}
		return p.refuse(ctx, fmt.Sprintf("refresh failed: %v", refreshErr))
	}

	// Nothing to refresh with: a token issued without a refresh grant, or a
	// provider built without refresh configuration. Dead either way.
	return p.refuse(ctx, "no refresh token")
}

// InvalidateToken clears the cached token and deletes the persisted one from
// disk.
//
// Its caller is refuse, and only after a decision: the delete is the part that
// costs an authorization, so it is spent on the case that has already proved the
// credential is dead — a refresh the authorization server refused, or no grant
// to spend — never on a bare 401, and never on a refresh that went unanswered.
//
// The cache and the file are all it can reach: the inner provider holds the same
// credential, which is why refuse also records the decision.
func (p *PersistentTokenProvider) InvalidateToken(_ context.Context) error {
	p.mu.Lock()
	p.cached = nil
	p.mu.Unlock()

	if p.store != nil {
		if err := p.store.DeleteToken(p.serverID); err != nil {
			return err
		}
	}
	return nil
}

// persistToken saves the token to disk via the store.
// Errors are silently ignored — persistence is best-effort, and a failed write
// costs the next start a refresh rather than a new authorization: a refresh
// only happens when the file was readable, so the old token is still there.
func (p *PersistentTokenProvider) persistToken(tok *Token) {
	if p.store == nil {
		return
	}
	_ = p.store.SaveToken(p.serverID, tok) // best-effort
}
