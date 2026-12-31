# Vocabulary

One concept, one name. One name, one concept. Both failures are invisible to
the compiler — a synonym costs a reader a guess, and an overload costs a
reader a wrong guess — which is why they are written down here and checked in
`make check` (`misc/check-terms.sh`).

A name is used **where it is defined**; a name that crosses a file boundary is
qualified. That is the rule the table encodes.

## The session

| Term | In code | Means | Never |
|------|---------|-------|-------|
| **task** | `task`, `beginTask`, `in-progress` | One run of the session: `in-progress` true → false. Contains N steps. Its *kind* — `promptKind` — is the only distinction there is: `userPrompt` (the user's words started it) or `summarizeCall` (`:summarize`, auto-summarize). | `job`, `run` (except Go's own `run()` loop), **`turn`** — a run is a task; say which kind when the difference matters |
| **step** | `step`, `current-step` | One LLM request and the tool calls it asks for, inside a task. | `round`, `iteration` |
| **prompt** | `prompt` | The user's words. In the TUI, the text in the prompt box. | `query`, `message` |
| **command** | `command`, `:name` | A session command: `:save`, `:continue`. Never prompt text. A tool's `command` argument is a **shell command** (the row below). | — |
| **shell command** | `command` on the `shell` tool, `internal/tools/shell` | The line the `shell` tool hands to the detected shell. | `cmd`, `exec`, `terminal command`, `bash command` |
| **content part** | `chat.ContentPart`, `Contents` | One item of conversation history. | — |
| **protocol state** | `chat.ProtocolState`, `ContentMeta.State` | What a protocol handed out with a model part and expects back on replay: an Anthropic thinking signature, a Gemini `thoughtSignature`, a Responses reasoning item (its display text dropped — the part already holds it). One per part, tagged with the protocol that wrote it; file-only, never on a frame. | `signature` for the concept (it is one protocol's word for its own payload), `blob`, `opaque` |

## The wire

| Term | In code | Means | Never |
|------|---------|-------|-------|
| **frame** | `wire.WriteFrame`, `Tag*` | The transport unit: a tag byte, a body, a newline. | `message` for the unit (a `system message` names one frame's payload) |
| **tag** | `wire.TagUserX` | The two letters that open a frame. | — |

### Spelling: every name we choose is kebab-case

A name this project invents is lower-case kebab-case (`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`):
a config key, a field of a frame or command payload, an SM type, a command name,
a status, an error code, a tool name, a tool argument. One spelling, wherever it
is read — `model.conf`'s `protocol-type` and the `model-list` frame that mirrors
it are the same word, so a file and a wire cannot disagree about what a key is
called.

A name that is not ours keeps the spelling its owner gave it, and that is not an
exception to the rule — the rule is about the names **we** choose:

| Not ours | Where it shows |
|---|---|
| a provider's wire field | `max_tokens`, `reasoning_content`, `tool_call_id`, `is_error` on an Anthropic `tool_result`, `call_id` on the Responses API |
| an MCP, JSON-RPC or OAuth name | `protocolVersion`, `authorization_endpoint`, `authorization_code`, `{{redirect_uri}}` |
| what a user or server supplies | `env` keys, `args`, the JSON inside `reasoning-0/1/2`, a server's own tool names |
| a shell variable | `ALAYACORE_SHELL` — a shell name cannot hold a hyphen |

`TestNamesWeChooseAreKebabCase` (`internal/session/naming_test.go`) is the
mechanical half: it reflects over the struct tags and reads the value lists the
producers keep, so a name that leaves this rule fails `go test` and not a
reader's patience.

### A built-in tool is named for what the model says

The four are `read`, `edit`, `write` and `shell`. The bare verb when the verb
alone names the operation — `read`, `edit`, `write` — and the medium when it
does not: `shell` is where a command runs, and `run` alone would be the task's
word (above) with no object. There is no `-file` and no `-content`: the argument
schema already carries the object (`path`), it is the schema the model reads, and
a name that repeats it goes wrong the moment the tool holds a second one (`read`
reads media too).

No name is borrowed from the program behind a tool. `rg`, `bash` and `grep` are
other people's names: code search is `rg` run through `shell`, and which binary
a machine has is that machine's to say — the prompt names `rg` only when it is on
PATH and the `shell` tool is enabled.

### A built-in tool is ordered by what one call can destroy

The registry lists them `read`, `edit`, `write`, `shell`, and the order is not
arbitrary: it is the ladder of what a single call can destroy. `read` mutates
nothing. `edit` mutates one exact substring, and refuses when the match is not
unique rather than guessing which one was meant. `write` replaces the whole
file, so the old content is gone when the rename lands. `shell` reaches
anything, anywhere, by any means, and nothing inside the tool draws the
boundary. A new tool takes the rung its destructiveness earns — appended after
the entry it is governed by, not wherever the slice happens to end.

That order is the one the request carries: `DefaultTools` returns the registry's
order however `--builtin-tools` spelled the filter, because a filter list is a
filter and not a ranking ([architecture.md](architecture.md) → "Tools Layer").
It is also the order that page lists the tools in, and its Safety column reads
down this same ladder. Nothing pins a new entry's rung — the test that covers
the registry fails when the order stops being kept and stays green when an
entry lands on the wrong one — so the rung is a judgment this page asks for
and a reader enforces.

### A short form belongs to an adapter

`:q` and `:r` are words a user may type, not wire values. `commands.shortForms`
holds the table and every interactive adapter resolves a name at its input
boundary — the one place a typed line becomes a frame; the session and a Raw IO
client see the full name only. A nickname on the wire would be a second name for
a command, which is what this page exists to prevent.

### A wire value is a constant

Every status, state and phase string — `ready`/`closed`, `connecting`/`done`,
`queued`/`refused` — is declared once in `internal/protocol`, the producer
returns it, and every adapter compares it. A literal in an adapter is a second
home for the same word, and it is the copy the producer changes that nobody
sees (`misc/check-terms.sh` fails on one).

## The TUI

| Term | In code | Means | Never |
|------|---------|-------|-------|
| **window** | `Window`, `WindowBuffer` | One entry in the transcript: a prompt, an answer, a tool call, a notice. Its own line is the only chrome. | `block`, `entry`, `item` |
| **overlay** | `overlay`, `*Overlay` | A floating surface that owns the keyboard: help, attachments, model/theme selectors, the confirm dialog. | `window`, `panel`, `popup` |
| **folded** | `Window.Folded` | The one-line state of a window. The other state is **unfolded**. | `collapsed`, `expanded` |
| **window cursor** | `windowCursor`, `WithWindowCursor`, `EnsureWindowCursorVisible` | Which window the keyboard is on, and its highlight. | bare `cursor` |
| **caret** | `caret`, `CaretCell`, `WithCaretPos` | The insertion point inside a text field (the prompt box, a filter box). | bare `cursor` |
| **screen** | `Screen`, `screenWidth`, `ScreenSizeMsg` | The terminal surface and its size. | `window` for the size |
| **screen cursor** | `screen.Cursor`, `screen.NewCursor` | The host terminal's own cursor, drawn where the caret is. | bare `cursor` at a file boundary |
| **prompt box** | `PromptInput`, `Terminal.promptBox` | The box the user types in. | `input box`, `prompt input`, `input field` (`InputField` is the generic text field it embeds) |
| **keys** | `KeyParser`, `keySource`, `readKeys` | Bytes read from the host, and their parsing. | `input` for the host side |
| **session pipe** | `Terminal.sessionPipe` | The writer a prompt or command leaves the TUI through. | `streamInput`, `stdin` |
| **display** | `DisplayModel`, `Terminal.display` | The pane that shows the transcript. | `screen` (that is the terminal) |
| **transcript** | the windows, in order | Everything the display shows: the conversation and the machinery around it, as one document. | `scrollback`, `content area` |
| **live edge** | `live_edge.go` | The transcript's closing row: the newest line plus what the viewport hides. | — |

Three layer-local shortcuts are allowed because the file owns the word:

- inside the screen package, `cursor` is the **screen cursor** (the terminal's own
  term — `DECSCUSR` is "cursor style");
- inside `display.go` / `window.go` / `window_buffer.go`, `cursor` is the
  **window cursor**;
- inside `input_field.go` / `prompt_input.go`, `caret` is the **caret**.

Nothing else may use an unqualified `cursor` or `input`, and `window` never
means the screen or an overlay.

## A stop, in words

A tool call can end without answering, and the sentence that says so is a name
like any other: one fact, one spelling, wherever the fact is reported. The
sentences themselves, and which layer writes each, are in
[tool-execution.md](tool-execution.md#results-side-by-side). What this page
owns is the rule that fixes their shape.

### A sentence states, a label names, a bracket is lower-case

| Kind | Shape | Example |
|------|-------|---------|
| **label** — a bare line naming a field | upper-case, then `: ` | `EXIT CODE: 130`, `STDOUT:`, `STDERR:` |
| **sentence** — a line stating something | sentence-case, no terminal period, no subject | `canceled by the user`, `timed out (30s)` |
| **bracketed line** — anything inside `[ ]` | **content lower-case**, whether it states something or names a field | `[file is empty — 0 lines]`, `[resource from db: report.md]`, `[image (image/png)]` |

The bracket is what marks a line as AlayaCore's rather than the payload's, and
it is what lets the same line sit beside content it did not write: a truncation
marker appended to a line of a file, a note after a command's output, a label
standing in for media that never arrived.

Its content is lower-case **without exception**, so no line has to be judged for
which kind it is. A name that is not ours keeps the spelling its owner gave it —
a media type, a server's resource name — and the words AlayaCore writes around
it are lower-case: `[image (image/png)]`, `[resource from db: report.md]`,
`[image from db: no content]`.

A sentence carries no subject because the frame already names what it is about:
a tool window is labeled with the tool, and a result answers a `tool_use` the
record already holds. A limit is stated as `(30s)`, rendered by
`tools.FormatDuration` and appended to the sentence that names the stop — one
spelling, because more than one layer reports the same limit.

A label and a sentence do not interchange. `exit code: 130` is a label wearing
a sentence's clothes, and `Command canceled.` is a sentence wearing a label's,
period and all. Inside brackets the question does not arise: the bracket already
says these are ours, and the lower case is the one thing every bracketed line
agrees on.

**What the brackets settle is the form, not the wording.** The notes that say
media could not be delivered are lower-cased like every other bracket, but what
they say is load-bearing and stays. A terse `[image unsupported]` reads to a
model as a result that came back, and it describes what it thinks it saw, so the
sentence states flatly that nothing arrived and what to do about it.
`tools.MediaOverLimitNote` is where a tool and the providers meet — a file read
and a server's payload hit the same limit for the same reason, so the sentence
is one.

### A sentence that names a person needs the person

A canceled context says a call stopped. It does not say who stopped it, and a
person's cancel, a session teardown and a failed write to the adapter end a
context the same way — so `canceled by the user` is an **attestation**, and only
the layer holding the evidence may write it.

The attestation rides the cancellation as its cause (`context.WithCancelCause`),
which is why it reaches every context derived from the one it was attached to:
the session attaches it when a person cancels a task, and the tools read it back
off the context their call ran under. A teardown attaches none, and those say
`canceled`.

Both directions are defects. Writing it without the attestation is a claim the
evidence does not support. Writing `canceled` while holding one throws away the
fact that decides what happens next: a model that reads a bare failure runs the
call again, which is the one thing someone who asked for this to stop does not
want.

### This text is not frozen

None of this is [Frozen vocabulary](#frozen-vocabulary). `UF.output` carries
prose for the model; an adapter renders it and does not parse it. Changing a
sentence is therefore a change to what the model is told and not a protocol
change — no version bump, and a session file saved under an older spelling still
loads.

That freedom is also the risk, and it is why the rule is written down: text
nothing matches on is text anyone can change, and a fact with several spellings
is several facts to a reader trying to work out what happened.

## Frozen vocabulary

Frame tags, command names, session-file keys and CLI flags are contracts:
`UX`, `:continue`, `in-progress`, `--terseio`. Renaming one of them is a
protocol or format change, not a clarity change, so it travels with a version
bump — never as a rename alone.
Their meaning is already single, which is why they are not on the list of
defects this page exists to prevent.

## Terms that look like duplicates and are not

| Pair | Why both stand |
|------|----------------|
| `userPrompt` / `summarizeCall` | Two kinds of task, not two units: one publishes its progress, keeps the conversation and takes steering; the other does none of that. Both are tasks, and neither is called anything else. |
| `retry` / `resume` | Both make the step's request again, and they differ in what the next request is built on. A retry re-sends an attempt that delivered nothing, byte for byte. A resume carries the salvage forward — it is a step of its own, the automatic `:continue` — and applies only where a stream was cut after it delivered content. |
| `frame` (wire) / `frame` (screen) | The transport unit versus one painted screenful. The file owns the word: `wire`/`protocol` versus the screen package. |
| `Msg` (Elm) / `system message` | A UI event versus one frame's payload. In the `terminal` package, Elm's `Msg` owns the bare word; the wire side says `Frame`. |
