package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/alayacore/alayacore/internal/httpx"
)

// ASMetadata holds the discovered authorization server metadata
// (RFC 8414 / OpenID Connect Discovery).
type ASMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	JWKSetURI                         string   `json:"jwks_uri,omitempty"`
	RegistrationEndpoint              string   `json:"registration_endpoint,omitempty"`
	ScopesSupported                   []string `json:"scopes_supported,omitempty"`
	ResponseTypesSupported            []string `json:"response_types_supported,omitempty"`
	GrantTypesSupported               []string `json:"grant_types_supported,omitempty"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported,omitempty"`
	AuthorizationResponseIssParameter *bool    `json:"authorization_response_iss_parameter_supported,omitempty"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported,omitempty"`
	UserInfoEndpoint                  string   `json:"userinfo_endpoint,omitempty"`

	// SourceURL is where this document was fetched from. Not part of the wire:
	// it is recorded so a report can say which candidate won, which is the first
	// question when a server's behavior changes.
	SourceURL string `json:"-"`
}

// DiscoverASMetadata fetches authorization server metadata from the given
// issuer URL by probing well-known endpoints per RFC 8414 and OpenID Connect.
//
// Every candidate is built from the same issuer identifier, and the document
// each one returns is checked against it: a document whose `issuer` is not
// that identifier is not used (RFC 8414 §3.3, OIDC Discovery §4.3).
func DiscoverASMetadata(ctx context.Context, issuerURL string) (*ASMetadata, error) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: httpx.NewTransport()}

	urls := wellKnownURLs(issuerURL)
	misses := make([]string, 0, len(urls))
	for _, u := range urls {
		meta, err := fetchMetadata(ctx, client, u, issuerURL)
		if err == nil {
			return meta, nil
		}
		// Kept, not dropped: "no metadata found" alone hides the reason that
		// usually matters, which is a candidate that answered with the wrong
		// issuer.
		misses = append(misses, fmt.Sprintf("%s: %v", u, err))
	}

	return nil, fmt.Errorf("no authorization server metadata found for %s (%s)",
		issuerURL, strings.Join(misses, "; "))
}

// wellKnownURLs generates the list of well-known URLs to try, in the priority
// order RFC 8414 §3.1 prescribes.
//
// An issuer with a path component (https://host/tenant1) has three candidates:
// the well-known segment is inserted before the path for both suffixes, and the
// OIDC suffix is also appended to the issuer itself. An issuer without a path
// has two.
func wellKnownURLs(issuerURL string) []string {
	base, path, ok := splitIssuer(issuerURL)
	if !ok {
		return []string{
			issuerURL + "/.well-known/oauth-authorization-server",
			issuerURL + "/.well-known/openid-configuration",
		}
	}
	return []string{
		base + "/.well-known/oauth-authorization-server" + path,
		base + "/.well-known/openid-configuration" + path,
		base + path + "/.well-known/openid-configuration",
	}
}

// splitIssuer splits an issuer with a path component into the origin and the
// path, dropping a trailing slash so the well-known segment does not end up
// doubled. ok is false for an issuer without a path — which RFC 8414 gives the
// two plain append forms to, not three — or for one that cannot be parsed.
func splitIssuer(issuerURL string) (base, path string, ok bool) {
	u, err := url.Parse(issuerURL)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	path = strings.TrimSuffix(u.Path, "/")
	if path == "" {
		return "", "", false
	}
	return u.Scheme + "://" + u.Host, path, true
}

// fetchMetadata attempts to retrieve and parse AS metadata from a URL.
// expectedIssuer is the issuer identifier the URL was constructed from; the
// document must name it.
func fetchMetadata(ctx context.Context, client *http.Client, url string, expectedIssuer string) (*ASMetadata, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned %d", url, resp.StatusCode)
	}

	body, err := readCapped(resp.Body)
	if err != nil {
		return nil, err
	}

	var meta ASMetadata
	if err := json.Unmarshal(body, &meta); err != nil {
		return nil, err
	}

	if meta.Issuer == "" || meta.AuthorizationEndpoint == "" || meta.TokenEndpoint == "" {
		return nil, fmt.Errorf("incomplete metadata at %s (missing issuer, authorization_endpoint, or token_endpoint)", url)
	}

	// RFC 8414 §3.3 / OIDC Discovery §4.3. Without this the document decides
	// what issuer it speaks for, and everything anchored to it later — the
	// RFC 9207 `iss` comparison, the credential binding — inherits the claim.
	if meta.Issuer != expectedIssuer {
		return nil, fmt.Errorf("issuer mismatch: document says %q, expected %q", meta.Issuer, expectedIssuer)
	}

	meta.SourceURL = url
	return &meta, nil
}
