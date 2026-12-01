# MCP 2026-07-28 Specification Compliance

> Status: tracking document — last updated 2026-12
> Applies to: `internal/mcp` (client-side 2026-07-28 protocol support)

AlayaCore implemented the MCP `2026-07-28` protocol **before its release**
(implementation landed 2026-07-14 against the draft; the spec was published
2026-07-28). This document records the differences between our 0728
implementation and the released specification.

## Summary

The draft → release transition introduced **no breaking changes** for our
implementation. The only post-release schema change (`271ecc9a` in
modelcontextprotocol) touched `subscriptions/listen` envelopes, which we do
not implement.

A second review against the released text (2026-12) found four more MUST-level
gaps and two robustness defects that the release check had missed — the OAuth
half was read against the pre-release draft, where the credential-binding and
metadata-validation paragraphs did not yet exist. All are fixed; the table
below is the complete list. What remains is a list of deliberate feature-scope
decisions, all declared in the adapter doc comment.

## Release-verified: draft vs 2026-07-28 schema

`diff schema/draft schema/2026-07-28` shows only doc-link differences.
The sole released-schema fix (`SubscriptionsListenResultMeta` rename +
`SubscriptionsListenResultResponse` envelope) affects only
`subscriptions/listen` — not implemented by AlayaCore, so no impact.

## Fixed MUST-level gaps

| # | Gap | Spec requirement | Fix |
|---|-----|------------------|-----|
| 1 | OAuth `resource` parameter (RFC 8707) missing from authorization / token / refresh requests | MUST be included in both authorization and token requests; MUST use the canonical MCP server URL | `4383487`, `651848a` — `AuthCodeConfig.Resource` / `RefreshConfig.Resource`, sent only for proto-version `2026-07-28` |
| 2 | OAuth `iss` parameter (RFC 9207) not validated before redeeming the authorization code | MUST validate a present `iss` against the recorded issuer (exact match, no RFC 3986 normalization); reject absent `iss` when the AS advertises `authorization_response_iss_parameter_supported` | `b069468` — `auth.ValidateIssParam`, callback captures `iss`, threaded through `:mcp_confirm` |
| 3 | `x-mcp-header` constraint violations silently skipped instead of rejecting the tool | MUST reject tool definitions with violating annotations (exclude from `tools/list`, log warning): RFC 9110 token header names, case-insensitive uniqueness, primitive types only (no `number`), statically-reachable placement, integer safe range ±2⁵³ | `08a919c` — `validateXMcpHeaderAnnotations` + `ListTools` filtering (2026-07-28 + HTTP only) |
| 4 | `Mcp-Name` header not Base64 sentinel-encoded for unsafe values | MUST encode values that are not safe plain-ASCII header values as `=?base64?...?=` (also re-encode values matching the sentinel pattern) | `296cec7` — `EnrichRequest` routes `Mcp-Name` through `encodeHeaderValue` |
| 5 | Leftovers from pre-release drafts | Released `Tool` has no `execution`/`taskSupport` (tasks → extension); `DiscoverResult` has no top-level `serverInfo` (server identity in `_meta.io.modelcontextprotocol/serverInfo`); `ping` removed from 2026-07-28; `resources` capability has `subscribe` + `listChanged` | `310e4dc` — removed `ToolExecution`, parse `_meta` serverInfo in handshake, dropped unused `Client.Ping()`, added `ServerResourceCapabilities.Subscribe` |
| 6 | Persisted credentials not bound to the authorization server that issued them | MUST key persisted credentials by the issuer identifier, MUST NOT reuse them with a different authorization server, MUST re-register when it changes (SEP-2352) | `c44e836a` — `Token.Issuer` persisted, `Client.loadPersistedToken` reuses a token only when its issuer is the one just discovered; anything else is deleted and re-authorized |
| 7 | Authorization server metadata accepted without checking its `issuer` | MUST be identical to the issuer identifier the well-known URL was built from; otherwise MUST NOT use it (RFC 8414 §3.3 / OIDC Discovery §4.3) | `d41941a4` — `fetchMetadata` compares against the expected issuer and refuses a mismatch |
| 8 | Well-known URLs wrong for an issuer with a path component | MUST try path-insertion forms first: `{origin}/.well-known/oauth-authorization-server{path}`, then the OIDC equivalents (RFC 8414 §3.1) | `d41941a4` — `wellKnownURLs` builds all three candidates for a pathed issuer |
| 9 | An empty `x-mcp-header` parameter value produced no header | MUST mirror a parameter that has a value, including the empty string; a server MUST reject a body value the header does not mirror | `390b478b` — `encodeHeaderValue` reports "mirrorable" separately from "encoded", and `formatSafeInteger` reports out-of-range explicitly |
| 10 | An HTTP error status was decoded as a successful response | The `-3202x` codes are specified with `400 Bad Request`; an intermediary is only required to send the status, not a JSON-RPC body | `418fce91` — `SendReceive` answers the status first, keeping the server's JSON-RPC error when there is one |
| 11 | 2026-07-28 connections answered server-to-client requests | The revision removed them and forbids the client writing JSON-RPC responses | `edd4e1a5` — `StdioTransport` stays silent when the revision has no server requests |

## Deliberate feature-scope decisions (declared in `adapter_v20260728.go`)

These are optional (or SHOULD-level) spec features that AlayaCore does not
implement. They do not violate MUST requirements.

| Feature | Spec status | Notes |
|---------|-------------|-------|
| MRTR input requests (`inputRequests`: elicitation / sampling / roots) | Active | Refused, naming what the server asked for. This client declares none of those capabilities, so a conforming server cannot send them; the state-only form (`requestState`) is implemented |
| `subscriptions/listen` beyond change detection | Active | The stream is opened after the lists are read, for the list types the server declared `listChanged` for; its `list_changed` notifications mark the server stale. Nothing is re-read: MCP content is frozen into the request prefix, so a change is answered with an error and a restart (`docs/architecture.md#mcp-content`). The acknowledged filter is compared with what was asked for, and a declined type is reported — otherwise the session would wait for a report that cannot come. `resourceSubscriptions` and `notifications/resources/updated` are not used |
| Response caching (`ttlMs` / `cacheScope` on list/read results) | Active | Fields parsed but ignored; list results are not cached |
| `extensions` in `ClientCapabilities` / `ServerCapabilities` | Active | Not declared; optional MCP extensions beyond core protocol unsupported |
| OpenTelemetry trace context (`traceparent`, `tracestate`, `baggage` in `_meta`) | Documented convention | Not propagated |
| Emitting `-32020` / `-32021` / `-32022` | Active (reserved range) | AlayaCore is a client and produces none of them. Receiving is handled: `-32022` names the versions the server accepts plus the `proto-version` edit, `-32021` names the missing capability, and `-32020` takes the server out of service and is reported — deliberately **not** the re-list-and-retry the spec asks for, which would rewrite the frozen prefix (`rpc_errors.go`) |
| Tasks (`io.modelcontextprotocol/tasks` extension) | Extension | Not implemented (moved out of core by SEP-2663) |
| Elicitation | Active (under MRTR) | Not implemented |
| Progress notifications | Active | `progressToken` never set; incoming progress notifications discarded |
| Roots / Sampling / Logging | Deprecated (SEP-2577) | Intentionally not implemented |
| stdio process restart on unexpected termination | SHOULD | Client transitions to `StateFailed`, reports it, and stays failed; the user restarts the process, which is the same recovery a mid-session change takes |
| `resources/templates/list` | Active (client MAY) | Implemented — read once with the resources and written into the same prompt fragment. A failure to list them is a debug-log line, not a failed server: the resources that were listed are still real |
| `completion/complete` | Active (client MAY) | Not implemented |
| Scope selection strategy (`WWW-Authenticate` scope → `scopes_supported` priority) | SHOULD | Uses configured scopes only |

## Version-boundary guarantees

Shared code paths (OAuth, callback chain, `ListTools`) are shared across all
supported protocol versions (`2024-11-05` … `2026-07-28`). Version-specific
behavior is gated as follows so legacy servers are never affected:

- RFC 8707 `resource`: sent only when `proto-version=2026-07-28`
  (`initializer.go`, `client.go`); empty for legacy → parameter omitted entirely
- RFC 9207 `iss`: validated only when present in the callback; legacy
  authorization servers do not send `iss`, so validation is skipped
- `x-mcp-header` tool rejection: enabled only for 2026-07-28 over the HTTP
  transport; other versions/transports keep lenient behavior (the spec
  allows ignoring the annotation entirely)
- `Mcp-Name` / `Mcp-Param-*` headers: 2026-07-28 HTTP only (legacy adapters
  have no-op `SetToolHeaderMappings`)
- `ping`: kept in the stdio transport and legacy adapters (still valid in
  `2024-11-05` … `2025-11-25`); removed only from the 2026-07-28 client path
- server-to-client request replies: answered for every revision except
  `2026-07-28`, which removed them and forbids the client writing a response
  (`StdioTransport.SetServerRequestsAllowed`)
- MRTR `requestState` replay: `2026-07-28` only — earlier adapters never see a
  `resultType`, so `ValidateResult` cannot pass one through
- credential issuer binding, AS-metadata issuer validation, and HTTP error
  status handling are **not** version-gated: they are OAuth and transport
  correctness, so a `2025-11-25` server gets the same treatment as a
  `2026-07-28` one

## Known observations (accepted, no code change)

Reviewed after the fixes above; all four are intentional non-issues
documented for future maintainers:

1. **RFC 9207 `iss` not validated on callback error responses.** The
   `error`/`error_description` callback path does not parse `iss`. RFC 9207
   also covers error responses, but AlayaCore never redeems a code on that
   path — the error is only displayed — so the attack surface is limited to
   cosmetic error text. If error handling is ever extended, `iss` should be
   validated there too (`auth.ValidateIssParam`).
2. **`collectAllXMcpHeaderAnnotations` recurses into data containers.**
   The whole-schema walk also descends into data keywords (`enum`, `const`,
   `default`, …). In the pathological case where a data value contains an
   `x-mcp-header` key, the tool would be conservatively rejected. This is
   extremely unlikely and the direction is safe (reject, never allow);
   a future cleanup could skip known data keywords.
3. **`ListTools` parses the input schema twice.** `validateXMcpHeaderAnnotations`
   re-runs `parseHeaderMappings` for the reachability count. `ListTools` is
   called once per server at init (no refresh path), so the cost is
   negligible; the duplicate call could be eliminated by passing the parsed
   mappings in, but it is not worth the signature churn.
4. **No auto-recovery on `HeaderMismatch` (`-32020`).** The transport spec
   says a client that receives `HeaderMismatch` because `Mcp-Param-*`
   headers are missing/mismatched SHOULD re-fetch `tools/list` and retry.
   AlayaCore does not retry, and cannot: the tool definitions were frozen at
   startup, and re-reading them would rewrite the request prefix and drop the
   provider's cache for the conversation. The mismatch is treated as evidence
   that the server changed, which is reported and answered with a restart.

## Verification

Each change was verified with `go build ./...`, `go test ./...`,
`make lint`, and `gofmt`. Tests covering the version boundaries:

- `internal/mcp/auth/authcode_test.go` — RFC 9207 validation rules
- `internal/mcp/auth/token_refresh_test.go` — resource param present/absent
- `internal/platform/oauth_test.go` — callback `iss` capture + state check
- `internal/mcp/header_mappings_test.go` — x-mcp-header constraint cases
- `internal/mcp/xmcpheader_reject_test.go` — ListTools rejection (0728)
  vs retention (2025-11-25)
- `internal/mcp/adapter_v20260728_test.go` — Mcp-Name encoding + headers,
  param headers reaching the server
- `internal/mcp/http_transport_status_test.go` — error statuses keep the
  server's JSON-RPC error; a non-JSON-RPC body is a status error, not a result
- `internal/mcp/rpc_errors_test.go` — `-32022` / `-32021` messages, and
  everything else left alone
- `internal/mcp/token_issuer_test.go` — token reuse decisions by issuer
- `internal/mcp/initializer_token_test.go` — reuse vs re-authorize end to end
- `internal/mcp/stdio_server_requests_test.go` — silence on 2026-07-28
- `internal/mcp/client_test.go` — MRTR state replay, bounded at one retry
