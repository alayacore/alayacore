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
}

func newAuthServer(t *testing.T) *authServer {
	t.Helper()

	s := &authServer{}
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
