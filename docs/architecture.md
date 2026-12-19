# Architecture

AlayaCore follows a layered architecture with **strict adapter-agent isolation**.
The adapter (UI) and agent (session + LLM) communicate **exclusively** via a
lightweight frame protocol — one frame per line, no direct
function calls, no shared mutable state, no bypass. See [development-principles.md](development-principles.md)
for the full rules.

## Components

### Entry Point (`main.go`, `internal/config/`, `internal/app/`)

The entry point wires together all components:

1. **`config.Parse()`** — Parses CLI flags into `config.Settings`
2. **`app.Setup()`** — Initializes shared components:
   - Skills manager (loads skill metadata from the directories given to `--skill`, one level deep)
   - Tools (`read`, `edit`, `write`, `shell` — controlled via `--builtin-tools` flag)
   - System prompt (default + skills section/fragment when configured + current working directory)
3. **Adapter creation** — Starts the terminal, PlainIO, TerseIO, or RawIO adapter

### Session Layer (`internal/agent/`)

The session layer manages conversation state, task execution, and model interaction.

| Component | Description |
|-----------|-------------|
| `Session` | Main struct managing conversation state, message history, and task execution |
| Model management | Owns model config loading, runtime settings, provider/agent creation, reasoning level, and model resolution |
| MCP lifecycle | Owns MCP initialization (connect, OAuth, discover, ready flag) |
| Session persistence | Handles session file I/O and markdown/frame serialization |
| Command dispatch | Declarative command registration and dispatch for `:save`, `:cancel`, etc. |
| Model config loading | Loads and manages AI model configurations from `model.conf`, the one place models are written. |
| Runtime settings | Persists runtime settings (active model, active theme) to `runtime.conf`, one field at a time: each write re-reads the file so two instances sharing a config directory do not overwrite each other's setting |
| `ContextTokens` | Tracks conversation context size across API calls. See [context-tracking.md](context-tracking.md). |
| `StepStats` | Measures per-step provider speed (end-to-end tok/s) and time-to-first-token, broadcast via the `task` system message for the status bar. See [speed-tracking.md](speed-tracking.md). |

#### Concurrency Model

The session uses three goroutines for concurrent operation:

| Goroutine | Source | Role |
|-----------|--------|------|
| **Main loop** (`run()`) | `Session.Start()` | Owns all mutable state, processes commands |
| **Input pump** (`inputPump()`) | launched by `run()` | Reads frames from the input stream, sends parsed messages to the main loop |
| **Task worker** (`runTaskNormal` / `runTaskContinue` / `runTaskSummarize`) | spawned by `run()` per task | Executes a single task (LLM streaming + tool calls), returns final messages via `taskResultCh` |

**Cross-goroutine communication:**

| Mechanism | From | To | Purpose |
|-----------|------|----|---------|
| `inputMsgCh` (buffered, cap 100) | inputPump | run() | Parsed user input messages |
| `cancelReqCh` (buffered, cap 1) | any goroutine | run() | Request task cancellation; run() replies with whether a task was canceled |
| `taskResultCh` (buffered, cap 1) | task worker | run() | Return final messages and signal task completion |
| `taskEventCh` (buffered, cap 64) | task worker | run() | Step progress, token counts |
| `outputBroken` (atomic.Bool) | both | — | Output stream failure flag (any goroutine can set) |
| `confirmChs` (map + mutex) | both | — | Per-tool confirmation channel map (MCP-style) |
| `steering` (slice + mutex) | both | — | Prompts that arrive while a task runs, waiting for that task's next step boundary |

**Lifecycle — the end of input:**

Input ends when the adapter's stream ends (EOF: `inputPump` closes `inputMsgCh`)
or when the adapter says so with a `CE` frame — the same fact on a stream that
stays open for commands. Either way `run()` records that its input has ended and
keeps looping: a task that is already running, or a prompt accepted before the
session was ready, is work the user asked for, so the loop goes on serving
cancels, task events, and task results until nothing is in flight. Only then
does it return — after broadcasting the terminal `session{state:"closed"}` frame.

```
input ends (EOF or CE) ──▶ run() records it ──┐
                                              │
                        ┌─────────────────────┴──────────────────────┐
                        │ a task, or a prompt waiting for readiness, │
                        │ is still in flight → keep looping (serves  │
                        │ :cancel and task events) until it is not   │
                        └─────────────────────┬──────────────────────┘
                                              │
                        session{state:"closed"} goes out ──▶ return
```

**State ownership:**
- The input pump goroutine is a pure frame parser. It reads frames from the input stream, builds inputMsg values, and sends them to `run()` via `inputMsgCh`. It has zero knowledge of commands and never touches session state — commands arrive as CI frames (`TagCommandIn`) and are dispatched entirely in `run()`. All command dispatch, cancellation, and output writing happens in `run()`.
- Commands are a request/response control plane: CI `{command-id, name, args}` → CO `{command-id, result, is-error}`. Results never travel as SM `error`/`notice` — those are reserved for non-command events.
- `sendSystemInfo` runs only in the `run()` goroutine; the task goroutine sends state mutations via `taskEventCh` which trigger broadcasts.

**Gotcha — everything is in run():** There is no "fast path" in the input pump for latency-critical commands. The `inputMsgCh` buffer is cap 100 but each message is processed in microseconds — the input channel drains orders of magnitude faster than a human can type or an LLM can stream. If you're tempted to add a special case to the input pump, ask: is the latency measurable? If not, keep it in `run()` where it belongs.

**Design rationale:** Tasks must run in a separate goroutine because LLM streaming is blocking (3-10s per step). If tasks ran synchronously in `run()`, the main loop could not process user input (`:cancel`, new prompts, commands) during task execution. The per-task goroutine keeps the main loop responsive.

#### Steering — a prompt that arrives mid-task

One task runs at a time, and there is no task queue (see the `run()` comment in
`internal/agent/session_loop.go`). A prompt that arrives while a task is in
flight is therefore neither parked as a second task nor refused: it is **spliced
into the running task** at that task's next step boundary, so a correction
reaches the model without canceling the step in flight and paying for a repeat
task. Only a full steering queue is refused (reported as a `steering` message
with phase `refused`, not the `state-busy` refusal a busy session answers a
command with).

The boundary is the only injection point there can be. It is the one place the
agent loop lets a caller rewrite the history (`OnBeforeSend`) and the one place
the history is a valid request — by then every tool call of the previous step has
its result. Words typed while a tool is running thus reach the model *after* that
tool returns, never between a call and its answer (which the Anthropic Messages
API rejects outright).

Delivery is a single admission at the splice, which is what keeps `Contents` and
the adapter's view of history IDs in step. A part is fitted, given its user role,
numbered, echoed and published to `Contents` the moment it is spliced into a
request — the same treatment a fresh prompt gets in `runTaskNormal`, at the same
point in its life. The echo is *not* deferred to the step's `OnStepFinish`: the
adapter draws windows in the order their frames arrive, so an echo that waited
would land *under* the answer it caused — the transcript showing a prompt the
model had already answered. And the `Contents` entry goes with the echo, not with
the step's delta, so a `:save` or `:fork` during that step sees what the
transcript already shows.

The rule for where a steering message ends up turns on one question — had the
task spliced it in before the task ended?

- **Spliced** — the words were sent to the model and echoed to the adapter, so
  they are part of the conversation: numbered, in `Contents`, and a failure or a
  cancel afterwards cannot take them back.
- **Still queued when the task ended** — delivered as the next prompt if the task
  landed (the model answered without calling another tool, which is what "type
  the next thing while it is working" means, and the common case), or dropped
  with a `steering` message (phase `dropped`) if it did not. These words never reached a step, so a task
  that dies cannot leave them to run on afterwards. An input arriving *after* the
  task ends is untouched by any of this: it was never part of that task.

A canceled task is the clearest case of the second rule, since a queue that
survived it would start a new task on its own the moment the canceled one
unwound — a stop button that keeps going. The words it had already spliced stay,
because the model has been given them.

A cancel therefore decides the queue's fate at the instant it is processed, and
it has exactly two: drop it (`:cancel`, and every path that carries no argument —
a SIGINT, `CancelTask()`), or keep it (`:cancel keep-steering`). Keeping is not a
second owner of the queue and not a new terminal phase: it leaves the batch where
it is and lets `deliverLeftoverSteering` do what it does for a landed task, so the
batch is reported `delivered` and starts a task. What separates that from the stop
button is who asked — a task started by words the user chose to keep is an
instruction, not a task running on after a stop.

The take side needs no rule of its own: it falls out of the same distinction.
Only a `userPrompt` is given the hook that can reach the queue, so a
`summarizeCall` — even a multi-step one, tools and all — never takes the words,
and that has to be so: its history is a copy that either replaces the conversation
or is thrown away, so words consumed by it would vanish with nothing to report,
because from the queue's point of view they had been delivered. See
`internal/agent/session_steering.go` and `session_task.go`'s `processPrompt`.


### Session Persistence

- **Auto-save** — Always enabled when `--session` is specified. The session file is written after each task completes (and on `:save`). During a running task, completed steps are synced into the in-memory `Contents` via task events, so a `:save` mid-task captures all steps finished so far — but no disk write happens per step (each write is a full-file rewrite). A failed save is reported to the adapter as a system error message — the user must know the session may be lost.
- **Manual save** — `:save [file]` or `Ctrl+S` at any time (TUI mode).
- **Load** — On startup, AlayaCore starts a new empty session unless you specify `--session` to load an existing one. A file that is not there is the normal first-run case: silent, and the binding stays so the first save creates it. A file that exists but cannot be used — unreadable, empty, corrupt, a body that is not a conversation (a tool call with no result, a result with no call, a call id named twice or not at all), or written by another `message-version` — **stops the start with that error**: the user asked for that file, and running a fresh conversation against it would both hide the history they expected and overwrite the file they were about to fix.
- **Auto-summarize** — When `--auto-summarize` is set to a positive threshold percentage (e.g. `--auto-summarize=65`), AlayaCore automatically triggers `:summarize` when context reaches that percentage of the limit. It is checked at the start of every prompt **and before each step of a running task**, so a single long task is compacted mid-flight rather than only between prompts: the summarize prompt is sent after the step's tool result (so the model reads it before summarizing), the compacted history replaces the conversation, and the task continues from it. A failed summarization ends the task and is reported to the adapter as a system error message — the uncompressed history is preserved rather than the request that would follow being sent (see `docs/context-tracking.md`).

Session files use a key-value frontmatter + one-frame-per-line body format. The frontmatter uses `---` delimiters with simple `key: value` lines (parsed by `config.ParseKeyValue`). The body contains the conversation (messages, tool calls, tool results) written directly as frames after the frontmatter — conversation content only, so a stream's control frames (`UE`, `CE`) do not belong in it: the loader groups frames into messages by role, and a delimiter would be a boundary it cannot honor.

**The frontmatter holds session-level metadata only** — `created-at`, `updated-at`, `active-model`, `message-version`, `reasoning-level`, `context-tokens`. A video's `fps`/`res` belongs to the video: it rides on the content item that carries it (`protocol.ContentItem`), stamped when the video entered the record, so every video in the file carries the settings it was read with. `:video-config-set` sets the session's default for the videos ingested after it, and each of those carries what it got.

**History IDs are not in the file.** A body record carries a tag and its JSON body only — `HistoryID`/`Role`/`Time` are `json:"-"` on `ContentPartMeta`, and the writer serializes the frame with an empty `"id"` (`contentPartJSON(part, "")`). The id is a *stream* concern: added per frame for the adapter by `replayContentsToAdapter`, never by the writer. Loading re-issues IDs sequentially in file order (`persistence.go`: `seqID++` then `SetHistoryID(seqID)`), so a loaded session's IDs are exactly `1..N`, ascending with position, by construction. That is why `histCounter` can resume at `len(Contents)` without risking a collision, and why a numbering anomaly seen in a live session — a block numbered against the record, or IDs ordered against the record — is a property of that run's arrival order: it is never written down, and reopening the file clears it.

The frontmatter includes a `message-version` field carrying the **adapter protocol version** — the frame format adapters speak (tags, SM types, the states and the commands they carry). It is broadcast to adapters as the first `TagSystemMsg` frame on startup (`{"type":"version","data":{"message-version":25,"core-version":"<build-time version>"}}`), so an out-of-process adapter (a `--rawio` client) can validate format compatibility before processing subsequent messages. The built-in adapters are part of this same binary, so there is no version skew for them to detect and they do not act on the frame. `alayacore --version` reports it too, without starting a session ([getting-started.md](getting-started.md#cli-flags) shows what it prints), which is the check to reach for when there is no session to open yet. The number moves for additive changes too (a new tag, a new state, a renamed command, a widened field): an adapter that knows only the older format has no other way to learn that the newer one
exists. What each generation moved is [Wire version history](#wire-version-history) below.

Loading demands the number **exactly** (`parseSessionMeta`): a file from another generation does not open, and nothing here converts one — the core reads only the generation it writes, so a session file is read by the build that wrote it. The error names the number the file carries against this build's, and [Wire version history](#wire-version-history) says what moved between them.

#### Wire version history

Newest first, one entry per generation: what moved on the wire and in the file.
A session file from another generation does not load (see above), so these are a
record of the format, not a conversion to run. `model.conf` is the one file a
generation may ship a script for — v22 renamed its keys and
`misc/model_conf_upgrade_v22.sh` rewrites them.

- **v25** — the search tool is gone, and nothing took its place. `search` (the name v24 gave it) and its six fields are removed from the built-in set, which is `read`, `edit`, `write` and `shell`: code search is `rg` — or `grep`/`find` — run through the `shell` tool, which the model already knows how to write, and the `shell` cap and its `cmd-*.txt` summary are what a large search gets. The system prompt states the search-before-read rule as it always did; one more sentence naming `rg` is added only when an `rg` binary is on PATH and the `shell` tool is enabled — a model cannot see the machine, and naming a binary that is not installed would buy a failed command and a wasted step. `search` is retired, and so is the `search-*.txt` temp prefix. A v24 file does not load here and a v25 file does not load in a v24 core — the usual rule, no conversion.
- **v24** — the five built-in tools took shorter names, and nothing else moved. `execute-command` is `shell`; `read-file`, `write-file`, `edit-file` and `search-content` are `read`, `write`, `edit` and `search` — the bare verb where the verb alone names the operation, the medium (`shell`) where it does not. Every argument keeps its name (`path`, `content`, `old-string`, `new-string`, `start-line`, `num-lines`, `pattern`, `file-type`, `glob`, `ignore-case`, `max-lines`, `command`, `workdir`), and no frame shape changed. A tool name rides on the `AF` start frame's `name` and on a session file's tool call, and an adapter that recognizes a tool by name (this repository's own does, for its diff and its `[dir=…]` line) would otherwise keep claiming v23 compatibility while silently falling to a generic renderer — which is what the number moving is for. A v23 file does not load here and a v24 file does not load in a v23 core — the usual rule, no conversion.
- **v23** — a video's `fps` became a number rather than only an integer: the content item's `fps`, the part's, and `:video-config-set`'s first argument may be fractional — `0.5` is one frame every two seconds, the rate a long video wants. On the wire it is the same field, and a whole rate is still written as `5` (no decimal point), so a client that reads `fps` as an integer keeps working until a session actually sets a fraction — which is what the number moving is for. Both provider wires already take a number (Gemini's `videoMetadata.fps`, the OpenAI-compatible `fps`). The same generation tightens what a content item may carry: a field of another kind, a negative `fps`, or a `res` other than 0/1 is refused where the frame is read rather than quietly dropped (the zero pair still means "no settings of its own"). The same generation lets a command's argument text carry quoted tokens: `args` is still one string and the shape is still declared per command (`commands.Defs`: `Token`, `Rest`, `Optional`), but a token may now be written `"…"` — spaces included, `\"` and `\\` as its two escapes — where a quote is a delimiter only where a token starts. It is what a value that may hold a space travels as: an MCP server name (`:mcp-authorize "my server" code …`, `:mcp-decline "my server"`) used to be percent-encoded into the one token (`my server` → `my+server`, `commands.EncodeServerToken`) and is now quoted by the adapters that build those commands; a tail that opens a quote is one quoted token and must parse as one, so `:save "my report.alaya"` names the same file as the unquoted spelling and a value that begins or ends with a space has a spelling at all. An adapter that sends no quoted token is unaffected — the same frame means what it meant. A v22 file does not load here and a v23 file does not load in a v22 core — the usual rule, no conversion.
- **v22** — protocol state became part of the record, the vocabulary was respelled in kebab-case, and two configuration names moved. A content frame in a session file may carry `state` (`{"protocol":…,"data":…}`): what a protocol handed out with a model part and expects back — an Anthropic thinking block's `signature`, a Gemini part's `thoughtSignature`, a Responses reasoning item (its display text stays on the part, not in the state). It is the file's alone; no frame on the wire carries it, so an adapter is unaffected. Additive in the body: a content frame with no `state` is a valid v22 frame, and the provider that wants one notices and degrades. A v21 file does not load — the respelling below renamed the frontmatter's keys and the frame fields, and loading demands `message-version` exactly (see above). On the wire, `model-list`'s `model_name` is `model-id` (the identifier the endpoint resolves; the block's `name` is the label), and `protocol-type` values name the wire rather than a vendor: `openai` is `openai-chat-completions`, `anthropic` is `anthropic-messages`. `misc/model_conf_upgrade_v22.sh` rewrites both in `model.conf`, and the keys spelled below with them; the core keeps no compatibility layer for any of it.
  Every name this format invents is spelled with hyphens, not underscores: the
  keys of `model.conf` and the `model-list` object that mirrors them
  (`protocol-type`, `base-url`, `api-key`, `model-id`, `context-limit`,
  `max-tokens`, `reasoning-0/1/2`, `reasoning-field`, `serial-tool-calls`,
  `input-modalities`), those of `runtime.conf` (`active-model`, `active-theme`),
  the session file's frontmatter (`created-at`, `updated-at`, `active-model`,
  `message-version`, `reasoning-level`, `context-tokens`), and the fields of the
  frames and command payloads (`call-id`, `is-error`, `command-id`,
  `in-progress`, `current-step`, `max-steps`, `context-tokens`, `step-tps`,
  `ttft-ms`, `active-id`, `active-name`, `message-version`, `core-version`,
  `history-id`). A name that is not ours keeps its own spelling: a provider's wire
  fields (`max_tokens` on Anthropic, `call_id` on the Responses API, `is_error` on
  an Anthropic `tool_result`) and the environment variable `ALAYACORE_SHELL`,
  which cannot hold a hyphen. docs/vocabulary.md states the rule.
  Every value the protocol itself names is spelled the same way: the SM types
  `model-list`, `theme-list`, `tool-confirm-request` and
  `reasoning-level`; the commands `:model-set`, `:model-load`, `:theme-set`,
  `:reasoning-level-set`, `:tool-confirm`, `:tool-decline`, `:video-config-set`,
  `:mcp-authorize`, `:mcp-decline` and `:mcp-skip`; `:cancel`'s `keep-steering`
  argument; the MCP statuses `auth-required` and `auth-running`; and a CO error
  code, lower case now (`request-invalid-args`, `state-busy`, `io-read-failed`,
  …) with the same five class prefixes. `authorization_code` is untouched — it is
  the OAuth grant type's own spelling, not ours.
  Tool names are spelled that way too: the built-in tools are `read-file`,
  `write-file`, `edit-file`, `execute-command` and `search-content`, and their
  arguments follow (`start-line`, `num-lines`, `max-lines`, `ignore-case`,
  `old-string`, `new-string`, `file-type`). An MCP server's own tools are
  `<server>--<tool>` and the injected catalogs `<server>-list-resources`,
  `-read-resource`, `-list-prompts`, `-get-prompt` — one hyphen — with `-2`
  appended to a duplicate name. A server name's separators (space, `.`, `/`, `:`,
  `-`) collapse to one hyphen, and a leading or trailing one is dropped; `_` is a
  character a tool name holds, so `my_db` and `my-db` stay two servers. A name
  whose prefix would begin with a digit is refused, since Gemini's
  `FunctionDeclaration.name` has to begin with a letter or `_`.
- **v21** — three wire strings named two things each, and two payload fields had the wrong word. `notify` is `notice`: the SM type was the verb while every other type is a noun. The tool-confirmation request is `tool-confirm-request`, so that it no longer shares its string with the `tool-confirm` command that *answers* it — a request and its answer are different speech acts. `:video-config` is `:video-config-set`, matching the other setters (`:model-set`, `:theme-set`, `:reasoning-level-set`) and no longer colliding with the `video-config` SM that broadcasts those defaults. The human-readable line is `text` everywhere: `CmdError.message` and `MCPMsg.error` became `text`, the name the error, notice and steering payloads already used. Nothing of it is in a file: a session file carries no commands and no SM frames.
- **v20** — a command was renamed, and nothing else. `:mcp_confirm` is `:mcp-authorize`: the command does not confirm anything (the confirmation is the dialog the user answers before the browser opens), it carries the authorization code the browser produced to the flow that is waiting for it — the word `docs/oauth.md` already used, and the one the dialog asks its question with. `:mcp-decline` and `:mcp-skip` are unchanged, so the trio now reads as the two answers a pending authorization takes plus the way out of initialization. A rename is not additive for a client still sending the old name — it gets `request-unknown-command` instead of a result, which is what the number moving is for. Nothing of it is in a file: a session file carries no commands.
- **v19** — a command left the vocabulary, and the wire lost its one write path into the model list. `:model_sync` is gone: an adapter no longer posts an edited model array back, it edits `model.conf` and sends `:model-load`, which was always the file that `:model_sync` rewrote anyway. A removal is not additive for a client still sending the name — it gets `request-unknown-command` instead of a result — which is exactly what the number moving is for: an adapter that reads the version frame learns a priori that its editor flow has to change, instead of at the first refusal. Nothing of it is in a file: a session file carries no commands.
- **v18** — one command argument, and nothing else. `:cancel` accepts an optional `keep-steering`: the cancel stops the running task but leaves the queued steering to run as the next prompt instead of dropping it with the task. The bare form — what every adapter sent before this — is unchanged, so the addition is invisible to a client that does not use it, and one that does is told `request-invalid-args` by a core that does not know the word. Not in a file: the optional argument is an adapter's to send.
- **v17** — the command plane's vocabulary, and what a command accepts. What moved: CI's `call-id`/`input` are `command-id`/`args` and CO's `call-id`/`output` are `command-id`/`result` — the tool plane keeps `call-id` (the provider's tool_call_id) and `input`/`output` (typed content); a command request has no provider behind it and its answer is whatever the command returns. Every CO error code is renamed into one vocabulary whose first segment says what a caller can do (`request-`, `config-`, `state-`, `io-`, `internal-`), and the fallback is `internal-unclassified` rather than `ERROR`, which told a client nothing `is-error` had not already said. A CI the agent cannot read is answered with an SM error instead of a CO: a CO answers exactly one command, and a request that could not be read has no id to echo. The empty id that used to stand in for one also let a well-formed CI without a `command-id` run and reply with a frame no adapter could correlate, so that is refused instead. A command now accepts exactly the arguments `commands.Defs` declares, while a readable-but-refused request (a CI sent with unsent content staged) still gets its CO. A canceled MCP initialization no longer reports per-server `failed` frames ("context canceled" for the user's own `:mcp-skip`), and a stream that ends without a terminal event says "aborted unexpectedly" rather than `canceled`. None of it is in a file.
- **v16** — the vocabulary only, with no framing change. What moved: `:mcp_cancel` is `:mcp-skip` (`cancel` already stops the running task); `:reason` is `:reasoning-level-set`, the setting's name plus the verb; the SM that reports a reasoning-level change is `reasoning-level`, so no wire string means two things; the task SM's token count is `context-tokens`, the name the session file and the adapters already used; a tool call's id is `call-id` in the CO result too, and the arguments that carry an id say which one (`:tool-confirm <call-id>`, `:fork <history-id> <filename>`). A short form is an adapter's word, not a wire name: `q` is refused like any unknown command, and the adapter that accepts it resolves it before writing the frame. Adapters that speak v15 keep working until they use one of those names.
- **v15** — the wire dropped its 4-byte length field. A frame is one line — a two-byte tag, a JSON value, an LF — so the boundary now rests on the value being one line, which the encoder enforces and the decoder checks, instead of on a length that a peer could get wrong. Session file bodies lost their blank line between frames with it: every line is one frame, which is also what makes the body readable. The frame bound is 64MB, matching what the MCP transports bound one of their messages by, down from 2GB.
- **v14** — every content frame's value is JSON. Text and media tags collapsed into a 2x2 — UX/AX (content) and AF/UF (function) — with the concrete kind carried as a content item's `type`. The history id moved from a NUL-delimited prefix into the frame's top-level `id`, so `WrapID`/`UnwrapID` are gone; the tool-call id became `call-id` (freeing `id` to mean history id everywhere), and `ContentMeta` gained `time` (message time, persisted and replayed). Video fps/resolution became per-part (`llm.VideoPart`), so a `:video-config` change no longer rewrites already-sent messages.
- **v13** — steering is reported by a dedicated `steering` SM (queued / delivered / dropped / refused), replacing the "steering queued" and "steering dropped" notify texts and the SM error a full queue used to raise for a prompt. Additive for adapters that ignore unknown SM types; the session-file version moves with it as always.
- **v12** — the input plane gained CE (`TagInputEnd` — the adapter's input is exhausted without closing the stream, so commands may still follow), the `session` message gained the terminal state `closed`, and the quit command joined the vocabulary (with the `q` alias). All additive: an adapter that knows none of them still speaks v11.
- **v11** — commands moved to the CI/CO control plane — text commands (`UT` `:` sniffing) removed, command results now travel as CO frames, the task message gained `command-id` for async command correlation.

**Message grouping on load:** The session format stores a flat sequence of frames with no explicit message boundaries. On load, frames are grouped into messages by role: consecutive frames with the same role are merged into a single message's `Content` array. This correctly handles multi-part user messages (e.g., when a user adds context after a failed prompt) and assistant messages containing reasoning + text + tool calls.

### Agent Layer (`internal/llm/`)

The agent layer handles LLM interaction and tool-calling orchestration.

| Component | Description |
|-----------|-------------|
| `Agent` | Tool-calling loop orchestration with configurable max steps |
| `Provider` interface | Streaming LLM abstraction — `StreamMessages` returns an event iterator the agent consumes |
| `factory` package | Creates the correct provider based on `protocol-type` |
| `Providers` | Four implementations: Chat Completions, Responses, Anthropic Messages, Gemini generateContent |
| `TypedExecute` | Type-safe tool execution via Go generics |
| `GenerateSchema` | Auto-generates JSON schemas from struct tags |

**Key pattern — Callback Streaming:**

```go
Agent.Stream(ctx, contents, llm.StreamCallbacks{
	OnTextDelta:         func(delta string, historyID uint64) error { ... },
	OnReasoningDelta:    func(delta string, historyID uint64) error { ... },
	OnToolInputStart:    func(toolCallID, name string, historyID uint64) error { ... },
	OnToolInputComplete: func(toolCallID string, input json.RawMessage, historyID uint64) error { ... },
	OnToolOutput:        func(toolCallID string, contents []ContentPart, err error, historyID uint64) error { ... },
	OnToolConfirm:       func(req llm.ToolConfirmRequest) <-chan bool { ... },
	ToolNeedsConfirm:    func(name string) bool { ... },
	OnStepStart:         func(step int) error { ... },
	OnStepFinish:        func(contents []ContentPart, usage Usage) error { ... },
	IDGen:               func() uint64 { ... },
})
```

Messages are appended incrementally in `OnStepFinish` so they're preserved even if the user cancels. On a canceled or failed step, the results of tools that already executed are also folded into history via `OnStepFinish` (the salvage path), so side effects stay visible to the request that follows — a cut step's automatic continuation, or the user's own `:continue` — see [tool-execution.md](tool-execution.md).

### Tools Layer (`internal/tools/`)

| Tool | Description | Safety | Dependency |
|------|-------------|--------|------------|
| `read` | Read file contents with optional line ranges. 64KB max per read, full or range (truncates at line boundary with metadata; the cap also holds when the first line alone is larger). A range stops at the same budget and names the `start-line` that continues. Individual lines are capped at 1MB while scanning, so files made of very long lines stay readable; a first line over the whole budget says its remainder needs `shell`. An empty range says why (past EOF vs. empty file). | Safe | — |
| `edit` | Search/replace edits on existing files. Atomic (temp file + rename, via `internal/atomicfile.Commit`, the same step `write` lands through), writing through a symlink to the real file and preserving its mode; a symlink that cannot be followed is refused, naming its target (`internal/atomicfile`'s `Resolve`). Needs write permission on the containing directory (the rename requires the sibling temp file); unlike `write` it has no in-place fallback, because truncating the target would destroy the source it is still reading. | Medium | — |
| `write` | Create or replace files, creating a missing parent directory first (`MkdirAll`, 0755 under the umask): the model names a file, not the tree above it. Writing through a symlink keeps the link; a link that cannot be followed is refused instead of renamed over or written where it points. `internal/atomicfile.Write`, which serves AlayaCore's own files, still reports a missing directory as the setup bug it is. Atomic (temp file + rename, via `internal/atomicfile.WriteBestEffort`), so an interrupted write cannot leave a half-written target; writing empty content truncates. Preserves an existing file's mode. When the directory cannot hold a temp file it writes in place instead of losing the capability (a writable file inside a read-only directory), and says so in its result: that write is not atomic. AlayaCore's own config files have no such fallback. A canceled call writes nothing: the context is checked before anything is resolved and again once the file-mutation lock is held. | Dangerous | — |
| `shell` | Execute commands in the detected shell (cross-platform). Runs in the process's working directory unless the optional `workdir` argument names another — absolute or relative to that directory, and it must exist and be a directory, or the call fails before the command starts. It applies to that call only. Large output (>64KB) saved to a temp file under `os.TempDir()/alayacore-<suffix>/cmd-*.txt`; only file path and metadata returned. Streams are spilled to disk past the 64KB in-memory budget, so unbounded output cannot grow the process. Streams live output previews (`Uf`) while running. | Most Dangerous | — |

Each tool is implemented with type-safe input structs and auto-generated JSON schemas. All tools accept a `context.Context` parameter and respect cancellation — `:cancel` will interrupt long-running tool execution. See [schema-improvements.md](internal/schema-improvements.md) for the pattern.

Built-in tools are controlled via the `--builtin-tools` flag:
- **Not specified** (default): all four built-in tools are available.
- **Empty** (`--builtin-tools=`): no built-in tools are available (the agent relies solely on MCP tools).
- **List** (`--builtin-tools=read,write`): only the specified tools are available.

The system prompt always states the search-before-read rule — locate code and patterns before reading files in detail — without naming a tool: the means is whatever the model has, whether that is `rg` or `grep` through the `shell` tool, an MCP-provided search tool, or anything else. The rule is about order, not about a tool called `search`, so it holds for every tool set.

#### Shell Detection (`internal/tools/shell/`)

The `shell` tool uses a cross-platform shell detection system. On startup, it probes the OS environment for an available shell and selects the best candidate.

**Detection order:**

1. `ALAYACORE_SHELL` environment variable (matched against known shells by display name, case-insensitively, or by binary name). A value that cannot be honored — an unknown name, or one whose binary is not on PATH — is reported on stderr with the names that would work, and detection continues without it: a silent miss would leave the model writing one shell's syntax while the user believed it had another
2. OS-specific `knownShells` list tried in preference order (guaranteed to succeed — `sh` on Unix, `cmd` on Windows)

**Supported shells:**

| Shell | Binary | OS | Invocation | Notes |
|-------|--------|----|------------|-------|
| Bash | `bash` | Unix | `bash -c <cmd>` | Preferred on Unix; LLMs naturally write bash syntax |
| Zsh | `zsh` | Unix | `zsh -c <cmd>` | Second choice on Unix |
| POSIX sh | `sh` | Unix | `sh -c <cmd>` | Guaranteed on all POSIX systems |
| PowerShell Core | `pwsh` | Windows | `pwsh -NoLogo -NonInteractive -Command <cmd>` | Preferred on Windows |
| Windows PowerShell | `powershell` | Windows | `powershell -NoLogo -NonInteractive -Command <cmd>` | Ships with Windows |
| cmd | `cmd` | Windows | `cmd /c <cmd>` | Guaranteed on all Windows machines |

The tool description (shown to the LLM) is the detected shell's syntax fragment plus the working-directory sentences — "Commands already start in the current working directory. Use the workdir argument to run in another directory; do not prepend cd." — which are stable text and the one home of that rule (see [Current Working Directory](#current-working-directory)). Nothing a startup flag sets is spelled there: a description is prompt prefix, and `--command-timeout` — which a description used to spell out — is stated in the result of a command it stops instead (`Command timed out. (30s)`; see [tool-execution.md](tool-execution.md#where-the-command-timeout-is-stated)). Platform-specific process isolation is handled per-OS:

- **Unix**: `setsid` creates a new session; cancellation sends `SIGINT` to the
  process group, then `exec.Cmd.WaitDelay` sends `SIGKILL` to the direct child
  alone — a grandchild that ignores `SIGINT` (a `… &` in a non-interactive shell
  does) or leaves the group is not killed
- **Windows**: `CREATE_NO_WINDOW`, and one Job Object per command —
  `TerminateJobObject` on cancel, `KILL_ON_JOB_CLOSE` when the handle closes, so
  the whole tree goes; `taskkill /F /T` is the fallback when the Job cannot be
  created

The package uses Go build tags (`//go:build !windows` / `//go:build windows`) for all OS-specific code.

## Cross-Platform Architecture

AlayaCore uses Go build tags for all OS-specific code. The only platform-dependent subsystem is shell execution, isolated in the `internal/tools/shell/` package:

| File | Build tag | Provides |
|------|-----------|----------|
| `shell.go` | *(all)* | `Shell` type, `Detect()`, `detect()` |
| `shell_unix.go` | `!windows` | Unix shell defs (`bash`, `zsh`, `sh`), `knownShells` |
| `shell_windows.go` | `windows` | Windows shell defs (`pwsh`, `powershell`, `cmd`), `knownShells` |
| `exec_unix.go` | `!windows` | `SetDetachFlags` (setsid), `OpenDevNull` (/dev/null) |
| `exec_windows.go` | `windows` | `SetDetachFlags` (CREATE_NO_WINDOW + CREATE_NEW_PROCESS_GROUP), `OpenDevNull` (NUL) |
| `terminate_unix.go` | `!windows` | `Job` (no-op), `AssignJob` (no-op), `SignalProcessGroup` (SIGINT; SIGKILL follow-up via `exec.Cmd.WaitDelay`) |
| `terminate_windows.go` | `windows` | `Job` type, `AssignJob` (one Job per command), `SignalProcessGroup` (`taskkill /F /T` → `Kill`, used when the command has no Job) |

All other packages (LLM providers, session management, frame protocol, skills, schema generation) are pure Go with no OS-specific code.

## System Prompt Architecture

The system prompt is built in **two parts** rather than as a single template:

```
System Message 1: Default Prompt (rules: verify with tools before claiming,
                  and say so if you did not; search before reading; the
                  tool-call ordering contract)
                  + Skills section (only when skills configured)
                  + Current working directory
                  + MCP section (only when MCP servers connected)

System Message 2: Extra System Prompt (from --system flag, repeatable)
```

The verify rule is stated for every model and every tool set: read the file,
run the command, check the result — and say so if you did not. Its actions are
verbs rather than tool names, so no `--builtin-tools` list can make it false;
its last clause says what to do when verification did not happen, which is the
half a reader can hold the reply to (the summarize prompt's `assumed` marker is
the same rule at compaction time). It sits in `systemPromptBase` like the rest.
Pinned by `TestSystemPromptStatesTheVerifyRule`.

The default prompt states one rule about tool calls: calls made together may run
concurrently and in any order, so a call that needs another call's result belongs
in a later step. It is stated without naming a mode, because there is only one
prompt string for every `model.conf` and it is not rebuilt when the user switches
models — a promise written for `serial-tool-calls: true` would be false the
moment the session moved to a model that does not set it. See
[tool-execution.md](tool-execution.md#writes-exclude-all-access-and-order-nothing).

The search-before-read instruction is unconditional and names no tool: it sits
in `systemPromptBase` and says to search before reading, leaving the means to
whatever the model has — there is no built-in tool called `search` (v25 removed
it), and the same words have to serve a model with `rg` or `grep` in the shell,
a model with an MCP-provided search tool, and a model with neither. It is sent
whether or not `rg` is installed and whether or not the `shell` tool is enabled
(`--builtin-tools`). The one sentence that names `rg` is the part that depends
on the machine: `app.baseSystemPrompt` adds it only when an `rg` binary is on
PATH and the `shell` tool is among the enabled built-ins — a model cannot see
the machine, and a binary that is not installed answers every command with a
failure. With no `rg` the prompt says nothing about it, and the model searches
with whatever else it has (an MCP search tool, or `grep`/`find` through the
shell).

When skill container paths are provided via `--skill` and skills are discovered, the prompt includes instructions for reading skill `SKILL.md` files from their `<location>` — and for running a skill's own relative paths from the folder holding that file: with `shell`'s `workdir` when the `shell` tool is enabled, and by naming that folder as the working directory when it is not — followed by an `<available_skills>` XML fragment listing each skill's name, description, and location. Both are omitted entirely when no skills are configured. The three values come from files that may have come from anywhere, so each is folded to a single line and XML-escaped as it is written: the fragment stays well-formed no matter what a manifest contains.

`anthropic-messages` and `google-generate-content` send these as separate parts
(`system` blocks and `systemInstruction.parts` — the extra one only when
`--system` gave something to send), so the API can cache the stable prefix
independently. `openai-chat-completions` and `openai-responses` join them into
one system message or `instructions` string instead (see
[providers.md](providers.md#one-system-message-on-the-openai-protocols)).

### Current Working Directory

The current working directory is appended to the end of System Message 1. This
placement has two benefits:

1. **Absolute path anchoring** — LLMs use the CWD to construct correct absolute
   paths from the first tool call onward, rather than guessing or assembling
   paths incorrectly. Empirical testing shows that without the CWD, LLMs still
   use absolute paths but occasionally construct them with the wrong base
   directory, wasting steps.

2. **Cache reuse** — The stable portion of the system prompt (the rules,
   skills) remains identical across sessions and can be served from the API
   cache. Only the CWD suffix changes between projects, minimizing cache misses.

The CWD is **not** persisted in the session file. On session load, it is
rebuilt from the current runtime environment, ensuring the LLM always sees the
correct base directory for the current session.

With the shell tool enabled, the line also states that shell commands already
start there — "(shell commands already start here)". A directory stated on its
own can be read as the place to move to, and a model that answers it with
`cd <dir> && ...` pays for a directory its command was already in. The clause
is gated on the shell tool, like the rg sentence and the skills workdir clause:
without that tool it would name a tool the request does not carry. The
forbidding half — do not prepend cd — is stated once, in the shell tool's own
description, where the call is written; the system prompt states the fact and
carries no second copy of the rule.

### MCP Content

Everything an MCP server contributes to the request prefix is written when
initialization finishes: its tool definitions, which join the tool array, and its
`instructions`, appended to the end of System Message 1.

Nothing else goes in. Resource and prompt catalogs — what a server holds — are
fetched by a tool call when something needs them (`{server}-list-resources`,
`{server}-list-prompts`), so they cost one result at the moment of use rather than
every request for the life of the session. A catalog is data, and data is asked
for.

That write is the **only** one. The tool array and the system prompt are the
provider's cached prefix, and a change anywhere in it invalidates the cache for
the entire conversation behind it — not just the section that changed. So MCP
content is frozen for the life of the session, and the session is built on the
assumption that the servers do not change under it.

When one does, the assumption is broken and the session says so instead of
quietly re-reading: a `*_list_changed` notification (on protocol versions that
allow one), a lost connection, or a `HeaderMismatch` (`-32020`) from a server
whose tool definitions no longer match marks that server out of service and
reports it to the user as an error frame. The only recovery is a restart, which
re-reads every server. See [mcp.md](mcp.md#stale-detection).

Losing the ability to *notice* a change is reported too, but as a notification:
the notification stream ending on its own, or a server granting fewer notification
types than were asked for, leaves the server usable and the frozen view as true
as it was — only the alarm is gone. In the terse adapter that difference decides
whether an in-flight answer is withheld.

Consequences worth knowing before changing any of this:

- Writing `SystemPrompt` or `BaseTools` after initialization would re-bill the
  conversation. `internal/agent/mcp_prompt_freeze_test.go` pins the gate that
  prevents it.
- Refreshing the tool list on a notification — what the MCP spec suggests for
  clients generally — is incompatible with the freeze. It is not the road
  blocked by policy; it is the road that costs every user their cache.

## Design Decisions

1. **Frame Protocol** — A simple line protocol enforces strict separation between adapters and session. The TUI, plain-IO, and raw-IO modes all share the same session/agent logic. No adapter may call agent functions directly — all communication goes through frames.
2. **Virtual Scrolling** — Only visible windows are rendered. See [virtual-rendering-performance.md](internal/virtual-rendering-performance.md).
3. **Typed Tools** — `TypedExecute[T]` wrapper for type-safe tool implementations with auto-generated schemas. See [schema-improvements.md](internal/schema-improvements.md).
4. **Lazy Agent Init** — Agent and provider are created on first use, not at startup.
5. **Tool Execution** — Tools execute concurrently during streaming. Tools needing confirmation block on per-tool channels until the user responds (MCP-style). See [tool-execution.md](tool-execution.md).
6. **Context Efficiency** — Large outputs (>64KB) saved to `os.TempDir()/alayacore-<suffix>/` instead of inline. See [truncation.md](truncation.md).
7. **Reasoning Mode** — Provider-specific thinking fields added to API requests. Three levels: 0=off, 1=normal, 2=max. Toggled via `:reasoning-level-set <0|1|2>`; the startup level is set via `--reasoning-level <0|1|2>`, which wins over the session file's saved `reasoning-level` (an absent flag restores the saved value). The level is a request parameter, so the toggle is accepted while a task runs and applies from the task's next request; `messages` and the system prompt are unchanged, so the provider's cached prefix survives it. The level itself is one shared object (`llm.ReasoningLevel`) that the session owns and the provider reads through — not a copy pushed into the provider, so the two cannot drift, and a provider built outside a session carries its own.
8. **Concurrent Task Execution** — Each task runs in its own goroutine so the main loop stays responsive during LLM streaming. Communication via typed channels and atomic fields.
9. **Filter-What-You-See** — Searchable list components (ModelSelector, HelpOverlay, AttachmentOverlay) build a pre-computed, lowercased search key for each item at load time. Filtering is a single `FuzzyMatch(term, key)` against this pre-computed string, ensuring zero per-filter allocations and consistent matching with what the user sees on screen (e.g. typing "quitexit" matches `:quit` + `Exit application`).

