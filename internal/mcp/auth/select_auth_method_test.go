package auth

// Which client authentication method to present, decided with both sides in view.
//
// A server advertising client_secret_basic is telling a confidential client what
// to do and telling a public one nothing: the method is a way of presenting a
// secret, and a public client has none — its PKCE verifier is the authentication.
// Deciding from the server's list alone made a secret-less client choose
// client_secret_basic, and the exchange then failed asking for a secret that was
// never configured. The list is one input; whether there is a secret is the other.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSelectAuthMethod(t *testing.T) {
	tests := []struct {
		name       string
		advertised []string
		hasSecret  bool
		want       string
		wantErr    bool
	}{
		{
			name:      "nothing advertised, a secret to present",
			hasSecret: true,
			want:      AuthMethodClientSecretBasic, // RFC 8414's default
		},
		{
			name:      "nothing advertised, no secret",
			hasSecret: false,
			want:      AuthMethodNone, // a public client; basic is impossible for it
		},
		{
			name:       "basic advertised, a secret to present",
			advertised: []string{AuthMethodClientSecretBasic},
			hasSecret:  true,
			want:       AuthMethodClientSecretBasic,
		},
		{
			name:       "basic advertised, no secret",
			advertised: []string{AuthMethodClientSecretBasic},
			hasSecret:  false,
			wantErr:    true, // the fix is a secret in mcp.conf, not a guess
		},
		{
			name:       "post advertised, no secret",
			advertised: []string{AuthMethodClientSecretPost},
			hasSecret:  false,
			wantErr:    true,
		},
		{
			name:       "both advertised, a secret to present",
			advertised: []string{AuthMethodClientSecretPost, AuthMethodClientSecretBasic},
			hasSecret:  true,
			want:       AuthMethodClientSecretBasic,
		},
		{
			name:       "both advertised, no secret",
			advertised: []string{AuthMethodClientSecretBasic, AuthMethodClientSecretPost},
			hasSecret:  false,
			wantErr:    true,
		},
		{
			name:       "none advertised, no secret",
			advertised: []string{AuthMethodNone},
			hasSecret:  false,
			want:       AuthMethodNone,
		},
		{
			name:       "none advertised, a secret to present",
			advertised: []string{AuthMethodNone},
			hasSecret:  true,
			want:       AuthMethodNone, // the server allows exactly this
		},
		{
			name:       "public client offered both, no secret",
			advertised: []string{AuthMethodClientSecretBasic, AuthMethodNone},
			hasSecret:  false,
			want:       AuthMethodNone,
		},
		{
			name:       "only a method this client cannot use",
			advertised: []string{"private_key_jwt"},
			hasSecret:  true,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta := &ASMetadata{Issuer: "https://auth.example.com", TokenEndpointAuthMethodsSupported: tt.advertised}
			got, err := SelectAuthMethod(meta, tt.hasSecret)

			if tt.wantErr {
				if err == nil {
					t.Fatalf("SelectAuthMethod = %q, want an error", got)
				}
				if !errors.Is(err, ErrUnsupportedAuthMethod) {
					t.Errorf("error = %v, want it to wrap ErrUnsupportedAuthMethod", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("SelectAuthMethod: %v", err)
			}
			if got != tt.want {
				t.Errorf("SelectAuthMethod = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestSelectAuthMethodNamesWhatItCannotUse: the error has to say which decision
// failed and on what, because the two reasons behind it have different fixes.
func TestSelectAuthMethodErrorNamesTheMethods(t *testing.T) {
	meta := &ASMetadata{
		Issuer:                            "https://auth.example.com",
		TokenEndpointAuthMethodsSupported: []string{AuthMethodClientSecretPost},
	}

	_, err := SelectAuthMethod(meta, false)
	if err == nil {
		t.Fatal("SelectAuthMethod accepted a secret-bearing method for a client with no secret")
	}
	for _, want := range []string{"client_secret_post", "auth-client-secret"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to mention %q", err, want)
		}
	}
}

// TestExchangeCodePublicClientSendsNoSecret is the reported failure, end to end:
// a server whose metadata advertises no client authentication methods, and a
// client configured with only a client id. The exchange must go out as a public
// client and succeed, not fail asking for a secret that was never configured.
func TestExchangeCodePublicClientSendsNoSecret(t *testing.T) {
	var authorization, form string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		authorization = r.Header.Get("Authorization")
		form = r.PostForm.Encode()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"at","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()

	meta := &ASMetadata{Issuer: srv.URL, TokenEndpoint: srv.URL}
	pkce, err := NewPKCE()
	if err != nil {
		t.Fatal(err)
	}

	tok, err := ExchangeCode(t.Context(), meta, &AuthCodeConfig{
		ClientID: "public-client",
	}, pkce, "https://app.example.com/cb", "the-code")
	if err != nil {
		t.Fatalf("ExchangeCode: %v", err)
	}
	if tok.AccessToken != "at" {
		t.Errorf("access token = %q, want at", tok.AccessToken)
	}

	if authorization != "" {
		t.Errorf("Authorization = %q, want no client authentication for a public client", authorization)
	}
	if strings.Contains(form, "client_secret") {
		t.Errorf("form = %q, want no secret", form)
	}
	if !strings.Contains(form, "code_verifier") {
		t.Errorf("form = %q, want the PKCE verifier, which is this client's authentication", form)
	}
}
