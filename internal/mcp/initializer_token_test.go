package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/mcp/auth"
)

// authServer is a fake authorization server and MCP endpoint behind one URL.
//
// The issuer it advertises is derived from the well-known path it was asked on,
// so the same handler answers for any issuer prefix — which is what a real
// deployment does, and what lets a test point the client at /mcp and get
// http://host/mcp back as the issuer.
type authServer struct {
	*httptest.Server
	// mcpURL is the MCP endpoint (and the issuer identifier the client probes).
	mcpURL string

	// tokenStatus is what the token endpoint answers, when a test needs one to
	// answer at all. Zero leaves it a path nothing has to reach.
	tokenStatus int

	// mcpStatus, when set, is the MCP endpoint's answer to everything —
	// server/discover included, because that reply is what decides whether the
	// connection needs a fresh credential or a different server.
	mcpStatus int
}

// authServerOption configures the fake before it starts serving. Options rather
// than fields so every knob is written before a handler can read it.
type authServerOption func(*authServer)

// refuseTokens makes the token endpoint answer 400 invalid_grant: the
// authorization server deciding a grant is dead, as opposed to failing to
// answer — the distinction ForceRefresh is built on.
func refuseTokens() authServerOption {
	return func(s *authServer) { s.tokenStatus = http.StatusBadRequest }
}

// mcpAnswers gives the MCP endpoint one status for every request.
func mcpAnswers(status int) authServerOption {
	return func(s *authServer) { s.mcpStatus = status }
}

func newAuthServer(t *testing.T, opts ...authServerOption) *authServer {
	t.Helper()

	s := &authServer{}
	for _, opt := range opts {
		opt(s)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		const wellKnown = "/.well-known/oauth-authorization-server"
		if strings.HasPrefix(r.URL.Path, wellKnown) {
			// The issuer is the URL the well-known segment was inserted into.
			issuer := s.URL + strings.TrimPrefix(r.URL.Path, wellKnown)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 issuer,
				"authorization_endpoint": issuer + "/authorize",
				"token_endpoint":         issuer + "/token",
			})
			return
		}

		// Before the MCP branch: this path is the token endpoint the metadata
		// advertises, so it answers a refresh as a grant decision rather than
		// with whatever status the test gave the MCP endpoint.
		if strings.HasSuffix(r.URL.Path, "/token") {
			w.Header().Set("Content-Type", "application/json")
			status := s.tokenStatus
			if status == 0 {
				status = http.StatusNotFound
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"refresh token expired or revoked"}`))
			return
		}

		if s.mcpStatus != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(s.mcpStatus)
			_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
			return
		}

		// MCP endpoint: answer server/discover and nothing else.
		var req jsonrpcRequest
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)

		w.Header().Set("Content-Type", "application/json")
		if req.Method == methodDiscover {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": jsonrpcVersion,
				"id":      req.ID,
				"result": map[string]any{
					"resultType":        "complete",
					"supportedVersions": []string{protocolVersion20260728},
					"capabilities":      map[string]any{},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32601,"message":"Method not found"}}`))
	})

	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	s.mcpURL = s.URL + "/mcp"
	return s
}

// newInitializerFor builds an initializer with one authorization-code server
// pointing at mcpURL, and a token store holding stored (or nothing).
func newInitializerFor(t *testing.T, mcpURL string, stored *auth.Token) (*Initializer, *Client, *auth.FileTokenStore) {
	t.Helper()

	store := auth.NewFileTokenStore(t.TempDir())
	if stored != nil {
		if err := store.SaveToken("srv", stored); err != nil {
			t.Fatalf("SaveToken: %v", err)
		}
	}

	cfg := ServerConfig{
		Name:         "srv",
		URL:          mcpURL,
		ProtoVersion: protocolVersion20260728,
		TokenStore:   store,
		Auth: &AuthConfig{
			Type:     AuthTypeAuthorizationCode,
			ClientID: "client-id",
		},
	}
	in := NewInitializer([]ServerConfig{cfg})
	client := in.Manager().Clients()[0]
	return in, client, store
}

// TestConnectOAuth_ReusesTokenFromTheSameIssuer: the token on disk was issued
// by the authorization server this server still points at, so connecting must
// not ask the user to authorize again.
func TestConnectOAuth_ReusesTokenFromTheSameIssuer(t *testing.T) {
	srv := newAuthServer(t)

	in, client, _ := newInitializerFor(t, srv.mcpURL, &auth.Token{
		AccessToken: "access",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(time.Hour),
		Issuer:      srv.mcpURL,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := in.connectOAuth(ctx, client); err != nil {
		t.Fatalf("connectOAuth: %v", err)
	}
	if client.State() != StateReady {
		t.Errorf("state = %v, want ready", client.State())
	}
	select {
	case evt := <-in.Events():
		t.Fatalf("event %+v: the user was asked to authorize despite a usable token", evt)
	default:
	}
}

// TestConnectOAuth_ReauthorizesWhenTheIssuerChanged: the token on disk belongs
// to a different authorization server than the one this server points at now,
// so it must not be used — the flow asks the user instead.
func TestConnectOAuth_ReauthorizesWhenTheIssuerChanged(t *testing.T) {
	srv := newAuthServer(t)

	in, client, store := newInitializerFor(t, srv.mcpURL, &auth.Token{
		AccessToken: "access",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(time.Hour),
		Issuer:      "https://old.example.com",
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- in.connectOAuth(ctx, client) }()

	// The flow blocks on the user's answer; the event saying so is the proof
	// that the stored token was refused.
	select {
	case evt := <-in.Events():
		if evt.Type != InitAuthConfirm {
			t.Fatalf("event = %+v, want %s", evt, InitAuthConfirm)
		}
		if evt.Server != "srv" {
			t.Errorf("event.Server = %q, want srv", evt.Server)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the authorization prompt")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connectOAuth did not return after cancellation")
	}

	if tokenOnDisk, err := store.LoadToken("srv"); err != nil || tokenOnDisk != nil {
		t.Errorf("token from the old issuer survived: %+v, %v", tokenOnDisk, err)
	}

	// Nothing must have been sent to the new authorization server.
	if client.State() == StateReady {
		t.Error("client connected with credentials that were not authorized for this server")
	}
}

// TestConnectOAuth_ReauthorizesWhenTheStoredCredentialIsRefused: the file held
// something refreshable, so this start tried to connect with it; the MCP
// endpoint refused the token and the authorization server refused to replace
// it. The start has to ask the user, because asking is the one thing left to
// do and it is still in a position to do it. The failure it replaces —
// "re-authorize this server" — sent the user away to start the program again,
// which is the same question asked later with the same answer.
func TestConnectOAuth_ReauthorizesWhenTheStoredCredentialIsRefused(t *testing.T) {
	srv := newAuthServer(t, refuseTokens(), mcpAnswers(http.StatusUnauthorized))

	in, client, store := newInitializerFor(t, srv.mcpURL, &auth.Token{
		AccessToken:  "refused",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(-time.Minute),
		RefreshToken: "refused-refresh",
		Issuer:       srv.mcpURL,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- in.connectOAuth(ctx, client) }()

	select {
	case evt := <-in.Events():
		if evt.Type != InitAuthConfirm {
			t.Fatalf("event = %+v, want %s — a refused credential asks, it does not fail the start", evt, InitAuthConfirm)
		}
		if evt.Server != "srv" {
			t.Errorf("event.Server = %q, want srv", evt.Server)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the authorization prompt")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connectOAuth did not return after cancellation")
	}

	// The prompt is only honest if the credential it replaces is gone: a token
	// left on disk is one the next start reuses and the next request refuses.
	if tokenOnDisk, err := store.LoadToken("srv"); err != nil || tokenOnDisk != nil {
		t.Errorf("the refused credential survived: %+v, %v", tokenOnDisk, err)
	}
}

// TestConnectOAuth_FailsWhenTheFailureIsNotTheCredential: a server that answers
// 500 has said nothing about the credential, so the start reports the failure
// instead of asking the user to authorize a server that is simply broken.
// Pinned because the branch that answers a refused credential is one widening
// away from asking on every failed connection.
func TestConnectOAuth_FailsWhenTheFailureIsNotTheCredential(t *testing.T) {
	srv := newAuthServer(t, mcpAnswers(http.StatusInternalServerError))

	in, client, _ := newInitializerFor(t, srv.mcpURL, &auth.Token{
		AccessToken: "access",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(time.Hour),
		Issuer:      srv.mcpURL,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := in.connectOAuth(ctx, client); err == nil {
		t.Fatal("connectOAuth = nil, want the server's failure")
	}

	select {
	case evt := <-in.Events():
		t.Fatalf("event %+v: the user was asked to authorize over a server error", evt)
	default:
	}
}
