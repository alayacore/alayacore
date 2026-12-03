package auth

// A refused refresh is a decision, and the provider has to remember it.
//
// Token() is otherwise a sequence of attempts — the clock, the disk, the grant,
// the fallback — and each step is a reason to try the next. A refusal is the one
// answer that is not: the authorization server has said this credential is not
// coming back. The fallback holds the same credential a second time (the
// authorization-code flow hands its token to the provider as the inner one), so
// a provider that forgets which answer it got hands the refused token out again
// on the next request, spends the grant a second time, and writes back to disk
// the token it was told to discard — undoing the discard that makes the next
// start ask.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// refusedTokenServer answers every refresh with 400 invalid_grant, and counts
// how many times it was asked. The count is the assertion that matters: a
// decision already made is not worth a second round trip.
func refusedTokenServer(t *testing.T) (*httptest.Server, *int32) {
	t.Helper()
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
	}))
	t.Cleanup(ts.Close)
	return ts, &calls
}

// TestRefusedCredentialIsNotHandedOutAgain: the refusal ends the sequence. The
// same credential lives in the cache, in the fallback and on disk, and all three
// have to stop offering it — otherwise every later request in this process
// repeats the exchange that was just refused, which is both a doomed request and
// a grant attempt the authorization server has already answered.
func TestRefusedCredentialIsNotHandedOutAgain(t *testing.T) {
	ts, calls := refusedTokenServer(t)

	store := NewFileTokenStore(t.TempDir())
	expired := &Token{
		AccessToken:  "expired-token",
		TokenType:    "Bearer",
		RefreshToken: "revoked-refresh",
		ExpiresAt:    time.Now().Add(-time.Minute),
	}
	if err := store.SaveToken("srv", expired); err != nil {
		t.Fatalf("seed token: %v", err)
	}

	// The fallback holds the same credential: this is what setupAuth builds for
	// the authorization-code flow.
	pp := NewPersistentTokenProvider(&StaticProvider{TokenValue: expired}, store, "srv", &RefreshConfig{
		TokenEndpoint: ts.URL,
		ClientID:      "client",
		ClientSecret:  "secret",
	})
	ctx := context.Background()

	if _, err := pp.Token(ctx); !errors.Is(err, ErrReauthorizationRequired) {
		t.Fatalf("Token() error = %v, want it to wrap ErrReauthorizationRequired", err)
	}
	if n := atomic.LoadInt32(calls); n != 1 {
		t.Fatalf("refresh endpoint called %d times, want 1 — one refusal is enough to know", n)
	}

	// Second call: the same answer, and no new round trip.
	if _, err := pp.Token(ctx); !errors.Is(err, ErrReauthorizationRequired) {
		t.Fatalf("second Token() error = %v, want it to wrap ErrReauthorizationRequired", err)
	}
	if n := atomic.LoadInt32(calls); n != 1 {
		t.Errorf("refresh endpoint called %d times after a refusal, want 1 — the decision was already made", n)
	}

	// The other door to the same credential.
	if err := pp.ForceRefresh(ctx); !errors.Is(err, ErrReauthorizationRequired) {
		t.Fatalf("ForceRefresh() error = %v, want it to wrap ErrReauthorizationRequired", err)
	}
	if n := atomic.LoadInt32(calls); n != 1 {
		t.Errorf("ForceRefresh() called the refresh endpoint again (%d calls)", n)
	}

	// Nothing may still offer it: not the cache, and not the disk — a token
	// written back here is one the next start trusts and the next request is
	// refused for.
	if tok := pp.getCached(); tok != nil {
		t.Errorf("the refused credential is still cached (%+v)", tok)
	}
	if loaded, err := store.LoadToken("srv"); err != nil || loaded != nil {
		t.Errorf("the refused credential is back on disk (%+v, %v)", loaded, err)
	}
}

// TestTransientRefreshFailureKeepsTheCredential is the other side of the same
// rule, pinned so a fix for the refusal cannot swallow it: a 503 is the absence
// of a decision, so the credential stays and the request may still go out with
// it — a token endpoint that was briefly unreachable must not cost an
// authorization.
func TestTransientRefreshFailureKeepsTheCredential(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer ts.Close()

	store := NewFileTokenStore(t.TempDir())
	expired := &Token{
		AccessToken:  "expired-token",
		TokenType:    "Bearer",
		RefreshToken: "refresh",
		ExpiresAt:    time.Now().Add(-time.Minute),
	}
	if err := store.SaveToken("srv", expired); err != nil {
		t.Fatalf("seed token: %v", err)
	}
	pp := NewPersistentTokenProvider(nil, store, "srv", &RefreshConfig{
		TokenEndpoint: ts.URL,
		ClientID:      "client",
		ClientSecret:  "secret",
	})

	tok, err := pp.Token(context.Background())
	if err != nil {
		t.Fatalf("Token() error = %v, want the expired token and no error", err)
	}
	if tok == nil || tok.AccessToken != "expired-token" {
		t.Fatalf("Token() = %+v, want the expired token (the request may still succeed with it)", tok)
	}
	if loaded, err := store.LoadToken("srv"); err != nil || loaded == nil {
		t.Errorf("an unanswered refresh lost the credential (%+v, %v)", loaded, err)
	}
}
