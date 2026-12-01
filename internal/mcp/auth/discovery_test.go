package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWellKnownURLs(t *testing.T) {
	urls := wellKnownURLs("https://auth.example.com")
	if len(urls) != 2 {
		t.Fatalf("expected 2 URLs, got %d", len(urls))
	}
	if urls[0] != "https://auth.example.com/.well-known/oauth-authorization-server" {
		t.Errorf("urls[0] = %q", urls[0])
	}
	if urls[1] != "https://auth.example.com/.well-known/openid-configuration" {
		t.Errorf("urls[1] = %q", urls[1])
	}
}

// TestWellKnownURLs_WithPath pins the priority order RFC 8414 §3.1 prescribes
// for an issuer that has a path: the well-known segment is inserted before the
// path for both suffixes, and the OIDC suffix is also appended to the issuer.
func TestWellKnownURLs_WithPath(t *testing.T) {
	want := []string{
		"https://auth.example.com/.well-known/oauth-authorization-server/tenant1",
		"https://auth.example.com/.well-known/openid-configuration/tenant1",
		"https://auth.example.com/tenant1/.well-known/openid-configuration",
	}
	got := wellKnownURLs("https://auth.example.com/tenant1")
	if len(got) != len(want) {
		t.Fatalf("got %d URLs, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("urls[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// A trailing slash on the issuer must not double the separator.
	got = wellKnownURLs("https://auth.example.com/tenant1/")
	if len(got) != len(want) || got[0] != want[0] {
		t.Errorf("trailing-slash issuer produced %v, want %v", got, want)
	}
}

func TestDiscoverASMetadata_OAuth(t *testing.T) {
	var meta ASMetadata
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/oauth-authorization-server" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(meta)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	// A real server names itself as the issuer its well-known URL was built
	// from, which is what the metadata check requires.
	meta = ASMetadata{
		Issuer:                        ts.URL,
		AuthorizationEndpoint:         ts.URL + "/authorize",
		TokenEndpoint:                 ts.URL + "/token",
		CodeChallengeMethodsSupported: []string{"S256"},
	}

	result, err := DiscoverASMetadata(context.Background(), ts.URL)
	if err != nil {
		t.Fatalf("DiscoverASMetadata() error = %v", err)
	}

	if result.Issuer != meta.Issuer {
		t.Errorf("issuer = %q, want %q", result.Issuer, meta.Issuer)
	}
	if result.AuthorizationEndpoint != meta.AuthorizationEndpoint {
		t.Errorf("auth endpoint = %q, want %q", result.AuthorizationEndpoint, meta.AuthorizationEndpoint)
	}
	if result.TokenEndpoint != meta.TokenEndpoint {
		t.Errorf("token endpoint = %q, want %q", result.TokenEndpoint, meta.TokenEndpoint)
	}
}

// TestDiscoverASMetadata_RejectsIssuerMismatch: a document served at a
// discoverable location that names a different issuer must not be used, even
// though it is otherwise complete and well-formed.
func TestDiscoverASMetadata_RejectsIssuerMismatch(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issuer":"https://attacker.example",` +
			`"authorization_endpoint":"https://attacker.example/authorize",` +
			`"token_endpoint":"https://attacker.example/token"}`))
	}))
	defer ts.Close()

	meta, err := DiscoverASMetadata(context.Background(), ts.URL)
	if err == nil {
		t.Fatalf("metadata naming another issuer was accepted: %+v", meta)
	}
	if !strings.Contains(err.Error(), "issuer mismatch") {
		t.Errorf("error = %q, want it to name the mismatch", err)
	}
	if !strings.Contains(err.Error(), "https://attacker.example") {
		t.Errorf("error = %q, want it to quote the claimed issuer", err)
	}
}

func TestDiscoverASMetadata_NotFound(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	_, err := DiscoverASMetadata(context.Background(), ts.URL)
	if err == nil {
		t.Fatal("expected error for 404")
	}
}

func TestDiscoverASMetadata_Incomplete(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"issuer":"https://example.com"}`))
	}))
	defer ts.Close()

	_, err := DiscoverASMetadata(context.Background(), ts.URL)
	if err == nil {
		t.Fatal("expected error for incomplete metadata")
	}
}
