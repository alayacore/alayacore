# Provider Wire Format → Domain Type Mapping

How the four wire formats map to the domain types in `chat/types.go`. The tables below are
Chat Completions and Anthropic, the two the domain was shaped after; Responses and Gemini map
through the same types and each has a section in [providers.md](../../docs/providers.md) for what
its wire does differently.

## Domain Layer Overview

All providers eat different wire formats and emit the same domain types:

```go
// chat/types.go — the domain types

// ContentPart is implemented by all content block types.
// Each implementation embeds ContentPartMeta for HistoryID, Role, Time and the
// protocol state, and declares the isContentPart marker. The interface is
// sealed: only the part types below can be content parts, so "a kind nobody
// handles" is a compile error where the value is used, not a silent drop in a
// type switch.
type ContentPart interface {
	isContentPart()
	GetHistoryID() uint64
	SetHistoryID(uint64)
	GetRole() MessageRole
	SetRole(MessageRole)
	GetTime() time.Time
	SetTime(time.Time)
	GetState() *ProtocolState
	SetState(*ProtocolState)
}

// Implementations:
type TextPart       struct { ContentPartMeta; Text string }
type ReasoningPart  struct { ContentPartMeta; Text string }
type ImagePart      struct { ContentPartMeta; URI string }
type AudioPart      struct { ContentPartMeta; URI string }
type VideoPart      struct { ContentPartMeta; URI string; FPS float64; Res int }
type DocumentPart   struct { ContentPartMeta; URI string }
type ToolInputPart  struct { ContentPartMeta; ID string; Name string; Input json.RawMessage }
type ToolOutputPart struct { ContentPartMeta; ID string; Output []ContentPart; IsError bool }

// Messages are represented as flat []ContentPart slices.
// There is no Message wrapper struct — role, history ID and time are stored
// on each ContentPart via ContentPartMeta. These are in-memory fields
// (all three are `json:"-"`): the session file stores no history ID, and
// loading re-issues IDs sequentially in file order. See architecture.md,
// "History IDs are not in the file".

type StreamEvent interface {
	isStreamEvent()
}
```

## Design: Domain Layer Models Anthropic, Not OpenAI

The domain layer `[]ContentPart` is practically a **generic version** of Anthropic's `[]anthropicContentBlock` array, **not** OpenAI's flat-field model.

Compare the three representations for the same assistant message:

```go
// Domain (chat/types.go) — flat array of ContentPart interfaces
[]ContentPart{
	&ReasoningPart{Text:"Let me think...", ContentPartMeta: {Role: "assistant"}},
	&TextPart{Text:"The answer is 42", ContentPartMeta: {Role: "assistant"}},
	&ToolInputPart{ID:"call_abc", Name:"read", Input: json.RawMessage(`{"path":"/tmp/foo"}`), ContentPartMeta: {Role: "assistant"}},
}
```

```go
// Anthropic Messages wire (anthropic_messages.go) — array of concrete blocks, nearly 1:1
anthropicMessage{
	Role: "assistant",
	Content: []anthropicContentBlock{
		{Type:"thinking", Thinking: &"Let me think..."},
		{Type:"text", Text: "The answer is 42"},
		{Type:"tool_use", ID:"call_abc", Name:"read", Input: {"path":"/tmp/foo"}},
	},
}
```

```go
// OpenAI Chat Completions wire (openai_chat_completions.go) — THREE separate top-level fields
openAIMessage{
	Role:             "assistant",
	ReasoningContent: &"Let me think...",
	Content:          "The answer is 42",
	ToolCalls: []openAIToolCall{
		{ID:"call_abc", Function: {Name:"read", Arguments:"{\"path\":\"/tmp/foo\"}"}},
	},
}
```

### Why this matters: Adapter complexity

The Anthropic adapter is a **direct 1:1 mapping** — each `ContentPart` becomes one `anthropicContentBlock`:

```go
// Anthropic — simple type switch, one block per ContentPart.
// Every part is a pointer, so every case is a pointer type: that is what
// isContentPart's pointer receivers mean, and the same part never arrives as a
// value.
for _, part := range msg.Contents {
	switch v := part.(type) {
	case *chat.TextPart:
		→ {Type:"text", Text: v.Text}
	case *chat.ReasoningPart:
		→ {Type:"thinking", Thinking: &v.Text}
	case *chat.ToolInputPart:
		→ {Type:"tool_use", ID: v.ID, Name: v.Name, Input: v.Input}
	case *chat.ToolOutputPart:
		→ {Type:"tool_result", ToolCallID: v.ID, Output: [...], IsError: v.IsError}
	// Output is an array of content blocks (text, image, etc.)
	// Single text block uses string shorthand for backward compat
	}
}
```

The OpenAI adapter must **split** a single `[]ContentPart` across three independent fields:

```go
// OpenAI — must distribute ContentParts into separate wire fields
apiMsg.Content = ...          // TextParts — plus media blocks on user messages
                              // (content array; see openAIConvertRegularContent)
apiMsg.ReasoningContent = ... // only ReasoningParts go here
apiMsg.ToolCalls = ...        // only ToolInputParts go here
// ToolOutputParts become entirely separate messages with role="tool", whose
// content is always a plain string — media inside a tool result is therefore
// promoted onto a follow-up user message (see docs/providers.md → "Tool results").
```

And on receive, the providers use the same pattern: accumulate content across streaming chunks, then assemble into a single `[]ContentPart` at step completion. OpenAI accumulates three parallel fields (reasoning, text, tool arguments) by index; Anthropic accumulates content blocks by index; Responses takes an item's identity from `output_index`; Gemini has no index to take and opens a block on a change of kind — structurally the same approach.

**Conclusion:** The domain layer was clearly inspired by Anthropic's content block array model. It's the more general and extensible design — but the extent is bounded, on purpose: a new content type means a new part type with its `isContentPart` marker in `chat/types.go`, its kind admitted on the right plane in `internal/protocol/kinds.go`, and a new case in each provider's switch. The sealed interface and the plane table task "somewhere you might have to add a case" into a fixed, findable set — a missing one fails the build or a test. OpenAI's flat-field model is the odd one out requiring non-trivial split/merge logic.

## Wire Format Comparison

| Domain Type | OpenAI Wire | Anthropic Wire |
|---|---|---|
| `TextPart` | `content` (top-level field) | `content[]` array: `{type:"text", text:"..."}` |
| `ReasoningPart` | Top-level key named by model.conf `reasoning-field` (same key on send and receive) — `reasoning_content` (default) or `reasoning` (vLLM) | `content[]` array: `{type:"thinking", thinking:"..."}` |
| `ImagePart` | `content[]` array: `{type:"image_url", image_url:{url:"data:image/...;base64,..."}}` | `content[]` array: `{type:"image", source:{type:"base64", media_type:"image/jpeg", data:"..."}}` |
| `AudioPart` | `content[]` array: `{type:"input_audio", input_audio:{data:"UklGRiQ...", format:"wav"}}` | ❌ No audio block exists → `{type:"text"}` placeholder (payload not echoed) |
| `VideoPart` | `content[]` array: `{type:"video_url", video_url:{url:"data:video/...;base64,..."}, fps:2, media_resolution:"default"}` | ❌ No video block exists → `{type:"text"}` placeholder (payload not echoed) |
| `DocumentPart` | ❌ No document block → `{type:"text"}` placeholder naming the file | `content[]` array: `{type:"document", source:{type:"base64", media_type:"application/pdf", data:"..."}}` |
| `ToolInputPart` | `tool_calls[]` (top-level array) | `content[]` array: `{type:"tool_use", id, name, input}` |
| `ToolOutputPart` | Separate message: `{role:"tool", tool_call_id, content}` — `content` is the tool's own text, with `Error: ` prepended when the call failed (see note below). Media inside the result cannot live on this message; it is **promoted** to one follow-up `user` message carrying native media blocks (see note below) | `content[]` array: `{type:"tool_result", tool_use_id, content, is_error}`, **role remapped to "user"**. `content` can be a string or an array of content blocks (text, image, etc.) |

> **Note on OpenAI tool result content format:** a `tool` message carries `role`, `content` (a string) and `tool_call_id`, and nothing else — this API has no `is_error` field for tool results (unlike Anthropic's `tool_result.is_error`, and the Responses API's `function_call_output` has none either), and an unrecognized key is rejected rather than ignored. Failure is therefore marked in the text:
>
> - Success: `<plain text output>`, unwrapped and unescaped
> - Error:   `Error: <error output>` — inline, at the very start of the content
>
> Inline rather than on a line of its own because the text already opens with the tool's own header lines (`Exit Code: 130`, `Command canceled.`), so a separate marker line would stack two headers with the reason second. It costs 7 characters on a failed result and nothing on a successful one; the JSON envelope it replaced (`{"status":…,"data":…}`) cost every result 29 characters plus an escape pass over every newline and quote, for the same one bit.
>
> The trade is honest: this is a prefix convention, not a structural flag. A tool whose output happens to begin with `Error: ` reads as a failure — a much narrower ambiguity than the one the envelope was defending against, and one only failures pay for. The Anthropic provider keeps the native `is_error: true` flag and sends results as unwrapped plain text.
>
> The Responses API's `function_call_output` has no `is_error` field either and uses the same `Error: ` prefix. Its `output` can also be a content-item array (when the result carries media); the marker is then a text item — the first item when it is text, otherwise a leading `{type:"input_text", text:"Error: "}` — so a failed result with media still reads as failed.

> **Note on media inside OpenAI tool results (promotion):** `role:"tool"` accepts only a string, so an `ImagePart`/`AudioPart`/`VideoPart` nested in a `ToolOutputPart` cannot be serialized on its own message. `openAIConvertToolOutputs()` therefore *promotes* it: all tool messages are emitted first, then a single `user` message carries the media as native content blocks (built by the same `openAIMediaBlock()` used for regular messages). The tool message itself keeps a text label that points forward — `"[Image (image/png)] — attached to the next message"` — so the model correlates the label with the attachment instead of concluding the media is unavailable.
>
> Promotion covers image, video, and audio-as-data-URI. Document/PDF and audio-behind-a-remote URL have no Chat Completions block at all, so they remain flattened to a text note stating the content was not delivered, and spawn no promoted message. `openAIMediaBlock()` reports which case applies via its boolean return.

## Protocol state

One field on a part is not content: `ContentPartMeta.State` / `protocol.ContentMeta.State`.
A protocol hands it out with a model part and expects it back on the next
request — an Anthropic thinking block's `signature`, a Gemini part's
`thoughtSignature`, a Responses reasoning item. Two of the three refuse the request
without it (a Gemini function call missing its signature is a 400, and since every
later task re-sends the history, that ends the session rather than one request),
which is why it is history and not decoration.

```go
type ProtocolState struct {
	Protocol string          `json:"protocol"` // a protocol type — protocol.ProtocolTypes
	Data     json.RawMessage `json:"data"`     // that protocol's own encoding; what is stored is sent back byte for byte
}
```

| Protocol | Rides on | `Data` | Without it |
|---|---|---|---|
| `anthropic-messages` | a reasoning part (a `thinking` block's signature; a `redacted_thinking` block's whole body) | `{"kind":"signature"\|"redacted","value":"…"}` | the API refuses a thinking block with no signature; a redacted block is not replayed at all |
| `openai-responses` | a reasoning part (the reasoning item the API returned, `id` and `encrypted_content` with it) | the item with its display channels dropped — `content` removed, `summary` emptied, everything else as issued; the item untouched when it has no complete replay payload | no error: a reasoning item is the server's opaque object and the part's text is its display summary, so the part is left out of the request |
| `google-generate-content` | whichever part the API attached it to — usually a `functionCall`, and any part of a model response may carry one | the signature as a JSON string | the API refuses a function-calling step whose first `functionCall` has none (400); the provider sends its documented placeholder instead |

The field is deliberately protocol-shaped rather than signature-shaped because
each protocol's is a different thing: a signature string in one, a whole item in
another, and a third protocol's will be a third `Protocol` tag.

Rules, all of them checked at a boundary rather than trusted:

- **Only model-produced parts carry state** — `TextPart`, `ReasoningPart` and
  `ToolInputPart`. A user part or a tool result with one is a file load error.
- **One protocol per part.** A part is produced by one model response, so it belongs
  to one protocol's state; a provider reads only its own and ignores the rest, which
  is what makes switching models or protocols mid-session work.
- **State is scoped to its issuer, and the tag names a protocol, not an
  account.** An `openai-responses` item's `encrypted_content` decrypts only for
  the organization and model family that issued it, a `google-generate-content`
  `thoughtSignature` only for its project and model family — and the tag records
  neither. So a state replayed to its own protocol in another account is still
  sent as issued, and the service decides: OpenAI removes a reasoning item whose
  organization, user or model family does not match (the response's
  `input_transformations` says which reason — `organization_mismatch`,
  `model_mismatch`, `end_user_mismatch`, `prefix_mismatch`, `turn_boundary`),
  and an item carried to a different organization has been reported as a 400
  `invalid_encrypted_content`; Gemini omits a mismatched thought and the request
  still succeeds.
- **The file only.** A frame is display, so no frame carries state — an adapter has
  no use for a signature. The `id` argument to `contentPartJSON` is what tells the
  two media apart, and it holds both rules at once: a live history id never reaches
  a file, a signature never reaches a frame.
- **State never repeats the part's text.** State is what the wire needs back and the
  part does not already hold. A signature and a `thoughtSignature` are opaque
  payloads; a Responses reasoning item arrives with the thinking in it twice over —
  `summary` and `content` are the same text the part carries — so the provider keeps
  only the fields the item replays with (`id`, `encrypted_content`, and the rest of
  the item as issued) and drops the display channels. The part stays the one place
  the text is stored.
- **A block whose only content is its state is recorded.** `parts()` drops an empty
  text or reasoning block, and keeps it when it carries state: a signature-only part
  is what a model with reasoning summaries turned off produces.
- **State never affects layout.** It does not reorder a block, renumber a history id,
  or change what a frame shows.

## Receiving (Wire → Domain)

### Example 1: Reasoning only

**OpenAI wire:**
```
Chunk 1: {"choices":[{"delta":{"reasoning_content":"Let me think..."}}]}
Chunk 2: {"choices":[{"delta":{"reasoning_content":" about this"}}]}
```

> On a vLLM endpoint the same two chunks arrive as
> `{"delta":{"reasoning":"Let me think..."}}` — vLLM renamed the key and no
> longer emits `reasoning_content`. The key is therefore declared per
> model.conf entry (`reasoning-field: "reasoning"`); unset means
> `reasoning_content`, and a configured key is read exclusively. Replayed
> reasoning is sent under that same key — one key per deployment, both
> directions.

**Anthropic wire:**
```
event: content_block_start / {"type":"thinking","thinking":""}
event: content_block_delta / {"delta":{"type":"thinking_delta","thinking":"Let me think..."}}
event: content_block_delta / {"delta":{"type":"thinking_delta","thinking":" about this"}}
event: content_block_stop
```

**Domain output (same for both):**
```go
// Stream events:
ReasoningDeltaEvent{Delta: "Let me think..."}
ReasoningDeltaEvent{Delta: " about this"}

// Final content (flat []ContentPart — no Message wrapper):
[]ContentPart{
	&ReasoningPart{
		Text: "Let me think... about this",
	},
}
```

### Example 2: Tool calls only

**OpenAI wire** (args arrive as chunks linked by `index`):
```
Chunk 1: {"choices":[{"delta":{"tool_calls":[
  {"index":0,"id":"call_abc","function":{"name":"read"}}
]}}]}

Chunk 2: {"choices":[{"delta":{"tool_calls":[
  {"index":0,"function":{"arguments":"{\"path\":"}}
]}}]}

Chunk 3: {"choices":[{"delta":{"tool_calls":[
  {"index":0,"function":{"arguments":"\"/tmp/foo\""}}
]}}]}

Chunk 4: {"choices":[{"delta":{"tool_calls":[
  {"index":0,"function":{"arguments":"}"}}
]}}]}
```

**Anthropic wire** (tool call is a block lifecycle):
```
event: content_block_start / {"type":"tool_use","id":"toolu_abc","name":"read"}
event: content_block_delta / {"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}
event: content_block_delta / {"delta":{"type":"input_json_delta","partial_json":"\"/tmp/foo\""}}
event: content_block_delta / {"delta":{"type":"input_json_delta","partial_json":"}"}}
event: content_block_stop
```

**Domain output (same for both):**
```go
// Stream event at name arrival:
ToolInputStartEvent{ID: "call_abc", Name: "read"}

// Stream event at completion (after all args received):
ToolInputPart{
	ID:    "call_abc",
	Name:  "read",
	Input: json.RawMessage(`{"path":"/tmp/foo"}`),
}

// Final content (flat []ContentPart — no Message wrapper):
[]ContentPart{
	&ToolInputPart{
		ID:    "call_abc",
		Name:  "read",
		Input: json.RawMessage(`{"path":"/tmp/foo"}`),
	},
}
```

### Example 3: Reasoning + Tool calls (mixed in same message)

**OpenAI wire** (both fields arrive interleaved, accumulated separately):
```
Chunk 1: {"choices":[{"delta":{"reasoning_content":"Read file"}}]}
Chunk 2: {"choices":[{"delta":{"tool_calls":[
  {"index":0,"id":"call_abc","function":{"name":"read"}}
]}}]}
Chunk 3: {"choices":[{"delta":{"reasoning_content":" to check"}}]}
Chunk 4: {"choices":[{"delta":{"tool_calls":[
  {"index":0,"function":{"arguments":"{\"path\":"}}
]}}]}
Chunk 5: {"choices":[{"delta":{"tool_calls":[
  {"index":0,"function":{"arguments":"\"/tmp/foo\""}}
]}}]}
Chunk 6: {"choices":[{"delta":{"tool_calls":[
  {"index":0,"function":{"arguments":"}"}}
]}}]}
```

**Domain output:**
```go
// Interleaved stream events:
ReasoningDeltaEvent{Delta: "Read file"}
ToolInputStartEvent{ID: "call_abc", Name: "read"}
ReasoningDeltaEvent{Delta: " to check"}
// (no more ReasoningDelta or ToolInputStart — just args accumulating)

ToolInputPart{
	ID:    "call_abc",
	Name:  "read",
	Input: json.RawMessage(`{"path":"/tmp/foo"}`),
}

// Final content — both parts in flat []ContentPart:
[]ContentPart{
	&ReasoningPart{Text: "Read file to check"},
	&ToolInputPart{ID: "call_abc", Name: "read",
		Input: json.RawMessage(`{"path":"/tmp/foo"}`)
	},
}
```

**Why this works:** `openAIStreamState` remembers the identity of each tool call by index — the protocol sends ID and name once and fragments the arguments afterwards — while the argument fragments and the reasoning text travel out as deltas and are accumulated only by `chat.Loop`. Nothing is kept twice, so the two cannot disagree.

## Sending (Domain → Wire)

### Example 4: Message with reasoning + tool calls

**Domain input:**
```go
// Flat []ContentPart — there is no Message wrapper struct
[]ContentPart{
	&ReasoningPart{Text: "Let me read the file"},
	&ToolInputPart{
		ID:    "call_abc",
		Name:  "read",
		Input: json.RawMessage(`{"path":"/tmp/foo"}`),
	},
}
```

**OpenAI wire output** (flat fields):
```json
{
    "role": "assistant",
    "reasoning_content": "Let me read the file",
    "tool_calls": [{
        "id": "call_abc",
        "type": "function",
        "function": {
            "name": "read",
            "arguments": "{\"path\":\"/tmp/foo\"}"
        }
    }]
}
```

**Anthropic wire output** (array of content blocks):
```json
{
    "role": "assistant",
    "content": [
        {"type": "thinking", "thinking": "Let me read the file"},
        {"type": "tool_use", "id": "call_abc", "name": "read",
         "input": {"path": "/tmp/foo"}}
    ]
}
```

### Example 5: Multimodal user message (image + audio + video)

**Domain input:**
```go
// Flat []ContentPart — there is no Message wrapper struct
[]ContentPart{
	&TextPart{Text: "Describe this multimedia"},
	&ImagePart{URI: "data:image/jpeg;base64,/9j/4AAQ..."},
	&AudioPart{URI: "data:audio/wav;base64,UklGR..."},
	&VideoPart{URI: "data:video/mp4;base64,AAAA..."},
}
```

**OpenAI wire output** (content array with typed blocks):
```json
{
    "role": "user",
    "content": [
        {"type": "text", "text": "Describe this multimedia"},
        {"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,/9j/4AAQ..."}},
        {"type": "input_audio", "input_audio": {"data": "UklGRiQ...", "format": "wav"}},
        {"type": "video_url", "video_url": {"url": "data:video/mp4;base64,AAAA..."},
         "fps": 2, "media_resolution": "default"}
    ]
}
```

**Anthropic wire output** (only image survives as a media block):
```json
{
    "role": "user",
    "content": [
        {"type": "text", "text": "Describe this multimedia"},
        {"type": "image", "source": {"type": "base64", "media_type": "image/jpeg", "data": "/9j/4AAQ..."}},
        {"type": "text", "text": "[Unreadable audio (audio/wav): this API has no audio input block, so the content was NOT delivered to you and you have not perceived it. Do not describe or quote it. To inspect it, transcribe it to text (e.g. an available CLI via shell).]"},
        {"type": "text", "text": "[Unreadable video (video/mp4): this API has no video input block, so the content was NOT delivered to you and you have not perceived it. Do not describe or quote it. To inspect it, extract a frame as an image (e.g. ffmpeg via shell).]"}
    ]
}
```

> **Why degrading beats a native block:** an unrecognized block type makes the
> API reject the *whole* request, and the realistic trigger is a model calling
> `read` on a video or audio file (the tool description advertises both),
> not a user attaching media. See docs/providers.md → "Multimodal support
> comparison" for the placeholder wording rationale.

> **Note:** All media content parts store a URI (`data:{mime};base64,...` or `https://...`) in the domain layer. Each provider extracts or passes through the format it needs:
> - OpenAI `image_url` / `video_url`: passes the URI directly as the `url` field
> - OpenAI `input_audio`: parses the data URI to extract raw base64 `data` and `format` from the MIME type; remote URLs are not supported and replaced with a text placeholder
> - Anthropic (image and document only): parses data URIs to extract `media_type` and raw base64 `data`; plain URLs use the `url` source type

### Wire Format Differences (Anthropic vs OpenAI)

| Aspect | OpenAI | Anthropic |
|---|---|---|
| **Message structure** | Flat fields (`content`, `reasoning_content` or `reasoning`, `tool_calls` at top level) | Content is always `[]anthropicContentBlock` array |
| **Tool result role** | `"tool"` | Remapped to `"user"` |
| **Tool call args encoding** | Double-encoded JSON string (`json.Marshal(string(rawMsg))`) | Raw JSON object (`json.RawMessage` directly) |
| **Reasoning** | `"reasoning_content"` (or the configured `reasoning-field`) on an assistant message that has reasoning | A reasoning part becomes a `thinking` block |
| **SSE event format** | Data-only lines, `[DONE]` terminator | Named events (`message_start`, `content_block_start`, etc.) |
| **Tool call arg chunks** | Linked by `index` field across multiple deltas | Grouped by block lifecycle (start → delta → stop) |

## Stream State Machines

Neither state machine holds content. What a provider tracks is which blocks the
wire described, under what identity, and in what order they closed — because that
is the part only the parser can know. The bodies belong to the assembler
("Who accumulates streamed content" in [providers.md](../providers.md)), and a
provider keeping a copy would be a second source for one fact.

### OpenAI: identity by index, plus the ending

```
openAIStreamState {
	toolAccumulators  map[int]*openAIToolAccumulator // tool call index → identity
	usage             chat.Usage
	stopReason        string
}

openAIToolAccumulator {
	id   string // the call's id, as sent
	name string // the function's name
}
```

The accumulator carries no arguments: the fragments go out as
`ToolInputDeltaEvent` and the assembler joins them. What it exists for is the
protocol's one awkwardness — the id and the name arrive once, on the first chunk
of a call, and every later chunk carries neither.

### Anthropic: identity by index, plus the closing order

```
blockAccumulator {
	blockType string // "text" | "thinking" | "tool_use"
	id        string // tool_use id, empty for the other two
	name      string // tool_use name, empty for the other two
	emitted   bool   // a delta has already opened this block's stream
}

anthropicStreamState {
	usage          chat.Usage
	stopReason     string
	blocks         map[int]*blockAccumulator // index → block still open
	pendingCloses  map[int]pendingClose      // a closure, held until the blocks before it are delivered
	started        []int                     // the indices that have opened
	closureEmitted map[int]bool
	sawMessageStop bool                      // the only thing that ends a message
}
```

`pendingClose` is why a closure waits: the server's index order is the record's
order, so delivering a stop on arrival would let block 1 close before block 0 and
record the answer ahead of the thinking that produced it.

Every wire event carries an `index` (start, delta, stop), just like OpenAI's `tool_calls[index]`. Blocks may arrive interleaved — block 1 can start before block 0 finishes. Each block is independently accumulated by index. `content_block_stop(i)` records that block `i` closed and emits no content; closures are delivered in declared index order (a stop arriving early waits for the blocks before it, and `message_stop` releases whatever is left), so the assembler's record follows the index the server named rather than the order its stop events happened to arrive in.

### Block keys: how a history ID finds its content

A block's protocol `index` is a chunk-correlation handle: it says which fragments belong together. It is **not** an identity, and it must never be used as one — the first version of this bound history IDs by position in the array assembled at step end, which quietly assumes `event index == array position`, a thing no provider guarantees. A server whose tool-call indices skipped a number left that tool holding `HistoryID = 0` for the rest of the session, the same value as "never numbered".

Providers therefore name each block, and the name is held by `chat.Loop`'s assembler for the block's whole life:

```
streaming event   Key: "tool:0", Position: 3
        ──▶  assembler block { key, kind, body, histID, position, closed }  ──▶  persisted part
```

`Key` says which block a fragment belongs to; `Position` says where that block sits in the record. Both are per-event, both are the provider's own knowledge: only the parser knows its wire's layout.

Neither travels to the part: they were the join between a streamed block and a separately-assembled part, and once one object holds the content, its ID and its layout, there is nothing left to join. `persisted part` above is the record's entry, and what it carries is content, role, and the ID minted at the block's first byte.

| Provider | Naming | Why |
|----------|--------|-----|
| OpenAI reasoning / text | `"reasoning"` / `"text"` | Flat fields, exactly one builder each, so a per-kind name is unique by construction. |
| OpenAI tool calls | `"tool:<raw SSE index>"` | Same handle the accumulator map uses: present on the first chunk and immutable for the block's life. The call ID is **not** usable — continuation chunks send `id: ""` and some servers reuse one ID across calls, which would move or merge the key mid-stream. |
| Anthropic | `"block:<index>"` | The server declares one shared index space, so the number is given, not invented. A message can hold several thinking or text blocks, so a per-kind string would collide. |

Three rules follow for anyone implementing a provider:

1. `Key` is opaque. It is compared for equality and never ordered, incremented, or used to index a slice. The old `2 + index` arithmetic existed only to fake a position, and faking a position is what broke.
2. A block's key must not change between its first event and its assembly into a part. OpenAI's `"tool:<index>"` is stable precisely because it is fixed before the call ID arrives.
3. A part exists only if its block streamed content under a key. There is no step-end binding step to get wrong, so a provider cannot persist a part the stream never carried, and an unfilled slot cannot become an empty part. (An `Agent` with no `IDs` configured still numbers every block, from a counter it owns; numbering is a property of the assembler a caller drives directly, and it may turn it off there.)

IDs are issued in first-touch order, so they number blocks by arrival, not by record position. See [providers.md](../providers.md) → "Complete-event order" for the obligation that puts on providers, and [tui.md](../tui.md) → "Window Order" for the one place that reads ID magnitude as an order.
