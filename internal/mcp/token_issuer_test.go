package mcp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/mcp/auth"
)

// testIssuer is the authorization server the tests below disagree or agree with.
const testIssuer = "https://auth.example.com"

// newAuthCodeClient builds a client configured for an authorization code
// server, with the given token already in dir (nil for none).
func newAuthCodeClient(t *testing.T, dir string, stored *auth.Token) (*Client, *auth.FileTokenStore) {
	t.Helper()

	store := auth.NewFileTokenStore(dir)
	if stored != nil {
		if err := store.SaveToken("srv", stored); err != nil {
			t.Fatalf("SaveToken: %v", err)
		}
	}

	c := NewClient(ServerConfig{
		Name:         "srv",
		URL:          "https://example.com/mcp",
		ProtoVersion: protocolVersion20260728,
		TokenStore:   store,
		Auth: &AuthConfig{
			Type:     AuthTypeAuthorizationCode,
			ClientID: "client-id",
		},
	})
	return c, store
}

// authCodeClient is newAuthCodeClient in a fresh directory.
func authCodeClient(t *testing.T, stored *auth.Token) (*Client, *auth.FileTokenStore) {
	t.Helper()
	return newAuthCodeClient(t, t.TempDir(), stored)
}

// tokenFileExists reports whether a token is still cached for "srv".
func tokenFileExists(t *testing.T, store *auth.FileTokenStore) bool {
	t.Helper()
	token, err := store.LoadToken("srv")
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	return token != nil
}

// TestLoadPersistedToken_IssuerMatches: the cached token belongs to the
// authorization server that is still in use, so it is reused.
func TestLoadPersistedToken_IssuerMatches(t *testing.T) {
	c, _ := authCodeClient(t, &auth.Token{
		AccessToken: "access",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(time.Hour),
		Issuer:      testIssuer,
	})

	if !c.loadPersistedToken(testIssuer) {
		t.Fatal("loadPersistedToken = false, want the matching token to be loaded")
	}
	if c.config.Auth.obtainedToken == nil {
		t.Fatal("obtainedToken is nil after a successful load")
	}
	if c.needsPersistedAuth() {
		t.Error("needsPersistedAuth = true, want false once the token is in hand")
	}
}

// TestLoadPersistedToken_IssuerDiffers: the server now points at a different
// authorization server, so its credentials must not be presented there. The
// file is deleted as well, so the same refusal is not repeated on every start.
func TestLoadPersistedToken_IssuerDiffers(t *testing.T) {
	c, store := authCodeClient(t, &auth.Token{
		AccessToken: "access",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(time.Hour),
		Issuer:      "https://old.example.com",
	})

	if c.loadPersistedToken(testIssuer) {
		t.Fatal("loadPersistedToken = true, want a token from another issuer refused")
	}
	if c.config.Auth.obtainedToken != nil {
		t.Error("obtainedToken set from a token issued by another authorization server")
	}
	if tokenFileExists(t, store) {
		t.Error("token file survived; it would be refused again on every start")
	}
}

// TestLoadPersistedToken_NoIssuer: a token that names no authorization server
// cannot be shown to belong to this one, so it is not used either. This is the
// same rule as a different issuer, not an exception for it.
func TestLoadPersistedToken_NoIssuer(t *testing.T) {
	c, store := authCodeClient(t, &auth.Token{
		AccessToken: "access",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(time.Hour),
	})

	if c.loadPersistedToken(testIssuer) {
		t.Fatal("loadPersistedToken = true, want an unverifiable token refused")
	}
	if c.config.Auth.obtainedToken != nil {
		t.Error("obtainedToken set from a token that names no issuer")
	}
	if tokenFileExists(t, store) {
		t.Error("token file with no issuer survived the refusal")
	}
}

// TestLoadPersistedToken_Unusable: a matching issuer is not enough — an expired
// token with nothing to refresh with cannot stand in for an authorization.
func TestLoadPersistedToken_Unusable(t *testing.T) {
	c, store := authCodeClient(t, &auth.Token{
		AccessToken: "expired",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(-time.Hour),
		Issuer:      testIssuer,
	})

	if c.loadPersistedToken(testIssuer) {
		t.Fatal("loadPersistedToken = true, want an expired token without a refresh token refused")
	}
	// Kept: it belongs here, and only needs authorizing again.
	if !tokenFileExists(t, store) {
		t.Error("token file deleted for a token that belongs to this issuer")
	}
}

// TestLoadPersistedToken_ExpiredButRefreshable: the refresh token is what makes
// an expired token usable, and the issuer says where it may be used.
func TestLoadPersistedToken_ExpiredButRefreshable(t *testing.T) {
	c, _ := authCodeClient(t, &auth.Token{
		AccessToken:  "expired",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(-time.Hour),
		RefreshToken: "refresh",
		Issuer:       testIssuer,
	})

	if !c.loadPersistedToken(testIssuer) {
		t.Fatal("loadPersistedToken = false, want an expired token with a refresh token loaded")
	}
}

// TestLoadPersistedToken_NoStore: with no store there is nothing to load, and
// nothing to refuse.
func TestLoadPersistedToken_NoStore(t *testing.T) {
	c := NewClient(ServerConfig{
		Name:         "srv",
		URL:          "https://example.com/mcp",
		ProtoVersion: protocolVersion20260728,
		Auth:         &AuthConfig{Type: AuthTypeAuthorizationCode, ClientID: "client-id"},
	})

	if c.loadPersistedToken(testIssuer) {
		t.Error("loadPersistedToken = true with no token store")
	}
	if !c.needsPersistedAuth() {
		t.Error("needsPersistedAuth = false without a token or a store")
	}
}

// TestLoadPersistedToken_IgnoresStaticAuth: static tokens come from the config
// and are not bound to a discovered authorization server.
func TestLoadPersistedToken_IgnoresStaticAuth(t *testing.T) {
	dir := t.TempDir()
	store := auth.NewFileTokenStore(dir)
	if err := store.SaveToken("srv", &auth.Token{
		AccessToken: "access",
		ExpiresAt:   time.Now().Add(time.Hour),
		Issuer:      testIssuer,
	}); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}

	c := NewClient(ServerConfig{
		Name:         "srv",
		URL:          "https://example.com/mcp",
		ProtoVersion: protocolVersion20260728,
		TokenStore:   store,
		Auth:         &AuthConfig{Type: AuthTypeStatic, Token: "static-token"},
	})

	if c.loadPersistedToken(testIssuer) {
		t.Error("loadPersistedToken = true for static auth")
	}
	if c.usesAuthorizationCode() {
		t.Error("usesAuthorizationCode = true for static auth")
	}
	// The store must be untouched: static auth never uses it.
	if !tokenFileExists(t, store) {
		t.Error("static auth deleted a store entry it does not own")
	}
}

// TestNeedsPersistedAuth_DoesNotLoad pins the split: asking whether
// authorization is needed must not be the thing that supplies the credential,
// or a caller that asks first would bypass the issuer check.
func TestNeedsPersistedAuth_DoesNotLoad(t *testing.T) {
	c, _ := authCodeClient(t, &auth.Token{
		AccessToken: "access",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(time.Hour),
		Issuer:      testIssuer,
	})

	if c.needsPersistedAuth() {
		t.Fatal("needsPersistedAuth = true with a usable token on disk")
	}
	if c.config.Auth.obtainedToken != nil {
		t.Error("needsPersistedAuth loaded the token; loading is loadPersistedToken's job")
	}
}

// TestLoadPersistedToken_UnreadableFileIsNotFatal: a cache that cannot be read
// is treated as "no token" — the flow that follows is the only way back.
func TestLoadPersistedToken_UnreadableFileIsNotFatal(t *testing.T) {
	dir := t.TempDir()
	// A directory where the token file belongs makes the read fail.
	if err := os.Mkdir(filepath.Join(dir, "srv.conf"), 0o700); err != nil {
		t.Fatal(err)
	}

	c, _ := newAuthCodeClient(t, dir, nil)

	if c.loadPersistedToken(testIssuer) {
		t.Error("loadPersistedToken = true for an unreadable token file")
	}
	if !c.needsPersistedAuth() {
		t.Error("needsPersistedAuth = false for an unreadable token file")
	}
}
