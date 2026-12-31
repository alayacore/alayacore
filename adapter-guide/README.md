# Adapter Guide

This document is a **dual-purpose reference**: it describes the frame protocol
used by `alayacore --rawio` for **human adapter developers**, and it is also
designed to be read by **AI agents** that need to understand the protocol
in order to generate or update adapter implementations.

The `wire-samples/` subdirectory contains one sample file per frame it
documents, each holding that frame as it appears on the wire. When updating this
guide, maintain the structured, unambiguous style so that both human and AI
readers can rely on it as the single source of truth.

## Wire Format

One frame per line:

```
[2-byte tag][value]\n
```

The tag is two ASCII letters. The value is a JSON object, except for the control
frames `UE` and `CE`, whose line is the tag alone. Nothing else follows the value
on the line, and there are no separator lines: every line is a frame.

There is no separator between the tag and the value: the value begins at byte 2.
`UX{"type":"text","text":"hi"}` is a frame; `UX {"type":"text","text":"hi"}` is a
malformed one, because the space is then the value's first character and a value
is a JSON object. Every frame written in this guide is byte-exact for that reason;
where a caption wants to say what a frame carries, it says so in words.

A frame is at most 64MB: the tag, the value and the terminator together
(`wire.MaxFrameSize`). Both ends enforce it — a writer refuses to produce a frame
over the bound, and a reader refuses to buffer one — so a peer cannot make the
other allocate without limit, and exceeding it is a protocol error rather than
something either end recovers from.

**A value is never more than one line.** A raw LF or CR inside a value would end
the frame early, so it is not allowed, and a writer that marshals JSON with any
standard library gets that for free (`\n` is escaped). Skip the library and the
reader reports the fragments as malformed rather than reading them as frames —
no line of a multi-line JSON object begins with two ASCII letters.

A *trailing* CR is accepted on input and never written: a writer on a platform
that translates line endings produces it. Reading it is safe, since a JSON object
ends with `}` and a line ending in CR therefore ended in CRLF.

Two consequences shape everything that follows.

**A malformed frame ends the stream.** The reader does not skip it and does not
resynchronise: a frame that is not a frame means the writer lost its place, and
guessing where it meant to be is how a client misreads everything after it. The
reader reports the line — a blank one, a tag that is not two letters, a value
that is not a JSON object — and the session stops. For the same reason a stream
that ends mid-frame is an error rather than a frame: a truncated message must not
be read as a complete one.

## Protocol Version

The first `SM` frame of a session is the version frame:

```
SM{"type":"version","data":{"message-version":27,"core-version":"<build-time version>"}}
```

`message-version` identifies the wire format described in this document — the
tags, the SM types, and the states those carry. It is the number to check before
parsing anything else, because a session speaking a different version may use tags
this document does not define, and an older client has no other way to learn that
a newer session is there.

`alayacore --version` prints the same number without starting a session — the
check for tooling that needs it before a frame exists.

It moves for additive changes too. A new tag, a new state, a new command: each is
something an adapter may start relying on, and the number is where it finds out
that it can.

`core-version` is the alayacore build, for reporting.

## Tags

Every frame's value is either a zero-length control payload (`UE`, `CE`) or a
JSON object. The two-character tag names the frame's **plane**, not the concrete
content kind — the kind travels inside the JSON as a content item's `"type"`.
The vocabulary is a 2x2 over {into the model (`U`), out of the model (`A`)} x
{content (`X`), function (`F`)}:

```
UX  ↔   content    User content: JSON content item {"type":"..."} (both directions)
AX  ←   content    Assistant content: JSON content item, authoritative (block frame: start, close, and the text when there are no deltas)
Ax  ←   content    Assistant content delta: JSON content item, fragment
AF  ←   function   Function/tool call (JSON: {"call-id":...,"name":...,"input":...})
Af  ←   function   Function/tool argument delta (JSON: {"call-id":...,"delta":...})
UF  ←   function   Function/tool result (JSON: {"call-id":...,"output":[...],"is-error":...})
Uf  ←   function   Function/tool result preview (ephemeral, display-only)
UE  →   control    User message end — flushes staged content as a single message
CI  →   command    Command input (JSON CmdMsg: {"command-id":...,"name":...,"args":...})
CE  →   control    Input end — no more prompts. Not a closed stream: commands may still follow
CO  ←   command    Command output (JSON CmdResultMsg: {"command-id":...,"result":...,"is-error":...})
SM  ←   system     System message (JSON: {"type":"...","data":{...}})
```

A content item is `{"type":...}` plus that kind's payload:

```
{"type":"text","text":"..."}                       {"type":"image","uri":"..."}
{"type":"reasoning","text":"..."}                  {"type":"audio","uri":"..."}
{"type":"video","uri":"...","fps":5,"res":1}       {"type":"document","uri":"..."}
```

The same shape is used at the top level and inside a tool result's `output`
array. A content item carries only its own kind's fields — `text` for text and
reasoning, `uri` for image/video/audio/document, `fps`/`res` for video — and a
field of another kind is refused as a malformed content frame, never quietly
dropped. `fps`/`res` are a video's own settings: they are fixed when the video
enters the conversation, so a later `:video-config-set` never rewrites it. A
video that gives either field keeps both as given (`fps` omitted = the provider
picks its default rate); only a video that gives neither takes the session
default pair. `fps` is a number, not only an integer: `0.5` is one frame every
two seconds.

Which kinds a plane admits is fixed by the protocol, not by the shape: `UX`
bodies and `UF.output` elements carry `text`/`image`/`video`/`audio`/`document`
(both go into the model), and `AX` bodies carry `text`/`reasoning`. A kind
outside its plane's set is malformed and the session rejects the frame — it has no
part type to hold one. An adapter should degrade instead: skip a kind it cannot
draw, or show a placeholder, so an unrecognized kind never breaks the stream.

`UF.output` carries what the model reads, not a value to match on: the text is
prose, an adapter renders it and never parses it, so the core can reword a
result without a protocol change. What that text looks like, and why it is not
frozen, is [vocabulary.md](../docs/vocabulary.md#a-stop-in-words).

**History id and time.** Output content and function frames carry the history id
as the JSON top-level `"id"`, and authoritative frames — every `AX`, `AF`, `UF`
and the `UX` echo — also carry `"time"` (RFC3339, the block's time: when the
session opened the block whose frame this is; for a `UF`, when the tool ended).
That includes the empty `AX` that opens a content block: a block's window is
built from it, so the time an adapter draws is the block's own time from the
start. Every block has its own time — a reasoning block, the text after it and
a tool call in one step carry their own times — and a block's opening and closing
frames carry the same value. Deltas (`Ax`, `Af`, `Uf`) carry `"id"` but not
`"time"`. Input frames carry neither — the session assigns the id and sets the
time on ingest. `"id"` is an ordinary JSON field, not a prefix: the value starts
with `{`.

## Tag Naming Convention

Each tag is two characters: **side** + **kind**.

| First letter | Side | Tags |
|---|---|---|
| `U` | into the model (user content + tool results) | UX, UF, Uf |
| `A` | out of the model (assistant content + tool calls) | AX, Ax, AF, Af |
| `C` | **C**ommand (control plane) | CI, CO, CE |
| `S` | **S**ystem | SM |

| Second letter | Kind | Tags |
|---|---|---|
| `X` | content (kind in the JSON `"type"`) | UX, AX, Ax |
| `F` | **F**unction/tool | AF, UF, Af, Uf |
| `E` | **E**nd (flush / input end) | UE, CE |
| `I` / `O` | command **I**nput / **O**utput | CI, CO |
| `M` | **M**essage | SM |

**Case convention:** Uppercase tags carry complete, authoritative content;
lowercase tags carry provisional content — the streaming deltas, and the `Uf`
preview snapshot, which is a snapshot rather than a continuation:
- `Ax` — assistant content delta (text or reasoning, per the item's `"type"`), appended to the window per chunk. A delta never opens a window: the block's empty `AX` start frame has already done that.
- `AX` — the block's authoritative frame. A text or reasoning block opens with an empty `AX` carrying its id, kind and block's time (the start frame — the content-plane counterpart of the `AF` start), and closes with one: empty when fragments carried the content (the terminator), the full text when none did (`--no-delta`, or replay, where it is the one `AX` of the block)
- `Af` — tool argument delta, a partial JSON chunk during streaming
- `Uf` — tool result preview snapshot (ephemeral, display-only; the
  authoritative result always arrives via `UF`, which overwrites it)
- `AF` — complete tool call (start + input frames)
- `UX` has no delta: user content never streams.

The side indicates **which side of the model** the content belongs to, not the
direction of the message. A tool result (`UF`) goes *into* the model but appears
on stdout; `UX` on stdout is the echo of user content sent back to the adapter.

**Control-plane exception:** The `C` (Command) tags are not conversation
content. `I`/`O` encode **direction**: `CI` is sent by the adapter on stdin,
`CO` by the session on stdout. They never appear on both sides.

**Important:** `UX` appears on **both** stdin and stdout:

| Direction | Meaning |
|-----------|---------|
| **stdin** (adapter → session) | New user content — the adapter sends a user message to the session |
| **stdout** (session → adapter) | User content echo — the session echoes the user's message back to the adapter for display, with a history id assigned |

The adapter must be prepared to **receive** `UX` on stdout in these scenarios:

1. **Prompt echo** — When the user sends a prompt (`UX` + `UE` on stdin), the session echoes each content item back on stdout with an assigned history id before sending them to the LLM.
2. **Session replay** — When a saved session file (key-value frontmatter + frame body, specified via `--session`) is loaded, all historical content (including user messages) is replayed to the adapter on stdout with their original history ids. A file's body is conversation content only: `UE` and `CE` delimit messages on a stream, and a file has no message boundaries to mark — its messages are grouped by role — so a control frame in one is refused rather than ignored. A file's frames may also carry a `state` field, which the session replays to a provider and never to an adapter: it is the protocol's own (a signature, an encrypted reasoning item), a frame on the wire never carries it, and a reader of a file can ignore it.
3. **The session's own user tasks** — Not every `UX` frame is something the user typed: the `Continue` that resumes a canceled task (`:continue`) and the one a mid-task compaction appends are written by the session. They are parts of the conversation like any other, so they are echoed like any other.
4. **Steering** — A prompt sent while a task is running is spliced into that task at its next step boundary (or becomes the next prompt if the task ends first), so its echo (with its history id) arrives when the model receives it — one step later, not immediately. The session reports this lifecycle as an SM `steering` message carrying a `phase` of `queued`, `delivered`, `dropped`, or `refused`. The echo is the authoritative record — the words enter `Contents` only at delivery.

> **For adapter implementors:** You cannot assume user content only appears on stdin.
> The terminal adapter (`internal/adapters/terminal/output.go`), the plainio
> adapter (`internal/adapters/plainio/output.go`), and the terseio adapter
> (`internal/adapters/terseio/output.go`, which suppresses them — its stdout
> carries only the final answer) all receive user content from stdout.

## Delta Messages (Ax, Af)

Streaming content uses **lowercase** tags (`Ax`, `Af`). Each delta body carries
the history id and the fragment:

```
Ax ← stdout   {"id":"4","type":"text","text":"Here's what "}
Af ← stdout   {"id":"2","call-id":"t1","delta":"{\"path\":"}
```

The same history id can appear multiple times — each subsequent frame is a
continuation (delta) of that content block. The adapter concatenates them.

> **Uf is lowercase but not a continuation:** the tool result preview
> (`Uf`) is a **snapshot**, not a delta — each frame replaces the previous
> preview and frames are never concatenated. See [Function Lifecycle](#function-lifecycle-af-uf).

**Authoritative frames** use **uppercase** tags (`AX`). A content block is
opened by an empty `AX` — its start frame, carrying the history id, the item's
`"type"` and the block's time — and closed by another `AX`: empty in delta mode
(the fragments already carried the content), or carrying the full text when
there were none (`--no-delta`). So an empty `AX` is a marker (the start, or the
terminator) and a non-empty `AX` is the block's content.

How an adapter draws a block:

- **An `AX` opens the window.** Create it from the frame — the history id is its
  key, the `"type"` picks text or reasoning — and take the row's timestamp from
  the frame's `"time"`. Never read a clock of your own: the frame that opens the
  window is the one carrying the block's time, in every mode. The row's
  timestamp is set once, by the frame that opened the window: a later frame of
  the same window never moves it (a tool result's `UF` carries its own, later
  time, which belongs to the result part in the record, not to the call's row).
- **An empty `AX` draws nothing.** It is the block's start (which opened the
  window above) or its terminator.
- **A non-empty `AX` carries the block's content.** Write it into the window the
  start frame opened (`--no-delta`), or open the window with it (replay, where a
  file has one `AX` per block and no start frame).
- **An `Ax` fragment appends to the window its id names.** A fragment whose
  window does not exist (a malformed stream) is dropped: the `AX` frames are
  what create windows.

During replay (session load) only the content-bearing `AX` frames are sent; no
deltas and no start frame precede them — the adapter displays the frame's own
content.

**`--no-delta` mode:** When the `--no-delta` flag is set, no lowercase delta
frames (`Ax`, `Af`, `Uf`) are sent. An `AX` block still arrives as two frames —
the empty start, then the completion carrying the full text — and a tool call's
`AF` frames are sent as always (start and input). This mode is useful for
adapters that prefer batch delivery over streaming, or for environments where
the overhead of many small frames is undesirable.

| Mode | Ax | Af | Uf | AX content | AF content |
|------|-------|----|----|---------------|------------|
| Default (deltas on) | Sent | Sent | Sent (ephemeral preview) | Empty (start, then terminator) | Repaired JSON (always complete) |
| `--no-delta` | Not sent | Not sent | Not sent | Empty start, then full text | Repaired JSON (always complete) |

**History id format:** a flat monotonic counter, rendered as a JSON string (e.g.
`"1"`, `"2"`, `"3"`). Each content block (text, reasoning, tool call, user
content item) receives a unique id from this counter, and it is present on every
output content/function frame.

## User Echo on stdout (UX)

User echoes are **not** delta — each frame contains **complete content** (the full
text string, the full data URI or URL). There is no streaming/continuation for
user echo frames; each frame is a standalone content item.

When a user sends multiple items in one prompt (e.g. image + text), the session
echoes them as consecutive `UX` frames on stdout. The adapter groups them into a
single user message. Other tag types use different grouping mechanisms:

| Tags | Grouping mechanism |
|------|-------------------|
| UX (stdout) | **Position** — consecutive frames belong to one message; a non-`UX` tag starts the next |
| AX | **History id** — one block's frames (start, close, and the text when there are no fragments) share one id |
| Ax | **History id** — same id = same stream (delta concatenation) |
| Af | **JSON `"call-id"`** — partial JSON chunk for the named tool call |
| AF | **History id** (start+input share the same id) + **JSON `"call-id"`** — start announces name, input carries arguments |
| UF | **JSON `"call-id"`** — matches the corresponding AF |
| Uf | **JSON `"call-id"`** — snapshot preview for the named tool call (not concatenated; UF overwrites) |
| SM | **None** — each frame is standalone |

Each user content item gets its own **unique** history id (monotonic counter).

```
Adapter writes → stdin:       UX{"type":"image","uri":"data:image/jpeg;base64,..."}
                               UX{"type":"image","uri":"data:image/png;base64,..."}
                               UX{"type":"text","text":"What's in these images?"}
                               UE
Session writes → stdout:      UX{"id":"1","time":"...","type":"image","uri":"data:image/jpeg;base64,..."}
                               UX{"id":"2","time":"...","type":"image","uri":"data:image/png;base64,..."}  ← different id
                               UX{"id":"3","time":"...","type":"text","text":"What's in these images?"}    ← different id
                               AX{"id":"4","time":"...","type":"text","text":"These images show..."}       ← starts assistant message
```

## Function Lifecycle (AF, UF)

A tool call and its result are a **pair**, correlated by `call-id` — not by the
history id, which is present only to place the frame in the transcript. They can
run in parallel, interleave, stream half-way, and be reordered by id.

**AF** — function lifecycle (two or three frames live, one frame on replay):
- `{"id":"2","time":"...","call-id":"t1","name":"read"}` — tool name announced (start frame, no input yet)
- `{"id":"2","call-id":"t1","delta":"{\"path\":"}` — partial JSON argument (an `Af` frame, zero or more during streaming)
- `{"id":"2","time":"...","call-id":"t1","input":{...}}` — full tool arguments (input frame, name already known, same history id as start)

During live streaming `BlockOpen` → `AF` start, `BlockDelta` → `Af` (zero or more),
and `BlockClose` → `AF` input share the same history id (they belong to the same tool call).
During session replay the tool call is a single AF frame with both `name` and `input`.

**UF** — function result:
- `{"id":"3","time":"...","call-id":"t1","output":[...]}` — succeeded (`is-error` omitted when `false`)
- `{"id":"3","time":"...","call-id":"t1","output":[...],"is-error":true}` — failed

**Uf** — ephemeral result preview (display only, optional):
- `{"id":"2","call-id":"t1","text":" 42%"}` — live snapshot of the tool result while it runs
- `text` is a single line: the current line of the most recently written
  stream (stdout or stderr), with the other stream as fallback
- Sent only when the tool supports streaming (e.g. `shell`);
  zero or more frames, coalesced at ~100ms. **Never
  authoritative**: adapters may drop or ignore it, and the final `UF` frame
  always overwrites any preview content.

A tool call (AF) without a matching UF is still in progress — while the step that
announced it runs. A step that ends without a result for a call it opened sends
that call's `UF` itself, with `is-error:true` and one short line of explanation
naming the cause: the arguments were cut off mid-stream, the call never answered
its confirmation prompt, its tool panicked, or a person stopped the task. Which
sentence, and which layer may write it, is in `docs/tool-execution.md`
§ "Results, Side by Side". So an adapter never has to age a pending call
out on its own, and the only AF that stays unanswered is one whose session ended
first — the settlement belongs to the step, not to the frame that happened to be
missing. Each `.txt` sample below shows one frame in this lifecycle.

## Example: Text Prompt Flow (with streaming deltas)

```
Adapter writes → stdin:       UX{"type":"text","text":"Read the file main.go"}
                               UE
Session writes → stdout:      UX{"id":"1","time":"...","type":"text","text":"Read the file main.go"}  ← echo
                               AF{"id":"2","time":"...","call-id":"t1","name":"read"}                 ← non-UX tag flushes user msg
                               Af{"id":"2","call-id":"t1","delta":"{\"path\":"}                       ← partial arg delta
                               Af{"id":"2","call-id":"t1","delta":"\"main.go\"}"}                     ← more args
                               AF{"id":"2","time":"...","call-id":"t1","input":{"path":"main.go"}}    ← complete args
                               Uf{"id":"2","call-id":"t1","text":"reading main.go..."}                ← ephemeral result preview (optional)
                               UF{"id":"3","time":"...","call-id":"t1","output":[{"type":"text","text":"package main..."}]}
                               AX{"id":"4","time":"...","type":"text"}                                ← block opens (start frame: empty, carries the block's time)
                               Ax{"id":"4","type":"text","text":"Here's what main.go does..."}        ← streaming text delta
                               AX{"id":"4","time":"...","type":"text"}                                ← block closes (terminator: empty)
                               SM{"type":"task","data":{"in-progress":false,"context-tokens":1500}}
```

## Example: Text Prompt Flow (replay, no deltas)

```
Session writes → stdout:      UX{"id":"1","time":"...","type":"text","text":"Read the file main.go"}
                               AF{"id":"2","time":"...","call-id":"t1","name":"read","input":{"path":"main.go"}}
                               UF{"id":"3","time":"...","call-id":"t1","output":[{"type":"text","text":"package main..."}]}
                               AX{"id":"4","time":"...","type":"text","text":"Here's what main.go does..."}
                               SM{"type":"task","data":{"in-progress":false,"context-tokens":1500}}
```

## Example: Image Prompt Flow

```
Adapter writes → stdin:       UX{"type":"image","uri":"data:image/jpeg;base64,..."}
                               UX{"type":"image","uri":"data:image/png;base64,..."}
                               UX{"type":"text","text":"What's in these images?"}
                               UE
Session writes → stdout:      UX{"id":"1","time":"...","type":"image","uri":"data:image/jpeg;base64,..."}
                               UX{"id":"2","time":"...","type":"image","uri":"data:image/png;base64,..."}
                               UX{"id":"3","time":"...","type":"text","text":"What's in these images?"}
                               AX{"id":"4","time":"...","type":"text","text":"These images contain..."}
```

The three user frames (ids 1, 2, 3) are accumulated into one user message.
The `AX` frame triggers the flush and begins the assistant response.

## Example: Media Prompt Flow

```
Adapter writes → stdin:       UX{"type":"image","uri":"data:image/jpeg;base64,..."}   (or URL)
                               UX{"type":"audio","uri":"data:audio/mpeg;base64,..."}   (or URL)
                               UX{"type":"video","uri":"data:video/mp4;base64,...","fps":5,"res":1}  (or URL)
                               UX{"type":"document","uri":"data:application/pdf;base64,..."}  (or URL)
                               UX{"type":"text","text":"Analyze these files"}          (optional — media-only is valid)
                               UE
Session writes → stdout:      UX{"id":"1","time":"...","type":"image","uri":"..."}
                               UX{"id":"2","time":"...","type":"audio","uri":"..."}
                               UX{"id":"3","time":"...","type":"video","uri":"...","fps":5,"res":1}
                               UX{"id":"4","time":"...","type":"document","uri":"..."}
                               UX{"id":"5","time":"...","type":"text","text":"Analyze these files"}  (absent for media-only)
                               AX{"id":"6","time":"...","type":"text","text":"Here's my analysis..."}
```

All media types accept either `data:` URIs or plain URLs. Media frames and text
can be combined in any order. The adapter accumulates them all until the first
non-`UX` tag. A video's `fps`/`res` are its own settings when it gives either
one — both are kept exactly as given, and an omitted `fps` leaves the rate to
the provider. Only a video that gives neither takes the session default pair,
set by the session (from `:video-config-set`) when the video is ingested. `res`
is 0 (default) or 1 (max), and `fps` must not be negative; any other value is
refused as a malformed content frame. `fps`/`res` belong to the video alone — a
content item of any other kind that carries one is refused the same way. A value
the provider refuses (each provider has its own limits) comes back as the
provider's error: the session passes the settings through as given and does not
clamp them.

## Example: Session Replay Flow

When a saved session is loaded, all previous content is replayed on stdout.
Each content part gets a sequential history id (rebuilt from `seqID++`).
Startup system-info frames (version, task, model, theme, reasoning) are
broadcast first, then the replayed content, and finally —
once initialization completes — the session-ready frame:

```
Session writes → stdout:      SM{"type":"task","data":{"in-progress":false,"context-tokens":1500}}   ← startup broadcast (before replay)
                               UX{"id":"1","time":"...","type":"text","text":"Hello"}                ← user
                               AX{"id":"2","time":"...","type":"text","text":"Hi! How can I help?"}  ← assistant
                               UX{"id":"3","time":"...","type":"text","text":"Read main.go"}         ← user
                               AF{"id":"4","time":"...","call-id":"t1","name":"read","input":{"path":"main.go"}}
                               UF{"id":"5","time":"...","call-id":"t1","output":[...]}
```

Note: During replay, a tool call is a single AF frame with both `name` and
`input` together (one `ToolInputPart`). The two-frame split (start then input)
only happens during live streaming. User and assistant frames are interleaved
as they were in the original conversation.

### Session lifecycle signal

The session reports its lifecycle in `session` system messages — exactly one
per transition, so a client that waits for a frame is never left guessing:

```
SM{"type":"session","data":{"state":"ready"}}   ← ready to accept prompts
SM{"type":"session","data":{"state":"closed"}}  ← the session is over
```

**`ready`** — sent **once per session**, when the session becomes ready to
accept prompts — i.e. after session load + replay (always synchronous, before
startup) and after MCP init has settled (done / canceled / aborted, or never
configured).

- Ordering: with MCP configured it arrives after the final `mcp` frame
  (`done` or `canceled`); without MCP it arrives immediately after the
  replayed content / startup broadcast.
- This is the **authoritative** readiness signal. Clients that wait for
  initialization (spinner, blocked input box, "waiting for MCP" states)
  should wait for this frame instead of inferring readiness from `mcp`
  frames or the startup `task` frame.
- A prompt that arrives **before** this frame is accepted and held: the session
  runs it the moment it becomes ready. A client does not have to wait for the
  frame before prompting — which matters for one that has already reached the
  end of its input, because it has no way to send the prompt again.

**`closed`** — sent **once**, as the session's last act: after every other
frame, including the output of the last task. It is the terminal frame, and
nothing follows it on stdout. A client that needs to know the session has
ended — rather than inferring it from EOF on stdout — waits for this frame;
see [Delivery guarantee](#delivery-guarantee) for how it relates to `ready`.

Adapters that don't recognize the `session` type ignore it (unknown SM types
are skipped), so older adapters are unaffected.

#### Delivery guarantee

`ready` and `closed` are both **always** delivered exactly once each, and a
session that ends before it was ever ready still sends `closed`:

| MCP outcome | Path to the ready frame |
|-------------|------------------------|
| Not configured | Broadcast at the start of the session loop |
| Initialized (`done`) | After the final `mcp` `done` frame |
| User canceled (`:mcp-skip`) | After the `mcp` `done` frame that follows cancellation |
| Server failure (`failed`) | After the final `mcp` `done` frame — init always ends with a `done` event, even when some or all servers failed |
| Event stream closed abnormally | After the "MCP initialization aborted unexpectedly" error frame |

This is guaranteed by three layers:

1. The MCP initializer **always closes** its event stream on exit (success,
   failure, cancellation, or context cancellation — via `defer`).
2. A closed stream still delivers already-queued events (buffered channel
   semantics), so a final `done`/`canceled` event is never lost.
3. If the stream closes without a clean event, the session falls back to
   `aborted` — which still transitions to `ready`, so the adapter is never
   left waiting.

The ready frame is not sent when the session itself terminates (input stream
closed or session canceled) **before** MCP init settles — but that case gets
the `closed` frame instead, so a client waiting for either signal still hears
back. A client that only knows about `ready` should treat `closed` (or EOF)
as the end of the protocol; the session is gone either way, and no prompt it
sent can be answered.

## Adapter Implementation Notes

### Handling user tags on stdout

1. **Parse the history id** from the JSON top-level `"id"` field of a content or
   function frame. It is inside the value, so parsing the value is all there is.

2. **Group by position:** consecutive `UX` frames belong to one user message.
   When a non-`UX` tag arrives (AX, Ax, AF, Af, UF, Uf, SM), it starts the next
   message. There is no `UE` on stdout.

3. **Display:** Since there is no UE on stdout, the adapter cannot know if
   more user frames are coming until a non-user tag arrives. Render each
   frame incrementally as it arrives (e.g. the TUI adapter calls
   `SetWindowVisible` + `dirty.Store(true)` on every frame, then finalizes
   the window metadata when a non-user tag arrives).

### Handling history IDs

All stdout content and function frames (AX, Ax, AF, Af, UF, Uf, and `UX` echoes)
carry the history id as the JSON top-level `"id"`. It is a flat monotonic
counter that increases over the session lifetime. System messages (SM),
command frames (CI/CO), and stdin frames never carry it.

The **semantics** of the history ID differ by tag type:

| Tag | Same history id means | Grouping / matching |
|-----|-----------------------|---------------------|
| AX | **Same block** — the empty start frame that opens the window, the empty terminator, and (when there are no fragments) the text share one id | History id |
| Ax | **Content continuation** (delta) — concatenate frames with the same id into one block | History id |
| AF (start + input) | **Same tool call** — start frame announces the name, input frame carries arguments (not concatenated) | JSON `"call-id"` + history id |
| UF | **Same tool result** (matched to AF by `call-id`, not by history id) | JSON `"call-id"` |
| Uf | **Same tool result preview** (matched to AF by `call-id`; snapshot, not concatenated) | JSON `"call-id"` |
| UX (stdout) | **N/A** — each echo has a unique history id | **Position** (consecutive `UX` frames → one message) |

**Key rules:**
- Different history id → different content block (all tags)
- No `"id"` field → the frame carries no history id (SM, CI/CO, and all stdin frames)
- History ids are ephemeral: rebuilt from `seqID++` on session load, not persisted
- On session replay, every content and function frame (AX, AF, UF, and `UX` echoes)
  carries a history id, matching the format it had during live streaming

### Summarize (`--auto-summarize` and `:summarize`)

Compaction replaces the conversation, and no frame announces the replacement, so
after one the transcript an adapter has accumulated is not the session's
`Contents`. Three things to know:

- **The summary arrives as ordinary assistant text** (an empty AX start, Ax deltas, an empty AX terminator), like
  any other model output — it is produced by an ordinary request.
- **Its frame's history ID is not the stored part's ID.** The ID is assigned
  while streaming, and the compacted history then carries the summary as a fresh
  part with a fresh ID. A window keyed by the frame's ID names a part no
  `Contents` holds, and `:fork` on it answers `request-not-found`.
- **The user message that opens the compacted history is not sent as a frame.** The
  history opens on a user message (the summary request); it is never echoed, so live
  the summary appears with no user message in front of it, and a reload shows it.

### Error handling

1. **Unusable session file**: a file named by `--session` that cannot be loaded
   never becomes a session, and it produces **no frames**: the failure is the
   return value of the startup call, not an SM. What the adapter sees is a start
   that failed — the TUI shows the error and exits, the line modes print it on
   stderr and exit non-zero — and the file itself is left untouched for the user
   to fix:
   ```
   Error: failed to load session: could not load session file "s.alaya": session file missing frontmatter
   ```
   "Cannot be loaded" is any of: unreadable; empty (a file with no frontmatter is
   not a session); a body that is not frames; a tool call with no result or a
   result with no call; or another `message-version`. Starting without
   `--session` is the way forward when there is nothing to recover.

2. **Model config errors**: At startup, model configuration errors (invalid
   fields, duplicate names, etc.) are sent to the adapter as system error
   messages:
   ```
   SM{"type":"error","data":{"text":"model \"Bad Model\": unknown protocol-type \"foobar\" — skipped"}}
   SM{"type":"error","data":{"text":"model.conf block 3: duplicate name \"Model A\" — skipped"}}
   ```
   These are informational — the session continues with whatever valid models
   are available. The adapter should display them so the user can fix their
   `model.conf`. After `:model-load`, the same validation
   errors arrive differently: the command **fails** with a CO frame
   (`code:"config-model-invalid"`, errors joined in `text`) — the user must
   see them to fix the config.

3. **MCP config errors**: At startup, MCP configuration errors (empty server
   name, duplicate server names, etc.) are sent to the adapter as system error
   messages:
   ```
   SM{"type":"error","data":{"text":"mcp.conf block 1: skipping block with empty server name"}}
   SM{"type":"error","data":{"text":"mcp.conf block 2: duplicate server name \"my-db\" — skipped"}}
   ```
   These are informational — the session continues with whatever valid MCP
   servers are available. The adapter should display them so the user can fix
   their `mcp.conf`.

4. **Session-level errors (persistence, summarization)**: Failures that put
   the conversation at risk are sent as system error messages during or
   after task execution:
   ```
   SM{"type":"error","data":{"text":"Auto-save failed: <error>"}}
   SM{"type":"error","data":{"text":"Failed to create pre-summarize backup: <error>"}}
   SM{"type":"error","data":{"text":"Auto-summarization failed: <error>"}}
   ```
   - **Auto-save** arrives after the task completes (before the final `task`
     message with `in-progress:false`) — the conversation is unaffected, but
     the session file is stale and may be lost.
   - **Pre-summarize backup / auto-summarization** arrive during the task. A
     failed auto-summarization ends the task rather than sending the oversized
     request that would follow, and the task's completion arrives behind it. A
     failed backup does not stop the summarize. Display both: the first says
     why the task stopped, the second that a summarize which proceeds without
     a backup leaves the original conversation unrecoverable.

5. **Output stream broken**: On the first write error to stdout, the session
   cancels the session context and stops processing. No further frames are
   sent — not even the terminal `closed` frame, since writing it is what failed
   — so in this one case the adapter must read the end of stdout as the end of
   the session instead of waiting for that frame. Handle it gracefully (e.g.
   close the connection, show a notification).

6. **Missing UF**: A tool call (AF) without a matching UF is still in progress.
   A step that ends without a result settles its own calls with an error `UF`
   (see [Function Lifecycle](#function-lifecycle-af-uf)), so the case left over
   is the session ending first: if stdout ends before a step can settle what it
   opened, those calls are abandoned — no UF will arrive for them.

7. **History ID collision**: History IDs are assigned monotonically. During
   live streaming they come from a single counter; during replay they are
   rebuilt from `seqID++`. Collisions cannot occur under normal operation.
   If a corrupt session causes duplicate IDs, the adapter should treat each
   frame as an independent content block (Ax deltas on the same ID still
   concatenate).

## Samples by Tool

Each tool's samples list the stdin frames (adapter → session) followed by
the stdout frames (session → adapter). The first stdout frame carries the
user's prompt echo with its assigned history id. A sample's filename names the
tag it carries and the frame is the JSON body in the file.

### read

```
stdin:  UX-read.txt            UX{"type":"text","text":"Read the file main.go"}
                               UE
stdout: UX-echo-read.txt       UX{"id":"5","time":"...","type":"text","text":"Read the file main.go"}
        AF-read-start.txt      AF{"id":"6","time":"...","call-id":"t1","name":"read"}
        AF-read-input.txt      AF{"id":"6","time":"...","call-id":"t1","input":{"path":"main.go"}}   ← or AF-read-input-range.txt
        UF-read-success.txt    UF{"id":"7","time":"...","call-id":"t1","output":[{"type":"text","text":"package main..."}]}
        UF-read-failed.txt     UF{"id":"7","time":"...","call-id":"t1","output":[{"type":"text","text":"file not found"}],"is-error":true}
```

The `AF-read-input-range.txt` sample is an **alternative** to `AF-read-input.txt` — it demonstrates the `start` and `count` optional parameters. Only one input frame is sent per tool invocation.

### write

```
stdin:  UX-write.txt           UX{"type":"text","text":"Write a hello world Go program to hello.go"}
                               UE
stdout: (echo)                 UX{"id":"9","time":"...","type":"text","text":"Write a hello world Go program to hello.go"}
        AF-write-start.txt     AF{"id":"10","time":"...","call-id":"t3","name":"write"}
        AF-write-input.txt     AF{"id":"10","time":"...","call-id":"t3","input":{"content":"package main","path":"main.go"}}
        UF-write-success.txt   UF{"id":"11","time":"...","call-id":"t3","output":[{"type":"text","text":"File written successfully"}]}
        UF-write-failed.txt    UF{"id":"11","time":"...","call-id":"t3","output":[{"type":"text","text":"permission denied"}],"is-error":true}
```

### edit

```
stdin:  UX-edit.txt            UX{"type":"text","text":"Edit main.go to fix the greeting"}
                               UE
stdout: (echo)                 UX{"id":"7","time":"...","type":"text","text":"Edit main.go to fix the greeting"}
        AF-edit-start.txt      AF{"id":"8","time":"...","call-id":"t2","name":"edit"}
        AF-edit-input.txt      AF{"id":"8","time":"...","call-id":"t2","input":{"new":"fmt.Printf","old":"fmt.Println","path":"main.go"}}
        UF-edit-success.txt    UF{"id":"9","time":"...","call-id":"t2","output":[{"type":"text","text":"File edited successfully"}]}
        UF-edit-failed.txt     UF{"id":"9","time":"...","call-id":"t2","output":[{"type":"text","text":"old not found"}],"is-error":true}
```

### shell

```
stdin:  UX-shell.txt           UX{"type":"text","text":"Run: ls -la"}
                               UE
stdout: (echo)                 UX{"id":"13","time":"...","type":"text","text":"Run: ls -la"}
        AF-shell-start.txt     AF{"id":"14","time":"...","call-id":"t5","name":"shell"}
        AF-shell-input.txt     AF{"id":"14","time":"...","call-id":"t5","input":{"command":"ls -la"}}
        Uf-shell-preview.txt   Uf{"id":"14","call-id":"t5","text":"total 42..."}   ← ephemeral preview (optional)
        UF-shell-success.txt   UF{"id":"15","time":"...","call-id":"t5","output":[{"type":"text","text":"total 42..."}]}
        UF-shell-failed.txt    UF{"id":"15","time":"...","call-id":"t5","output":[{"type":"text","text":"command not found"}],"is-error":true}
```

### Text / Reasoning / System / Tool samples

Samples are grouped by direction below.

**stdin (adapter → session, no history id, no time):**

```
UX-hello.txt                   UX{"type":"text","text":"hello"}
UX-empty.txt                   UX{"type":"text"}   (no text — an empty prompt)
UX-image.txt                   UX{"type":"image","uri":"data:image/jpeg;base64,..."}
UX-image-url.txt               UX{"type":"image","uri":"https://..."}
UX-audio.txt                   UX{"type":"audio","uri":"data:audio/mpeg;base64,..."}
UX-audio-url.txt               UX{"type":"audio","uri":"https://..."}
UX-video.txt                   UX{"type":"video","uri":"data:video/mp4;base64,...","fps":5,"res":1}
UX-video-url.txt               UX{"type":"video","uri":"https://...","fps":5,"res":1}
UX-video-res-only.txt          UX{"type":"video","uri":"data:video/mp4;base64,...","res":1}   (res alone — its own settings, fps left to the provider)
UX-document.txt                UX{"type":"document","uri":"data:application/pdf;base64,..."}
UE.txt                         UE                  (the tag alone — a control frame carries no value)
CE.txt                         CE                  (the tag alone) — input end: no more prompts, commands may still follow
CI-cancel.txt                  CI{"command-id":"1","name":"cancel"}
CI-cancel-keep-steering.txt    CI{"command-id":"4","name":"cancel","args":"keep-steering"}
CI-save.txt                    CI{"command-id":"2","name":"save","args":"/tmp/x.alaya"}
```

**stdout — content (history id in `"id"`, time on authoritative frames):**

```
UX-echo-hello.txt              UX{"id":"1","time":"...","type":"text","text":"Hello"}
UX-echo-read.txt               UX{"id":"5","time":"...","type":"text","text":"Read the file main.go"}
UX-echo-image.txt              UX{"id":"2","time":"...","type":"image","uri":"data:image/jpeg;..."}
UX-echo-audio-url.txt          UX{"id":"3","time":"...","type":"audio","uri":"https://..."}
UX-echo-video-url.txt          UX{"id":"4","time":"...","type":"video","uri":"https://..."}
AX-start.txt                   AX{"id":"4","time":"...","type":"text"}   (the start frame: empty, opens the block's window)
Ax-hello.txt                   Ax{"id":"1","type":"text","text":"Hello"}
Ax-world.txt                   Ax{"id":"1","type":"text","text":" world"} (same stream)
Ax-new-step.txt                Ax{"id":"2","type":"text","text":"Next step"} (new stream)
Ax-thinking.txt                Ax{"id":"3","type":"reasoning","text":"thinking..."}
AX-complete.txt                AX{"id":"4","time":"...","type":"text","text":"Here's what main.go does..."}   (content varies by mode)
AX-reasoning.txt               AX{"id":"3","time":"...","type":"reasoning","text":"I need to read the file first..."} (content varies by mode)
```

**stdout — tool frames (history id in `"id"`; matching by `"call-id"`):**

```
AF-read-start.txt              AF{"id":"6","time":"...","call-id":"t1","name":"read"}
AF-read-input.txt              AF{"id":"6","time":"...","call-id":"t1","input":{"path":"main.go"}}
AF-read-input-range.txt        AF{"id":"6","time":"...","call-id":"t1","input":{"path":"main.go","start":10,"count":20}}
UF-read-success.txt            UF{"id":"7","time":"...","call-id":"t1","output":[{"type":"text","text":"package main..."}]}
UF-read-failed.txt             UF{"id":"7","time":"...","call-id":"t1","output":[{"type":"text","text":"file not found"}],"is-error":true}
AF-edit-start.txt              AF{"id":"8","time":"...","call-id":"t2","name":"edit"}
AF-edit-input.txt              AF{"id":"8","time":"...","call-id":"t2","input":{"new":"fmt.Printf","old":"fmt.Println","path":"main.go"}}
UF-edit-success.txt            UF{"id":"9","time":"...","call-id":"t2","output":[{"type":"text","text":"File edited successfully"}]}
UF-edit-failed.txt             UF{"id":"9","time":"...","call-id":"t2","output":[{"type":"text","text":"old not found"}],"is-error":true}
AF-write-start.txt             AF{"id":"10","time":"...","call-id":"t3","name":"write"}
AF-write-input.txt             AF{"id":"10","time":"...","call-id":"t3","input":{"content":"package main","path":"main.go"}}
UF-write-success.txt           UF{"id":"11","time":"...","call-id":"t3","output":[{"type":"text","text":"File written successfully"}]}
UF-write-failed.txt            UF{"id":"11","time":"...","call-id":"t3","output":[{"type":"text","text":"permission denied"}],"is-error":true}
Af-tool-delta.txt              Af{"id":"6","call-id":"t1","delta":"{\"path\":\""}
Uf-shell-preview.txt           Uf{"id":"14","call-id":"t5","text":"total 42..."}
```

**stdout — commands and system messages (no history id):**

```
CO-save-success.txt            CO{"command-id":"2","result":{"path":"/tmp/x.alaya"}}
CO-command-error.txt           CO{"command-id":"2","is-error":true,"result":{"code":"request-model-unknown","text":"model-set: model not found: 99"}}
CO-task-started.txt            CO{"command-id":"9","result":{"status":"started"}}
```

The system-message samples follow with their schema.

**stdout — system messages (no history ID, JSON `{"type":"...","data":{...}}`):**

| Type | JSON Schema (data fields) | Example `.txt` |
|------|--------------------------|----------------|
| `version` | `message-version` (int), `core-version` (string) | `SM-message-version.txt` |
| `model` | `active-id` (int), `active-name` (string), `context-limit` (int) | `SM-model.txt` |
| `model-list` | `models` (array of `{id:int, name:string, protocol-type:string, base-url:string, api-key:string, model-id:string, context-limit:int, max-tokens:int, input-modalities:array of strings or null, reasoning-0/1/2:raw JSON (optional), reasoning-field:string (optional)`) | `SM-model-list.txt` |
| `theme` | TUI only (not sent in NoTheme modes: plainio/terseio/rawio). `name` (string) — the palette travels in `theme-list`, which an adapter caches, so this frame only says which entry is active | `SM-theme.txt` |
| `theme-list` | TUI only (not sent in NoTheme modes: plainio/terseio/rawio). `themes` (array of `{name:string, theme:{primary, dim, muted, warning, error, added, removed: string}}`) | `SM-theme-list.txt` |
| `reasoning-level` | `level` (int: 0=off, 1=normal, 2=max) | `SM-reasoning-level.txt` |
| `task` | `in-progress` (bool), `current-step` (int, opt), `max-steps` (int, opt), `context-tokens` (int), `command-id` (string, opt — set when the task was started by `continue`/`summarize`), `step-tps` (float, opt — latest step's end-to-end throughput in tokens/sec: output tokens ÷ round-trip duration, latency included; absent until a step with output tokens completes; 0 for a step with no output tokens), `ttft-ms` (int, opt — latest step's time-to-first-token in ms) | `SM-task-start.txt`, `SM-task-step.txt`, `SM-task-end.txt` |
| `error` | `text` (string) | `SM-error.txt` |
| `notice` | `text` (string) | `SM-notice.txt` |
| `tool-confirm-request` | `call-id` (string) — a one-way request; the user's decision is returned via the `tool-confirm` / `tool-decline` commands (CI frames), not via an SM response | `SM-tool-confirm-request.txt` |
| `mcp` | `status` (string: one of `connecting`, `auth-required`, `auth-running`, `connected`, `failed`, `done`), `server` (string, opt), `url` (string, opt — set for `auth-required`; may contain `{{redirect_uri}}` and `{{state}}` placeholders), `text` (string, opt — the failure line, set for `failed`) | `SM-mcp-connecting.txt`, `SM-mcp-auth-required.txt`, `SM-mcp-auth-running.txt`, `SM-mcp-connected.txt`, `SM-mcp-failed.txt`, `SM-mcp-done.txt` |
| `session` | `state` (string: `ready` — sent **exactly once**, when initialization completes; `closed` — sent **exactly once**, as the last frame before the session exits) | `SM-session-ready.txt`, `SM-session-closed.txt` |
| `steering` | `phase` (string: one of `queued`, `delivered`, `dropped`, `refused`), `reason` (string, opt — `canceled`, `failed` or `quit`; set only for `dropped`), `text` (string, opt — a human-readable line; `delivered` carries none) | `SM-steering-queued.txt`, `SM-steering-delivered.txt`, `SM-steering-dropped.txt`, `SM-steering-refused.txt` |

Complete wire values:

```
SM-message-version.txt         {"type":"version","data":{"message-version":27,"core-version":"(set at build time)"}}
SM-model.txt                   {"type":"model","data":{"active-id":4,"active-name":"DeepSeek / DeepSeek-V4 Flash","context-limit":1000000}}
SM-model-list.txt              {"type":"model-list","data":{"models":[{"id":0,"name":"Anthropic / Claude Haiku 4","protocol-type":"anthropic-messages","base-url":"https://api.anthropic.com","api-key":"sk-ant-...","model-id":"claude-haiku-4-20260515","context-limit":200000,"max-tokens":0,"input-modalities":null},{"id":4,"name":"DeepSeek / DeepSeek-V4 Flash","protocol-type":"openai-chat-completions","base-url":"https://api.deepseek.com/v1","api-key":"sk-ds-...","model-id":"deepseek-v4-flash","context-limit":1000000,"max-tokens":0,"input-modalities":null}]}}
SM-theme.txt                   {"type":"theme","data":{"name":"theme-dark"}}
SM-theme-list.txt              {"type":"theme-list","data":{"themes":[{"name":"theme-dark","theme":{"primary":"#89d4fa","dim":"#313244","muted":"#6c7086","warning":"#f77923","error":"#f38ba8","added":"#a6e3a1","removed":"#f38ba8"}},{"name":"theme-light","theme":{"primary":"#1e66f5","dim":"#ccd0da","muted":"#9ca0b0","warning":"#df8e1d","error":"#d20f39","added":"#40a02b","removed":"#d20f39"}}]}}
SM-reasoning-level.txt         {"type":"reasoning-level","data":{"level":2}}
SM-task-start.txt              {"type":"task","data":{"in-progress":true,"current-step":1,"max-steps":10,"context-tokens":0}}
SM-task-step.txt               {"type":"task","data":{"in-progress":true,"current-step":2,"max-steps":10,"context-tokens":8600,"step-tps":12.5,"ttft-ms":1200}}
SM-task-end.txt                {"type":"task","data":{"in-progress":false,"context-tokens":1500,"step-tps":12.5,"ttft-ms":1200}}
SM-error.txt                   {"type":"error","data":{"text":"something broke"}}
SM-notice.txt                  {"type":"notice","data":{"text":"all good"}}
SM-tool-confirm-request.txt    {"type":"tool-confirm-request","data":{"call-id":"t1"}}
SM-mcp-connecting.txt          {"type":"mcp","data":{"status":"connecting","server":"github"}}
SM-mcp-auth-required.txt       {"type":"mcp","data":{"status":"auth-required","server":"github","url":"https://github.com/login/oauth/authorize?...redirect_uri={{redirect_uri}}&state={{state}}"}}
SM-mcp-auth-running.txt        {"type":"mcp","data":{"status":"auth-running","server":"github"}}
SM-mcp-connected.txt           {"type":"mcp","data":{"status":"connected","server":"github"}}
SM-mcp-failed.txt              {"type":"mcp","data":{"status":"failed","server":"github","text":"connection timeout"}}
SM-mcp-done.txt                {"type":"mcp","data":{"status":"done"}}
SM-session-ready.txt           {"type":"session","data":{"state":"ready"}}
SM-session-closed.txt          {"type":"session","data":{"state":"closed"}}
SM-steering-queued.txt         {"type":"steering","data":{"phase":"queued","text":"steering queued — delivered into the running task, or as your next prompt"}}
SM-steering-delivered.txt      {"type":"steering","data":{"phase":"delivered"}}
SM-steering-dropped.txt        {"type":"steering","data":{"phase":"dropped","reason":"canceled","text":"steering dropped — the task was canceled before it was delivered"}}
SM-steering-refused.txt        {"type":"steering","data":{"phase":"refused","text":"Too many prompts are already queued for the running task; this one was not queued. Wait for it to continue, or cancel it."}}
```

## Adapter → Session Commands

Commands are sent as **CI** (Command Input) frames — a JSON envelope with an
adapter-generated command ID, the command name, and an argument string:

```
CI{"command-id":"<command-id>","name":"<command>","args":"<args-string>"}
```

The `args` is an opaque string whose syntax is defined by each command
(e.g. `"/tmp/x.alaya"` for `save`, `"3"` for `model-set`). The adapter does
not need to understand command semantics — it only splits the human-facing
text into name + args. A value that may hold a space is one quoted token
(`"\"my server\""`), which is what the built-in adapters send for an MCP server
name; the quoting rule is in [commands.md](../docs/commands.md#arguments).

The command vocabulary — every name, its arguments, and its result — is listed
in [commands.md](../docs/commands.md); this chapter documents how a command
travels, not which ones exist. For a client with no built-in adapter, two matter
most: `cancel` stops the task in flight (with `args:"keep-steering"` it stops the
task but leaves the words the user steered in to run as the next prompt, so a
client that offers that choice sends one or the other), and `quit` ends the
session, letting a task that is already running finish first (the [session
lifecycle signal](#session-lifecycle-signal) is what follows).

Every CI frame the session can read receives exactly one **CO** (Command Output)
frame, echoing the same `command-id`:

```
CO{"command-id":"<command-id>","result":<command result>}                             ← success
CO{"command-id":"<command-id>","is-error":true,"result":{"code":"...","text":"..."}}  ← failure
```

- `result` is structured JSON defined per command (may be `null` for
  fire-and-forget commands like `cancel`).
- On failure, `result` is a **uniform error object**: `{"code":"<machine-readable>","text":"<human-readable>"}`.
  Machine clients key off `is-error`/`code`; the `text` is for display. The
  codes are a closed vocabulary — every one, and what a caller should make of
  it, is [the error-code table](../docs/commands.md#error-codes).
- The `command-id` is required. A CI without one, or with JSON the session cannot
  parse, gets no CO at all — the answer would have no id to echo — and is
  reported as an SM `error` instead. Read the id as the correlation handle it
  is: a CO answers one CI, and only a CI that carries an id is one.

**Rendering is the adapter's job:** CO carries only structured data, never
display text. To render a result (e.g. show the file name after `save`), the
adapter correlates the CO's `command-id` with the CI it sent (the request carries the
`name`) — exactly like tool results: AF carries the tool name, UF carries
only the `id`, and the adapter tracks the mapping. Commands whose effect is
self-evident in the UI (e.g. `cancel`, `theme-set`) render nothing — the
state change itself is the confirmation. (`save`/`fork` render their path,
`video-config-set` renders the default it set, `mcp-authorize`/`mcp-decline`
render a status line.)

**Important:** Command results travel exclusively via CO. SM `error`/`notice`
messages are reserved for non-command events (task errors, MCP status, etc.).

### Async task commands (`continue`, `summarize`)

These commands start a long-running task. CO replies **immediately** —
`{"status":"started"}` on acceptance, or an error if the task cannot start
(e.g. another task is running → `code:"state-busy"`). Task completion is reported
via an SM `task` message carrying the same `command-id`:

```
CI{"command-id":"9","name":"continue"}
SM{"type":"task","data":{"in-progress":true,"command-id":"9"}}   ← running
CO{"command-id":"9","result":{"status":"started"}}               ← accepted
SM{"type":"task","data":{"in-progress":false,"command-id":"9"}}  ← done
```

CI/CO (the control plane) and SM (the state plane) are independent channels
multiplexed on one stream: the CO ack and the `in-progress:true` frame are two
projections of the same acceptance, and **their relative order is not part of
the contract** — do not depend on seeing the ack before the running state. The
ack is still immediate; it is never deferred until the task finishes. A refused
command produces the CO error and no running frame.

### Example: save command

```
stdin:  CI{"command-id":"1","name":"save","args":"/tmp/x.alaya"}
stdout: CO{"command-id":"1","result":{"path":"/tmp/x.alaya"}}
```

### Example: failed command

```
stdin:  CI{"command-id":"2","name":"model-set","args":"99"}
stdout: CO{"command-id":"2","is-error":true,"result":{"code":"request-model-unknown","text":"model-set: model not found: 99"}}
```

### Tool Confirmation

When the session sends `SM-tool-confirm-request.txt`, the adapter **must** respond
with a `tool-confirm` or `tool-decline` CI frame:

| SM Received | Adapter Action | CI Response |
|-------------|----------------|-------------|
| `{"type":"tool-confirm-request","data":{"call-id":"t1"}}` | Show prompt to user | `{"command-id":"...","name":"tool-confirm","args":"t1"}` or `{"command-id":"...","name":"tool-decline","args":"t1"}` |

### MCP Initialization & OAuth

When the session sends `SM-mcp-auth-required.txt`, the adapter must open the
authorization URL in a browser, start a local callback server to capture
the OAuth code, then respond with the code:

| SM Received | Adapter Action | CI Response |
|-------------|----------------|-------------|
| `{"type":"mcp","data":{"status":"auth-required","server":"github","url":"https://..."}}` | Open browser to `url` (with `{{redirect_uri}}`/`{{state}}` replaced), start callback server | `{"command-id":"...","name":"mcp-authorize","args":"github <code> <redirect_uri>"}` |
| User declines or flow fails | Send decline command | `{"command-id":"...","name":"mcp-decline","args":"github"}` |
| User cancels entire init | Send cancel command | `{"command-id":"...","name":"mcp-skip"}` |

The `url` field may contain `{{redirect_uri}}` and `{{state}}` placeholders
that the adapter must replace with real values before opening the browser:

- `{{redirect_uri}}` → the adapter's local callback URL (e.g. `http://127.0.0.1:PORT/callback`)
- `{{state}}` → a random CSRF token generated by the adapter

The automatic flow is one implementation shared by all of them:
`internal/mcpauth/mcpauth.go` starts the callback server, substitutes the
placeholders, opens the browser, waits for the callback and writes the
`mcp-authorize` CI frame. What differs per adapter is when the flow starts and
where its progress goes.

The terminal adapter starts it from the confirmation dialog, through
`startMCPAuthFlow` (`internal/adapters/terminal/mcp_auth_flow.go`), and reports
progress into the display's notice and error windows. The plainio and terseio
adapters start it as soon as the `auth-required` frame arrives, with the URL
always printed — to stdout for plainio, to stderr for terseio.
Where there is somewhere to type — plainio on a terminal — a callback that
never arrives falls back to printing the manual
`:mcp-authorize`/`:mcp-decline` commands; where there is not — plainio on
piped stdin, and terseio always — the server is declined instead, so MCP
init settles. rawio delegates the whole flow to the controlling process.

### Editing the model list

There is no command that carries a model list: `model.conf` is the one place
models are written, and the wire is read-only for it (v19 removed `model_sync`,
which used to post an edited array back — see
[the wire version history](../docs/message-versions.md)).

An adapter that lets the user edit models therefore writes `model.conf` itself
and sends `model-load` when its editor session ends:

| Trigger | Adapter Action | CI Response |
|---------|----------------|-------------|
| The adapter's model-config editor session ends | Save the edited `model.conf`, then send the command | `{"command-id":"...","name":"model-load"}` |

The session re-reads the file, validates every block, re-resolves the active model
and reinitializes the provider. Blocks that fail validation are skipped and the
command fails with `code:"config-model-invalid"` and the errors in `text`; the
valid ones are applied regardless, so the user can fix the file and send
`model-load` again.

### Full command list

Command names are exact: `name` carries one of these strings and nothing else.
The built-in interactive adapters also accept a couple of short forms a user may
type (`:q` for `quit`, `:r` for `reasoning-level-set`) and resolve them before
writing the frame — that is an input convenience, not a protocol alias, and a
client speaking this protocol sends the full name.

| Command | args | CO result (success) |
|---------|------|---------------------|
| `quit` | — | `null` |
| `cancel` | `[keep-steering]` | `null` |
| `save` | `[filename]` | `{"path":...}` |
| `fork` | `<history-id> <filename>` | `{"path":...,"count":...,"history-id":...}` |
| `theme-set` | `<name>` (TUI only — `config-unsupported` in NoTheme modes: plainio/terseio/rawio) | `{"name":...}` |
| `tool-confirm` / `tool-decline` | `<call-id>` | `{"call-id":...}` |
| `model-set` | `<id>` | `{"active-id":...,"active-name":...}` |
| `model-load` | — | `{"models":[...]}` |
| `reasoning-level-set` | `<0\|1\|2>` | `{"level":...}` |
| `video-config-set` | `<fps> <res>` | `{"fps":...,"res":...}` — sets the session **default** for videos ingested after it; each video keeps the settings it was ingested with |
| `mcp-authorize` | `<server> <code> <redirect_uri> [iss]` | `{"server":...}` |
| `mcp-decline` | `<server>` | `{"server":...}` |
| `mcp-skip` | — | `null` |
| `continue` / `summarize` | — | `{"status":"started"}` (async; completion via SM `task` with `command-id`) |

## Use

A sample file *is* the bytes to send — one frame per line, so it can be piped
straight in. That is a *stream*: the control frames among the samples (`UE`,
`CE`) belong to one, and a session file's body does not take them. What comes
back is frames too, so the shell reads it as it stands: `grep '^SM'` for one
plane of the vocabulary, or `cut -c3-` to drop a tag and hand the value to `jq`.

```sh
# Pipe a user prompt to the session
cat wire-samples/UX-read.txt | alayacore --rawio

# Pipe a user prompt and watch the system messages that come back
cat wire-samples/UX-read.txt | alayacore --rawio | grep '^SM'

# A frame's value as JSON — cut -c3- drops the two-letter tag, since the value
# begins at byte 2
cat wire-samples/AF-read-start.txt | cut -c3- | jq -c .

# A user echo frame as it arrives (session → adapter, with a history ID)
cat wire-samples/UX-echo-hello.txt
```

## Generate Media Requests (Go)

```sh
go run misc/gen_wire_request.go "question" image.jpg audio.wav video.mp4
```
