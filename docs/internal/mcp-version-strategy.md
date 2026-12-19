# MCP Version Strategy: One Revision, One File

> Status: decision record — revisit if the specification stabilizes (see the end)
> Applies to: `internal/mcp`

Each MCP protocol revision is implemented in its own file. Duplication between
those files is accepted, deliberately, and is not a refactor waiting to happen.

This page exists because the rule keeps getting re-litigated. Five near-identical
files read as accidental copy-paste, and every reader who thinks so proposes
folding them together — a change that would look like cleanup and would be a
regression. The reasoning below is the answer, so the next reader does not have
to rediscover it.

## The rule

- One file per revision, named for its date: `adapter_v20251125.go`,
  `adapter_v20260728.go`.
- Shared code names no revision. `newAdapter` is the single place a version
  string appears, because something has to pick the object.
- Anything a revision can answer differently is a method on `Adapter`, implemented
  in that revision's file — `ProtocolVersion`, `Handshake`, `BuildRequestMeta`,
  `ValidateResult`, `CancelByNotification`, `ValidateConfig`,
  `AnswersServerRequests`, `ResourceIndicator`, `PrepareTools`, `StartPush`,
  `OnClose`.
- A revision that has to be special-cased anywhere else is a revision whose file
  is incomplete.

## Why: the specification is not monotonic

The reason a shared implementation is wrong here is not that versions differ —
parameterized code handles that. It is that MCP **removes** what it previously
required, so no "version ≥ X implies Y" model survives contact with the document:

| Revision | What it did |
|---|---|
| `2024-11-05` | HTTP+SSE transport (client opens a GET stream, server sends an `endpoint` event) |
| `2025-03-26` | Streamable HTTP replaces it; protocol sessions (`Mcp-Session-Id`); a server-to-client GET stream; `Last-Event-ID` resumption |
| `2025-06-18` | `MCP-Protocol-Version` becomes required, with "assume 2025-03-26 when absent" |
| `2025-11-25` | Same transport shape; the session header is spelled `MCP-Session-Id` in the document |
| `2026-07-28` | Removes sessions, the GET stream, resumption, `initialize`, `ping`, `logging/setLevel`, `roots/list_changed`, `resources/subscribe` and server-to-client requests. Adds `server/discover`, MRTR, `subscriptions/listen`, a required `resultType`, required `ttlMs`/`cacheScope`, and the `Mcp-Method`/`Mcp-Name`/`Mcp-Param-*` headers. Moves tasks to an extension, and renumbers the error codes it had introduced in its own earlier drafts |

Every one of those removals is a feature that a "shared, version-aware" adapter
would have had to keep and switch off — and a month later switch back on, or
delete.

## Why the axis is not only the revision

A revision and a transport together decide behavior, and the cross-product has
holes:

| Behavior | stdio | HTTP |
|---|---|---|
| Cancellation | a notification, at every revision | a notification until `2025-11-25`; closing the response stream since `2026-07-28` |
| Server-to-client requests | answered by writing to stdin | answered by POSTing, before `2026-07-28` |
| Change notifications | the shared channel (unasked until `2026-07-28`, then `subscriptions/listen`) | a GET stream until `2025-11-25`, then the `subscriptions/listen` response stream |
| `2024-11-05` | the only transport | does not exist |

So a version alone cannot answer, and a transport alone cannot either. The
revision's own file states both halves — that is why `PrepareTools` and
`CancelByNotification` take the transport: the question is genuinely about the
pair, and the file for that revision is the only place that can answer it.

## The trap

The predictable failure is treating the duplication as accidental. It is not, and
the corollaries are worth stating because each one looks like an improvement:

- **Extracting what two adjacent revisions share is a regression.** It makes the
  next revision edit code that belongs to revisions already shipped, and a bug
  fixed for the new one silently changes what the old one claims to do.
- **A version literal in shared code is a smell, not a shortcut.** It means a
  revision's file is missing an answer. Move the decision into that file.
- **A data-driven capability table is the most tempting and the most fragile.**
  It hides the history behind booleans, and the first reversal after it is
  written makes it lie.

## What is shared, and how the duplication stays honest

Shared: transport framing and JSON-RPC dispatch, pagination, error text,
notification plumbing, OAuth. None of these is something a revision answers
differently.

Not shared: anything in the list of `Adapter` methods above.

Duplication itself is not the risk — **unverified** duplication is. Four files
copied from a neighbor and never checked against their own documents is how the
2026-07-28 compliance review found four MUST-level gaps in the OAuth chapters
([mcp-2026-07-28-spec-compliance.md](mcp-2026-07-28-spec-compliance.md) is the
record of that review). Two
guards, both cheap:

- `internal/mcp/adapter_conformance_test.go` — one table, one row per revision,
  holding every revision to its stated answers. Adding a revision means adding a
  row, which forces the answers to be said out loud.
- `internal/mcp/legacy_wire_test.go` — the bytes, against a real server: session
  header received and echoed, protocol version header, GET stream, DELETE. The
  conformance table can only ask a revision about itself; this one watches what it
  sends.

Adding a revision: copy the closest file in time, correct it against that
revision's own document, add a conformance row, add a wire test.

## The cost we accept

- About 300 lines per revision — 1,600 across the five, the newest and largest
  being the one that has diverged most.
- Interface changes touch five files, and the boilerplate methods are mostly
  `return nil`.
- The compiler catches a missing method. Nothing catches a wrong answer — that is
  what the conformance table is for.

## When to revisit this decision

If the specification settles — two consecutive revisions that remove nothing —
the trade flips: parameterized shared code would then be an accurate model rather
than a fiction, and the duplication would stop buying anything. Until then, each
revision copying its own protocol is the honest representation of a protocol that
keeps changing its mind.
