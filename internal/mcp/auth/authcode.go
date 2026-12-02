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
	"time"

	"github.com/alayacore/alayacore/internal/httpx"
)

// Client authentication methods for the OAuth token endpoint.
const (
	AuthMethodClientSecretBasic = "client_secret_basic"
	AuthMethodClientSecretPost  = "client_secret_post"
	AuthMethodNone              = "none"
)

// ErrUnsupportedAuthMethod is returned when the authorization server only
// advertises client authentication methods that this client does not support.
var ErrUnsupportedAuthMethod = errors.New("server requires a client authentication method not supported by this client")

// SelectAuthMethod determines the client authentication method to use.
//
// hasSecret is what the client has. client_secret_basic and client_secret_post
// are both ways of presenting a secret, so neither is usable without one: a
// server advertising them says nothing about a public client, whose PKCE
// verifier is the authentication. RFC 8414's default when a server advertises
// nothing at all is client_secret_basic, which is right for a client holding a
// secret and impossible for one that is not — choosing it there guaranteed the
// exchange would fail with a demand for a secret that does not exist.
func SelectAuthMethod(meta *ASMetadata, hasSecret bool) (string, error) {
	advertised := meta.TokenEndpointAuthMethodsSupported
	if len(advertised) == 0 {
		if hasSecret {
			return AuthMethodClientSecretBasic, nil
		}
		return AuthMethodNone, nil
	}

	hasBasic := false
	hasPost := false
	hasNone := false
	for _, m := range advertised {
		switch m {
		case AuthMethodClientSecretBasic:
			hasBasic = true
		case AuthMethodClientSecretPost:
			hasPost = true
		case AuthMethodNone:
			hasNone = true
		}
	}

	switch {
	case hasBasic && hasSecret:
		return AuthMethodClientSecretBasic, nil
	case hasPost && hasSecret:
		return AuthMethodClientSecretPost, nil
	case hasNone:
		return AuthMethodNone, nil
	}

	// Nothing advertised is usable here, and which reason it is decides the fix:
	// a missing secret is a line in mcp.conf, the rest is a server this client
	// cannot talk to at all. Saying which, with the methods in the message,
	// keeps the reader from having to guess.
	if !hasSecret && (hasBasic || hasPost) {
		return "", fmt.Errorf("%w: %s accepts %s and this server has no auth-client-secret "+
			"(add one to mcp.conf, or use an authorization server that allows public clients)",
			ErrUnsupportedAuthMethod, meta.Issuer, strings.Join(advertised, ", "))
	}
	return "", fmt.Errorf("%w: %s accepts %s", ErrUnsupportedAuthMethod, meta.Issuer, strings.Join(advertised, ", "))
}

// AuthCodeConfig holds parameters for the authorization code flow.
//
//nolint:revive // stutter is acceptable for clarity
type AuthCodeConfig struct {
	ClientID     string
	ClientSecret string // optional, for confidential clients
	Scopes       []string
	// Resource is the RFC 8707 resource indicator (the canonical MCP
	// server URL). Required by the 2026-07-28 protocol (MUST be included
	// in authorization and token requests); empty for legacy versions.
	Resource string
}

// BuildAuthorizationURL constructs the authorization URL with all required parameters.
func BuildAuthorizationURL(meta *ASMetadata, cfg *AuthCodeConfig, pkce *PKCEParams, redirectURI, state string) (string, error) {
	params := url.Values{}
	params.Set("response_type", "code")
	params.Set("client_id", cfg.ClientID)
	params.Set("code_challenge", pkce.CodeChallenge)
	params.Set("code_challenge_method", pkce.Method)

	if len(cfg.Scopes) > 0 {
		params.Set("scope", strings.Join(cfg.Scopes, " "))
	}

	if cfg.Resource != "" {
		params.Set("resource", cfg.Resource)
	}

	u, err := url.Parse(meta.AuthorizationEndpoint)
	if err != nil {
		return "", fmt.Errorf("parse authorization_endpoint: %w", err)
	}
	// Build query string from safe params, then manually append
	// placeholders so they remain raw ({{...}}) in the URL.
	q := params.Encode()
	q += "&redirect_uri=" + redirectURI + "&state=" + state
	u.RawQuery = q
	return u.String(), nil
}

// ExchangeCode exchanges the authorization code for tokens at the token endpoint.
func ExchangeCode(ctx context.Context, meta *ASMetadata, cfg *AuthCodeConfig, pkce *PKCEParams, redirectURI, code string) (*Token, error) {
	data := url.Values{}
	data.Set("grant_type", "authorization_code")
	data.Set("code", code)
	data.Set("redirect_uri", redirectURI)
	data.Set("code_verifier", pkce.CodeVerifier)
	data.Set("client_id", cfg.ClientID)

	if cfg.Resource != "" {
		data.Set("resource", cfg.Resource)
	}

	authMethod, err := SelectAuthMethod(meta, cfg.ClientSecret != "")
	if err != nil {
		return nil, err
	}
	// The method is chosen with the secret in hand, so a secret-bearing method
	// is only ever returned to a client that has one.
	useBasic := authMethod == AuthMethodClientSecretBasic && cfg.ClientSecret != ""
	usePost := authMethod == AuthMethodClientSecretPost && cfg.ClientSecret != ""
	// If the server only supports "none" (public client), don't send
	// any client authentication regardless of configured client_secret.
	// Sending credentials when the server explicitly says it only supports
	// "none" will be rejected.
	if usePost {
		data.Set("client_secret", cfg.ClientSecret)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", meta.TokenEndpoint,
		strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("token request: %w", err)
	}

	if useBasic {
		auth := base64.StdEncoding.EncodeToString([]byte(cfg.ClientID + ":" + cfg.ClientSecret))
		req.Header.Set("Authorization", "Basic "+auth)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	return doTokenRequest(req)
}

// doTokenRequest performs the HTTP POST and parses the token response.
func doTokenRequest(req *http.Request) (*Token, error) {
	client := &http.Client{Timeout: 30 * time.Second, Transport: httpx.NewTransport()}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	body, err := readCapped(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read token response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token endpoint returned %d: %s", resp.StatusCode, snippet(body))
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
		Scope        string `json:"scope,omitempty"`
		RefreshToken string `json:"refresh_token,omitempty"`
		Error        string `json:"error,omitempty"`
		ErrorDesc    string `json:"error_description,omitempty"`
	}
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return nil, fmt.Errorf("parse token response: %w (body: %s)", err, snippet(body))
	}

	if tokenResp.Error != "" {
		return nil, fmt.Errorf("token endpoint error: %s: %s", tokenResp.Error, tokenResp.ErrorDesc)
	}

	if tokenResp.AccessToken == "" {
		return nil, fmt.Errorf("token endpoint returned no access_token (body: %s)", snippet(body))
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
	}
	if tokenResp.Scope != "" {
		token.Scopes = strings.Split(tokenResp.Scope, " ")
	}

	return token, nil
}

// ValidateIssParam validates the RFC 9207 `iss` parameter from an
// authorization response against the recorded authorization server
// issuer, per RFC 9207 Section 2.4. It MUST be called before the
// authorization code is transmitted to any token endpoint.
//
// Rules:
//   - If the authorization server advertises
//     `authorization_response_iss_parameter_supported: true` and `iss` is
//     absent, the response MUST be rejected.
//   - A present `iss` MUST exactly match the recorded issuer. No scheme or
//     host case folding, default-port elision, trailing-slash, or
//     percent-encoding normalization (RFC 3986 Sections 6.2.2-6.2.3) is
//     applied before comparison.
//
// Legacy protocol versions do not define RFC 9207; when the metadata does
// not advertise support and no `iss` is present, validation passes.
func ValidateIssParam(meta *ASMetadata, iss string) error {
	if meta == nil {
		return nil
	}
	if iss == "" {
		if meta.AuthorizationResponseIssParameter != nil && *meta.AuthorizationResponseIssParameter {
			return fmt.Errorf("authorization response missing required iss parameter (RFC 9207)")
		}
		return nil
	}
	if iss != meta.Issuer {
		return fmt.Errorf("authorization response iss %q does not match recorded issuer %q (RFC 9207)",
			iss, meta.Issuer)
	}
	return nil
}
