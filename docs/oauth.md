# MCP OAuth 2.1 Authorization

AlayaCore supports OAuth 2.1 **authorization_code** flow for MCP servers
that require user authentication. When a server declares `auth-type:
authorization_code`, AlayaCore handles the entire flow:

1. **Discovery** — Find the authorization server and its endpoints
2. **Authorization** — Open the user's browser to grant consent
3. **Token exchange** — Swap the authorization code for tokens
4. **Token refresh** — Automatically renew expired tokens

## Prerequisites

Before using `authorization_code` auth, you must **register an OAuth app**
with the service. For example, for GitHub Copilot:

1. Go to **GitHub Settings → Developer settings → OAuth Apps → New OAuth App**
2. Set the **Authorization callback URL** to `http://127.0.0.1` (AlayaCore
   will append the actual port and path at runtime)
3. After registration, note your **Client ID** and **Client Secret**

Then configure them in `mcp.conf`:

```ini
server: github
url: https://api.githubcopilot.com/mcp/
auth-type: authorization_code
auth-client-id: <your-client-id>
auth-client-secret: <your-client-secret>
```

> **Tip:** Some services (e.g. GitHub) support public OAuth clients that
> do not require a `client_secret` when used with PKCE. For those services,
> you can omit `auth-client-secret`.

## Configuration

```ini
server: github
url: https://api.githubcopilot.com/mcp/
auth-type: authorization_code
auth-client-id: Iv1.xxxxxxxxxxxxxxxx
auth-client-secret: xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

| Field | Required | Description |
|-------|----------|-------------|
| `auth-type` | Yes for OAuth | `authorization_code` or `static` |
| `auth-client-id` | Yes for `authorization_code` | Your OAuth app's client ID |
| `auth-client-secret` | No | OAuth client secret (required by most services) |
| `auth-scopes` | No | JSON array of OAuth scopes to request (e.g. `["repo", "gist"]`) |

For `static` auth, provide a pre-obtained token:

```ini
server: my-service
url: https://example.com/mcp
auth-type: static
auth-token: <your-token>
```

## Flow Overview

```
┌───────────┐      ┌──────────────────┐      ┌────────────────┐      ┌────────────┐
│  User     │      │  AlayaCore       │      │  Auth Server   │      │ MCP Server │
│ (Browser) │      │                  │      │  (e.g. GitHub) │      │            │
└────┬──────┘      └────────┬─────────┘      └────────┬───────┘      └─────┬──────┘
     │                      │                         │                    │
     │                      │  1. Connect             │                    │
     │                      │ ────────────────────────│───────────────────►│
     │                      │                         │                    │
     │                      │  2. 401 + WWW-Authenticate                   │
     │                      │ ◄────────────────────────────────────────────│
     │                      │                         │                    │
     │                      │  3. Discover AS metadata                     │
     │                      │ ───────────────────────►│                    │
     │                      │ ◄───────────────────────│                    │
     │                      │   (authorization_endpoint, token_endpoint)   │
     │                      │                         │                    │
     │                      │  4. Build auth URL      │                    │
     │                      │   (with PKCE challenge) │                    │
     │                      │                         │                    │
     │  5. Open browser     │                         │                    │
     │◄─────────────────────│                         │                    │
     │                      │                         │                    │
     │  6. Authorize        │                         │                    │
     │───────────────────────────────────────────────►│                    │
     │                      │                         │                    │
     │  7. Redirect to      │                         │                    │
     │     local callback   │                         │                    │
     │◄─────────────────────│                         │                    │
     │                      │                         │                    │
     │  8. Auth code        │                         │                    │
     │──────────────────────►                         │                    │
     │                      │                         │                    │
     │                      │  9. Exchange code       │                    │
     │                      │ ───────────────────────►│                    │
     │                      │ ◄───────────────────────│                    │
     │                      │   (access_token + refresh_token)             │
     │                      │                         │                    │
     │                      │ 10. Reconnect with token                     │
     │                      │ ────────────────────────│───────────────────►│
     │                      │                         │                    │
```

## Step-by-Step (GitHub Copilot Example)

### 1. Discovery

When AlayaCore connects to a server that requires OAuth, it first
discovers the authorization server metadata. For GitHub Copilot
(`https://api.githubcopilot.com/mcp`), the discovery chain is:

```
Step 2: Direct well-known at server URL
  GET https://api.githubcopilot.com/mcp/.well-known/oauth-authorization-server    → 404
  GET https://api.githubcopilot.com/mcp/.well-known/openid-configuration          → 404

Step 3: Protected Resource Discovery
  GET https://api.githubcopilot.com/mcp/.well-known/oauth-protected-resource      → 404
  POST https://api.githubcopilot.com/mcp  (unauthenticated)
       → 401 WWW-Authenticate: Bearer resource_metadata="https://api.githubcopilot.com/.well-known/oauth-protected-resource/mcp"
  GET https://api.githubcopilot.com/.well-known/oauth-protected-resource/mcp
       → 200 OK
       → authorization_servers: ["https://github.com"]

Step 4: Discover AS metadata on each authorization server
  GET https://github.com/.well-known/oauth-authorization-server                   → 404
  GET https://github.com/.well-known/openid-configuration                         → 200 OK
       → issuer: "https://github.com"
       → authorization_endpoint: "https://github.com/login/oauth/authorize"
       → token_endpoint: "https://github.com/login/oauth/access_token"
```

The full discovery chain implemented in `discoverASMetadata()` is:

1. **Configured token endpoint shortcut** — If `token_endpoint` is
   set in the server config, derive the issuer URL from it
   (e.g. `https://auth.example.com/token` → `https://auth.example.com`)
   and try `DiscoverASMetadata` on it directly.

2. **Direct well-known at server URL** — Probe
   `{serverUrl}/.well-known/oauth-authorization-server` and
   `{serverUrl}/.well-known/openid-configuration` (in that order).

3. **Protected Resource Discovery** — Call
   `DiscoverProtectedResource(serverURL)` which:
   a. Probes `{serverUrl}/.well-known/oauth-protected-resource` (root
      level) and `{baseUrl}/.well-known/oauth-protected-resource{path}`
      (path level, e.g. `/mcp`).
   b. Falls back to sending an unauthenticated POST request to the
      MCP server, which returns `401` with a `WWW-Authenticate:
      Bearer resource_metadata="<url>"` header. The resource metadata
      document is then fetched from that URL.
   c. Returns the `authorization_servers` list from the resource metadata.

4. **Authority discovery** — For each discovered authorization server
   URL, run `DiscoverASMetadata` (step 2) on it. Return the first
   successful result.

Each `DiscoverASMetadata` call probes two well-known paths in order:
`{issuer}/.well-known/oauth-authorization-server` (RFC 8414) then
`{issuer}/.well-known/openid-configuration` (OIDC fallback).

### 2. Authorization

AlayaCore builds the authorization URL with PKCE parameters and opens
it in the user's default browser:

```
https://github.com/login/oauth/authorize
  ?response_type=code
  &client_id=<your-client-id>
  &code_challenge=<SHA256 hash of code_verifier>
  &code_challenge_method=S256
  &redirect_uri=http://127.0.0.1:PORT/callback
  &state=<random CSRF token>
```

At the same time, AlayaCore starts a local HTTP server on a random
port to receive the callback (`http://127.0.0.1:PORT/callback`).

### 3. User Consent

The user logs into GitHub and grants consent in their browser.
GitHub redirects back to the local callback server:

```
HTTP 302 → http://127.0.0.1:PORT/callback
  ?code=<authorization_code>
  &state=<random CSRF token>
```

The callback server validates the `state` parameter (CSRF protection)
and extracts the authorization code.

### 4. Token Exchange

AlayaCore exchanges the authorization code for tokens:

```
POST https://github.com/login/oauth/access_token
Authorization: Basic <base64(client_id:client_secret)>
Content-Type: application/x-www-form-urlencoded
Accept: application/json

grant_type=authorization_code
&code=<authorization_code>
&redirect_uri=http://127.0.0.1:PORT/callback
&code_verifier=<original code_verifier>
&client_id=<your-client-id>

→ 200 OK
→ {
    "access_token": "ghu_...",
    "token_type": "Bearer",
    "expires_in": 28800,
    "refresh_token": "ghr_...",
    "scope": ""
  }
```

#### Which client authentication is used

The method comes from two things together: what the authorization server's
metadata advertises (`token_endpoint_auth_methods_supported`) and whether
`auth-client-secret` is configured.

- A secret configured, and the server advertising `client_secret_basic` (or
  advertising nothing, where RFC 8414 makes that the default): the secret goes in
  the `Authorization` header, as above. `client_secret_post` sends it in the body
  instead, for servers that only accept that.
- No secret configured — a public client using PKCE: **no client
  authentication is sent at all**, and the PKCE verifier is what proves the
  exchange belongs to this client.
- No secret configured, and the server advertising only a secret-bearing method:
  this is a configuration error, not something to guess around. The reported
  failure names the server, the methods it accepts, and the missing
  `auth-client-secret`.

With `--debug-log`, the discovery that decided it is recorded — the metadata
document's URL, its issuer, and the methods it advertised — because which
candidate wins is what changes when a server that used to work starts failing.

### 5. Connect with Token

AlayaCore saves the token to disk (`~/.alayacore/mcp-cache/{server}.conf`)
and reconnects to the MCP server with the access token in the
`Authorization` header:

```
Authorization: Bearer ghu_...
```

The server accepts the connection and AlayaCore proceeds to
discover tools.

## Token Refresh

When an access token expires, AlayaCore automatically refreshes it
using the stored refresh token:

```
POST https://github.com/login/oauth/access_token
Authorization: Basic <base64(client_id:client_secret)>
Content-Type: application/x-www-form-urlencoded

grant_type=refresh_token
&refresh_token=<stored refresh_token>
&client_id=<your-client-id>

→ 200 OK
→ {
    "access_token": "ghu_...",
    "token_type": "Bearer",
    "expires_in": 28800,
    "refresh_token": "ghr_..."
  }
```

As with the exchange, the `Authorization` header appears only when a client
secret is configured (see [Which client authentication is
used](#which-client-authentication-is-used)); a public client sends `client_id`
in the body and no client authentication at all. For the protocol revisions that
define it, the request also carries the RFC 8707 `resource` indicator naming the
MCP server.

If the authorization server refuses the refresh — the refresh token expired or
was revoked — AlayaCore discards the stored credential (memory and disk) and
answers the request with an error saying the server needs authorization again.
It does not re-send the request with the refused token, and nothing later in the
same run offers it again either: the decision is recorded, so a second request
reports it instead of spending the grant a second time.

Discarding is what brings the prompt back. When the refusal lands during
startup's handshake, the same start asks: the connection that failed with
`re-authorize this server` is answered by running the authorization flow, and no
restart is needed. A refusal that lands *after* startup, on a tool call, still
ends that call with the error — the tool list and instructions the session runs
on [are frozen](architecture.md#mcp-content), so a fresh credential would not
change them — and the next start asks. Deleting
`~/.alayacore/mcp-cache/{server}.conf` by hand is the manual form of the same
reset, and was the only way out before the discard existed.

A refresh that fails without an answer — a timeout, a 503 — is not a refusal.
The credential is kept and the request fails with the transport's error, so a
server that was briefly unreachable does not cost an authorization.

## A Token the Server Revokes

Expiry is not the only way a token stops working. A server may revoke one at any
time, and every local check still passes: the token has not expired, so nothing
in the refresh logic ever looks at it. That case arrives as a 401 on a request,
which AlayaCore answers by forcing one refresh rather than by sending the same
token again — a retry with the credential the server just refused can only be
refused again.

That answer needs a refresh grant to spend, and the two credentials without one
end differently:

- A `static` credential (`auth-type: static`) cannot produce a different one, so
  the request is retried once with the same token and the server's refusal —
  `POST: status 401 …` — is what the caller sees.
- An `authorization_code` credential issued without a refresh token has nothing
  to renew either, so it is discarded and the request ends with the same
  "re-authorize" error a refused refresh produces.

A server that refuses with something other than 401 — a 403 from a gateway, or an
error carried inside a 200 response — never reaches that branch, so nothing is
discarded and the next start reuses the credential the server keeps refusing.
When every request fails that way, deleting `~/.alayacore/mcp-cache/{server}.conf`
by hand is what makes the next start ask. Discarding on a 403 is deliberately not
done: a gateway that blocks a request and a credential missing a scope produce the
same status, and spending an authorization on that guess costs more than the
escape it would save.

## Token Storage

Tokens are persisted to disk at `~/.alayacore/mcp-cache/{server}.conf`:

```ini
access-token: "ghu_..."
token-type: "Bearer"
refresh-token: "ghr_..."
expires-at: 1744112345
scopes: ["repo", "gist"]
token-endpoint: "https://github.com/login/oauth/access_token"
client-id: "<your-client-id>"
client-auth-method: "client_secret_basic"
```

The format uses the same key-value syntax as `mcp.conf`, with JSON-encoded
values for arrays and maps — and the keys are spelled the same way, with
hyphens. The file is a cache, not a record: one this build cannot parse (a key
it no longer reads, a truncated write) is removed as it is reported, so the next
start authorizes fresh instead of re-reading a file that can only fail.

On start, tokens are loaded from disk. If the stored token is expired, it is
refreshed automatically without user interaction. If there is no usable
credential — the file is gone, or what it held was refused when the connection
presented it — the authorization flow runs.

## The `:mcp-authorize` Command

In the **Terminal (TUI)** adapter, when a server requires OAuth
authorization, a confirmation dialog is displayed. The user can:

- **Accept**: Press Enter — opens the browser to the authorization URL
- **Decline**: Press Esc — sends `:mcp-decline <server>` to skip the server
- **Manual**: Type `:mcp-authorize <server> <code> <redirect_uri>` to
  provide an authorization code obtained out-of-band

In the **PlainIO** adapter, when a server requires OAuth authorization,
the adapter prints the authorization URL to stdout, starts a local
callback server on `127.0.0.1` (replacing the `{{redirect_uri}}` and
`{{state}}` placeholders), and tries to open the browser automatically.
Once the code arrives, the adapter sends `:mcp-authorize` itself — no typing
needed, which is what makes the flow work with a piped stdin, where there
is nothing to type into at all. The output shows the filled-in URL:

```
[mcp: server "github" requires authorization]
[mcp: opening browser for "github"…]
[mcp: if the browser doesn't open, visit:]
https://github.com/login/oauth/authorize?redirect_uri=http%3A%2F%2F127.0.0.1%3A45231%2Fcallback&state=...
```

The **TerseIO** adapter runs the same automatic flow (shared code); its
progress lines and URL go to stderr, since stdout carries only the final
answer. Because it has no stdin left to type into, a server whose automatic
authorization does not complete is **declined** rather than left pending —
MCP init then settles and the prompt runs without that server's tools.

All three adapters share this flow (`internal/mcpauth`): the **Terminal** starts
it only after the user accepts the confirmation dialog, and shows its progress
and failures in notice/error windows. A flow stops when its server connects by
another path (for example a typed `:mcp-authorize`) or when MCP initialization
settles (`:mcp-skip`), so a callback wait never outlives the authorization it
was waiting for.

> **Invariant:** the input stream stays open until the session exits. The
> automatic flow submits its `:mcp-authorize` on that stream, and stdin is
> usually exhausted (and `CE` sent) long before the browser comes back — so an
> adapter that closed it at EOF would turn every automatic authorization into a
> silent decline: the write fails, the server is never authorized, and nothing
> reports it.

The manual fallback commands are printed where they are needed — when the
browser could not be opened, and when the callback wait times out after 5
minutes. The timeout is also what a browser opened on **another machine**
produces: its redirect reaches that machine's `127.0.0.1`, so the callback
here never fires.

```
[mcp: authorization for "github" timed out]
[mcp: to finish by hand (code = the ?code= value in the redirect URL), type:]
:mcp-authorize github <code> http://127.0.0.1:45231/callback
[mcp: to skip this server: :mcp-decline github]
```

To finish by hand: open the printed URL, read the authorization code off
the redirect (the browser shows a connection error — the code is in the
address bar), and type that command with `<code>` replaced. The redirect
URI is spelled out rather than left as a placeholder because the adapter
knows the value it substituted into the URL, which leaves `<code>` as the
only thing to fill in; the command line carries no `[mcp: …]` prefix for
it to be copied with. The redirect URI is spelled out for the same reason
the URL is printed bare — it is meant to be selected and typed.

A server name holding a space is printed percent-encoded in those commands
(`my server` → `my+server`): a command argument is one whitespace-separated
token, and the encoding is unambiguous — `%` and `+` cannot appear in a server
name. The automatic flow encodes the name itself, so a server named `my server`
authorizes without anyone typing the token.

`:mcp-decline <server>` skips just that server (the rest of MCP init and
any other server's authorization stay intact); `:mcp-skip` cancels the
whole init.

## External URLs Summary

| Step | Method | URL | Description |
|------|--------|-----|-------------|
| AS Discovery (probe) | GET | `{issuer}/.well-known/oauth-authorization-server` | RFC 8414 metadata |
| AS Discovery (fallback) | GET | `{issuer}/.well-known/openid-configuration` | OIDC fallback |
| Protected Resource (well-known) | GET | `{server}/.well-known/oauth-protected-resource` | RFC 9728 metadata |
| Protected Resource (401 fallback) | POST | `{mcp-server}` | Triggers `WWW-Authenticate` header, then fetches the metadata URL from it |
| Authorization | GET | `{authorization_endpoint}` | User grants consent in browser |
| Token Exchange | POST | `{token_endpoint}` | Swap code for tokens |
| Token Refresh | POST | `{token_endpoint}` | Renew expired token |

Only two of these are user-facing interactive services:

- **Authorization endpoint** — the user authorizes in their browser
- **Token endpoint** — AlayaCore exchanges and refreshes tokens server-to-server

## Security Notes

- **PKCE** (Proof Key for Code Exchange) is always used for
  `authorization_code` flow, preventing authorization code
  interception attacks
- **State parameter** provides CSRF protection for the callback
- **Your own credentials** — you register and control your own OAuth
  app credentials, reducing the risk of shared credential revocation
  or rate-limiting
- **Tokens are stored on disk** with the same permissions as other
  config files (`~/.alayacore/mcp-cache/`)
