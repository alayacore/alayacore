# Provider-Specific Gotchas

Non-obvious patterns when working with LLM provider implementations.

> **See also:**
> - [data-mapping.md](internal/data-mapping.md) — how the four wire formats map to domain types
> - [tool-input-repair.md](tool-input-repair.md) — how common JSON output errors are repaired at the agent level

## Images too large for an endpoint

An image whose longest side exceeds **4096 px** is shrunk to fit before it is stored or sent. 4096 is the largest side that is safe while a request carries few images: DeepSeek allows 8192 px per side and Anthropic 8000×8000. Both tighten that cap as the request grows — DeepSeek to 4096 once it carries 15 or more images, Anthropic to 2000 once it carries more than 20 — and the fit covers neither, because the cap counts the **request**, not the image. See **What this does not cover** below.

It is a constant rather than a `model.conf` field on purpose: the fit is re-evaluated on every send, so a value that could change between runs would let what the model is shown now differ from what an already-answered task was shown.

The fit runs in two places, and what separates them is the image that cannot be decoded:

| Where | What it does |
|---|---|
| **Ingest** — `agent.runTaskNormal` (user input), `newToolOutput` (tool output) | Shrinks what it can. An image it cannot read is left exactly as it is. |
| **Send** — each provider's `StreamMessages` | Shrinks what it can, and replaces an image it cannot decode with the text note below. |

Ingest shrinks and does nothing else, because the session stores what it is handed. A note written there would replace the user's own attachment in their session and — the echo being made from the fitted part — come back to the adapter as a wall of user text where the attachment's label belongs. The note is the wire's, computed per request, where nothing is written down. The send-time pass is not a duplicate of the ingest one: it is the only implementation of the note, and it keeps a source that forgot to fit from turning into a rejected request.

An image this client cannot decode — webp or heic, which the standard library has no decoder for — becomes a text block:

> `[Unreadable image (image/webp): this client cannot read its dimensions (unsupported image format), so the content was NOT delivered to you and you have not perceived it. Do not describe or quote it. To inspect it, convert it to JPEG or PNG at 4096 px or less (e.g. with an image tool via shell), then read or attach it again.]`

The wording is the substance. A terse `[image too large]` reads to a model as "a result came back", and it will describe media it never received.

### What survives the shrink

| Source | Result |
|---|---|
| **JPEG** | Re-encoded at quality 90. APP1 (EXIF — including the orientation tag a phone writes instead of rotating its pixels) and APP2 (the ICC color profile) are copied **verbatim**; nothing is interpreted, so a consumer that honored them before honors them after. |
| **PNG** | Re-encoded losslessly. |
| **GIF**, longest side ≤ 4096 | **Never re-encoded.** The part comes back untouched — bytes, format and animation alike. |
| **GIF**, longest side > 4096 | A **PNG still of its first frame**; `image.Decode` yields one frame, not a sequence. No endpoint here turns an image block into a frame sequence either — Anthropic documents that it uses only the first frame, and Kimi may decode an animation as video and bill it as one. |
| **GIF whose first frame is smaller than its logical screen** | Passed through untouched. `DecodeConfig` reports the logical screen while `Decode` returns the first frame, so the header calls the image oversized and the decode does not; the frame's offset is not recoverable, so the canvas cannot be rebuilt. An endpoint that measures the screen will still refuse it. |

### What this does not cover

Two limits are left to the endpoints, and both fail the same way: the request is **refused**, and because the image is in the persisted history that every later request re-sends, the refusal repeats — the session cannot recover.

- **The count, not the image.** The tightening above is measured across the whole request, and every request re-sends the history, so an image from an earlier task counts again — and so does one nested in a `tool_result`, which is where a `read` of a screenshot lands. Anthropic refuses a request whose images are over its many-image cap with an `invalid_request_error` naming "many-image requests"; 4096 is over the 2000 that applies past 20 images. The cap moves with the request, one constant cannot express it, and the fit does not try.
- **Bytes, not pixels.** The fit measures dimensions only. Endpoints also cap the encoded size of one image and of the whole body: Anthropic at 10 MB per image (base64; 5 MB on Bedrock and Google Cloud) and 32 MB per request, DeepSeek at 32 MiB per image and 48 MiB per request. An image can be under every dimension limit and still be over these, and nothing in the fit measures bytes.

## OpenAI multimodal content format

All media types (image, audio, video, document) are stored as a **URI** in the domain layer — either a data URI (`data:{mime};base64,...`) or a plain URL (`https://...`). The OpenAI provider transmits them as follows:

| Content Part | OpenAI Wire Format |
|---|---|
| `ImagePart` | `{"type":"image_url","image_url":{"url":"data:image/...;base64,..."}}` |
| `AudioPart` | `{"type":"input_audio","input_audio":{"data":"UklGRiQ...","format":"wav"}}` |
| `VideoPart` | `{"type":"video_url","video_url":{"url":"data:video/...;base64,..."},"fps":2,"media_resolution":"default"}` |
| `DocumentPart` | ❌ No document block — serialized as a text placeholder naming the file |

Key points:
- **Image** and **video** use the `url` field with the URI value (accepts both data URIs and remote URLs).
- **Audio** uses the `data` field with **raw base64 data** (not a data URI) plus a `format` field derived from the MIME type. **Remote URLs are not supported** for audio — if a plain URL is provided it is replaced with a text placeholder.
- **Video** includes additional parameters `fps` and `media_resolution`. They come from the video part itself (`llm.VideoPart.FPS`/`Res`), fixed when the video entered the conversation; `:video-config-set` only sets the default applied to videos ingested afterwards, so changing it never rewrites an earlier block. Unset means this wire's default (`2` and `"default"`). A rate is sent as the part has it — the endpoint's own limits are the endpoint's, and a value it refuses comes back as the endpoint's error.
- **Document** (e.g. PDF) becomes a text placeholder naming the file and MIME type, because OpenAI Chat Completions API has no document content block. It is the one media type that cannot be promoted out of a tool result either — there is no block to attach.

> **Note:** These wire formats are compatible with providers that extend the OpenAI-style API to support multimodal input (e.g. DeepSeek, Qwen, MiniMax, StepFun, Xiaomi MiMo). Standard OpenAI Chat Completions API only supports `image_url` and `input_audio` natively; `video_url` is a non-standard extension.

## Multimodal support comparison

The two tables below compare the Chat Completions and Anthropic wires, which have complementary
multimodal capabilities — neither covers all scenarios. Responses and Gemini take media as their
own sections describe ("Responses API", "Gemini (generateContent)").

The tables below are the **protocol's** limit. A model may take less than its protocol can
carry — a text-only model on an OpenAI-format endpoint is the common case — and says so in
`model.conf`: see [configuration.md](configuration.md#input-modalities-input-modalities).
That declaration only narrows what follows; it cannot add a block the API does not have.

### User / assistant messages

| Media type | OpenAI | Anthropic |
|---|---|---|
| **Image** | ✅ `image_url.url` (DataURI or URL) | ✅ `source.type="base64"` or `"url"` |
| **Audio** | ✅ `input_audio.data` + `format` (DataURI only) | ❌ No such block in the API → degraded to a text placeholder that tells the model it did not hear anything (`anthropicUnsupportedMediaBlock`) |
| **Video** | ✅ `video_url.url` + `fps` + `media_resolution` | ❌ No such block in the API → degraded to a text placeholder, same as audio |
| **Document (PDF)** | ❌ Falls back to text placeholder | ✅ `source.type="base64"` or `"url"` |

> **The URI must be one the server can fetch.** A native media block carries the
> URI verbatim, so only `data:` (which includes its own bytes) and `http(s):` are
> sent. A bare path, a `file:` URI or an empty string is degraded to a text
> placeholder on both providers rather than forwarded — `openAIPromotableURI` on
> either OpenAI path, `anthropicUnretrievableMediaBlock` on Anthropic. Forwarding
> one is not a partial failure: the server rejects the *whole* request, and since
> the part is persisted history, every later task in the session fails the same
> way. Built-in sources never produce such a URI (attachments and `read`
> embed a data URI, an attached URL stays an `http(s)` URL); the gate is what
> keeps a malformed frame from a `--rawio` adapter, or a hand-edited session,
> from poisoning the conversation.

> **Why audio/video degrade instead of failing loudly:** sending an
> `{type:"audio"}` or `{type:"video"}` block is not a partial failure — the API
> rejects the *whole* request. The realistic trigger is not a user attaching a
> clip but a model calling `read` on one, because the tool description
> advertises video and audio support; before this degradation, that model broke
> its own next task. The placeholder text is deliberately explicit that nothing
> was delivered: a bare "[video unsupported]" reads to a model as an ordinary
> tool result, after which it will describe frames it never received. This is a
> workaround to delete, not a policy to maintain — if the API gains the blocks,
> the two cases move back onto `anthropicMediaBlock`.

### Tool results

A `tool` message can only carry a string — that is a hard rule of the Chat
Completions wire format, and it still holds. What changed is that media is no
longer merely described: OpenAI **promotes** it to a follow-up `user` message,
which does accept a content array.

| Capability | OpenAI | Anthropic |
|---|---|---|
| **Nested media in tool result** | ✅ Media is promoted onto one follow-up `user` message, so the model sees the actual pixels/frames/audio rather than a label. Promotable: image (data URI or URL), audio (data URI only), video (data URI or URL) — and only when the URI is `data:` or `http(s)://`. Not promotable → stays text inside the tool message, as a note that names the media type and states the content was **not delivered**: document/PDF (no block type exists), audio behind a remote URL, and any media whose URI the server could not fetch (bare path, `file:`, empty). A bare `[Document (application/pdf)]` would read to the model as "a PDF came back" and it would describe what it never received. | ✅ `tool_result.content` is an array that can contain text, image, document, etc. sub-blocks, recursively serialized via `anthropicPartToBlock`. |
| **Implementation** | `openAIConvertToolOutputs()` collects native blocks via `openAIMediaBlock()`, emits all tool messages first, then appends exactly one `user` message. Inside it, every media-carrying result opens its own text heading naming its `tool_call_id`, so a result that returned several items (an MCP server may) stays attributable without the model counting items per id. The tool message keeps a forward-pointing label (`openAIPromotedMediaLabel()`) so the model does not read `[Image (image/png)]` as "pixels unavailable". | `anthropicPartToBlock()` calls itself recursively for each sub-part in `ToolOutputPart.Output`, producing proper content blocks. |

> ⚠️ **What the Anthropic column describes is what our serializer emits, not
> confirmed server acceptance.** `image` nested in `tool_result` is
> long-standing and exercised in practice; `document` nested in `tool_result`
> is **not verified here**. An unrecognized block type anywhere in the request
> fails the whole request — the exact failure mode audio and video had until
> `anthropic_messages.go` gotcha 3 was introduced. Verify against a live API before
> relying on a tool that returns a PDF.

Three consequences of promotion worth knowing:

- **Emission order is load-bearing.** Every `tool_call` of the preceding
  assistant message must be answered before any other role appears, so all tool
  messages go out first and their media is aggregated into a *single* trailing
  user message. Per-round promotion keeps each promoted message adjacent to the
  round that produced it.
- **Attribution travels as text, per result.** A media block has nowhere to
  carry provenance, so each media-carrying result opens its own text heading
  above its blocks. A single global header listing `tool_call_id`s would be
  ambiguous as soon as one result returns several items (an MCP server may) —
  resolving it needs the model to count items per id across messages, and a
  miscount misattributes media silently, with no error to reveal it.
- **Recomputed every task, but prefix-stable — which is what keeps prompt
  caching intact.** Promotion is a pure function of history, so unlike a
  cached/synthesized message it cannot drift between tasks: the same history
  serializes to the same bytes, and the message sequence of a shorter history
  stays an exact prefix of a longer one, with new content appended after it
  (locked by `TestOpenAIChatCompletionsPromotionIsDeterministicAndPrefixStable` — a property
  that no failure mode would reveal, since only cache hit rates change).
  The promoted media therefore sits inside the cached prefix and is typically
  accounted as cache reads rather than fresh input tokens on caching endpoints
  (provider-dependent; alayacore sets no explicit `cache_control` breakpoint,
  while still parsing `cache_read_input_tokens` into usage). The costs that are
  genuinely repeated are upload bytes and server-side tokenization, plus full
  input pricing on endpoints that do not cache. Nothing in alayacore rewrites an
  *earlier* block any more — a video's `fps`/`media_resolution` is fixed on the
  part when it enters the conversation, so `:video-config-set` cannot invalidate the
  prefix from the point of an existing video. One caveat remains for adoption:
  `video_url` itself is a non-standard extension — so promoting
  video to a strict Chat Completions endpoint can turn a request that
  previously succeeded (media flattened to text) into a 400.

### Key trade-off

```
User message:   OpenAI can send audio/video natively,
                Anthropic can only send image & document.

Tool result:    Both can now deliver media to the model —
                Anthropic nests it in tool_result natively,
                OpenAI promotes it to a follow-up user message.

                The remaining asymmetry is *which* media:
                OpenAI promotes image/audio/video but not PDF;
                Anthropic nests image/PDF but has no audio/video block.
```

## OpenAI tool call chunking

Tool arguments arrive in chunks across multiple delta events:
- First chunk: has `id` and `name`
- Subsequent chunks: `id: ""` but correct `index`
- **Must use `index` (not `id`) to associate chunks** — the provider recalls each call's identity by index (`openAIStreamState.toolAccumulator`) and emits the fragments as `ToolInputDeltaEvent`; `llm.Agent`'s `streamAssembler` joins them
- When sending back in history, arguments must be JSON-string (not raw JSON) — see `openAIConvertToolInputs()`

## Who accumulates streamed content

One place assembles a step: `internal/llm/assemble.go`'s `streamAssembler`, inside `llm.Agent`. Providers decode their wire format and say where each block ended; they hold no content.

That was not the shape until recently, and the reason to insist on it is not tidiness. Three pieces of code used to turn a stream into `[]ContentPart` — one per provider for the path that finished, two more in the agent for the paths that were cut — and none could keep the others in agreement. A differential probe (same body, terminated vs cut) found where the convention failed: a tool call whose arguments had fully streamed was neither executed nor recorded on the cut path, because only the provider's tail produced it, while the adapter had already drawn it from its deltas. Two implementations of one fact reproduce that class of bug indefinitely; one cannot.

Two rules make one assembler possible:

- **Content reaches the record through the delta methods only.** Boundary events (`TextCompleteEvent`, `ReasoningCompleteEvent`, `ToolInputCompleteEvent`) carry a block key and nothing else, and `StepCompleteEvent` carries `Usage` and `StopReason` and nothing else. A provider handed a whole block at once — a buffered final chunk, a non-streaming transport — sends it as one delta and then closes it. So the record cannot be told something the stream did not carry, and the check that used to reject a provider persisting a part it never streamed has nothing left to check: there is no second source to disagree with.
- **The assembler owns each block's history ID**, minting it when the block first appears. A window an adapter builds and the part that gets persisted are two views of one block, not two records to be reconciled.
- **And each tool call's id.** The provider's own id is used as it came; a call it left unnamed — an empty id, or one another call of the same step already holds — is minted one (`streamAssembler.claimCallID`). The id a start event names is therefore the one the adapter is shown, the one the tool runs under and the one history pairs the result by, so a provider that omits the field or repeats a value cannot produce two calls no result can be matched to. A repeated start for one block keeps the id it has: the adapter already holds a window for it.

What stays in the providers is what only they can know: that OpenAI splits tool arguments across chunks whose continuation carries no ID, that `arguments` may be a JSON string or raw JSON (`unquoteToolArg`), that a chunk has no per-field terminator, that Anthropic declares a block index and closes blocks in it.

**Order is still two different things, deliberately.** A block's history ID is fixed by when it *appeared*, which is what the display is keyed by; its place in the record is where the provider *closed* it, which is protocol shape (Anthropic: the declared index; OpenAI: reasoning, content, tool calls). `TestAssemblerNumbersByArrivalAndLaysOutByClose` pins that they are distinct, and
`openai_chat_completions_salvage_parity_test.go` pins the property the old design
only hoped for: the same stream, run finished and run cut, lands the same
history — same parts, same order, same IDs.

The adapter's `pendingTextDeltas` is a third buffer and unrelated to any of this: it exists to batch redraws, is emptied at flush, and holds nothing durable. `--no-delta` changes none of this — it selects which frames the session sends to its adapter, not whether the response streams, so numbering is still arrival-based there (`TestStreamNumbersBlocksAtDeltasEvenWithNoDeltaCallbacks`).

## Complete-event order

`parseStream()` closes the step's blocks after the stream ends (OpenAI has no per-block terminator, so all of them arrive here; Anthropic delivers each as its block closes, in declared index order). The closure order is **not what places blocks in the record** — that is `Position` — and since v26 it does not create or move a TUI window either: a content window is opened by the block's `AX` start frame, written when the block first appears.

### Position: the record's layout, declared with the content

Every content-bearing event carries `Position` (1-based; `0` = not declared) besides its `Key`: where the block belongs in the step's record. The assembler's layout rule is then a single total order used on every path a step can end by:

1. **Declared position**, if the provider named one — the strongest claim, valid whether or not the block ever closed.
2. **Closed before unclosed** — a closure is a weaker form of the same declaration (providers deliver them in declared order).
3. **Close order**, then **arrival order**.

Why the declaration must ride with the content rather than only with the closure: a stream can be cut before any block closes, and for OpenAI that is the *normal* shape (no per-field terminator at all). Before `Position` existed, a cut step's blocks were laid out by arrival — so a server streaming `content` before `reasoning_content`, or an Anthropic message whose `text` delta came before its `thinking` delta, **persisted the answer ahead of the thinking that produced it**, and that array is what gets replayed to the model on the next task and what a reopened session re-lays. Display order can be arrival-based (the user watched it arrive in that order); the file cannot.

| Provider | Declaration | Source of the claim |
|---|---|---|
| Anthropic | `Position = index + 1` on every event | The server announces `content_block_start(index)` before any of the block's content — a fact forwarded, not inferred |
| OpenAI | `1` = reasoning, `2` = content, `3 + tool_calls[].index` = tools | The shape an assistant message has in that protocol; the provider knows it statically, so it declares it on each chunk |
| Test stubs / non-declaring providers | `0` | Falls back to closure then arrival — the pre-`Position` behavior, still deterministic |

`Position` is the record's layout and nothing else: it never renumbers history IDs, which stay arrival-based because they are how the display addresses a block (`TestPositionDoesNotReorderIDs`). A block no one declared for lands after the declared ones; ordering it any other way would invent a slot the protocol never named.

Pinned by `TestDeclaredPositionOrdersBlocksThatNeverClosed`, `TestAnthropicMessagesCutStepStillOrdersByDeclaredIndex` and `TestOpenAIChatCompletionsCutStepRecordsAssistantTurnShape`. Guarded for the future by `TestAnthropicMessagesDeclaresPositionOnEveryContentEvent` and `TestOpenAIChatCompletionsDeclaresPositionOnEveryContentEvent`: each walks a full stream from its provider and fails if ANY content event arrives without a position, or declares two different ones for one block. Without that guard the rule decays the day someone adds a fourth event site — the failure would surface as scrambled order in a saved session, far from the cause.

`TestSessionFileKeepsProtocolOrderForCutStep` (internal/agent) closes the loop at the level that actually matters: a cut stream, through a real task, written by `saveContentToFile`, read back by `loadSession`, asserting the **file** reads thinking-then-answer.

- **historyID numbering.** The assembler hands out a historyID when a block first appears, independent of what the caller registers callbacks for — so IDs number blocks by stream arrival in every mode, `--no-delta` included (measured: identical numbering with and without delta callbacks). Closing a later block first does not reorder the numbering, because numbering was settled while the response streamed.
- **Adapter output.** Adapters render in frame order. The terminal creates a window per block the moment its frame arrives (positions are fixed at creation; `WindowBuffer` only ever appends), and `--plainio` prints content as it streams — measured: `[AT, AR]` → `"Hello!\nuser said hello"`, `[AR, AT]` → `"user said hello\nHello!"`. Emitting out of array order puts the answer above the reasoning it came from.

Both swaps are applied: `ReasoningCompleteEvent` precedes `TextCompleteEvent`, and the tool loop moved below that pair. Measured IDs per block for a `reasoning + text + one tool call` step:

| streamed order | mode | before | after |
|----------------|------|--------|-------|
| reasoning, text, tool | delta (default) | 100 / 101 / 102 ✅ | 100 / 101 / 102 ✅ |
| reasoning, text, tool | `--no-delta` | 102 / 103 / **100** ❌ | 100 / 101 / 102 ✅ |
| tool_calls first | delta | 101 / 102 / **100** ❌ | 101 / 102 / **100** ❌ |

Row 2's numbering did not move because of the frame reorder. It moved because numbering happens at a block's first streamed event whatever the caller's callbacks are, so a block is numbered even when no delta frame is emitted for it — which makes numbering arrival-based in *every* mode, `--no-delta` included (measured identical with and without). The frame reorder is what fixed row 2's *display*: under `--no-delta` the TUI used to create a window from each block's complete frame, so with tools emitted first, `TOOL CALL` landed *above* the `REASONING` that produced it. Since v26 a content window comes from the block's `AX` start frame, written when the block first appears (its first streamed event, whatever the mode), so the display order is the block-open order in `--no-delta` too.

**What the move fixes** (`--no-delta`): no deltas are ever pending in that mode, so `flushPendingDeltas` is a no-op and the TUI's windows come from the frames in the order the stream writes them. With tools emitted first, `TOOL CALL` landed *above* the `REASONING` that produced it while the record listed reasoning, text, tool — and reopening the saved session re-laid the same conversation as reasoning, text, tool, so live and reopened disagreed. `--plainio` printed in the same inverted order. Emission now equals array order, so all three agree.

**What it cannot fix** (row 3): a provider that *streams* its `tool_calls` delta before its reasoning/text deltas takes the tool's ID at that first delta, long before the trailing block runs — reordering the trailing block doesn't reach it.

**Why the record is ordered by kind, not by arrival.** For Anthropic the question does not arise: the server declares a block index, blocks arrive in it, and `anthropicConvertContents` emits content blocks back in array order, so arrival order *is* record order. For OpenAI it is a real choice, and arrival order was rejected because it is not reliably observable. `ChatCompletionStreamResponseDelta` has no notion of a block — `reasoning`, `content` and `tool_calls` are three flat fields that can all be populated in the same chunk, and `handleDelta` walks them in a fixed field order. So "which arrived first" is partly decided by our own handler, not by the model. Recording that as history would be exactly the invented-authority move that produced the bug above. OpenAI instead closes its blocks in the one shape its protocol defines for an assistant message — reasoning, content, tool calls — so the same reply yields the same record however it is transported. One order constraint is hard and unrelated to this: a `ToolInputPart` must precede its `ToolOutputPart`, since `attachToolResults` sequences results by input order (outputs are appended by the agent after execution, never by the provider).

Order *within* the tools is the protocol's, not ours to reinterpret: `closedToolCalls()` sorts by the declared `tool_calls[].index`, so a server that streams index 1 before index 0 still persists `call_first` first, and `attachToolResults` then sequences the results by that same call order. Block keys are `"tool:<index>"`, taken from that same value, so identity and order agree by construction. Nothing here may switch to first-appearance order — that would lay out and number parallel calls by streaming luck instead of by what the model asked for. Pinned by `openai_chat_completions_tool_order_test.go`.

So the remaining residue is OpenAI-only, needs a server to stream against its own message shape, and has never been observed; the code path is confirmed with a synthetic stream. Note also that array order carries no weight on OpenAI's *request* side (`openAIConvertContents` routes parts into separate fields by kind) — it is Anthropic, where the array becomes an ordered block list, where record order decides what the model sees next task. Either way the divergence is not durable: IDs are not saved, and reload renumbers in record order.

**Separately fixed:** an ID no longer depends on a position matching. Blocks are bound by the opaque key they stream under (see [data-mapping.md](internal/data-mapping.md) → "Block keys"), which retired the `2 + index` arithmetic entirely. A server whose tool-call indices skipped a number used to leave that tool holding `HistoryID = 0` for the rest of the session — indistinguishable from "never numbered", invisible, and unresolvable by `:fork`, which looks parts up by ID. It now claims its own ID, and a part naming a block that was never streamed is rejected with an error instead. (The bad value never reached disk: history IDs are not stored in the session file and are re-issued on load — see [architecture.md](architecture.md) → session file format.)

Pinned by `openai_chat_completions_event_order_test.go` (emission order, tools last), `openai_chat_completions_history_id_order_test.go` (ID numbering monotonic with content position; non-contiguous tool indices all get IDs), and `agent_blockkey_test.go` in the llm package (unstreamed block key is an error; no `IDGen` means no numbering to bind).

## Stream termination

Each protocol ends a stream differently, and the difference is load-bearing for what reaches history.

**Anthropic** ends a message with `message_stop`, and that event is the only place this provider emits `StepCompleteEvent`. A body that simply stops — a proxy timeout, an upstream close — therefore yielded no events and no error: `llm.Agent` saw a step that produced nothing, reported the task as a success, and the reasoning and text the user had watched stream in existed only in the display, so they disappeared on save-and-reopen. `parseStream` now tracks whether `message_stop` arrived and, on a clean EOF without it, yields `anthropic-messages stream ended before message_stop`. The error is the point: `llm.Agent`'s failed-step path then contributes the streamed blocks to history (see [step-messages.md](step-messages.md)), so a truncated task is kept *and* known to be truncated. Synthesizing a `StepCompleteEvent` instead was rejected because there would be no stop reason, and a cut connection presented as a normally finished task makes a retry believe the assistant concluded.

**OpenAI** has no terminal event, but it has two terminal *signals*: the `finish_reason` field on the last chunk, and the `[DONE]` sentinel that closes the stream. Neither used to be required — `parseStream` rebuilt the step from its accumulators whenever the body ended, so a proxy timeout or upstream close completed a task with whatever `finish_reason` had arrived, which for a cut stream is none at all, and `llm.Agent` treats only `max_tokens`/`length` as truncation. Measured before the change: a stream with no `[DONE]` returned `err = nil` and persisted its reasoning and text as a concluded answer, so a retry believed the assistant had finished thinking.

`parseStream` now requires **either** signal and errors on a body carrying neither, which puts all four protocols under one rule: a premature end is an error, and the streamed content still reaches history through the failed-step path (see [step-messages.md](step-messages.md)), kept *and* known to be partial.

**Where the error is raised matters as much as raising it.** It replaces the step's *conclusion* only — the per-block complete events are still emitted first, because a block whose arguments arrived in full did complete individually regardless of how the message ended. Reporting the error before them (the first version of this rule) made a cut stream drop the tool call entirely: never executed, never recorded, while the adapter had already drawn it from its deltas. Measured, that version gave `tool ran=0 history=[]` where the terminated stream gave `tool ran=1 history=[call result]` — the same "display holds what history lacks" shape as the ordering bug above, reached from the opposite direction.

Why *either*, not both: each signal alone is a legitimate ending for real endpoints, and demanding the pair would reject them. Measured against this repo's own suite — requiring `finish_reason` specifically fails 12 tests whose bodies close with `[DONE]` and never name a reason (including every tool-call streaming test); requiring `[DONE]` on top of a `finish_reason` fails the ones that end the body after the final chunk. A body with neither is the only shape that cannot be a finished task.

Pinned by `anthropic_messages_stream_termination_test.go` and
`openai_chat_completions_stream_termination_test.go` (each terminal signal
accepted on its own, no signal rejected, and the rejected stream's content
verified to land in history anyway). `openai_chat_completions_salvage_parity_test.go`
pins the stronger property, which is the one that keeps the two independent
assemblers honest: the same body run terminated and run cut must land the *same*
history — same parts, same order, same IDs — and must execute the tool both
times.

## Stream size bound

An SSE event is bounded at 8MB, and the bound is on the **decoded event** — the data accumulated between blank lines — not on a line. The reader is `internal/sse`, shared with the MCP HTTP transport; `internal/llm/providers/sse.go` holds the constant and this package's wording for a bound hit. The same reader bounds one line, which is what keeps a stream that never sends a terminator from growing the buffer instead.

The distinction is the point. SSE lets one event's data span several `data:` lines, so a per-line cap makes the same payload pass or fail depending on how the provider chose to break it up — and that is what the cap used to be: `bufio.Scanner`'s token budget, 1MB. A provider that sent a large tool call atomically (one `data:` line) failed the read; the same call streamed as many small deltas did not. The scanner is gone, so line breaks decide nothing.

8MB is fixed rather than derived from `max-tokens`: it is the memory ceiling, and a ceiling a config value can raise is not a ceiling. Provider output limits are tens of thousands to ~128K tokens — around half a megabyte of text, a few MB at the worst with JSON escaping — so nothing legitimate is rejected, while a misbehaving server is still bounded.

Past the bound the task fails with `SSE event exceeded 8MB — the model may have generated an oversized tool call`, and the reader stays stopped. This is not the EOF case: a pending event at EOF is still drained, so a cleanly truncated stream keeps its last event. A transport error is the other case — a half-read event is refused rather than handed over as if the stream had finished it (see [Stream termination](#stream-termination) above).

The constant tracks what providers can emit, not what is typical. **If a task can ever approach 1MB or more of output, revisit it** — that is the change that would invalidate the number.

## Null arguments in tool call chunks

Some providers emit no-op deltas with `"arguments": null` (JSON literal null):

```json
{
	"choices": [{
		"delta": {
			"tool_calls": [{
				"function": {"arguments": null},
				"id": "",
				"index": 0,
				"type": "function"
			}]
		},
		"index": 0
	}]
}
```

After `json.Unmarshal` into `json.RawMessage`, `args` becomes the 4 bytes `null`. `unquoteToolArg` unmarshals it into a string, which succeeds with an empty string — so the chunk contributes nothing to the accumulated arguments. Without that, a null chunk would corrupt the accumulated JSON (e.g. `{"path": "README.md"}null`), causing tool execution to fail.

`unquoteToolArg` handles three shapes: a JSON-string-encoded fragment (`"{\"path\":...}"` → the inner text, the standard OpenAI form), a raw JSON fragment (`{"path":...}` → passed through as-is, used by some compatible providers), and `null` (→ empty string). `OpenAIChatCompletionsProvider.handleDelta` emits each fragment as a `ToolInputDeltaEvent`, and `llm.Agent`'s `streamAssembler` appends it to the call's arguments.

## One system message on the OpenAI protocols

alayacore carries two system prompts — its own, and the operator's `--system` text — and the Chat
Completions conventions put a system prompt at the front of `messages`, once. They travel as **one
message**, the two texts joined by a blank line (`joinSystemPrompts` in `providers/base.go`). The
Responses API has one `instructions` string instead of a message list, so the same joined text is
sent there.

A server may enforce the Chat Completions shape literally. llama.cpp's Jinja chat templates for the
Qwen3.5 family raise `System message must be at the beginning.` on the second `role: "system"`
message, and every request in that session comes back 500 — permanently, so it outlives the retries
and the conversation cannot recover. Two messages was the shape sent until this rule existed, and it
is not one this wire promises.

`anthropic-messages` and `google-generate-content` are unaffected: Anthropic's `system` field takes
an array of text blocks and Gemini's `systemInstruction` takes an array of parts, so the two halves
still travel separately there, and the interface keeps both parameters for that reason. The joining
is the OpenAI protocols', not the domain layer's.

## `parallel_tool_calls` / `serial-tool-calls`: always sent, on the OpenAI protocols only

`model.conf`'s `serial-tool-calls` reaches the request body of an OpenAI-protocol
endpoint — Chat Completions and Responses alike — as `parallel_tool_calls`, and
it is sent on **every request that carries tools** — there is no configuration
that leaves it out. A default is
not a sufficient answer here: whatever default a deployment holds is invisible
from the client — an omitted field and an explicit `true` arrive as the same
request — so leaving it out would let a server-side setting nobody can read decide
the mode.

The two names run in opposite directions, which is a trap worth stating plainly:
`serial-tool-calls: true` is the same request as `"parallel_tool_calls": false`.
The config is spelled negatively so that omitting it keeps the behavior alayacore
has always had (an omitted key is `false` in this format); the request keeps the
API's own positive name. `providers/openai_chat_completions.go` and
`providers/openai_responses.go` hold
the one `!` each, and no other layer may have one.

Sending it is safe on this protocol because unknown top-level fields are recorded
here as passing unnoticed — see the note under "Common shapes" below, the same
property the `reasoning-*` escape hatch already relies on.

Anthropic's Messages API and Gemini's generateContent define no such field, so
nothing is sent there: doing so would be alayacore inventing a parameter that
protocol has no meaning for.
The setting still reaches an Anthropic or Gemini model, because the half of it
that matters most — running the calls one at a time in the order the model made
them — lives in `llm.Agent`, not in the protocol. See
[tool-execution.md](tool-execution.md#tool-execution-concurrent-or-serial-with-per-tool-confirmation).

One precedence rule worth knowing, because two mechanisms write the same body:
the field is assigned **after** `mergeReasoningConfig`, so a `parallel_tool_calls`
hand-written into `reasoning-0/1/2` is overwritten. The rule is that a setting
alayacore models as a config field is authoritative over the raw-JSON escape
hatch; `max_completion_tokens` already behaves the same way.

## Responses API

`protocol-type: "openai-responses"` speaks `POST /v1/responses`. It is a second
OpenAI wire, not a mode of the first: the input is an item list, a tool call is
its own item, and a tool result carries content items rather than a string.

- **Stateless by construction.** `store: false` is sent on every request, and
  neither `previous_response_id` nor a conversation id is ever used — the
  conversation is this client's, rebuilt from the record each step, exactly as it
  is on the other protocols. The API's default is to store, so the field is
  always present.
- **The reasoning item is the state.** With the server not storing, the only way
  the model's own thinking comes back is the reasoning item it was issued (`id`
  plus `encrypted_content`), sent back on the next request. (`include:
  ["reasoning.encrypted_content"]` is sent with every request; stateless mode now
  returns the field by default, and the API accepts the value for compatibility.)
  The item rides the part as its protocol state (see
  [data-mapping.md](internal/data-mapping.md) → "Protocol state"); a reasoning
  part without one is left out of the request — a reasoning item is the server's
  opaque object, and the API renders reasoning from the item, not from the
  summary text the part holds. Its display channels (`summary`, `content`) are
  the text the part already holds, so the state drops them and the record stores
  the thinking once; an item with no complete replay payload (no `id`, no
  `encrypted_content`) is kept as issued, because there the text is all it has to
  send. The reasoning text the record shows arrives on one of two channels, and
  the first to speak for an item owns it: the summary (`reasoning_summary_text`
  deltas) is what a **request has to ask for** —
  `reasoning: {"summary": "auto"}` — and the raw reasoning text
  (`reasoning_text` deltas) is what some endpoints send instead. Reading both
  would draw the same thinking twice, so one item is drawn once. This is the one
  place where a thinking window can be silent on this protocol and loud on
  Chat Completions and Anthropic: DeepSeek's Chat Completions endpoint returns
  `reasoning_content` unasked, and Anthropic turns thinking on with `thinking`
  in `reasoning_N`, while a Responses request that sets only an effort gets no
  summary text at all. If the `REASONING` window never appears on a Responses
  model, check that `reasoning_N` carries `summary`.
- **The item is the issuer's.** `encrypted_content` decrypts only for the
  organization and compatible model family that issued it. OpenAI removes a
  reasoning item whose organization, user, `safety_identifier`, prefix or model
  family does not match — the response's `input_transformations` names the
  reason — and an item carried to a different organization has been reported as
  a 400 `invalid_encrypted_content`. Earlier-turn reasoning is rendered only
  where `reasoning.context` allows it: `all_turns` on the GPT-5.6 family (its
  default), `current_turn` before it (which renders no earlier turn anyway); set
  it in `reasoning_N` beside the effort.
- **A tool call has two ids.** `id` names the item; `call_id` is the correlation,
  and it is what the `function_call_output` answers. Same rule as Chat
  Completions' `tool_call_id`.
- **Media.** Image (`input_image`), file (`input_file`, base64 as `file_data` or a
  URL as `file_url`) and audio (`input_audio`, a base64 data URL only — a remote
  audio URL is not fetched) have native items. An inline file also carries a
  `filename` derived from the data URI's media type: the API requires it with
  `file_data` (without one it answers 400 `Missing required parameter:
  'input[N].content[M]'`), although the OpenAPI schema's required list names
  only `type`. Pinned by `TestOpenAIResponsesInlineDocumentCarriesTheRequiredFilename`.
  Video has none: it is a reference to an uploaded file or a client-side frame
  read, so it is degraded to a note that says nothing was delivered, as
  Anthropic degrades audio and video. A tool result's media rides the
  `function_call_output`'s own content array — nothing is promoted onto a
  follow-up message the way Chat Completions needs.
- **Termination is an event.** The stream ends with `response.completed`,
  `response.incomplete` or `response.failed`, and a body that stops without one is
  a cut stream (see "Stream termination"). `incomplete` with
  `max_output_tokens` is the truncation Anthropic spells `max_tokens` (Chat
  Completions spells it `length`, Gemini `MAX_TOKENS`); `content_filter` is an
  error; `response.failed` and an `error` event carry the server's message.
- **Usage** is inclusive where the domain's buckets are disjoint:
  `input_tokens` counts the cached tokens and `output_tokens` the reasoning ones,
  so the cached count is subtracted out before it is stored — the same rule
  Gemini uses (see [context-tracking.md](context-tracking.md)).
- **`strict` is stated, not left out.** Omitted, the API picks strict when the
  schema happens to be compatible and non-strict otherwise, so the same
  `model.conf` would go out two different ways depending on a schema's shape.

## Gemini (generateContent)

`protocol-type: "google-generate-content"` speaks
`POST {base-url}/v1beta/models/{model-id}:streamGenerateContent?alt=sse` with the
key in `x-goog-api-key`. `base-url` is the host — the version and the model are
the path this provider builds, which is why the field is an identifier and not a
name.

- **The signature goes back on the part it came on.** A model response may carry
  a `thoughtSignature` on any part, and for function calling on Gemini 3 and
  later it is mandatory: the API refuses a step whose first `functionCall` has
  none (400), and since every later task re-sends the history that would end the
  session rather than one request. It is the part's protocol state — stored on the
  part it arrived on and replayed there, never moved to another part and never
  merged (the API says a merged signature breaks its positional context). A
  `functionCall` with no signature of this protocol's — a session that ran on
  another wire, a file from before the state existed — goes out with
  `skip_thought_signature_validator`, the placeholder the API documents for
  exactly that case. It is a sentinel the server recognizes ("skip validation"),
  not a signature the client invents, and the record never stores it.
- **The signature is the issuer's.** A `thoughtSignature` is compatible only
  with the model family and tier that issued it, and belongs to the Google Cloud
  project it was issued in; a signature from an incompatible model or project is
  *omitted* by the service and the request still succeeds (visible text and tool
  calls are kept), where a truncated or corrupted one is a 400
  (`INVALID_ARGUMENT`). A signature replayed from a different backend (Vertex
  and Antigravity among them) has been reported to answer such a 400 — the
  reason is the issuer's, not the protocol's. They do not expire, and from
  Gemini 3 on they are issued to every thinking response — thinking cannot be
  turned off — while on Gemini 2.5 returning one is optional.
- **The newest exchange is the one validated.** The API checks only the
  function calls after the newest user message that carries ordinary content, so
  a missing signature in older history is not an error. That is also why the
  placeholder is a request-level degradation and not a rewrite of the record:
  switching back to the original protocol replays its own state, and the only
  thing permanently different is what the model answered while degraded.
- **Calls and their results stay in two contents.** Parallel calls are replayed
  as `FC1, FC2` and answered as `FR1, FR2` in one user content; sending
  `FC1, FR1, FC2, FR2` is a 400. The record already holds a step's calls before
  their results — `attachToolResults` appends them — so nothing is reordered
  here, and the converter's job is to keep them apart from ordinary user content.
- **Two roles.** `user` and `model`, nothing else: a tool result is a `user`
  content carrying `functionResponse` parts, and it must be the content directly
  after the model content that asked. `functionResponse.response` is an object, so
  a tool's text is wrapped in one (`{"result": …}`) and a failure is an `error` key
  rather than a flag. A call's `id` is optional on this wire: the empty id travels
  on as it came and the agent's assembler mints one (see "Who accumulates streamed
  content"), which is replayed on the call itself and on the `functionResponse`
  that answers it.
- **No block index.** A chunk's `parts` array restarts at 0, so a part's index is
  not an identity. Blocks are opened by a change of kind — thought text, text,
  function call — which is the only boundary the protocol gives, and the stream
  ends with a `finishReason` rather than a terminal event (see "Stream
  termination").
- **Thinking is nested config.** `thinkingConfig` lives inside `generationConfig`
  beside `maxOutputTokens`, so the user's `reasoning_N` JSON merges into that
  object rather than replacing it — the one place a shallow merge would silently
  drop the output cap (see "Reasoning mode and reasoning fields"). A thought
  part replays with `thought: true`, which is what tells the model it is not an
  answer.
- **Media is inline only.** A `data:` URI becomes an `inlineData` blob. Anything
  else is a text note saying nothing was delivered: this API fetches media only
  from the Files API or Cloud Storage, and this client uploads to neither — a
  plain `https` URL is not fetched for it.
- **A video's own settings travel with it.** `videoMetadata.fps` when the part
  carries a rate, and a per-part `mediaResolution` level (`MEDIA_RESOLUTION_HIGH`)
  for `res: 1`. Both are omitted when the part carries neither, and the API then
  uses its own default — 1 fps, `MEDIA_RESOLUTION_UNSPECIFIED`. The values go out
  as the part has them: the API's range is the API's (`fps` accepts (0, 24], a
  fractional rate included — 0.5 is one frame every two seconds) and a rate it
  refuses comes back as the API's own error, not something this client clamps. A
  video that degrades to a note carries no settings. Per-part `mediaResolution`
  is the API's own Gemini 3 / Gemini 4 feature (and marked experimental there);
  an older model is not documented to act on it, and this client still sends the
  preference.
- **Usage** is inclusive in the same way: `promptTokenCount` counts the cached
  tokens and `candidatesTokenCount` leaves the thought tokens out, so the cached
  count is subtracted and `thoughtsTokenCount` added, which is what puts the
  numbers in the four disjoint buckets the domain adds up.
- **`finishReason`** names the ending: `STOP` is an answer (or a tool call),
  `MAX_TOKENS` and `CONTINUATION` are truncations, and everything else — `SAFETY`,
  `MALFORMED_FUNCTION_CALL`, the blocklist and PII stops — is an error. A blocked
  prompt arrives as a 200 with `promptFeedback.blockReason` and no candidates, and
  is an error too: reporting it as an empty answer would make the agent retry a
  prompt the API refused.

## Reasoning mode and reasoning fields

When reasoning mode is set via `:reasoning-level-set <0|1|2>` (or at startup via `--reasoning-level <0|1|2>`), the provider looks up `reasoning_<level>` from the active model in `model.conf` and **merges that JSON verbatim into the request body**. Top-level keys in the JSON become top-level keys of the request.

This is data-driven: each model carries its own `reasoning-0`, `reasoning-1`, `reasoning-2` blocks describing exactly what thinking-related fields the provider should send. Different provider families have different vocabularies (Anthropic uses `output_config.effort`; OpenAI/DeepSeek use `reasoning_effort`; Qwen3 might use yet another scheme) — the per-model config captures that, so alayacore itself stays provider-agnostic.

When **all** `reasoning-*` blocks are absent from a model entry, **no thinking-related fields appear in the request body** — the server picks its own defaults. This makes the fields purely additive: existing model.conf files keep working.

1. The provider reads `reasoning_<level>` from the active model.
2. It `json.Unmarshal`s the value into `map[string]any` and copies each top-level key into the request body map.
3. Empty/whitespace-only entries are silently skipped — so configuring only some levels is fine; the others fall through to the server default.

Reasoning level itself (`0`/`1`/`2`) drives:
- which `reasoning-*` block is merged into the request body,
- the `R0`/`R1`/`R2` status indicator.

The level is read once, when a request body is built, so `:reasoning-level-set`
is accepted while a task is running: the request already on the wire keeps the
level it was built with, and the task's next request — or the next prompt —
uses the new one. It is a request parameter and nothing else: `messages`,
`tools` and the system prompt do not change, so a level change does not
invalidate a provider's cached prefix — the same prefix-stability the promotion
below relies on.

**On Gemini it does.** That prefix is serialized in a fixed order and the
thinking level is the first thing in it, so switching levels mid-session
invalidates 100% of the cached prefix for every later request in that session
(see "Gemini (generateContent)" below). The knob is the same; what it costs is
not.

### Common shapes

The per-family `reasoning-1` / `reasoning-2` examples are the table in
[configuration.md](configuration.md#reasoning-configuration-reasoning-0--reasoning-1--reasoning-2) —
the home of the `reasoning-*` fields — and are not copied here.

> **Note:** The OpenAI-compatible thinking/reasoning parameters (`thinking`, `reasoning_effort`, `reasoning_content`) are not part of the official OpenAI API standard. They originate from [DeepSeek's thinking mode documentation](https://api-docs.deepseek.com/guides/thinking_mode) and are supported by **DeepSeek**, **GLM**, and **MiniMax**. Other providers silently ignore unknown fields — so a custom `reasoning-*` block for one provider is no harm to another. The response side is no more standard than this: the key carrying reasoning text is configurable (`reasoning-field`) — see below.

### OpenAI-compatible — request examples

When **no `reasoning-*` block is configured for the current level**, the request body contains no thinking-related fields and the server falls back to its own defaults:

```json
{
	"messages": [

		...

		{
			"role": "assistant",
			"tool_calls": [{
				"function": {
					"arguments": "{\"path\":\"/home/wallace/playground/alayacore/go.mod\",\"num-lines\":5}",
					"name": "read"
				},
				"id": "call_ca6eef24512147a6a9dae7bd",
				"index": 0,
				"type": "function"
			}]
		}

		...

	],

	"model": "deepseek-v4-flash"

}
```

When the user configures `reasoning-2: {"thinking":{"type":"enabled"},"reasoning_effort":"xhigh"}` and reasoning level is 2, those keys are merged into the request body:

```json
{
	"messages": [

		...

		{
			"role": "assistant",
			"reasoning_content": "",
			"tool_calls": [{
				"function": {
					"arguments": "{\"path\":\"/home/wallace/playground/alayacore/go.mod\",\"num-lines\":5}",
					"name": "read"
				},
				"id": "call_ca6eef24512147a6a9dae7bd",
				"index": 0,
				"type": "function"
			}]
		}

		...

	],

	"model": "deepseek-v4-flash",

	"thinking": { "type": "enabled" },
	"reasoning_effort": "xhigh"

}
```

### Anthropic-compatible — request examples

With `reasoning-2: {"thinking":{"type":"enabled"},"output_config":{"effort":"max"}}` and reasoning level 2:

```json
{
	"messages": [

		...

		{
			"role": "assistant",
			"content": [
				{
					"thinking": "",
					"type": "thinking"
				},
				{
					"id": "call_ca6eef24512147a6a9dae7bd",
					"input": {
						"num-lines": 5,
						"path": "/home/wallace/playground/alayacore/go.mod"
					},
					"name": "read",
					"type": "tool_use"
				}
			]
		}

		...

	],

	"model": "deepseek-v4-pro",

	"thinking": { "type": "enabled" },
	"output_config": { "effort": "max" }

}
```

### Sending reasoning back in tool-call chains

Some OpenAI-compatible providers (e.g. DeepSeek) return `reasoning_content` in assistant responses. [DeepSeek's thinking-mode documentation](https://api-docs.deepseek.com/guides/thinking_mode) makes whether a later request must carry it back depend on the request: with `tools`, the reasoning of earlier assistant messages should come back and is concatenated into the context; without them it need not be sent, and is ignored if it is.

> for requests carrying the `tools` parameter, the `reasoning_content` must be fully passed back to the API in all subsequent requests … If your code does not correctly pass back `reasoning_content`, the API will return a 400 error.

This agent sends `tools` on every request except one: `--builtin-tools=` with no MCP server contributing a tool leaves the list empty, and an empty list is not sent at all (see [architecture.md](architecture.md) → "Tools"). So every assistant message sends back the reasoning the record holds for it, under the key `reasoning-field` names — `reasoning_content` by default, the spelling DeepSeek expects.

**The field an endpoint has been observed to require is `content`**, not the reasoning key: an assistant message carrying neither `content` nor `tool_calls` is rejected with `Invalid assistant message: content or tool_calls must be set`. That is the shape a stream cut mid-reasoning leaves in history, so it decides whether a resumed task can be sent at all; `openAIConvertContents` answers it with `"content": ""`, pinned by `TestOpenAIChatCompletionsReasoningOnlyAssistantMessageCarriesEmptyContent`.

### Which key carries reasoning (`reasoning-field`)

This is Chat Completions' knob: the reasoning text of a Responses stream arrives
as `reasoning_summary_text` events and its state as the item, so nothing here
applies to `openai-responses` or `anthropic-messages`.

No key for reasoning exists in OpenAI's `ChatCompletionStreamResponseDelta`
schema (only `content`, `role`, `tool_calls`, `function_call`) — every server
that ships reasoning invented one, and the invented names differ:

| Key | Served by |
|---|---|
| `reasoning_content` | DeepSeek (originator), GLM, MiniMax, Qwen/DashScope — **the default here** |
| `reasoning` | vLLM (renamed from `reasoning_content`, old name no longer emitted), OpenRouter (`reasoning_content` is a documented alias of it) |
| `reasoning_details` | OpenRouter — an **array** of typed blocks (`reasoning.summary` / `reasoning.text` / `reasoning.encrypted`), not a string |

The key is **per model.conf entry**, because it is a property of the serving
stack, not of the model: the same deepseek weights answer as
`reasoning_content` on `api.deepseek.com` and as `reasoning` on a self-hosted
vLLM. Declare it explicitly:

```yaml
name: "172.16.9.6:9999 / Local LLM (OpenAI)"
protocol-type: "openai-chat-completions"
base-url: "http://172.16.9.6:9999/v1"
reasoning-field: "reasoning"
```

Rules:

- **Omitted → `reasoning_content`.** Existing configs are unaffected.
- **A configured key is used exclusively.** Nothing is read from any other
  spelling, so a wrong value reads as empty reasoning — see below.
- **A non-string value under the key is ignored.** Pointing
  `reasoning-field` at `reasoning_details` yields no reasoning rather than
  garbage; extracting those blocks needs type-aware parsing, not a name.
- **One field, both directions.** Replayed reasoning in a tool-call chain goes
  out under `reasoning-field` too. A deployment has one vocabulary for one
  concept, so declaring "this endpoint calls it `reasoning`" must not make
  alayacore answer with `reasoning_content`; and `reasoning` is vLLM's own
  canonical input field (`ChatMessage.reasoning`), so the symmetric choice is
  also the non-translated one. There is no separate send-side knob.
  Pinned by `TestOpenAIChatCompletionsReasoningFieldAppliesToSendSide` and
  `TestOpenAIChatCompletionsReasoningKeyCarriesOnlyReasoningTheRecordHas`.

Why the key is configured rather than auto-detected: a guess has no sound
tie-break once a server populates two names at once (OpenRouter does, as
aliases), and a hardcoded candidate list only grows by shipping a new binary —
whereas the model.conf entry already knows which stack it points at.

**The failure mode to watch for:** reasoning disappearing with no error. A
wrong or missing `reasoning-field` produces exactly that — the `REASONING`
window never appears, text streams normally, nothing logs. Check this setting
before suspecting `:reasoning-level-set` itself. See `TestOpenAIChatCompletionsReasoningField`.

### Reasoning in an assistant message

The reasoning the record holds goes out; nothing is invented for a message that has none.

- **OpenAI provider** (`openAIConvertContents`): the reasoning text, under the key above (a message with no reasoning carries no key).
- **Anthropic provider** (`anthropicConvertContents`): a `thinking` block, first in the message, as that API requires (a message with no reasoning carries no block). The signature the API issued for that block goes back on it — the block's protocol state, replayed as received — because the API refuses a thinking block replayed without one (see [data-mapping.md](internal/data-mapping.md) → "Protocol state").
