# Configuration

AlayaCore has four kinds of configuration: model config, runtime config, MCP server definitions, and theme files. All live under a single config directory — `~/.alayacore/` by default — making it easy to manage, back up, or share your entire configuration.

```
~/.alayacore/
├── model.conf        # LLM provider and model definitions
├── runtime.conf      # Active model/theme selections (auto-managed)
├── mcp.conf          # MCP server definitions (optional; see mcp.md)
├── themes/
│   ├── theme-dark.conf
│   └── theme-light.conf
└── mcp-cache/        # MCP OAuth tokens, written only by a server that needs them
```

## Config Directory

**Default location**: `~/.alayacore/`
**Override**: `--config-path /path/to/config-dir`

Use a single `--config-path` flag to point to a directory with the same layout:
every file below it is derived from that one path, so there is no per-file flag
that could disagree about which directory is in play.

```bash
# Use a custom config directory
alayacore --config-path ./my-project-config

# The directory should contain:
#   model.conf       (required — auto-created if missing)
#   runtime.conf     (auto-managed)
#   mcp.conf         (optional — MCP servers; see mcp.md)
#   themes/          (auto-created with defaults if missing)
```

> **Exception — Skills**: `--skill` is still a separate flag because skill
> folders are project-specific and rarely live inside the config directory.
> Each `--skill` value is a **container**: all of its immediate subdirectories
> holding a `SKILL.md` are loaded, so one flag is normally enough. Repeat it to
> add further containers (e.g. project plus personal) — the first one listed
> wins a name collision. Relative and `~` paths are resolved at startup.
> Pointing it at a single skill's own directory loads nothing. See
> [skills.md](skills.md#what-discovery-guarantees).

## Model Config

**Location**: `<config-path>/model.conf`

This file defines one or more LLM models that AlayaCore can use. It is auto-created with a default covering every wire protocol on first run — the shipped text is `internal/agent/model.conf`, embedded by `embed.go` — and it is the only place models are written: edit it and send `:model-load` to apply the change to a running session.

### Format

```
name: "Display Name"
protocol-type: "openai-chat-completions"
base-url: "https://api.example.com/v1"
api-key: "your-api-key"
model-id: "model-identifier"
context-limit: 262144
max-tokens: 65536
reasoning-0: {"thinking":{"type":"disabled"}}
reasoning-1: {"thinking":{"type":"enabled"},"reasoning_effort":"high"}
reasoning-2: {"thinking":{"type":"enabled"},"reasoning_effort":"xhigh"}
```

### Fields

| Field | Required | Description |
|-------|----------|-------------|
| `name` | Yes | Display name shown in the model selector |
| `protocol-type` | Yes | The wire protocol: `openai-chat-completions`, `openai-responses`, `anthropic-messages` or `google-generate-content`. It names the API shape, not the vendor — the same provider can serve several shapes, and this field picks which one this entry talks to. |
| `base-url` | Yes | API server base URL. Must be absolute and `http://` or `https://` — a bare host (`localhost:11434`) is rejected at load time rather than failing on the first request |
| `api-key` | Yes | API key for authentication |
| `model-id` | Yes | The model identifier the endpoint resolves — the value the API's own `model` field carries. (The block's `name` is the label you read; this is the identifier.) |
| `context-limit` | No | Maximum context window in tokens. `0` means unlimited. Used for context display and auto-summarization. |
| `max-tokens` | No | Maximum output tokens per response. `0` means use the default (131072), which is calibrated for a **1M context** — an eighth of it. **A model whose window is 262144 or less must set this**: at the default the prompt would be left half the window or less, and since a request is accepted only while `prompt + max-tokens` fits `context-limit` (where the provider checks it), that caps the `--auto-summarize` threshold with it. Sent as `max_tokens` for Anthropic, `max_completion_tokens` for Chat Completions, `max_output_tokens` for Responses, and `generationConfig.maxOutputTokens` for Gemini. Set it to the model's own output cap (see [context-tracking.md](context-tracking.md)). |
| `reasoning-0` | No | Raw provider-level JSON merged into the request body when reasoning level is **0** (off). Top-level keys must match the provider's wire format. Omitted (or empty) → no reasoning-related fields are sent for that level. |
| `reasoning-1` | No | Same as `reasoning-0` but for reasoning level **1** (normal). |
| `reasoning-2` | No | Same as `reasoning-0` but for reasoning level **2** (max). |
| `reasoning-field` | No | **Chat Completions only.** Which key this endpoint uses for reasoning text — read from responses and used again when replaying reasoning. Omitted (or empty) → `reasoning_content`. See below. |
| `serial-tool-calls` | No | `false` (default) or `true`. When `true`, alayacore runs a step's tool calls one at a time in the order the model made them, and the OpenAI-protocol request (Chat Completions or Responses) asks for the same. See below. |
| `input-modalities` | No | JSON array of the input modalities this model accepts, from `text`, `image`, `video`, `audio`, `document` — e.g. `["text","image"]`. Omitted → the protocol decides (Chat Completions: image/audio/video; Responses: image/document/audio; Anthropic: image/document; Gemini: all four media kinds). `[]` → no media (the same as `["text"]`). See below. |

### Tool-calling mode (`serial-tool-calls`)

Many models and servers have no notion of parallel tool calls. This option is
for them. It decides two things at once:

| | `false` — omitted (default) | `true` |
|---|---|---|
| **Execution** | Each call starts as soon as its arguments finish streaming, so several run at once | One at a time, in the order the model made them |
| **Chat Completions request** | `"parallel_tool_calls": true` | `"parallel_tool_calls": false` |

**Why the name is negative.** Omitting the line must mean what alayacore has
always done, and in this format an omitted key is a `false`. So the option is
spelled for the new behavior, not the old one: `serial-tool-calls: true` is the
thing you are opting into. The positive spelling (`parallel_tool_calls: false`)
would have described the same setting but could not have been defaulted — an
absent line would have read as `false`, and every existing `model.conf` would
have silently switched modes.

The request field keeps Chat Completions' own name, which is positive, so the
request body says the opposite word from the config line. That inversion happens
once per OpenAI protocol — in `openai_chat_completions.go` and in `openai_responses.go`, and nowhere
else.

The request field is sent on **every** request that carries tools — never
omitted. What default a given endpoint would have applied is not something
alayacore can observe — an unstated field and an explicit `true` arrive as the
same request from here — so relying on it would let a server-side setting nobody
can read decide which mode this client is in. Stating it makes the request say
what the client is doing.

The field exists only on the two OpenAI protocols. `anthropic-messages` and
`google-generate-content` have no equivalent, and nothing is invented onto those
wires — but the **execution order still applies**, since that part lives in the
agent rather than in the protocol. Setting `serial-tool-calls: true` on an
Anthropic or Gemini model is therefore meaningful, not a no-op.

Ordering is by the index the model declared, not by the order argument fragments
happened to arrive in. A model that asks for three things gets them run in the
sequence it asked for.

Two consequences worth knowing:

- **A serial task is slower** when the model asks for several things at once,
  because the calls queue instead of overlapping. The option is a correctness
  setting, not a performance one.
- **Tool confirmations become one-at-a-time by construction.** A confirmation is
  requested when its own task comes, so a later call will not have its window
  appear before an earlier one is answered.

### Input modalities (`input-modalities`)

Declares which media this model accepts, as a JSON array. Text is not in question:
a message is text, and there is no way to send one without it, so the declaration
governs the four media modalities and text always flows.

```
input-modalities: ["text", "image"]   # text and images
input-modalities: ["text"]            # text only
input-modalities: []                  # text only — the same thing
```

The accepted values, exactly spelled and case-sensitive:

| Value | Meaning |
|---|---|
| `text` | Text. Never filtered — a message is text, so there is no way to send one without it. |
| `image` | Images, classified by file extension (JPEG, PNG, GIF, webp, svg…). |
| `video` | Video. |
| `audio` | Audio. |
| `document` | Documents. The catch-all: anything that is not image/video/audio, PDF and unrecognized extensions included. |

A value outside that list is a configuration error and the model is skipped
(`unknown input-modalities value "vision" (expected some of text, image, video,
audio, document)`). The usual misses: `vision` for `image`, `pdf` or `file` for
`document`, and `reasoning`, which is an assistant-side output kind and not an
input modality at all.

Which of those to declare:

| Declared as | Meaning |
|---|---|
| the line is **omitted** | Not declared. The protocol decides, which is what every model.conf written before this option means: Chat Completions takes image, audio and video; Responses takes image, document and audio; Anthropic takes image and document; Gemini takes all four media kinds (see [providers.md](providers.md#multimodal-support-comparison)). |
| `[]` | Declared, and empty: no media. Every media part degrades to a note. |
| `["text"]` | The same model as `[]`, spelled out. `text` never has to be listed; listing it costs nothing and says what you mean. |

`[]` and `["text"]` are one behavior, not two: with text never filtered, a
declaration that names no media and one that names only text leave the model in
exactly the same state. Which to write is a matter of intent, not effect.

The declaration **narrows**; it never widens. What the protocol cannot encode stays
degraded whatever is written here: `input-modalities: ["text","audio"]` on an
Anthropic model does not give it audio, because the Messages API has no block for
it. The effective set of **media** is what is declared, intersected with what the
wire can carry.

A media part the model does not declare is replaced, at send time, by a text note
that states it was not delivered — the same treatment audio and video already get
on Anthropic, and for the same reason: a part that silently vanishes leaves the
model describing media it never perceived, while sending it anyway makes the
server reject the whole request, repeatedly, since the part is in the persisted
history. The substitution is per request and is never written back: the record
keeps the media it was given, so redeclaring the model later shows it again.

Declaring a value that is not one of the five is a configuration error and the
model is skipped (see the note on unparsable values below).

### Reasoning configuration (`reasoning-0` / `reasoning-1` / `reasoning-2`)

These three fields let the model decide exactly what thinking/reasoning
wire fields the provider sends for each reasoning level. Their values are
**raw provider wire-format JSON** — top-level keys become top-level keys
of the request body. The provider merges them in verbatim, so any field
the provider accepts can be expressed here without alayacore code
changes. Common shapes:

| Provider family | `reasoning-1` example | `reasoning-2` example |
|-----------------|-----------------------|-----------------------|
| Anthropic | `{"thinking":{"type":"enabled"},"output_config":{"effort":"high"}}` | `{"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}` |
| OpenAI / DeepSeek | `{"thinking":{"type":"enabled"},"reasoning_effort":"high"}` | `{"thinking":{"type":"enabled"},"reasoning_effort":"xhigh"}` |
| OpenAI Responses | `{"reasoning":{"effort":"high","summary":"auto"}}` | `{"reasoning":{"effort":"xhigh","summary":"auto"}}` |
| Gemini 3 and 4 | `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"high","includeThoughts":true}}}` | `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"xhigh","includeThoughts":true}}}` |
| Gemini 2.5 | `{"generationConfig":{"thinkingConfig":{"thinkingBudget":8192,"includeThoughts":true}}}` | `{"generationConfig":{"thinkingConfig":{"thinkingBudget":24576,"includeThoughts":true}}}` |
| Any OpenAI-compatible | the keys documented by that provider | the keys documented by that provider |

**What makes the thinking visible is a field of its own on two of these.**
`includeThoughts: true` on Gemini (a response carries the signature either way,
but the thought *text* — the `REASONING` window — comes back only when it is
asked for), and `summary` on Responses (no reasoning text at all unless the
request asks for a summary). An effort or a level alone is silent on both. On
Chat Completions and Anthropic the endpoint decides: DeepSeek returns
`reasoning_content` unasked and Anthropic turns thinking on with `thinking`.

**Gemini's two knobs belong to different models.** `thinkingLevel` is Gemini 3
and 4 (`minimal`, `low`, `medium`, `high`, `xhigh`); `thinkingBudget` is Gemini
2.5 (a token count, `0` off, `-1` dynamic). The API answers a level on a 2.5
model with an error, and Gemini 4 cannot be turned off at all — the nearest to
off is `minimal`, which only Gemini 3 Flash and Flash-Lite treat as such. Omit
`reasoning-0` entirely and the server applies its own default (Gemini 4 Neon and
Hydrogen default to `high`).

**Objects merge, scalars replace.** A key that is an object on both sides is
merged into the body's object rather than replacing it — which is what makes the
Gemini row above safe: `generationConfig` is also where `max-tokens` goes, as
`maxOutputTokens`, and a shallow merge would drop the cap the moment a thinking
level was set. Everything else (a string, a number, an array) replaces the key
outright.

If all three `reasoning-*` fields are omitted, **no thinking-related
fields appear in the request body** — the server falls back to its own
defaults. This makes the fields purely additive: existing model.conf
files without them keep working exactly as before.

Reasoning level is independent of provider configuration. The level
(`0`/`1`/`2`) is controlled by `:reasoning-level-set <level>` at runtime or
`--reasoning-level <level>` at startup, and is also persisted in the
session file. Switching levels picks a different `reasoning-*` block at
request time.

### Reasoning response key (`reasoning-field`)

`reasoning-0/1/2` decide which thinking fields go into the request body; this
decides **which key reasoning text travels under** — in the response alayacore
reads and in the assistant messages it replays. It needs declaring at all
because that key is not standardized either: OpenAI's `ChatCompletionStreamResponseDelta` schema has
only `content`, `role`, `tool_calls` and `function_call`; every server that
ships reasoning invented a key for it:

| Value | Served by |
|---|---|
| `reasoning_content` (default) | DeepSeek (originator), GLM, MiniMax, Qwen/DashScope |
| `reasoning` | vLLM (renamed from `reasoning_content`, old name no longer emitted), OpenRouter |

```yaml
name: "Local LLM / vLLM"
protocol-type: "openai-chat-completions"
base-url: "http://127.0.0.1:8000/v1"
reasoning-field: "reasoning"
```

Notes:

- **The key belongs to the deployment, not the model.** The same deepseek
  weights answer with `reasoning_content` on the DeepSeek API and `reasoning`
  on a self-hosted vLLM, so declare it per entry (each entry already carries
  its own `base-url`).
- **A configured value is used exclusively** — nothing is read from any other
  spelling. A wrong value therefore shows up as *reasoning silently missing*,
  with text streaming normally and no error; check this field first when the
  `REASONING` window never appears.
- **One field covers both directions.** Replayed reasoning in a tool-call
  chain is sent under the same key: unset keeps `reasoning_content` (what the
  DeepSeek family requires), `reasoning-field: "reasoning"` sends `reasoning`
  (vLLM's canonical input field).
- **Non-string values are ignored.** OpenRouter's `reasoning_details` is an
  array of typed blocks; reading those needs type-aware parsing, not a name, so
  pointing this field at it yields no reasoning rather than garbage.
- No equivalent is needed on `anthropic-messages`: thinking arrives as a
  `{"type":"thinking"}` block inside `content[]`, which is standard for that API.

### Multiple Models

Separate models with `---`. The first model becomes active on startup (unless `runtime.conf` has a saved preference):

```
name: "DeepSeek Flash"
protocol-type: "openai-chat-completions"
base-url: "https://api.deepseek.com"
api-key: "sk-..."
model-id: "deepseek-flash"
context-limit: 1048576
# No max-tokens, and this is the window that does not need one: the built-in
# 131072 is exactly an eighth of it, which is what it is calibrated for. A window
# of 262144 or less has to name its own.
---
name: "Qwen3.8-27B"
protocol-type: "anthropic-messages"
base-url: "http://127.0.0.1:11434"
api-key: "no-key-by-default"
model-id: "qwen3.8:27b"
context-limit: 262144
# This one does name it: at the 131072 default the prompt would be left half of
# the window or less, and where a provider checks the sum that is also the
# --auto-summarize ceiling (see context-tracking.md).
max-tokens: 65536
```

### Validation

Models are validated at load time (startup and after `:model-load`). A model is **rejected** if:

- `protocol-type` is missing or is not one this build speaks (`openai-chat-completions`,
  `openai-responses`, `anthropic-messages`, `google-generate-content`)
- `base-url` is missing, or is not an absolute `http://`/`https://` URL with a host.
  The scheme is the part that gets left out, and it cannot be guessed: a bare host
  and port is read as a scheme of its own, so `base-url: "localhost:11434"` is a
  URL with scheme `localhost` and no host — rejected here, and the message names
  the form that works:

  ```
  model "M": invalid base-url "localhost:11434": scheme "localhost" is not http or https — for a host and port, write "https://localhost:11434" — skipped
  ```

  Write `base-url: "http://localhost:11434"` instead. Without the scheme the
  failure used to arrive much later, from inside a task, as
  `unsupported protocol scheme ""` — an error naming neither the file nor the line
  to fix
- `model-id` is missing
- `api-key` is missing. Every provider refuses an empty key when it is built
  (`API key is required`), so such a block could load, appear in the selector
  and then fail on its first use — or be persisted as the active model by a
  `:model-set` that failed for that reason. A local endpoint that wants no key
  takes a placeholder string, as the sample above does.

Rejected models are skipped — they won't appear in the model selector. Errors are printed at startup and shown after `:model-load` as a command failure (`CO` with `is-error:true`, code `config-model-invalid`). Other valid models in the same file are unaffected.

If two or more models share the same `name`, the first occurrence is kept and subsequent duplicates are **rejected** with an error message. This prevents ambiguity in model selection.

If a field value has the wrong type (e.g. `context-limit: abc`), an error is printed but the model is still loaded with the zero value for that field. **`input-modalities` and `reasoning-0/1/2` are the exception**: their zero value is not "unset" but a mode — "not declared, so the protocol decides" and "no reasoning fields for this level" — so a value that cannot be parsed rejects the whole block with `could not be parsed, so the model cannot be used — skipped`. Loading it with the zero value would silently undo what the user wrote: a missing modality restriction, or a level that goes quiet instead of failing.

`reasoning-field` and the contents of `reasoning-0/1/2` are **not** checked against the server. They name wire-format keys, and a name is only right or wrong relative to what a given deployment emits — alayacore has no way to know, and guessing would override a deliberate declaration. A mismatch therefore loads fine and reads as empty reasoning: the `REASONING` window never appears, text streams normally, nothing logs. When reasoning seems broken on a Chat Completions model, compare this field against what the endpoint actually returns.

Comments (`#`) are **line-level**: a comment line may appear anywhere inside a model block — including the first line — and the rest of the block is still parsed. A block containing only comments or blank lines is skipped entirely.

### Switching Models at Runtime

Press `Ctrl+P` to open the model selector. From there:

| Key | Action |
|-----|--------|
| `j` / `k` | Navigate models |
| `Enter` | Select the highlighted model (after typing to filter or `Tab` to the list) |
| `Ctrl+R` | Reload models from config file |

When you select a model:

- **Sessions loaded from a file** (`--session`) store the switch in the session file's frontmatter on next `:save`. The global `runtime.conf` is left untouched — each session keeps its own preference.
- **Sessions without a file** update `runtime.conf` so the choice persists across sessions.

**A switch changes the wire, not the record.** Every part keeps the protocol
state its issuer handed out, and a provider reads only its own — so a model on
another protocol gets what its wire can carry (the part's text, or nothing where
the wire has no place for another protocol's reasoning) and the session
continues. Two models on the same protocol replay the state as issued, and the
service decides what to do with an item it did not issue: an `openai-responses`
reasoning item whose model family does not match is dropped by the API, and
carried to another organization it has been reported as a `400
invalid_encrypted_content`; a Gemini `thoughtSignature` from another project or
model family is omitted and the request still succeeds. See
[data-mapping.md](internal/data-mapping.md) → "Protocol state", and
[providers.md](providers.md) → "The item is the issuer's" and "The signature is
the issuer's".

## Runtime Config

**Location**: `<config-path>/runtime.conf`

Auto-managed by AlayaCore. Persists your active model and theme selections across sessions.

```
active-model: "OpenAI GPT-4o"
active-theme: "theme-dark"
```

The file belongs to you, not to one instance. Every AlayaCore started with the
same `--config-path` reads it at startup, and a switch writes back only the field
it changed (re-reading the file first), so two terminals of AlayaCore do not undo
each other: switching a model in one keeps the theme chosen in the other. The
replacement is atomic — a reader sees the previous file or the new one, never a
truncated one, even if the write is interrupted. If the directory cannot hold the
temporary file this needs, the switch fails and says so rather than degrading to a
write that another process could read half-finished.

The file may be a symlink, and a dotfiles checkout is the usual reason: the write
goes through it, so the link stays a link and the settings land in the file you
actually keep. A link whose target is missing is reported as that and nothing is
written — renaming over the link would break the layout you arranged, and writing
where it points would put the settings in a file you did not name.

A key this build does not read is reported at startup as a system error and the
selection falls back as if it were absent — the first model, the default theme.
That is what an older spelling (`active_model`) meets. The file repairs itself:
the next switch writes it back in the current spelling, both keys at once. Two
lines to edit by hand if you would rather not wait.

### Model Selection Priority

When a session starts (or reloads via `:model-load`), the active model is resolved using this priority chain:

1. **`--model` CLI flag** — highest priority. If specified and the name exists in `model.conf`, it overrides everything else.
2. **Session file frontmatter** — if loading a saved session (via `--session`), the `active-model` field in the file's frontmatter is applied next.
3. **Runtime config** — `<config-path>/runtime.conf`. Persisted across sessions. Updated only when switching models in sessions without a file-specified model.
4. **First model** — if none of the above are set or match, the first model in `model.conf` is used.

## Theme Configuration

**Location**: `<config-path>/themes/`

Themes are `.conf` files that define the TUI color scheme. If the themes directory doesn't exist, AlayaCore creates it with two defaults: `theme-dark.conf` (Catppuccin Mocha, the default) and `theme-light.conf` (Catppuccin Latte).

### Theme File Format

```
# ~/.alayacore/themes/theme-dark.conf
primary: #89d4fa
dim: #313244
muted: #6c7086
warning: #f77923
error: #f38ba8
added: #a6e3a1
removed: #f38ba8
```

### Color Roles

| Color | Used for |
|-------|----------|
| `primary` | Focused box rules (the prompt box and a selector overlay's filter box), and the text on the display cursor's window line (label and timestamp: underlined and bold; a `SYS ERROR` row keeps its `error` color when focused and takes the underline without the accent; the fold marker, the tool status indicator, the pinned row's ` \| ` and its hidden-line count take the dim, bold chrome register instead). The status bar is one muted foreground |
| `dim` | Unfocused box rules (the prompt box and a selector overlay's filter box) and their blurred text and placeholder, the status bar while an overlay dims it, an overlay's help-bar rule, the live edge, and a window line's chrome marks — the fold marker, the tool status indicator, the pinned row's ` \| ` and its hidden-line count |
| `muted` | Secondary text, system messages, tool content, the window line's default color, the status bar (segments, ` \| ` separators and indicator — one foreground) |
| `warning` | Confirm dialogs, multi-line prompt hints |
| `error` | Errors, and the `SYS ERROR` line |
| `added` | Diff additions |
| `removed` | Diff removals |

Body text (assistant messages, reasoning, user input, tool input/output) is rendered without an explicit foreground color — it uses the terminal's default. When an overlay (model selector, help overlay, confirm dialog, …) is open, the body dims to the theme's `dim` color together with the rest of the background content. Selected/active items in overlay lists are emphasized with **underline and bold**, never with a selection color ([Cursor highlight](tui.md#cursor-highlight) states the rule). A user message's attachment badges share the body's default foreground but add **bold** — told apart by weight alone, deliberately not by the window line's `muted` color (which would make them read as part of the tag), and never by `warning`, because the alert color marks what the reader is asked to decide about, not what happened to arrive with a message. The terminal cursor uses the emulator's default color (the theme does not control it).

Switch themes at runtime with `Ctrl+T`.
