# MCP (Model Context Protocol)

AlayaCore can connect to external **MCP servers** to extend the agent's
toolset. MCP (Model Context Protocol) is an open standard that defines
how LLMs discover and invoke tools from external services — databases,
APIs, web scraping, code analysis, and more.

When MCP servers are configured, their tools and resources are automatically
discovered and merged with AlayaCore's built-in tools (`read`,
`edit`, `write`, `shell`). The agent can use all of them
transparently in the same tool-calling loop.

## Configuration

MCP servers are configured via the `mcp.conf` file in your config directory
(`~/.alayacore/` by default). This is the only configuration method.

```
~/.alayacore/
├── model.conf
├── runtime.conf
├── mcp.conf         # MCP server definitions
└── themes/
```

### Format

One block per server, separated by `---`:

```
server: my-db
command: npx
args: ["@anthropic/mcp-db-server"]
proto-version: 2025-11-25
---
server: my-git
command: uvx
args: ["mcp-git"]
proto-version: 2025-11-25
---
server: remote-api
url: https://example.com/mcp
proto-version: 2026-07-28
---
server: my-service
url: https://example.com/mcp
proto-version: 2025-11-25
auth-type: static
auth-token: <your-token>
---
server: github
url: https://api.githubcopilot.com/mcp/
proto-version: 2026-07-28
auth-type: authorization_code
auth-client-id: <your-client-id>
auth-client-secret: <your-client-secret>
```

### Fields

| Field | Required | Description |
|-------|----------|-------------|
| `server` | Yes | Server name (used for tool naming: `{server}--{tool}`; see [Tool Naming](#tool-naming)) |
| `url` | One of url/command | MCP server HTTP endpoint (Streamable HTTP transport) |
| `command` | One of url/command | Executable command for stdio transport |
| `args` | No | JSON array of command-line arguments |
| `env` | No | JSON object of environment variables (`{"KEY": "val"}`) |
| `proto-version` | Yes | MCP protocol version (see [Protocol Support](#protocol-support)) |
| `auth-type` | No | OAuth type: `authorization_code` or `static` |
| `auth-scopes` | No | JSON array of OAuth scopes to request (e.g. `["repo", "gist"]`) |
| `auth-client-id` | No* | OAuth client ID (required for `authorization_code`) |
| `auth-client-secret` | No | OAuth client secret (required by some services for `authorization_code`) |
| `auth-token` | No | Pre-obtained access token (for `static` auth only) |

> **Note:** For `authorization_code` auth, you **must** register an OAuth app
> with the service and provide `auth-client-id` (and `auth-client-secret` if
> required) in your `mcp.conf`. AlayaCore does not ship with built-in
> credentials.
>
> See [OAuth Flow](oauth.md) for the full authorization flow.
> For `static` auth, only `auth-token` is used (a pre-obtained API key or token).

### Validation

Server configurations are validated at load time. A server block is **rejected** if:

- `server` name is empty
- `server` name holds a character no tool name can hold (`数据库`, `db数据库`,
  `müller`) or is nothing but separators (`.:`) — see [Tool Naming](#tool-naming)
  for what a name may contain and why cutting one is refused
- `server` name begins with a digit — the sanitized prefix opens every tool name
  that server's tools get, and a tool name has to begin with a letter or `_`
  (Gemini's `FunctionDeclaration.name` rule; the other three accept any of
  `[a-zA-Z0-9_-]`, so the check is the tightest of the four). A name that begins
  otherwise makes Gemini refuse the whole request the tool array is part of —
  every tool the session sends, not just that server's
- `server` name duplicates another block — the first occurrence is kept, subsequent duplicates are skipped
- `url` and `command` are both set, or neither is — they are the two transports
  (HTTP and stdio), and a block naming both would have had `command` win
  silently while one naming neither could not connect at all
- `proto-version` is missing or unsupported — see [Protocol Support](#protocol-support) for valid versions

Rejected servers are skipped and an error is reported to the adapter. Other valid servers in the same file are unaffected.

Two names that sanitize to the same tool-name prefix (`a/b` and `a-b`) are
reported the same way but **not** rejected: they are distinct servers, and only
the naming suffers. See [Tool Naming](#tool-naming).

Comments (`#`) are **line-level**: a comment line may appear anywhere inside a block — including the first line — and the remaining lines of the block are still parsed. A block containing only comments or blank lines is skipped entirely.

### Quick Start

Create `~/.alayacore/mcp.conf` with your server definitions:

```bash
# stdio transport
cat >> ~/.alayacore/mcp.conf << 'EOF'
server: my-db
command: npx
args: ["@anthropic/mcp-db-server"]
proto-version: 2025-11-25
---
server: my-git
command: uvx
args: ["mcp-git"]
proto-version: 2025-11-25
EOF

# Streamable HTTP transport
cat >> ~/.alayacore/mcp.conf << 'EOF'
server: remote-api
url: https://example.com/mcp
proto-version: 2026-07-28
EOF
```

Then run `alayacore` normally. The servers are automatically connected
and their tools are discovered at startup.

## CLI Flags

| Flag | Description |
|------|-------------|
| `--debug-log` | Debug log directory (`.` = CWD, or any path). Enables both JSON-RPC and API debug logging. |

## Tool Naming

A server's own tools are prefixed with the server name, separated by a
**double** hyphen:

```
<server>--<tool>
```

For example, with a server named `db` that exposes a `query` tool:

| Original tool name | Prefixed name | Description |
|--------------------|---------------|-------------|
| `query` | `db--query` | Run SQL query |
| `list_tables` | `db--list_tables` | List database tables |

The prefixed name is set as the tool's `name` in the API `tools` parameter,
so the LLM always uses it when making tool calls.

### Why two hyphens

Tools this client adds on top of a server's own tools — the resource and
prompt catalogs below — are named with a **single** hyphen:
`db-read-resource`, `db-list-resources`, `db-get-prompt`, `db-list-prompts`.

The two namespaces cannot overlap, for any name a server can choose:

- A server tool name is `<server>--<whatever the server called it>`, so it
  always contains `--`, whatever that name is — `list-resources`,
  `-list-resources`, or empty.
- An injected name is `<server>-<verb>` where the verb is one of four fixed
  names, none containing `--`. The server-name part is sanitized so that it too
  contains no `--` and neither begins nor ends in `-` (runs of separators
  collapse: `a  b` and `a--b` both become `a-b`). So an injected name never
  contains `--`.

A server that ships its own tool called `list-resources` therefore gets
`db--list-resources` while the catalog lister is `db-list-resources`. Both
work, neither shadows the other, and the model can tell them apart from the
name alone. Built-in tools are out of reach for the same reason: a server
named `read` with a tool called `file` is `read--file`, and no built-in name
holds a `--` to spell.

The remaining collision source is two configured server names that sanitize to
the same prefix (`a/b` and `a-b`). Both servers are kept — they are distinct
servers with distinct tools — but the later one's tool names have to be
suffixed `-2` to stay unique, which tells the model nothing about which server
they belong to. So the pair is reported as a startup error naming both servers.
A server name is refused, rather than cut, when it holds a character nothing can
be made of: `数据库`, and equally `db数据库` or `müller`. A name must not arrive at
the tool-name prefix with pieces missing — the prefix is the only thing saying
which server answered, and `mller` is a server nobody configured. The error names
the characters to remove and what a name may hold: letters, digits, `_`, and the
separators space `.` `/` `:` which become `-`. Those are rewritten, not lost,
so `my server` loads as `my-server`. A name made of nothing but separators
(`.:`) is refused too, since it sanitizes to nothing at all. So is a name whose
prefix cannot open a tool name: the first character has to be a letter or `_`
(Gemini's rule), which a name like `3d` cannot give it (`_` is a character a tool
name keeps, so `-db` sanitizes to `db` and loads).

### Length

The names also have to fit: every provider caps a tool name at 64 characters of
`[a-zA-Z0-9_-]`, and a name over that does not disable the one tool — the
provider rejects the request the tool array is part of, so nothing the session
sends gets through from then on. Nobody involved can see the total: the user
picks the server name, the server picks the tool name, and the cap applies to
the two joined.

So a name that does not fit is shortened, never sent as it is. The prefix and
the namespace marker stay (one says which server answers, the other which
namespace the name is in); the tool name after the marker gives way, and a
server name long enough to leave no room for even that gives way too. What is
cut is replaced by a tag of eight hex characters — a hash of the whole name —
which keeps two long names that share a beginning apart, and keeps a name the
same on every run, since saved sessions refer to tool names.

## Injected Tools

In addition to the tools exposed by the server's `tools/list`, AlayaCore
injects the following utility tools for each server that declares the
corresponding capability:

| Tool | Capability | MCP method | Parameters | Description |
|------|------------|------------|------------|-------------|
| `{server}-list-resources` | Resources | `resources/list`, `resources/templates/list` | none | List the resources and resource templates the server exposes |
| `{server}-read-resource` | Resources | `resources/read` | `uri` (required) | Read a resource by URI |
| `{server}-list-prompts` | Prompts | `prompts/list` | none | List the prompts the server exposes, with their arguments |
| `{server}-get-prompt` | Prompts | `prompts/get` | `name` (required), `arguments` (optional) | Get a prompt template with arguments |

The names are the protocol's method names with `/` turned into `-`, so anyone who
knows the spec can predict them. That is why the second prompt tool is `get-prompt`
and not `read-prompt`: the method is `prompts/get`, and it answers with a prompt
rendered from its arguments — messages to put in the conversation — where
`resources/read` answers with the contents stored at a URI. `list-resources` is the
one name that does not map to a single method: a template and a resource both answer
"what can I read", and a second tool for the second half would be a step with no
decision in it.

The listing tools exist because a catalog is data, and data is asked for. What
a server exposes used to be written into the system prompt — every resource URI,
every prompt argument, on every request for the life of the session. That made
the server, not the user, decide how much context the session spent, and it made
a changed catalog a frozen view that needed a restart. Now the catalog costs
one tool result when something asks for it, and it lands in the conversation
where a change is picked up by the next call.

The one thing that stays in the prompt is the server's own `instructions`
(bounded at 4KB): guidance that applies across its tools, which no tool
description has room for and no call can carry.

### What a read may cost

A read is bounded the way a `tools/call` result is, because the text is the
remote server's to choose and is re-sent on every later turn: the text a
`{server}-read-resource` or `{server}-get-prompt` result adds to the
conversation is capped at 64KB (`maxToolResultText`, the same budget `read`
applies), the part that crosses it is cut on a rune boundary and ends
`[MCP tool output truncated: 64KB of 200KB shown]`, and the parts after it are
dropped. Media is not truncated but described: an embedded blob above the 16MB
media limit (`tools.MaxMediaBytes`) is replaced by
`application/pdf content from db is 19.1MB — over the 16MB media limit. Media is embedded as base64 and cannot be truncated, so it was NOT delivered to you and you have not perceived it. Do not describe or quote it.`
rather than being attached — the sentence `tools.MediaOverLimitNote` builds, which
`read` uses for a file over the same limit and adds its own next step to. The budget is stated in [truncation.md](truncation.md) with
the other tools'.

## How It Works

```
Tool loop
  │
  ├── Built-in tools (read, edit, write, shell)
  │
  └── MCP tools (db--query, git--status, db-read-resource, db-get-prompt, ...)
        │
        ▼
    Manager
      ├── Client "db"  ─── StdioTransport ─── npx @anthropic/mcp-db-server
      ├── Client "git" ─── StdioTransport ─── uvx mcp-git
      └── Client "mcp" ─── StreamableHTTP  ─── https://example.com/mcp
```

1. **Startup**: AlayaCore reads `mcp.conf`, creates the appropriate
   transport for each server (stdio or Streamable HTTP), performs the
   MCP handshake (`initialize` for 2025-11-25 or `server/discover` for
   2026-07-28), and calls `tools/list` to discover available tools. That is all
   it reads: resource and prompt catalogs are asked for when something wants
   them, not fetched to sit unused.

2. **Tool registration**: Each discovered tool is wrapped as an
   `chat.Tool` with the prefixed name and wired to route calls back
   to the originating server. For servers that declare Resources or
   Prompts, the catalog tools are injected: `read-resource` with
   `list-resources`, `get-prompt` with `list-prompts` — the pair per
   capability, since reading by a URI or a name needs a way to learn it.

3. **Tool execution**: When the agent calls a tool, the request is
   sent as a JSON-RPC `tools/call` message to the corresponding
   server. The response is converted back into AlayaCore's content
   format and returned to the agent.

4. **Cancellation**: If the user cancels a task while waiting for an
   MCP tool response, the pending request is unregistered and a
   `notifications/cancelled` notification is sent to the server
   (best-effort) so it can abort processing early. On stdio that is the
   only signal there is; on Streamable HTTP since `2026-07-28` closing the
   response stream *is* the cancellation, and no message is sent. Whether or
   not the server learns of it, any late response from the server is
   discarded.

   One stdio case is not a signal but a stop. A request whose **write** has not
   completed cannot be cancelled by a message — the server is not reading its
   stdin, which is why the write is stuck (a handler in progress, or a frame
   larger than the pipe's buffer). Cancelling it closes the server's stdin
   instead: half a frame desynchronizes the JSON-RPC stream, so the server would
   read the tail of one request as the head of the next, and closing stdin is how
   a stdio server is told to stop in this protocol (EOF, then its own exit). The
   request is lost — it already was — and the server goes with it. Without that,
   the write had no deadline of any kind, so the tool call it belonged to could
   not be ended by `:cancel` at all.

5. **Freeze**: What a server contributes to the request prefix — its tool
   definitions, and its `instructions` — is written once, when initialization
   finishes. Nothing re-reads it afterwards; see
   [Stale Detection](#stale-detection) for why. Everything else a server holds
   (resources, templates, prompts) is data, fetched by a tool call when
   something needs it.

6. **Server crash**: If an MCP server process exits unexpectedly, a
   monitor goroutine detects the death via the transport's Done channel,
   transitions the client to a failed state, and reports it to the user as
   an error. Subsequent tool calls to that server return `"name": server
   connection lost`.

## Stale Detection

The tool array and the system prompt are the provider's cached prefix, and MCP
content is frozen into them at startup (see
[architecture.md](architecture.md#mcp-content)). Rewriting any part of that
prefix mid-session would invalidate the cache for the whole conversation behind
it, so a server that changes is not re-read — it is taken out of service and
the user is told to restart.

Only the tool definitions can make that happen. Resource and prompt catalogs
are fetched by a tool call, so a change to one is picked up by the next call and
needs no restart; `notifications/resources/list_changed` and
`notifications/prompts/list_changed` are therefore ignored on purpose.

Three things mean the frozen copy no longer describes the server:

| Detected from | Protocol versions |
|---|---|
| `notifications/tools/list_changed` | 2024-11-05 … 2025-11-25 over stdio and the HTTP GET stream; 2026-07-28 over a `subscriptions/listen` stream |
| The transport ending while the client was serving | all |
| `-32020` `HeaderMismatch` — the server rejected a request because the mirrored headers no longer match its tool definition | all |

Each of them marks that server stale and sends **one error frame** naming it —
not a notification, because the server is out of service, not merely changed.
From then on every call to that server fails with the reason instead of reaching
it. A restart is the only recovery.

On 2026-07-28 the notification has to be asked for: the revision removed the GET
stream and requires the client to opt in to each notification type with
`subscriptions/listen`, and a server **MUST NOT** send a type the client did not
ask for. AlayaCore subscribes to `toolsListChanged` alone — the only list whose
change invalidates the frozen view — and uses the stream only to detect that
change; it never re-reads the tool list in response.

Two ways of losing the alarm are reported at a lower severity than a stale
view — as a notification, because the server still works and the frozen view is
still as true as it was:

- the subscription stream ends on its own (a proxy timeout, a server restart), so
  no further change can be reported;
- the server's `notifications/subscriptions/acknowledged` grants fewer types than
  were asked for, so the omitted ones will never be reported.

A third way is not reported at all, and this is deliberate: a stream can stop
delivering **without ending** — a middlebox dropping the flow, a peer whose
process is wedged — leaving the reader blocked on a socket that will never
produce another byte. There is no evidence to detect it with. A quiet server
sends nothing for hours and that is not a fault, so any bound on silence would be
a guess; and a guess here is worse than the silence, because a stale report takes
a server *out of service* — the one outcome an alarm must never cause on its own.
So a lost subscription is silent, and the tool list stays as stale as it was. The
two detections that do not depend on the stream — a transport that ends, and
`-32020` from a server whose definitions no longer match — still fire.

## Debugging

### A server with more tools than the window can hold

Tool definitions are resent with every request, so a server that exposes hundreds
of them spends the context window whether or not any of its tools is called. The
session measures what each server's definitions serialize to and says so at
startup when one of them takes a tenth of the model's window:

```
MCP tools take roughly 113% of this model's context (200K tokens), and are
resent on every request. The largest contributor is "vercel" with 289 tools,
roughly 92%. ...
```

The share is of the total, because several middling servers leave no more room
than one large one — the largest is named because that is the server a user drops
first.

The share is estimated from the size of the definitions; only the provider knows
how it tokenizes them, so treat it as an order of magnitude. There is no filter to
configure — the decision it implies is at the configuration level: drop the server
from `mcp.conf`, or use a model whose window can hold it.

### JSON-RPC logs

Use `--debug-log` to log all JSON-RPC messages:

```bash
alayacore --debug-log=.         # write to current directory
alayacore --debug-log=/tmp      # write to /tmp
```

This creates `alayacore-debug-mcp-N.log` (N = 0, 1, 2, ...) in the current
directory — one file per server, for that server's whole life, so a server that
has to authorize and reconnect does not split its own history across two. Each run
creates new files so historical logs are preserved:

```
MCP debug log started for: npx @anthropic/mcp-db-server
>>> initialize {"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"alayacore","version":"0.1.0"}}
<<< {"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"mcp-db","version":"1.0.0"}}}
>>> notifications/initialized
>>> tools/list
<<< {"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"query","description":"Run SQL query","inputSchema":{"type":"object"}}]}}
>>> tools/call {"name":"query","arguments":{"sql":"SELECT * FROM users"}}
<<< {"jsonrpc":"2.0","id":3,"result":{"content":[{"type":"text","text":"..."}]}}
```

`>>>` marks requests sent to the server, `<<<` marks responses.
Notifications (like `notifications/initialized`) have no response.
JSON is pretty-printed for readability.

If the directory cannot be created or is not writable, alayacore rejects the
flag at startup (exit code 2) rather than falling back to stderr — stderr is
part of the protocol surface in the plain/terse adapters and would corrupt the
TUI. The check runs once, before any server connects, so a bad path is one
clear error instead of a repeated per-server failure. A slot is reused only
when all 1000 are taken, and then the oldest log is the one rotated out:
refusing to log was a startup failure reached by nothing more than a
debugging habit, and the oldest log is scratch by definition.

## Error Handling

- **Connection failures**: If an MCP server cannot be started or
  initialized, an error message is displayed via the adapter and the
  server is skipped. Other servers are unaffected.

  For stdio servers the message also carries the server's own stderr, so
  the actual cause is visible instead of a bare `EOF`:

  ```
  handshake: EOF (server stderr: Error: Cannot find module '@acme/mcp-db-server')
  ```

  Only the last 8KB of stderr is kept, and it is not passed through to the
  terminal (that would scribble over the TUI). With `--debug-log` the
  server's stderr is also written to the transport's log.

- **Tool call failures**: If a tool call returns an error (JSON-RPC
  error or `isError: true`), the error message is included in the
  tool result and returned to the agent like any other tool error.

- **Server crashes**: If an MCP server process exits unexpectedly,
  subsequent tool calls to that server fail with a connection error.
  The agent handles this like any other tool failure.

- **Stale server**: If the server announces that a list changed, if its
  connection is lost, or if it rejects a request with `-32020`
  `HeaderMismatch`, the server is marked stale and reported to the user as
  an error frame. Later tool calls return the reason instead of reaching the
  server, e.g. `"name": server tool list changed, restart required`. See
  [Stale Detection](#stale-detection).

- **Shutdown**: All server connections are closed in parallel. Each stdio
  transport waits up to 5s for its process to exit (stdin EOF → SIGTERM →
  SIGKILL), so a server that ignores termination costs 5s of exit latency —
  but only once, not once per server.

## Protocol Support

AlayaCore implements the MCP **client** side of the protocol (it acts as
an MCP Host). The protocol version is selected per-server via the
`proto-version` config field.

Each revision has its own implementation rather than sharing one with version
checks, because the specification removes features between revisions as well as
adding them. Why that is not refactorable is recorded in
[internal/mcp-version-strategy.md](internal/mcp-version-strategy.md).

The `tools/call` rows below list the content types **the revision defines**.
What this client does with a block is one rule for all of them, and the lists
are not a limit of it: `text`, `resource` and `resource_link` are shapes and
convert by type, and every other block is converted by the MIME type it carries
— so media a server sends under a type no revision defines still arrives as that
media, and no block is skipped without a note saying what arrived. What a block
over the media limit becomes is [truncation.md](truncation.md#mcp-tools).

### 2024-11-05 ⚠️

| Feature | Notes |
|---------|-------|
| `initialize` / `initialized` | Version negotiation, capability exchange |
| `tools/list` | With cursor-based pagination |
| `tools/call` | With content type conversion (text, image, audio, resource, resource_link) |
| `resources/list` / `resources/read` | Read on demand through `{server}-read-resource` and `{server}-list-resources`; the catalog is never in the prompt |
| `resources/templates/list` | Returned by `{server}-list-resources` with the plain resources |
| `prompts/list` / `prompts/get` | Read on demand through `{server}-get-prompt` and `{server}-list-prompts` |
| `ping` | Both client → server and server → client |
| `notifications/cancelled` | Best-effort on context cancellation |
| `notifications/tools/list_changed` | Marks server stale, requires restart |
| Stdio transport | NDJSON, graceful shutdown (stdin→SIGTERM→SIGKILL) |

> ⚠️ **HTTP not supported.** 2024-11-05 uses the legacy HTTP+SSE transport
> pattern (client opens SSE connection first, server sends `endpoint` event,
> responses arrive on the SSE stream). AlayaCore only implements Streamable
> HTTP, so this version is restricted to stdio transport.

### 2025-03-26 ✅

| Feature | Notes |
|---------|-------|
| `initialize` / `initialized` | Version negotiation, capability exchange |
| `tools/list` | With cursor-based pagination |
| `tools/call` | With content type conversion (text, image, audio, resource, resource_link) |
| `resources/list` / `resources/read` | Read on demand through `{server}-read-resource` and `{server}-list-resources`; the catalog is never in the prompt |
| `resources/templates/list` | Returned by `{server}-list-resources` with the plain resources |
| `prompts/list` / `prompts/get` | Read on demand through `{server}-get-prompt` and `{server}-list-prompts` |
| `ping` | Both client → server and server → client |
| `notifications/cancelled` | Best-effort on context cancellation |
| `notifications/tools/list_changed` | Marks server stale, requires restart |
| Stdio transport | NDJSON, graceful shutdown (stdin→SIGTERM→SIGKILL) |
| Streamable HTTP transport | JSON + SSE responses, GET stream, `Mcp-Session-Id`, `MCP-Protocol-Version` header |

### 2025-06-18 ✅

| Feature | Notes |
|---------|-------|
| `initialize` / `initialized` | Version negotiation, capability exchange |
| `tools/list` | With cursor-based pagination |
| `tools/call` | With content type conversion (text, image, audio, resource, resource_link) |
| `resources/list` / `resources/read` | Read on demand through `{server}-read-resource` and `{server}-list-resources`; the catalog is never in the prompt |
| `resources/templates/list` | Returned by `{server}-list-resources` with the plain resources |
| `prompts/list` / `prompts/get` | Read on demand through `{server}-get-prompt` and `{server}-list-prompts` |
| `ping` | Both client → server and server → client |
| `notifications/cancelled` | Best-effort on context cancellation |
| `notifications/tools/list_changed` | Marks server stale, requires restart |
| Stdio transport | NDJSON, graceful shutdown (stdin→SIGTERM→SIGKILL) |
| Streamable HTTP transport | JSON + SSE responses, GET stream, `Mcp-Session-Id`, `MCP-Protocol-Version` header (required by spec) |

### 2025-11-25 ✅

| Feature | Notes |
|---------|-------|
| `initialize` / `initialized` | Version negotiation, capability exchange |
| `tools/list` | With cursor-based pagination |
| `tools/call` | With content type conversion (text, image, audio, resource, resource_link) |
| `resources/list` / `resources/read` | Read on demand through `{server}-read-resource` and `{server}-list-resources`; the catalog is never in the prompt |
| `resources/templates/list` | Returned by `{server}-list-resources` with the plain resources |
| `prompts/list` / `prompts/get` | Read on demand through `{server}-get-prompt` and `{server}-list-prompts` |
| `ping` | Both client → server and server → client |
| `notifications/cancelled` | Best-effort on context cancellation |
| `notifications/tools/list_changed` | Marks server stale, requires restart |
| Stdio transport | NDJSON, graceful shutdown (stdin→SIGTERM→SIGKILL) |
| Streamable HTTP transport | JSON + SSE responses, GET stream, `Mcp-Session-Id`, `MCP-Protocol-Version` header |
| Cursor pagination | All list methods |

### 2026-07-28 ✅

The compliance record for this revision — the MUST-level gaps found and fixed,
and the deliberate feature-scope decisions — is
[internal/mcp-2026-07-28-spec-compliance.md](internal/mcp-2026-07-28-spec-compliance.md).

| Feature | Notes |
|---------|-------|
| `server/discover` | Version discovery and capability advertisement |
| `tools/list` | With cursor-based pagination |
| `tools/call` | With content type conversion |
| `resources/list` / `resources/read` | Same as 2025-11-25 |
| `resources/templates/list` | Same as 2025-11-25 |
| `prompts/list` / `prompts/get` | Same as 2025-11-25 |
| `_meta` per-request | Carries `protocolVersion`, `clientInfo`, `clientCapabilities` |
| `Mcp-Method`, `Mcp-Name`, `Mcp-Param-{Name}` HTTP headers | Required request metadata for intermediaries |
| `x-mcp-header` annotation support | Mirror tool parameters to HTTP headers |
| `subscriptions/listen` | Opened for the list types the server declares `listChanged` for; used to detect change only — a notification marks the server stale, and no list is re-read |
| Streamable HTTP transport (POST only) | No session, no GET stream, no `Mcp-Session-Id` |

### ❌ Not Implemented

| Feature | Spec Section | Reason |
|---------|-------------|--------|
| `progressToken` | Progress | Progress notifications; optional, we don't initiate long-running ops |
| `resources/subscribe` / `resources/unsubscribe` | Resources | Resource change subscription; not needed for agent use case |
| `notifications/resources/list_changed` | Resources | Resource catalogs are fetched by a tool call, so a change is picked up by the next one — being told would be a notification nothing acts on |
| `notifications/resources/updated` | Resources | Requires subscribe; not implemented |
| `notifications/prompts/list_changed` | Prompts | Same: the catalog is read on demand, not held |
| `notifications/progress` | Progress | Requires `progressToken` in `_meta` |
| `notifications/message` (logging) | Logging | Server log messages; optional |
| `structuredContent` on a tool result | Tools | The field is parsed into the result and never read: a tool result's content comes from its `content` blocks alone, so a server that returns only structured content gives the agent an empty result |
| `logging/setLevel` | Server → Logging | Server log level control |
| `completion/complete` | Server → Completions | Argument autocomplete suggestions |
| `roots/list` / `roots/list_changed` | Client → Roots | Not needed; agent doesn't expose file system roots |
| `sampling/createMessage` | Client → Sampling | Server-initiated LLM sampling; not needed |
| Client `elicitation` capability | Client → Elicitation | Server requests user info; not needed (agent controls the loop) |
| Client `tasks` capability | Client → Tasks | Task-augmented execution (polling pattern) |
| Server `tasks` capability | Server → Tasks | Task-augmented execution (polling pattern) |
| `subscriptions/listen` beyond change detection | Server → Subscriptions | The stream is opened and its `list_changed` notifications are acted on, and a type the server declined in its acknowledgement is reported (see [Stale Detection](#stale-detection)). `resourceSubscriptions` is not requested and `notifications/resources/updated` is ignored — resource contents are not in the frozen prefix, so there is nothing to invalidate |

### Schema Coverage

Our Go types match the `2025-11-25` JSON Schema for all implemented
features. Known omissions (all optional):

| Field | Types |
|-------|-------|
| `_meta map[string]any` | Tool, CallToolResult, Resource, Prompt, InitializeRequest, InitializeResult, ListToolsResult, ListResourcesResult, ListPromptsResult, ReadResourceResult, GetPromptResult, TextContent, ImageContent, AudioContent, ResourceLink, EmbeddedResource |
| `annotations` on content blocks | TextContent, ImageContent, AudioContent, ResourceLink, EmbeddedResource |

These are silently ignored by Go's JSON decoder and have no functional
impact.

## Technical Notes

- **Request/response matching**: Each JSON-RPC request gets a unique
  ID. A dedicated background goroutine (`readLoop`) reads all response
  lines from the server and dispatches them to the waiting caller by ID.
  This eliminates the risk of response desynchronization on cancellation.

- **Cancellation is best-effort, and the server usually survives it**: a canceled
  tool call unregisters its request and sends `notifications/cancelled` so the
  server can stand down; a late response is discarded either way. The server
  process is not killed, so its state survives and no reconnection is needed. The
  one exception is a **write that has not completed** — the server is not reading
  its stdin, which is why the write is stuck — and there closing stdin is the
  only stop available, so that server does go. See
  [How It Works](#how-it-works) step 4.

- **Concurrent tool execution**: Multiple MCP tools from different
  servers can execute concurrently, matching the same concurrency model
  as built-in tools.
