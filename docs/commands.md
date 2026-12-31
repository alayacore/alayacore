# Commands

AlayaCore provides colon-prefixed commands (`:command`) that work across all adapters — TUI, Plain IO, Terse IO, and Raw IO.

## Protocol

Commands travel over a dedicated control plane, mirroring the tool control
plane (AF/UF):

```
CI{"command-id":"<command-id>","name":"<command>","args":"<args-string>"}   adapter → session
CO{"command-id":"<command-id>","result":<result>}                         session → adapter
CO{"command-id":"<command-id>","is-error":true,"result":{"code":"...","text":"..."}}  ← failure
```

- The adapter generates the `command-id` and the session echoes it back — every
  CI the session can read receives exactly one CO. It is the command plane's own
  id: a tool call's `call-id` (the provider's `tool_call_id`) is a different
  value in a different plane, and the two are never compared.
- The id is required, and its absence is a protocol violation, not a request:
  a CI without one, or with JSON the session cannot read, is answered with an SM
  `error` instead — there is no id to echo, so a CO would be a frame no adapter
  could correlate. The same goes for frame-level failures that are not commands
  at all (a malformed frame, a bad content frame, an unknown tag).
- `result` is structured JSON defined per command (see table below); on
  failure it is a uniform error object `{code, text}`. Rendering is the
  adapter's job: CO carries no display text — adapters correlate the CO `command-id`
  with the CI they sent (which carries the `name`) to render results.
- Adapters translate the human-facing `:command args` text into CI frames;
  the session never sees colon-text. The TUI, Plain IO, and Terse IO adapters
  do this translation automatically (terseio: the whole stdin starting
  with `:` is one command; see [terseio.md](terseio.md)).
- Async commands (`:continue`, `:summarize`) reply `{"status":"started"}`
  immediately; completion is reported via the `task` SM message carrying
  `command-id`.
- Command results never travel as SM `error`/`notice` — those are reserved
  for non-command events (task errors, MCP status, etc.).

## Arguments

`args` is text on the wire and nowhere else: the session splits it once,
with the declaration in `commands.Defs`, and a handler receives the resulting
values — it never reads, trims or splits the argument text itself. Every command
is one of two shapes.

- **Tokens** — whitespace-separated, with an exact count. A token may be
  quoted: `"…"` is one value, spaces included, with `\"` and `\\` as its two
  escapes (`commands.QuoteArg` writes that spelling, quoting only a value that
  needs it — one with whitespace, one that opens a quote). A quote is a
  delimiter only where a token starts; anywhere else it is an ordinary byte. A
  quoted token that never closes is `request-invalid-args`, not a token read
  half-way. That is how a value that may hold a space travels as one argument:
  an MCP server name (`:mcp-authorize "my server" code …`, `:mcp-decline "my
  server"`), which the adapters that build these commands quote themselves — so
  the automatic OAuth flow works for such a name and a typed command spells it
  the same way. Too many tokens is `request-invalid-args` too — never silently
  ignored.
- **A free-text tail** — the rest of the line, spaces included, with
  surrounding whitespace trimmed: `:save [filename]`, `:fork <history-id>
  <filename>`, `:theme-set <name>`. Only the last argument may be one, which is
  what makes it safe for a value that is itself full of spaces: a JSON payload
  (`{"name": "my model"}`) arrives byte for byte, newlines and all, and so does a
  path like `my report.alaya`. A tail that opens a quote is one quoted token and
  must parse as one — `:save "my report.alaya"` names the same file as the
  unquoted spelling, and a value that begins or ends with a space has a spelling
  at all. Two values that may both hold spaces is the quoted tokens' case, not
  this one's: a command that needs a second free-text value declares two
  tokens.

A command whose usage line is empty (`:quit`, `:summarize`, `:continue`,
`:model-load`, `:mcp-skip`) takes no arguments at all; a stray word is
`request-invalid-args`. `:cancel` is no longer one of them: its one optional
token picks a behavior rather than supplying a value — `[keep-steering]`.

## Error codes

A failed CO carries `{"code": ..., "text": ...}`. `text` is for display
and may change; `code` is the contract, and these are all of them — a client can
branch on it without reading the source. `protocol.CmdErrorCodes` is the same
list on the Go side, and `make check` fails if the two disagree.

One rule builds every code: **the first segment says what a caller can do about
it**, the rest names the cause. Match the prefix for the coarse answer, or the
whole string for the detail.

| Prefix | What a caller can do |
|--------|----------------------|
| `request-` | the request cannot be satisfied as sent — change what is asked |
| `config-` | the installation or model setup is at fault — fix the configuration |
| `state-` | nothing is wrong; the session is not in a position to act — wait |
| `io-` | a file operation failed — check the path and permissions |
| `internal-` | a bug: the state a command needs was never built — report it |

| Code | Meaning |
|------|---------|
| `request-invalid-args` | the arguments do not match the command's usage line |
| `request-unknown-command` | the name is not a command |
| `request-not-found` | the thing named does not exist, or is not pending: a history id, a tool confirmation, a theme, an MCP authorization |
| `request-model-unknown` | no model has that id |
| `request-invalid-state` | the request cannot be satisfied by this history, e.g. forking across an unpaired tool call |
| `config-missing` | nothing is configured to act on: no model, no MCP server, no session file |
| `config-model-invalid` | the config parsed but models were rejected; `text` lists why |
| `config-model-failed` | the model subsystem failed: switching, rebuilding, or creating the provider |
| `config-unsupported` | the feature does not exist in this adapter mode |
| `state-busy` | a task is already running |
| `state-shutting-down` | the session is ending |
| `state-mcp-not-ready` | MCP initialization or authorization is still pending |
| `state-not-in-progress` | nothing is in flight to act on |
| `state-nothing-to-cancel` | no task and no held prompt |
| `io-read-failed` | a file could not be read: the model config, a theme file |
| `io-write-failed` | a file could not be written: the session, the runtime settings |
| `internal-not-initialized` | a subsystem that should exist does not |
| `internal-unclassified` | a bug inside the session: a handler returned a bare error, or a command the registry dispatched had no declaration to read its arguments from |

## Commands

Everything in this table is dispatched from the session's main loop and answered
before the next input is read, so any of it can be used at any time — including
while a task is running. The model switch is the one worth saying out loud: it
takes effect on the next step, and the session reports that in a `notice` (see
below).

`:continue` and `:summarize` are not here. They need an LLM call, so they start a
task of their own and answer asynchronously; they are under
[Task Commands](#task-commands).

| Command | Action | CO result |
|---------|--------|-----------|
| `:quit` | End the session. A task that is already running is allowed to finish first. | `null` |
| `:cancel [keep-steering]` | Cancel current task. The argument keeps the queued steering instead of dropping it — see below. | `null` |
| `:save [filename]` | Save session. Uses `--session` path if no filename given. | `{"path"}` |
| `:theme-set <name>` | Switch to a different theme. TUI only — rejected with `config-unsupported` in Plain IO, Terse IO, and Raw IO (`NoTheme`) | `{"name"}` |
| `:fork <history-id> <filename>` | Fork session — save all content up to a history ID to a file | `{"path","count","history-id"}` |
| `:tool-confirm <call-id>` | Confirm a pending tool execution | `{"call-id"}` |
| `:tool-decline <call-id>` | Decline a pending tool execution | `{"call-id"}` |
| `:reasoning-level-set <0\|1\|2>` | Set reasoning level (0=off, 1=normal, 2=max). Default: 1 — set the startup level with `--reasoning-level <0\|1\|2>` (CLI flag wins over the session file's saved `reasoning-level`) | `{"level"}` |
| `:video-config-set <fps> <res>` | Set the default video FPS and resolution (`res`: 0=default, 1=max) applied to videos ingested after it — each video keeps the settings it was ingested with. `fps` is a positive number and may be fractional (`0.5` = one frame every two seconds). The values reach the provider as given: the limits are the provider's own, and a value it refuses comes back as the provider's error | `{"fps","res"}` |
| `:mcp-authorize <server> <code> <redirect_uri> [iss]` | Complete the pending MCP authorization with an authorization code | `{"server"}` |
| `:mcp-decline <server>` | Decline the pending MCP authorization | `{"server"}` |
| `:mcp-skip` | Skip MCP server initialization | `null` |
| `:model-set <id>` | Switch to a model by numeric ID | `{"active-id","active-name"}` |
| `:model-load` | Reload model configs from the config file | `{"models"}` |

`:reasoning-level-set` and `:video-config-set` say what happens *from now on*, so
they are accepted while a task runs and take effect at its next request — the
request already being built keeps the level it was built with, and the videos
already in the record keep the settings they were ingested with. Changing the
level does not disturb prompt caching: it is a top-level request field, and the
message prefix the provider caches is untouched (see
[providers.md](providers.md#reasoning-mode-and-reasoning-fields)). The two MCP
authorization answers are accepted mid-task for a different reason: an
authorization is only ever pending before the session is ready, which is also
what stops a task from starting, so there is nothing to serialize them against —
and what they answer when nothing is pending (`state-not-in-progress`) is more
informative than "busy".

A model switch is a different case from both: it replaces the model, not the
machinery a task runs on. It is accepted mid-task because a switch only writes
state — the loop, the tools and the prompt are the session's and a model has no
part in them — and the step in flight was already handed the provider it is
streaming from, so nothing reaches it. The next step asks for the state and gets
the new model, so the switch takes effect on the next step. The session says so
with a `notice` frame at the moment it happens, because the alternative is an
answer arriving from a model the user believes they already left. That is why the
vocabulary has no "wait for the task to finish" refusal: the only command that
ever needed one now explains itself instead.

`:model-load` is the only way models get into a running session: `model.conf` is
the one place they are written, and nothing on the wire replaces the list (see
[message-versions.md](message-versions.md)).

One timing detail follows from "ingested": a video that arrives with a prompt
queued as steering is ingested when the task splices it in at its next step
boundary, so it takes the default in effect there — not the one in effect when
the words were typed.

Two commands carry a short form a user may type instead — `:q` for `:quit` and
`:r` for `:reasoning-level-set <0|1|2>`. An adapter resolves a short form where a
typed line becomes a frame, so the session (and a Raw IO client) sees the full
name; the wire has no aliases, and a client that sends `q` is told the command
is unknown. A command with a keybinding does not get one: `Ctrl+S`, `Ctrl+P`,
`Ctrl+T`, `Ctrl+G` and `Ctrl+X` already cover `:save`, `:model-set`,
`:theme-set`, `:cancel` and `:fork`.

`:cancel` cancels the running task, and it takes the task's *queued* steering with
it: words that have not yet been spliced into a step are dropped, with a
`steering` message (phase `dropped`, reason `canceled`) saying so. Leaving them queued would start a fresh task on its own the
moment the canceled one unwinds — a stop button that keeps going. Words the task
had already spliced were sent to the model, so they stay in the conversation —
a cancel stops the task, it cannot unsend what the model was given. A prompt that
arrives *after* the cancel is a fresh intent and is delivered normally (see
[architecture.md](architecture.md#steering--a-prompt-that-arrives-mid-task)).

`:cancel keep-steering` is the one alternative, and the argument is one word
because the behavior is one thing: stop the task, and keep the queued words, so
they run as the next prompt (the same path a leftover queue takes after a task
that landed). The batch is then reported `delivered`,
not `dropped`, so every queued submission still ends in exactly one terminal
phase. It is not the stop button that keeps going, because the user asked for
that task by asking for its words; the bare form keeps meaning what it always
meant. Only what is queued at the instant the cancel is processed is kept — a
prompt typed afterwards is part of the next prompt either way. Any other word is
`request-invalid-args`, with the usage line.

The TUI reaches both forms from `Ctrl+G`: the confirmation dialog offers the
keeping form only when the session reports queued steering, so the common case
(nothing queued) asks nothing extra.

## Task Commands

These commands require LLM calls and run in a separate goroutine:

| Command | Action | CO result |
|---------|--------|-----------|
| `:continue` | Retry the last prompt | `{"status":"started"}` (async; completion via `task` SM with `command-id`) |
| `:summarize` | Summarize conversation to reduce token usage ⚠️ **Replaces entire conversation history with a summary** — see [context-tracking.md](context-tracking.md) | `{"status":"started"}` (async; completion via `task` SM with `command-id`) |

## Adapter-Specific Commands

These commands are intercepted by the adapter before they reach the session
command dispatch. An interception either adds interaction and then forwards
the command (the TUI confirmation dialogs), or handles it entirely locally:

| Command | TUI | Plain IO | Terse IO | Raw IO |
|---------|-----|----------|----------|--------|
| `:quit` / `:q` | Shows confirmation dialog, then sends `quit` and exits when the session ends | Sends `quit`, then exits (code 0) | Sends `quit`, then exits (code 0) | Not interpreted — raw CI/CO pass-through |
| `:cancel` | Shows confirmation dialog, then forwards `:cancel` to the session — with queued steering, a second dialog decides whether the words go too (`:cancel` or `:cancel keep-steering`). Typed with the argument, it goes straight to the session: an explicit full form is the user's own answer, the way `:quit foo` is not the local quit | Sent to session | Sent to session | Not interpreted — raw CI/CO pass-through |
| `:help` | Opens help overlay. An argument is refused by the TUI itself (`:help takes no arguments`) | Sent to session (unknown command) | Sent to session (unknown command) | Not interpreted — raw CI/CO pass-through |
| `:suspend` | Suspends process (Ctrl+Z). An argument is refused by the TUI itself | Not supported | Not supported | Not interpreted — raw CI/CO pass-through |

`:quit` appears in both tables: the session owns what quitting means — a `quit`
CI frame ends the session, which is how a rawio client quits — while each
adapter intercepts the user-facing `:quit`/`:q` to keep control of the
confirmation and of the process exit code.

An adapter-local control is matched by its **name**, and whether it takes
arguments is that control's own business rather than a rule of the dispatch. Two
kinds exist, and they answer differently when given one:

- `:help` and `:suspend` exist only in the TUI, so the TUI answers for them —
  including refusing an argument (`:help me` → `:help takes no arguments`). The
  vocabulary has no such command and could only say "unknown command", which is a
  lie about a command the user just used.
- `:quit` and `:cancel` are session commands the TUI wraps, so a request that
  carries arguments is the session's, and it answers with the shape it declares
  (`:quit foo` → `request-invalid-args` with `usage: :quit`).

Neither is silently ignored, and a control that later needs an argument reads it
in its own entry — no rule about arguments has to change for it.

## :fork Details

The `:fork` command saves all session content from the beginning up to (and including) a specific history ID to a new file. This is useful for extracting a conversation segment into a standalone session file.

```
:fork 42 ./extract.alaya
```

The two arguments are the history ID and the filename, and **the filename is
everything after the ID** — a path may contain spaces, so `:fork 42 my
notes.alaya` writes `my notes.alaya`. Surrounding whitespace is trimmed from
both (a trailing space would name a file the user cannot see), and inner
whitespace is kept. Whatever follows the ID is the path, verbatim — unless it
opens a quote: a tail that starts with `"` is one quoted token (`:fork 42 "my
notes.alaya"`), which is the same path and the only way to write one that
begins or ends with a space. `:save [filename]` takes its path the same way, and so does
`:theme-set <name>` — a theme is named by its file (`my theme.conf` →
`my theme`), so its name may contain spaces.

In the TUI, you can also press `Ctrl+X` at a window to pre-fill the `:fork` command with that window's history ID.

**The cut never separates a tool call from its result.** A file ending in a `tool_use` with no matching `tool_result` loads without complaint and is rejected by the provider on the *next* prompt, so `forkEndIndex` extends the cut forward until every tool call inside the prefix has its result inside it too. Because a step's results follow all of its calls (`call1, call2, result1, result2`), forking a two-call step at the first call writes both calls and both results — the whole group moves, rather than the named entry being quietly dropped. Forking at anything that carries no tool call (a prompt, reasoning, text) cuts exactly there.

The reported `count` is the number of parts written, so a group extension is visible in the command result. When a call's result does not exist anywhere in the session, widening cannot help. A trailing one — what a cancel leaves behind — is dropped, reusing the same guard the task path applies. A dangling call in the **middle** of the history cannot be dropped without inventing a rule about whose content disappears, and writing it would ship a file that only fails later, so `:fork` refuses with `request-invalid-state` naming the call and writes nothing; fork at a point before that call instead.

Note that a forked file stores no history IDs (see [architecture.md](architecture.md): IDs are re-issued sequentially on load), so the new file's IDs start from 1 regardless of where the fork landed.

## :continue

See [error-handling.md](error-handling.md) for details on error recovery with `:continue`.

## :summarize

The `:summarize` command asks the LLM to produce a concise summary of the conversation, then replaces the entire message history with that summary. This is the only way to reduce context usage manually when auto-summarize is disabled.

> ⚠️ **Destructive** — The conversation history is replaced by the summary. Previous tasks are lost. Consider saving first with `:save`.

See [context-tracking.md](context-tracking.md) for details.
