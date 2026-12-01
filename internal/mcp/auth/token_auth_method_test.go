package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// newRefreshEndpoint serves a token endpoint and reports the Authorization and
// form bodies of each refresh it receives.
func newRefreshEndpoint(t *testing.T) *tokenRecordingServer {
	t.Helper()

	rec := &tokenRecordingServer{}
	rec.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		rec.mu.Lock()
		rec.authorization = append(rec.authorization, r.Header.Get("Authorization"))
		rec.form = append(rec.form, r.PostForm.Encode())
		rec.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new-access",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	t.Cleanup(rec.Close)
	return rec
}

type tokenRecordingServer struct {
	*httptest.Server
	mu            sync.Mutex
	authorization []string
	form          []string
}

func (s *tokenRecordingServer) last() (authorization, form string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.authorization) == 0 {
		return "", ""
	}
	return s.authorization[len(s.authorization)-1], s.form[len(s.form)-1]
}

// expiredProvider builds a provider holding an expired token with a refresh
// grant, using the given client authentication method and secret.
func expiredProvider(t *testing.T, tokenEndpoint, method, secret string) *PersistentTokenProvider {
	t.Helper()

	inner := &StaticProvider{TokenValue: &Token{
		AccessToken:  "expired",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(-time.Hour),
		RefreshToken: "refresh-token",
	}}
	return NewPersistentTokenProvider(inner, nil, "srv", &RefreshConfig{
		TokenEndpoint:    tokenEndpoint,
		ClientID:         "client-id",
		ClientSecret:     secret,
		ClientAuthMethod: method,
	})
}

// TestRefreshWithoutRecordedMethodUsesBasic: an unrecorded client
// authentication method must not turn a confidential refresh into an
// unauthenticated one. RFC 8414's default is client_secret_basic, so that is
// what goes out — the credential is sent rather than dropped.
func TestRefreshWithoutRecordedMethodUsesBasic(t *testing.T) {
	srv := newRefreshEndpoint(t)
	provider := expiredProvider(t, srv.URL, "", "s3cret")

	if _, err := provider.Token(context.Background()); err != nil {
		t.Fatalf("Token() error = %v", err)
	}

	authorization, form := srv.last()
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("client-id:s3cret"))
	if authorization != want {
		t.Errorf("Authorization = %q, want %q", authorization, want)
	}
	if strings.Contains(form, "client_secret") {
		t.Errorf("form = %q, want the secret in the header, not the body", form)
	}
}

// TestRefreshWithoutRecordedMethodUsesNoneWhenThereIsNoSecret: a client without
// a secret is a public client, and the refresh goes out that way rather than
// demanding a credential it never had.
//
// Asserted through ForceRefresh, which is the path a 401 takes: Token() reports
// the fallback credential for an expired token on purpose (the server, not the
// local clock, says whether it is dead), so this decision cannot surface there.
func TestRefreshWithoutRecordedMethodUsesNoneWhenThereIsNoSecret(t *testing.T) {
	srv := newRefreshEndpoint(t)
	provider := expiredProvider(t, srv.URL, "", "")
	provider.setCached(&Token{
		AccessToken:  "expired",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(-time.Hour),
		RefreshToken: "refresh-token",
	})

	if err := provider.ForceRefresh(context.Background()); err != nil {
		t.Fatalf("ForceRefresh: %v", err)
	}

	authorization, form := srv.last()
	if authorization != "" {
		t.Errorf("Authorization = %q, want none for a public client", authorization)
	}
	if strings.Contains(form, "client_secret") {
		t.Errorf("form = %q, want no secret in the body", form)
	}
	if !strings.Contains(form, "grant_type=refresh_token") {
		t.Errorf("form = %q, want the refresh grant", form)
	}
}

// TestRefreshWithRecordedMethodIsHonoured: when the method is recorded, it wins
// over the default — including "none", where the token endpoint must be called
// with no client authentication at all.
func TestRefreshWithRecordedMethodIsHonoured(t *testing.T) {
	srv := newRefreshEndpoint(t)
	provider := expiredProvider(t, srv.URL, AuthMethodNone, "")

	if _, err := provider.Token(context.Background()); err != nil {
		t.Fatalf("Token() error = %v", err)
	}

	authorization, form := srv.last()
	if authorization != "" {
		t.Errorf("Authorization = %q, want none for a public client", authorization)
	}
	if !strings.Contains(form, "grant_type=refresh_token") {
		t.Errorf("form = %q, want the refresh grant", form)
	}
}
