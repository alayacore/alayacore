# Architecture

## How this system is shaped: processes that talk by messages

Everything in AlayaCore that runs is a process. A process owns its state, and the
only way it learns anything is a message. It does not call another process's
function, and it does not reach into state another process is writing.

That is the organizing idea of the whole tree, and it is worth stating before any
component, because every rule below it follows from it. Two consequences do all
the work:

- **No shared state, so no locks.** A value one process owns is read and written
  by that process, and nothing has to agree about who is holding it.
- **Nobody is called into.** A process is never interrupted mid-thought by
  something that needed an answer *now*. It handles what arrives, in the order it
  arrived.

Four things run, and each owns one thing:

| Process | Owns |
|---------|------|
| The session (`internal/session`) | The wire: every frame that reaches an adapter |
| The walk (`chat.Loop.Run`) | One step: the record being assembled, which tool calls have answered, the history |
| Each tool call | Its own execution and its own output |
| Each provider reply | Its own response body and its own parsing |

The edges between them are messages. One of the four is done, and the honest
state of the other three matters more than the one that is:

| Edge | Shape | Cost of the shape it has instead |
|------|-------|----------------------------------|
| provider → walk | **a channel** (`chat.Stream`) | — |
| walk → session | a callback (`emitEvents`) | The sink's error is the only way a consumer can say "stop", so there are two ways to end a step and only one reaches every goroutine |
| tool call → walk | a direct call into that sink | Two goroutines can reach for one call, which is what the emitter's mutex is for. The session's half of it is no longer a lock: a frame is a value, so every producer queues it and one goroutine (`writeLoop`) owns `Output` — see [Concurrency Model](#concurrency-model) |
| session → walk | callbacks (`Prepare`, `Confirmer`) | The walk can be re-entered from inside its own callback, which only works because `chat.Loop` holds no per-step state |

The last three are where the remaining work is. They are not wrong — the code is
correct as it stands — but each one is a place where a message would remove a
rule someone has to remember. One of them has already been paid down: the session
used to serialize its frames with a mutex, and it now queues them to a single
writer instead. What is left of the mutex on that edge is the emitter's claim, and
`docs/tool-execution.md` says what that one is still buying.

This is not an instruction to use goroutines everywhere. Erlang's value here is
not the concurrency; it is that **a process owns its state**, which is what makes
the concurrency safe to have at all. A goroutine that shares everything is worse
than no concurrency.

### Why Go, and what it costs

Go was chosen for this shape *and* for what Erlang cannot offer here: one binary,
no runtime to install, no release packaging, and it runs where a BEAM release
does not. The shape is the reason the design looks like this; the portability is
the reason the language is this. Drop either and the answer is a different tree.

The cost is that Erlang's runtime supplies three things this one has to write by
hand, and every one of them shows up as code that looks like ceremony until you
know what it is standing in for:

- **A panic does not stay in its goroutine.** In Erlang a crashing process is
  contained and linked neighbors are told. Here it ends the program, so each
  process that can panic on the user's behalf recovers for itself — three of them,
  one per goroutine that runs someone else's code: the provider's parsing, a tool
  call, and the step's own loop. That is a supervision tree written as `defer`.
- **A channel send blocks the sender.** Erlang mailboxes do not. So every send
  here selects on a context, or a step that has left strands whatever is still
  trying to speak to it.
- **Nothing reports a goroutine that outlived its step.** There is no process
  registry to ask. So a lifetime is carried by a context and pinned by a test
  (`TestEndingTheStepEndsTheProvider`), because the alternative is a leak nobody
  is told about.

The rule that follows, and it is the one to apply when adding an edge: **a message
must say how it stops.** A message that cannot be stopped is a goroutine that
outlives the thing it works for, and in this tree nothing would ever notice.

## The outermost boundary

AlayaCore follows a layered architecture with **strict adapter-core isolation**.
The adapter (UI) and session communicate **exclusively** via a
lightweight frame protocol — one frame per line, no direct
function calls, no shared mutable state, no bypass. That is the rule above applied
at the widest distance: the adapter and the session are processes, and a frame is
the message. See [development-principles.md](development-principles.md)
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

### Session Layer (`internal/session/`)

The session layer manages conversation state, task execution, and model interaction.

| Component | Description |
|-----------|-------------|
| `Session` | Main struct managing conversation state, message history, and task execution |
| Model management | Owns model config loading, runtime settings, provider/loop creation, reasoning level, and model resolution |
| MCP lifecycle | Owns MCP initialization (connect, OAuth, discover, ready flag) |
| Session persistence | Handles session file I/O and markdown/frame serialization |
| Command dispatch | Declarative command registration and dispatch for `:save`, `:cancel`, etc. |
| Model config loading | Loads and manages AI model configurations from `model.conf`, the one place models are written. |
| Runtime settings | Persists runtime settings (active model, active theme) to `runtime.conf`, one field at a time: each write re-reads the file so two instances sharing a config directory do not overwrite each other's setting |
| `ContextTokens` | Tracks conversation context size across API calls. See [context-tracking.md](context-tracking.md). |
| `StepStats` | Measures per-step provider speed (end-to-end tok/s) and time-to-first-token, broadcast via the `task` system message for the status bar. See [speed-tracking.md](speed-tracking.md). |

#### Concurrency Model

The session uses four goroutines for concurrent operation:

| Goroutine | Source | Role |
|-----------|--------|------|
| **Main loop** (`run()`) | `Session.Start()` | Owns all mutable state, processes commands |
| **Input pump** (`inputPump()`) | launched by `run()` | Reads frames from the input stream, sends parsed messages to the main loop |
| **Writer** (`writeLoop()`) | launched by `run()` | Owns `Output`; the only goroutine that writes a frame once the session has started |
| **Task worker** (`runTaskNormal` / `runTaskContinue` / `runTaskSummarize`) | spawned by `run()` per task | Executes a single task (LLM streaming + tool calls), returns final messages as its last event |

The pump and the writer are mirrors: reading blocks on the stream, writing blocks
on the terminal, and neither stage owns session state or makes a decision. That
symmetry is what lets `run()` stay the only owner of everything else.

The writer does keep one piece of knowledge to itself: whether a write has failed
yet. It is a local, because the writer is the only goroutine that writes and so
the only one with anything to say about it. Once a frame could not be delivered
it stops writing — the rest would go to a reader that is not there — while still
draining the queue so no sender waits on it, and ends the session. Producers do
not check it and cannot: what they get is a cancelled session, which is the same
answer.

**Cross-goroutine communication:**

| Mechanism | From | To | Purpose |
|-----------|------|----|---------|
| `inputMsgCh` (buffered, cap 100) | inputPump | run() | Parsed user input messages |
| `outFrameCh` (buffered, cap 256) | run(), task worker, tool calls | writeLoop | The frames. A frame is two strings, so it cannot be changed after it is queued |
| `taskEventCh` (buffered, cap 64) | task worker | run() | Everything the task has to say: step progress, token counts, and the final messages last |
| `askCh` (unbuffered) | task worker, tool calls, adapters | run() | The three things a goroutine other than run() asks run() for: the steering queue, a place in the confirmation registry, and cancellation of the task in flight. One channel because they are one kind of request. Allocated by the constructor, not by run(): the adapter's signal handler is a sender run() does not spawn |
| `steering` (slice, `run()` only) | run() | — | Prompts that arrive while a task runs, waiting for that task's next step boundary |
| `confirmChs` (map, `run()` only) | run() | — | Per-tool confirmation channels (MCP-style). A tool call registers and unregisters by asking |

**No locks.** Three goroutines used to reach into two pieces of state that run()
also used — the steering queue and the confirmation registry — and each was
serialized by a mutex. Both are run()'s alone now, and everyone else asks on
`askCh`. That removed the mutexes, and it is worth saying what replaced them:
**a convention and a call graph, not a compiler.** The ask methods are ordinary
methods on Session; nothing marks them run()'s, and calling one from a signal
handler is a data race that nothing will report. `session_steering.go` carries
that, along with why run() rather than the task goroutine owns them — the task is
reading a stream at every moment run() needs to settle something, so a request
sent to it would go unanswered.

**Why a queue and not a lock.** Three goroutines have a frame to send — `run()`,
the task worker reporting the walk, and each tool call reporting its own result
and previews. An adapter reads what it is handed as a sequence of frames, so two
frames interleaved are not two frames but one that cannot be parsed, and the
adapter cannot tell where the damage starts. Serializing the writes with a mutex
would have been correct, and it is what this used to do.

A frame is a `tag` and a `value`, both strings, so it is immutable once built:
handing one to another goroutine cannot let the sender change what gets written.
That is the whole reason a queue works here where a pointer would have needed an
ownership rule. One writer means there is nothing to serialize against, and a sender
that finds the queue full waits for the writer to drain or for the session to shut
down. Cancellation is not one of them — there is no context in that select — and
`run()` is what closes the shutdown signal, so a `run()` blocked here cannot close it
itself; for that sender only the writer draining ends the wait. The queue therefore
did not buy interruptibility, which it does not have either. What it bought is that a
slow writer stops the others only once the buffer is full, where a mutex held across
the write stopped every sender the moment it blocked.

`TestTheSessionNeverWritesTwoFramesAtOnce` holds it: it drives a real `run()` with
a tool whose previews overlap the stream, and fails if two writes are ever inside
`Output.Write` at once.

**The one path that is not queued.** `outFrameCh` does not exist until `run()`
creates it, and a frame written before that goes straight to `Output`. That is not
a fallback but the session's other half of its life: before `Start()` there is one
goroutine — whoever is constructing the session, writing the restored contents and
the startup broadcast — so there is nothing to queue against. `Start()` hands that
goroutine to the runtime before `run()` creates the queue, which is the ordering
that keeps the two paths from overlapping.

What holds the rule is worth naming, because nothing enforces it: the only session
methods reachable from outside the package are `Start`, `CancelTask` and `Done`, and
the last two write no frame. An exported method that writes a frame *and* is called
from another goroutine before `Start()` would put two writers on `Output` with no
queue to serialize them, and nothing would say so. `app.Latch` exists to keep that
from happening by accident — an adapter learns what it needs from the wire rather
than by reaching into the session.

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
- The input pump goroutine is a pure frame parser. It reads frames from the input stream, builds inputMsg values, and sends them to `run()` via `inputMsgCh`. It has zero knowledge of commands and never touches session state — commands arrive as CI frames (`TagCommandIn`) and are dispatched entirely in `run()`. All command dispatch and cancellation happens in `run()`; the bytes reach `Output` from `writeLoop`, which is the one goroutine that writes them.
- Commands are a request/response control plane: CI `{command-id, name, args}` → CO `{command-id, result, is-error}`. Results never travel as SM `error`/`notice` — those are reserved for non-command events.
- `sendSystemInfo` runs only in the `run()` goroutine; the task goroutine sends state mutations via `taskEventCh` which trigger broadcasts.

**Gotcha — everything is in run():** There is no "fast path" in the input pump for latency-critical commands. The `inputMsgCh` buffer is cap 100 but each message is processed in microseconds — the input channel drains orders of magnitude faster than a human can type or an LLM can stream. If you're tempted to add a special case to the input pump, ask: is the latency measurable? If not, keep it in `run()` where it belongs.

**Design rationale:** Tasks must run in a separate goroutine because LLM streaming is blocking (3-10s per step). If tasks ran synchronously in `run()`, the main loop could not process user input (`:cancel`, new prompts, commands) during task execution. The per-task goroutine keeps the main loop responsive.

#### Steering — a prompt that arrives mid-task

One task runs at a time, and there is no task queue (see the `run()` comment in
`internal/session/session_loop.go`). A prompt that arrives while a task is in
flight is therefore neither parked as a second task nor refused: it is **spliced
into the running task** at that task's next step boundary, so a correction
reaches the model without canceling the step in flight and paying for a repeat
task. Only a full steering queue is refused (reported as a `steering` message
with phase `refused`, not the `state-busy` refusal a busy session answers a
command with).

The boundary is the only injection point there can be. It is the one place the
history is rewritten between steps (`chat.Prepare`) and the one place
the history is a valid request — by then every tool call of the previous step has
its result. Words typed while a tool is running thus reach the model *after* that
tool returns, never between a call and its answer (which the Anthropic Messages
API rejects outright).

Delivery is a single admission at the splice, which is what keeps `Contents` and
the adapter's view of history IDs in step. A part is fitted, given its user role,
numbered, echoed and published to `Contents` the moment it is spliced into a
request — the same treatment a fresh prompt gets in `runTaskNormal`, at the same
point in its life. The echo is *not* deferred to the step's `StepDone`: the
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
`internal/session/session_steering.go` and `session_task.go`'s `processPrompt`.


### Session Persistence

- **Auto-save** — Always enabled when `--session` is specified. The session file is written after each task completes (and on `:save`). During a running task, completed steps are synced into the in-memory `Contents` via task events, so a `:save` mid-task captures all steps finished so far — but no disk write happens per step (each write is a full-file rewrite). A failed save is reported to the adapter as a system error message — the user must know the session may be lost.
- **Manual save** — `:save [file]` or `Ctrl+S` at any time (TUI mode).
- **Load** — On startup, AlayaCore starts a new empty session unless you specify `--session` to load an existing one. A file that is not there is the normal first-run case: silent, and the binding stays so the first save creates it. A file that exists but cannot be used — unreadable, empty, corrupt, a body that is not a conversation (a tool call with no result, a result with no call, a call id named twice or not at all), or written by another `message-version` — **stops the start with that error**: the user asked for that file, and running a fresh conversation against it would both hide the history they expected and overwrite the file they were about to fix.
- **Auto-summarize** — When `--auto-summarize` is set to a positive threshold percentage (e.g. `--auto-summarize=65`), AlayaCore automatically triggers `:summarize` when context reaches that percentage of the limit. It is checked at the start of every prompt **and before each step of a running task**, so a single long task is compacted mid-flight rather than only between prompts: the summarize prompt is sent after the step's tool result (so the model reads it before summarizing), the compacted history replaces the conversation, and the task continues from it. A failed summarization ends the task and is reported to the adapter as a system error message — the uncompressed history is preserved rather than the request that would follow being sent (see `docs/context-tracking.md`).

Session files use a key-value frontmatter + one-frame-per-line body format. The frontmatter uses `---` delimiters with simple `key: value` lines (parsed by `config.ParseKeyValue`). The body contains the conversation (messages, tool calls, tool results) written directly as frames after the frontmatter — conversation content only, so a stream's control frames (`UE`, `CE`) do not belong in it: the loader groups frames into messages by role, and a delimiter would be a boundary it cannot honor.

**The frontmatter holds session-level metadata only** — `created-at`, `updated-at`, `active-model`, `message-version`, `reasoning-level`, `context-tokens`. A video's `fps`/`res` belongs to the video: it rides on the content item that carries it (`protocol.ContentItem`), set when the video entered the record, so every video in the file carries the settings it was read with. `:video-config-set` sets the session's default for the videos ingested after it, and each of those carries what it got.

**History IDs are not in the file.** A body record carries a tag and its JSON body only — `HistoryID`/`Role`/`Time` are `json:"-"` on `ContentPartMeta`, and the writer serializes the frame with an empty `"id"` (`contentPartJSON(part, "")`). The id is a *stream* concern: added per frame for the adapter by `replayContentsToAdapter`, never by the writer. Loading re-issues IDs sequentially in file order (`persistence.go`: `seqID++` then `SetHistoryID(seqID)`), so a loaded session's IDs are exactly `1..N`, ascending with position, by construction. That is why `histCounter` can resume at `len(Contents)` without risking a collision, and why a numbering anomaly seen in a live session — a block numbered against the record, or IDs ordered against the record — is a property of that run's arrival order: it is never written down, and reopening the file clears it.

The frontmatter includes a `message-version` field carrying the **adapter protocol version** — the frame format adapters speak (tags, SM types, the states and the commands they carry). It is broadcast to adapters as the first `TagSystemMsg` frame on startup (`{"type":"version","data":{"message-version":27,"core-version":"<build-time version>"}}`), so an out-of-process adapter (a `--rawio` client) can validate format compatibility before processing subsequent messages. The built-in adapters are part of this same binary, so there is no version skew for them to detect and they do not act on the frame. `alayacore --version` reports it too, without starting a session ([getting-started.md](getting-started.md#cli-flags) shows what it prints), which is the check to reach for when there is no session to open yet. The number moves for additive changes too (a new tag, a new state, a renamed command, a widened field): an adapter that knows only the older format has no other way to learn that the newer one
exists. What each generation moved is [Wire version history](message-versions.md).

Loading demands the number **exactly** (`parseSessionMeta`): a file from another generation does not open, and nothing here converts one — the session reads only the generation it writes, so a session file is read by the build that wrote it. The error names the number the file carries against this build's, and [Wire version history](message-versions.md) says what moved between them.

**Message grouping on load:** The session format stores a flat sequence of frames with no explicit message boundaries. On load, frames are grouped into messages by role: consecutive frames with the same role are merged into a single message's `Content` array. This correctly handles multi-part user messages (e.g., when a user adds context after a failed prompt) and assistant messages containing reasoning + text + tool calls.

### Chat Layer (`internal/chat/`)

The chat layer handles model interaction and tool-calling orchestration.

| Component | Description |
|-----------|-------------|
| `Loop` | Tool-calling loop orchestration with configurable max steps |
| `Provider` interface | Streaming model abstraction — `StreamMessages` returns a channel of events the loop receives |
| `factory` package | Creates the correct provider based on `protocol-type` |
| `Providers` | Four implementations: Chat Completions, Responses, Anthropic Messages, Gemini generateContent |
| `TypedExecute` | Type-safe tool execution via Go generics |
| `GenerateSchema` | Auto-generates JSON schemas from struct tags |

**Key pattern — one event stream:**

```go
loop.Run(ctx, contents, func(ev chat.Event) error {
	switch e := ev.(type) {
	case chat.BlockOpen:     // a block began: kind, history ID, time
	case chat.BlockDelta:    // one fragment of its body
	case chat.BlockClose:    // it ended: the body the record will store
	case chat.ToolResult:    // a tool answered (or the step settled it)
	case chat.ToolPreview:   // a running tool's output so far; display only
	case chat.StepOpen:      // a step is beginning
	case chat.StepDone:      // it ended: the conversation, its usage, its speed
	case chat.Retrying:      // an attempt failed transiently; a wait is starting
	case chat.Unfinished:    // a cut step left this many calls without a result
	}
	return nil
}, prepare)
```

The boundary is one function, not a struct of sixteen optional callbacks, and it
is nil only for a walk with no step boundary. Everything the loop has to say
arrives as a `chat.Event`; the consumer decides what to do with what arrived, so
there is no "is anyone listening" for the loop to check and no invariant it has
to maintain by hand at each of sixteen call sites.

The fourth argument is `chat.Prepare`, which rewrites the history before each step
and is what makes a cut step resumable — see below.

Messages are appended incrementally on `StepDone` so they're preserved even if the
user cancels. On a canceled or failed step, the results of tools that already
executed are also folded into history (the salvage path), so side effects stay
visible to the request that follows — a cut step's automatic continuation, or the
user's own `:continue` — see [tool-execution.md](tool-execution.md).

### Tools Layer (`internal/tools/`)

| Tool | Description | Safety | Dependency |
|------|-------------|--------|------------|
| `read` | Read file contents with optional line ranges. A media file (image, video, audio, document/PDF) comes back as content to see rather than as text, and it is the only built-in path to media. 64KB max per read, full or range (truncates at line boundary with metadata; the cap also holds when the first line alone is larger). A range stops at the same budget and names the `start` that continues. Individual lines are capped at 1MB while scanning, so files made of very long lines stay readable; a first line over the whole budget says its remainder needs `shell`. An empty range says why (past EOF vs. empty file). | Safe | — |
| `edit` | Search/replace edits on existing files. Atomic (temp file + rename, via `internal/atomicfile.Commit`, the same step `write` lands through), writing through a symlink to the real file and preserving its mode; a symlink that cannot be followed is refused, naming its target (`internal/atomicfile`'s `Resolve`). Needs write permission on the containing directory (the rename requires the sibling temp file); unlike `write` it has no in-place fallback, because truncating the target would destroy the source it is still reading. | Medium | — |
| `write` | Create or replace files, creating a missing parent directory first (`MkdirAll`, 0755 under the umask): the model names a file, not the tree above it. Writing through a symlink keeps the link; a link that cannot be followed is refused instead of renamed over or written where it points. `internal/atomicfile.Write`, which serves AlayaCore's own files, still reports a missing directory as the setup bug it is. Atomic (temp file + rename, via `internal/atomicfile.WriteBestEffort`), so an interrupted write cannot leave a half-written target on the route that renames; writing empty content truncates. Preserves an existing file's mode. When the directory cannot hold a temp file it writes in place instead of losing the capability (a writable file inside a read-only directory), and says so in its result: that write is not atomic. A write that fails on that route has already truncated the target, and says so. AlayaCore's own config files have no such fallback. A canceled call writes nothing: the context is checked before anything is resolved and again once the file-mutation lock is held. | Dangerous | — |
| `shell` | Execute commands in the detected shell (cross-platform). Runs in the process's working directory unless the optional `workdir` argument names another — absolute or relative to that directory, and it must exist and be a directory, or the call fails before the command starts. It applies to that call only. Large output (>64KB) saved to a temp file under `os.TempDir()/alayacore-<suffix>/cmd-*.txt`; only file path and metadata returned. Streams are spilled to disk past the 64KB in-memory budget, so unbounded output cannot grow the process. Streams live output previews (`Uf`) while running. | Most Dangerous | — |

Each tool is implemented with type-safe input structs and auto-generated JSON schemas. All tools accept a `context.Context` parameter and respect cancellation — `:cancel` will interrupt long-running tool execution. See [schema-improvements.md](internal/schema-improvements.md) for the pattern.

Built-in tools are controlled via the `--builtin-tools` flag:
- **Not specified** (default): every built-in tool.
- **Empty** (`--builtin-tools=`): no built-in tools are available (the loop relies solely on MCP tools).
- **List** (`--builtin-tools=shell,read`): only the specified tools are available. The list is a filter, not an order: `DefaultTools` returns the registry's order however the filter spelled them.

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

The tool description (shown to the LLM) is the detected shell's syntax fragment plus the working-directory sentences — "Commands already start in the current working directory. Use the workdir argument to run in another directory; do not prepend cd." — which are stable text and the one home of that rule (see [Current Working Directory](#current-working-directory)). Nothing a startup flag sets is spelled there: a description is prompt prefix, and `--tool-timeout` — which a description used to spell out — is stated in the result of a command it stops instead (`Command timed out. (30s)`; see [tool-execution.md](tool-execution.md#where-the-tool-timeout-is-stated)). Platform-specific process isolation is handled per-OS:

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

AlayaCore uses Go build tags for all OS-specific code. Three places carry
platform files: the shell package, the terminal adapter, and the umask read.

The shell package (`internal/tools/shell/`):

| File | Build tag | Provides |
|------|-----------|----------|
| `shell.go` | *(all)* | `Shell` type, `Detect()`, `detect()` |
| `shell_unix.go` | `!windows` | Unix shell defs (`bash`, `zsh`, `sh`), `knownShells` |
| `shell_windows.go` | `windows` | Windows shell defs (`pwsh`, `powershell`, `cmd`), `knownShells` |
| `exec_unix.go` | `!windows` | `SetDetachFlags` (setsid), `OpenDevNull` (/dev/null) |
| `exec_windows.go` | `windows` | `SetDetachFlags` (CREATE_NO_WINDOW + CREATE_NEW_PROCESS_GROUP), `OpenDevNull` (NUL) |
| `terminate_unix.go` | `!windows` | `Job` (no-op), `AssignJob` (no-op), `SignalProcessGroup` (SIGINT; SIGKILL follow-up via `exec.Cmd.WaitDelay`) |
| `terminate_windows.go` | `windows` | `Job` type, `AssignJob` (one Job per command), `SignalProcessGroup` (`taskkill /F /T` → `Kill`, used when the command has no Job) |

The terminal adapter (`internal/adapters/terminal/`) splits the console and
terminal I/O (`termio`'s `console_windows.go`, `console_unix.go`,
`term_io_windows.go`, `term_io_unix.go`), the input loop, signals and
foreground-child handoff (`elm`'s `program_keys_windows.go`,
`program_keys_unix.go`, `signals_windows.go`, `signals_unix.go`,
`exec_windows.go`, `exec_unix.go`), and the editor launch (`editor_windows.go`,
`editor_unix.go`). [windows-console.md](internal/windows-console.md) is that
code's design record. `internal/atomicfile` splits only the umask read
(`umask_unix.go` / `umask_windows.go`).

Every other package (LLM providers, session management, frame protocol, skills,
schema generation) is pure Go with no OS-specific code. `internal/tmuxpane` is
build-tagged `linux` because it is the tmux-backed terminal helper the e2e tests
own.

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
in a later step. It is the weakest promise that holds for every model, and the
prompt is one string for all of them — not rebuilt when the user switches models,
so it cannot promise more than every model satisfies. See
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
  conversation. `internal/session/mcp_prompt_freeze_test.go` pins the gate that
  prevents it.
- Refreshing the tool list on a notification — what the MCP spec suggests for
  clients generally — is incompatible with the freeze. It is not the road
  blocked by policy; it is the road that costs every user their cache.

## Design Decisions

1. **Frame Protocol** — A simple line protocol enforces strict separation between adapters and session. The TUI, plain-IO, and raw-IO modes all share the same session logic. No adapter may call session functions directly — all communication goes through frames.
2. **Virtual Scrolling** — Only visible windows are rendered. See [virtual-rendering-performance.md](internal/virtual-rendering-performance.md).
3. **Typed Tools** — `TypedExecute[T]` wrapper for type-safe tool implementations with auto-generated schemas. See [schema-improvements.md](internal/schema-improvements.md).
4. **Lazy Loop Init** — The loop and provider are created on first use, not at startup.
5. **Tool Execution** — Tools execute concurrently during streaming. A call that needs confirmation blocks in the session's `Confirmer` until the user answers; how the wait is parked is the session's business, not the loop's. See [tool-execution.md](tool-execution.md).
6. **Context Efficiency** — Large outputs (>64KB) saved to `os.TempDir()/alayacore-<suffix>/` instead of inline. See [truncation.md](truncation.md).
7. **Reasoning Mode** — Provider-specific thinking fields added to API requests. Three levels: 0=off, 1=normal, 2=max. Toggled via `:reasoning-level-set <0|1|2>`; the startup level is set via `--reasoning-level <0|1|2>`, which wins over the session file's saved `reasoning-level` (an absent flag restores the saved value). The level is a request parameter, so the toggle is accepted while a task runs and applies from the task's next request; `messages` and the system prompt are unchanged, so the provider's cached prefix survives it. The level itself is one shared object (`chat.ReasoningLevel`) that the session owns and the provider reads through — not a copy pushed into the provider, so the two cannot drift, and a provider built outside a session carries its own.
8. **Concurrent Task Execution** — Each task runs in its own goroutine so the main loop stays responsive during LLM streaming. Communication via typed channels and atomic fields.
9. **Filter-What-You-See** — Searchable list components (ModelSelector, HelpOverlay, AttachmentOverlay) build a pre-computed, lowercased search key for each item at load time. Filtering is a single `FuzzyMatch(term, key)` against this pre-computed string, ensuring zero per-filter allocations and consistent matching with what the user sees on screen (e.g. typing "quitexit" matches `:quit` + `Exit application`).

