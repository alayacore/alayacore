# Error Handling

How AlayaCore detects and propagates errors from LLM API providers during streaming responses.

## Overview

Every provider reports why a streaming response ended — a finish reason, a stop reason, or (on Responses, Gemini) a terminal event carrying one. AlayaCore monitors these to detect errors and prevent silent failures — cases where incomplete responses could be processed as if complete, the agent loop stops without explanation, or users see "context: 0" with no error message.

## OpenAI Provider

### Valid Finish Reasons

| Finish Reason | Meaning | Handling |
|---------------|---------|----------|
| `stop` | Normal completion | Process the full message |
| `length` | Hit `max_tokens` limit, response is truncated | **Error** — `ErrResponseTruncated` |
| `tool_calls` | Model wants to call tools | Execute tools and continue |
| `""` (empty) | Still streaming | Continue processing |

### Error Finish Reasons

| Finish Reason | Meaning | Handling |
|---------------|---------|----------|
| `content_filter` | Content blocked by safety filters | **Error** — `"content blocked by safety filter"` |
| Any other value | Unknown reason | **Error** — `"stream finished with unexpected reason: ..."` |

### Implementation

`internal/chat/providers/openai_chat_completions.go` → `checkFinishReason`, which
`handleEvent` calls for every choice in the chunk:

```go
func (p *OpenAIChatCompletionsProvider) checkFinishReason(reason string) (bool, error) {
	if reason == "content_filter" {
		return false, fmt.Errorf("content blocked by safety filter")
	}
	if reason != "" && reason != "stop" && reason != "length" && reason != "tool_calls" {
		return false, fmt.Errorf("stream finished with unexpected reason: %s", reason)
	}
	return true, nil
}
```

## Anthropic Provider

### Valid Stop Reasons

| Stop Reason | Meaning | Handling |
|-------------|---------|----------|
| `end_turn` | Natural stopping point | Normal completion |
| `max_tokens` | Hit token limit | **Error** — `ErrResponseTruncated` |
| `stop_sequence` | Hit custom stop sequence | Valid |
| `tool_use` | Tool call complete | Execute tool and continue |
| `pause_turn` | Server-side extended task | Valid — part of extended flow |

### Error Stop Reasons

| Stop Reason | Meaning | Handling |
|-------------|---------|----------|
| `refusal` | Model refused (content policy) | **Error** — `"model refused to respond: content policy violation"` |
| Any other value | Unknown reason | **Error** — `"stream finished with unexpected stop reason: ..."` |

### Implementation

`internal/chat/providers/anthropic_messages.go` → `handleStopReason`. It reports
through the stream's `yield` rather than returning the error, because the
provider's job is to end the stream, and the boolean says whether to keep read
it:

```go
func (p *AnthropicMessagesProvider) handleStopReason(stopReason string, yield func(chat.StreamEvent, error) bool, state *anthropicStreamState) bool {
	if stopReason == "" {
		return true
	}
	if stopReason == "refusal" {
		yield(nil, fmt.Errorf("model refused to respond: content policy violation"))
		return false
	}
	valid := stopReason == "end_turn" || stopReason == stopReasonMaxTokens ||
		stopReason == "stop_sequence" || stopReason == stopReasonToolUse || stopReason == "pause_turn"
	if !valid {
		yield(nil, fmt.Errorf("stream finished with unexpected stop reason: %s", stopReason))
		return false
	}
	state.setStopReason(stopReason)
	return true
}
```

## Responses Provider

The ending arrives as one of three terminal events, and a stream that ends without
any of them is a cut stream — an error, not an empty answer.

| Terminal | Meaning | Handling |
|---|---|---|
| `response.completed` | Finished (`status: completed`) | Normal completion (`tool_use` when the output carried function calls) |
| `response.incomplete` → `max_output_tokens` | Hit the output cap | **Error** — `ErrResponseTruncated` (the provider reports `max_tokens`) |
| `response.incomplete` → `content_filter` | Content blocked | **Error** — `"content blocked by safety filter"` |
| `response.incomplete` → anything else | Unknown reason | **Error** — `"openai-responses: response incomplete: ..."` |
| `response.failed` | Server-reported failure | **Error** — `"openai-responses: <error.message>"` |
| `error` event | Mid-stream failure | **Error** — `"API error: <message>"` |
| no terminal event | The body stopped | **Error** — `"openai-responses stream ended before a terminal event"` |

`internal/chat/providers/openai_responses.go` → `handleTerminal`, `handleErrorEvent`,
`parseStream`.

## Gemini Provider

The ending is a `finishReason` on the candidate's last chunk, plus a
`promptFeedback.blockReason` for a prompt the API refused before generating —
which comes back as a 200 with no candidates and is an error, never an empty
answer.

| Finish reason | Meaning | Handling |
|---|---|---|
| `STOP` | Finished | Normal completion (`tool_use` when the response carried function calls) |
| `MAX_TOKENS` | Hit the output cap | **Error** — `ErrResponseTruncated` (the provider reports `max_tokens`) |
| `CONTINUATION` | Output cap reached, continuation offered | **Error** — `ErrResponseTruncated`; this client does not follow the continuation token |
| `SAFETY`, `RECITATION`, `BLOCKLIST`, `PROHIBITED_CONTENT`, `SPII`, `MALFORMED_FUNCTION_CALL`, … any other value | Stopped for a reason that is not an answer | **Error** — `"google-generate-content: response ended with finish reason <reason>"` |
| `promptFeedback.blockReason` | The prompt itself was blocked | **Error** — `"prompt blocked by safety filter: <reason>"` |
| no finish reason at all | The body stopped | **Error** — `"google-generate-content stream ended before a finish reason"` |

`internal/chat/providers/google_generate_content.go` → `googleGenerateContentStopReason`, `handleChunk`,
`parseStream`.

## Error Propagation

### Provider-level errors (content filter, refusal, unknown reasons)

1. The provider's parse tree records the failure and sends it down the stream as a result carrying the error
2. The agent's loop in `streamEvents` classifies it — re-send if nothing was recorded, cut if the step had already delivered content
3. The agent loop terminates and returns the error to the caller
4. The UI displays the error message to the user

### Agent-level errors (truncation, max steps)

Truncation (`max_tokens` / `length`) is **not** an error at the provider level — the response is valid, just incomplete. The provider includes the stop reason in `StepCompleteEvent.StopReason`.

The agent detects truncation in `streamEvents` and checks for it in `Agent.Run`, which stops the walk and returns `ErrResponseTruncated`. Partial messages are still included in the `RunResult` so the caller can inspect what was generated before the cutoff.

```go
// In streamEvents:
case StepCompleteEvent:
	out.usage = e.Usage
	out.contents = assembler.parts()
	completed = true
	if e.StopReason == "max_tokens" || e.StopReason == "length" {
		out.truncated = true
	}
```

### Session-level errors (persistence, summarization)

Failures that put the conversation at risk are reported to the adapter as
SM system errors (`type: "error"`) — the same channel as task failures,
so adapters treat them consistently (e.g. terseio sets exit code 1):

- **Auto-save** — writing the session file when a task ends (success or failure — including after a failed step) failed (`Auto-save failed: ...`)
- **Pre-summarize backup** — the timestamped backup written before auto-summarization failed (`Failed to create pre-summarize backup: ...`); without it the original conversation is unrecoverable after summarization
- **Auto-summarization** — the summarization LLM call failed (`Auto-summarization failed: ...`). A reply with no summary text is asked once more before it is reported (see [context-tracking.md](context-tracking.md#when-the-model-writes-no-summary-text)); a retry that also writes no text arrives here. The task ends rather than continuing on the uncompressed history: the request that would follow is the one the threshold exists to prevent, and where the provider enforces `prompt + max-tokens` it is that request the user sees rejected a step later, with no mention of the summarize that failed to prevent it. This arrives at the start of a task or part-way through one (see [context-tracking.md](context-tracking.md)).

## Automatic Retry of Transient Failures

A provider that is rate-limiting (429), overloaded (529), or briefly unavailable
(any 5xx) is retried automatically before the task is allowed to fail. So is an
attempt that delivered nothing: a connection that failed before any
response (a timeout, a reset, an EOF where the response should have been —
`Post "...": EOF`, which is what a local server leaves behind when it is killed
mid-request, or an intermediary that drops the connection) and a stream that
ended with an error before it recorded anything. A transient failure therefore
stays invisible unless it outlives the retry budget.

**Why the ambiguity does not stop the retry.** That last class is ambiguous: the
provider may have generated — and billed — the answer before the response was
lost. Withholding the retry does not buy those tokens back. The user's only
alternative is [`:continue`](#continue), and because a step that delivered
nothing contributes nothing to the history, `:continue` re-sends the **identical**
request — the same tokens, plus a human, plus a wait (`:continue` is never
cheaper: past the auto-summarize threshold it summarizes first). So the ambiguity
is a reason to keep the retry bounded, visible and interruptible, not a reason to
skip it.

**Where.** `chat.Loop.sendWithRetry` (`internal/chat/loop.go`) re-sends a step's
**attempt** — its request *and* its stream — as one unit, and the safety argument
is a single condition: the attempt delivered nothing — no block was opened, so the
adapter was told nothing, no history ID was minted and nothing entered history.
Re-sending is therefore idempotent: it cannot duplicate content, re-run a tool
whose side effects already happened, or pollute history.

Two failures meet that condition, and both are re-sent. One is a request that
failed inside `Provider.StreamMessages`, before anything could stream. The other
is a stream that ended with an error **before it recorded anything** — a 200 whose
body stopped, a gateway that answered with nothing usable, an in-band error as the
opening message — where no block was opened, so the step's record is empty and the
adapter has seen nothing. That second case is retried by construction, not by
classification: a stream failure never arrives inside a `*url.Error` and carries
no status, so `IsRetryable` could only ever say no (`streamBreakError` is what
tells the loop the record was empty). The price is the one already accepted
elsewhere: a permanent in-band error — an `invalid_request` the provider sends as
its opening message — spends the budget before it is reported, where a wrong port
spends it too.

The condition is asked of the **record**, not of the event count, and the
difference is not academic: a provider is free to declare the end of blocks it
never opened before it reports the error. OpenAI closes all three — reasoning,
text, tool calls — so that a body which simply stops is not mistaken for a step
that finished; those boundaries open no block, mint no history ID and reach no
callback. Counting events looked equivalent and left that shape unreported and
un-retried; `streamAssembler.empty` is what answers the question. The gate is
deliberately conservative where the two directions differ: under `--no-delta` a
block can hold text the adapter was never sent, but the record already has it, so
a re-send would duplicate it in history — nothing to gain, so nothing is re-sent.

An error that arrives once a block has been opened is never re-sent: content the
user already watched stream in cannot be taken back, so a second request would
duplicate it. It is **resumed** instead — see
[A Cut Stream Is Resumed, Not Re-sent](#a-cut-stream-is-resumed-not-re-sent).

**Classification is structural, not a string match.** The provider returns a
typed `*chat.APIError` (`internal/chat/retry.go`) carrying the HTTP status and the
parsed `Retry-After` hint; `chat.IsRetryable` decides from those. A status is
decided by its class, and only the exceptions are written down. 5xx is the server
failing to fulfill a valid request, so it is re-sent unless the code names a
permanent condition: 501/505, a decision a retry answers identically, and
525/526, a TLS misconfiguration no retry turns into a good certificate. That
covers an unregistered code too — a gateway's own 550 is re-sent as the 500 it
stands for, which RFC 9110 §15 requires of a client anyway — and it is why
Cloudflare's 520–524 need no rule of their own. 4xx is the request's own fault and
is the other way round: re-sent only where the code itself says "ask again" —
408, 425, 429. The price is the one the transport rule below already names: a 5xx
that names a permanent condition spends the budget — three notices, about seven
seconds — instead of failing once, exactly as a wrong port does. A `Retry-After`
on any of them — 425 is the usual carrier — wins over the backoff, so the wait is
the server's, not ours.

A transport failure carries no decision at all, so it is decided by the one
question that matters — could a second attempt get a different answer? — and the
default is **yes** (`transportFailed`, same file). That default is deliberate.
The vocabulary for "the answer is not here" is open: kernels, resolvers, proxies,
gateways and intermediaries each have their own, and the last three fixes each
added a shape the previous classification had missed (`io.EOF`, then
`net.ErrClosed`, then `ECONNREFUSED`). Enumerating it is a treadmill. What a retry
cannot change is closed and small, so that is what gets written down: a
certificate that does not verify, an https URL answered by a plain-HTTP server,
and a name that does not resolve — plus anything that never reached the transport
at all, which is structural to detect because `http.Client` wraps everything it
returns in `*url.Error`. The price is stated once: a wrong port costs the
budget — three notices, about seven seconds — and a host that never answers
costs the same three notices at 30s apiece, about two minutes. That is the
accepted price of a local model server: from the client, one that is restarting
and one that is gone look exactly alike.

A cancellation is never retried, and one that beats its own connection error is
reported as the cancellation (no notice) — including on the last attempt, where
the budget has already run out: what the user did outranks the transport error the
budget happened to end on.

A deadline is not in that list, because the error cannot say whose it was. net's
`errTimeout` — the `i/o timeout` of a connect nobody answered — reports
`Is(context.DeadlineExceeded)` whatever set the deadline, so refusing the name
refuses the dialer's own deadline as well, and that is what a model server that
stopped answering produces: the field's `dial tcp 192.168.3.233:9999: i/o timeout`
was read as "the caller gave up" — `provider connection failed — retrying in 1s
(retry 1/3)`, then the timeout, and no second retry.
Whose deadline it was is a fact about the context, so the context is asked, by
the layer that holds it: `sendWithRetry` checks `ctx.Err()` before it classifies,
and a caller that gave up is reported as the cancellation. What reaches the
classifier is then an attempt that got no answer — re-sent like any transport
failure, which now covers a resolver that timed out and a per-attempt deadline
inside the request — or a bare `context.DeadlineExceeded`, refused because it
never reached the transport.

One shape still needs the argument spelled out, because its name says the
opposite. `net.ErrClosed` means a socket was written to after it was closed, and
on this path it is **not** "we closed it on purpose". The closers reachable here
are `net/http`'s read half, reacting to a peer that has gone, and the request's
own context ending — and the second is reported as the cancellation, not as this
shape. A peer that leaves while the body is still going out is reported in
whichever costume wins the race: if the body fit in the kernel's buffers the
write is already over, and the missing response arrives as a bare `EOF`; if it
did not, the read half notices the peer first, closes the connection underneath
the writer, and the write reports `readfrom tcp …: write tcp …: use of closed
network connection`. One peer event, two costumes, decided by how long the write
stays in flight — that is, by the size of the request. The earlier report was
the `EOF` costume; this one is a summarize, the largest body the program sends
(`Auto-summarization failed: provider stream failed: failed to send request:
Post "…": readfrom tcp …: … use of closed network connection`).

**Timing.** `Retry-After` wins when the server sent one; otherwise exponential
backoff (1s, 2s, 4s…), both capped. Retries are bounded (`maxRetries`), so a
persistent failure cannot loop forever. The wait is a `select` on the context,
so `:cancel` interrupts a backoff immediately.

**Visibility.** Each retry is announced **before** the wait through
the `Retrying` event, which the session turns into an SM `notice` (not an
`error` — the task has not failed):

```
provider rate limited the request (status 429) — retrying in 1s (retry 1/3)
provider connection failed — retrying in 1s (retry 1/3)
provider stream ended early — retrying in 1s (retry 1/3)
provider stream was cut off — retrying in 1s (retry 1/3)
provider answered nothing — retrying in 1s (retry 1/3)
```

If every retry is exhausted, the ordinary failed-step path reports the final
failure as it always has. Because the retry lives in the agent layer
(`internal/chat`), all four adapters inherit it. The last line is the one the
next section is about.

### A Step That Answered Nothing

A provider can report a step as finished and have nothing in it. The loop ends a
task when a step carries no tool call, and such a step carries none — so without
this rule the task landed as a **success** with no content, no error and nothing
to diagnose. That is what a local model server that is switched off looks like
from here: it answers 200 with an empty message instead of refusing the
connection, and the task simply ended.

Answering is **text or a tool call**. Reasoning alone is not an answer: it says
what the model thought, not what it told the user, and an assistant message
carrying neither `content` nor `tool_calls` is the shape providers reject
(`Invalid assistant message: content or tool_calls must be set` — see
`openai_chat_completions_reasoning_only_test.go`). Both shapes are one failure, `chat.ErrNoAnswer`,
and both are **resumed** ([A Cut Stream Is Resumed, Not Re-sent](#a-cut-stream-is-resumed-not-re-sent)),
because a model that answered nothing is a hiccup far more often than a verdict:
a server reloading its model, a generation dropped by the slot, an immediate EOS
from a quantized sample. A user is not sitting there to type `:continue`, so the
task survives the hiccup or the failure is reported — it is not handed back.

What separates the two shapes is not the error but the **next request**, and that
is a fact about the history, not about the answer:

| The step | Continuation |
|---|---|
| recorded nothing at all | the identical request again: nothing ends on an assistant part, so the caller's rule adds nothing |
| recorded reasoning, no answer | the request plus `Continue`: a request may not end on an assistant message |

What the continuation carries is the caller's, because the history is — and it is the
same rule `:continue` follows (`Session.stepUserParts`), not a second copy of it. So
there is one value and one recovery, and a caller without that hook is not resumed:
it gets `chat.ErrNoAnswer` and answers it its own way, which for a summarize is its
"ask once more" ([context-tracking.md](context-tracking.md#when-the-model-writes-no-summary-text)).

The check sits where the step's record is built, not at the loop's "no tool call
means done" test, so a step that answered nothing never becomes a step: no stats,
no step-finish, no usage counted. **Truncation is decided first**: a reply that
stopped on `length` reports `ErrResponseTruncated`, because that names why it
stopped and outranks its having no answer. The budget is the same `maxRetries`
consecutive resumes a cut stream gets, and when it is spent the task fails with
`provider answered nothing` — the sentence the notices already used.

### A Cut Stream Is Resumed, Not Re-sent

A stream can also die **after** it delivered something: a 200 whose body stopped
in the middle of an answer, a connection reset between two blocks, an in-band
error that arrived after the model had already started writing — `unexpected EOF`
on screen, mid-reasoning. The attempt's record is no longer empty, so it cannot be
re-sent: the content the user watched is on screen and in history. It is not thrown
away either. The step is **resumed**: what streamed stays, and the model is asked
to carry on from it.

That is the move `:continue` makes, so the choice needs no classification: the
argument is the one the section above already made for the ambiguous failure
before the response — the user's only alternative is `:continue`, so the automatic
move is that same request minus the human and minus the wait. A stream failure
carries no status and never arrives inside a `*url.Error`, so `IsRetryable` could
only ever answer the wrong question here; `streamCutError`
(`internal/chat/retry.go`) is what tells the loop the record was *not* empty, which
is the one fact the answer turns on. Both markers come from the same place —
`streamEvents`, where the stream's own error arrives — so a failure that is this
program's own (an adapter write that failed, a tool pairing defect, a panic) is
never resumed: asking the model again repairs none of them.

**How a continuation is made whole.** A resume is a new step, and its request is
the history that now holds the salvage — which ends on what the model had already
said. It cannot end there: Anthropic rejects a request whose last message is an
assistant one (that shape is prefill, and its current models answer 400), and on a
model that still accepts one it means "keep writing this message" — not "carry on
with the task", which is what a resume asks. So the request gets a trailing user
part, the same one a compaction gets: `stepUserParts` appends the synthetic
`Continue` at the step boundary, numbered and echoed like any other part added
there, so the window the adapter shows and the part history keeps are the same
block. That is why a resume needs a walk with a boundary
(`chat.Prepare`): a summarize passes none, cannot make its next request
well-formed, and keeps its existing retry instead. One consequence is visible and
intended: a `USER` window reading `Continue` appears in the transcript — exactly
what the user would have typed — which is why the wait before it is announced (the
last line of the notices above).

**Not every error after content is a cut.** An error that arrives *after* the
step's terminal event (`StepCompleteEvent`) is about the bytes that follow the
answer, not about the answer: the provider said the step was over, so the step
lands and the task carries on. Ending the task there would put a complete answer
behind an error whose only recovery is `:continue` — a request to continue an
answer the model already finished — and dropping the epilogue hides nothing: if
the connection really is gone, the next step's request reports it, with a notice
and a retry.

**What the salvage keeps, and what it drops.** The reasoning and text that
streamed, plus every tool call whose result actually arrived — the pairs whose
side effects happened. A call whose arguments never completed, or whose result
never came back, is left out: a `tool_use` without its `tool_result` is a request
the next step cannot build. The model may therefore re-issue such a call, and a
tool that had already begun its work may run twice — the exposure `:continue` has
always had, unchanged by being automatic.

Dropping it from history does not leave it on screen, either: the step settles
every tool window it opened and left without a result as it ends, so a call cut
off mid-arguments turns ✗ with `tool call did not complete` instead of spinning
until the task ends — the spinner stops turning before the resume is even
announced, which is the same settlement a canceled confirmation or a panicking
tool gets (`chat.settleUnansweredToolCalls`, and
[tui.md](tui.md#tool-status-indicator) for what the window shows and which line
it names — a step a person stopped says so).

**Bounds.** The resume budget is `maxRetries` consecutive resumes, cleared by a
step that lands, so a long task that loses the network once every few steps is not
penalized for it. A continuation is also a step, and spends the step budget as
one: a task on its last `--max-steps` step reports the stream's own error, not a
maximum it never reached. The wait is the ordinary backoff, interruptible, so
`:cancel` ends it immediately. When the budget is spent the task fails in the
provider's own words.

**What this does not cover.** A connection that goes silent — established,
request delivered, then no bytes and no FIN/RST — has no client-side deadline,
and that is deliberate: any "wait for the response header" limit is a guess, and
a wrong guess fails a request the provider had already generated (and billed) in
exactly the deployments nobody tests — the big model on the slow box. The gap is
also narrower than it sounds. `DefaultTransport` already bounds connect (a 30s
dialer), the TLS handshake (10s) and idle reuse (90s), and a peer whose kernel
died with our bytes in flight gives up once its retransmit budget runs out,
surfacing as a timeout — which *is* retried, above. What remains is a peer whose
kernel answers while its application never does: rare, visible in that server's
own logs, and `:cancel` ends it. Should it ever become necessary, the shape that
cannot misfire is an opt-in limit (0 = off) or a notify-only watchdog that
reports the silence without failing the request; `http.Client.Timeout` is the
one thing not to reach for, since it cuts a long generation mid-answer.

**It costs a request, not the session.** A connection carrying a request is
never returned to the idle pool, so the next request cannot inherit a hang; and
a connection that dies while idle is reaped by `IdleConnTimeout`. The worst case
is one hung request per dead idle connection in the pool, each of which `:cancel`
ends locally. That is the whole reason this program speaks HTTP/1.1 only
(`internal/httpx`), in both places the protocol is decided: `Protocols` and the
ALPN list the handshake offers. Miss the second and the client advertises `h2`,
is handed an HTTP/2 connection, and fails its first request with `malformed
HTTP response` or a bare `EOF`. Under HTTP/2 every request to a host shares one
connection, so the same silence would take every later request with it — the
writes still succeeding, the reads never returning, no error to retry on — and
nothing short of a restart would recover the session. A proxy is not an
exception to any of this: `internal/chat/providers/proxy.go` starts from that
same transport and
changes only how the endpoint is reached, and the SOCKS5 branch, the one place
the dial function itself must be replaced, dials the proxy with
`DefaultTransport`'s own dial function rather than with numbers of its own.

## Error Recovery

When an error occurs during prompt processing, the prompt **fails** instead of
continuing. That is what remains once the automatic handling above has been tried
and its budget spent: a rate limit or a dead connection is re-sent, a stream cut
mid-answer is resumed, and only what outlives both reaches the user as a failure.

Errors include:
- **Provider errors** — network failure, API error, content filter, refusal
- **Max steps exceeded** — agent loop hit `--max-steps` limit without final response (error: `"agent loop exceeded maximum steps"`)
- **Response truncated** — model hit output token limit (error: `"response truncated: hit output token limit"`)

### Recovery

The user can:
- `:continue` — retry the last prompt
- `:model-set` — switch to a different model, then `:continue`
- Type a new prompt — sent as a new user message; if a task is still running, it is spliced into that task at its next step boundary instead (see [architecture.md](architecture.md#steering--a-prompt-that-arrives-mid-task))

The session is idle as soon as a task fails, which is what makes the two commands
above usable: a failed task does **not** start anything on its own. Anything the
user had steered into it — never delivered, because the task did not land — is
discarded, with a `steering` message (phase `dropped`, reason `failed`) saying so; retyping it is the user's call. That is
the one place the session drops input, and it is never silent.

### `:continue`

`:continue` runs in a separate goroutine — it can be canceled with `:cancel` while the LLM call is in progress. It resends the last prompt to the LLM, appending the synthetic `Continue` when the last message is the assistant's — the tail a cut stream leaves behind, and the part the automatic continuation is named for. See [commands.md](commands.md) for details.

No queue management needed.

## Testing

Error handling is tested in `internal/chat/providers/openai_chat_completions_test.go`
and `internal/chat/providers/anthropic_messages_test.go`:

| Test | Verifies |
|------|----------|
| `TestOpenAIChatCompletionsNetworkError` | Unexpected finish reasons trigger error |
| `TestOpenAIChatCompletionsContentFilter` | `content_filter` triggers error |
| `TestOpenAIChatCompletionsLengthFinishReason` | `length` doesn't trigger provider error, `StopReason` is populated |
| `TestAnthropicMessagesRefusalStopReason` | `refusal` triggers error |
| `TestAnthropicMessagesUnknownStopReason` | Unknown stop reasons trigger error |
| `TestAnthropicMessagesValidStopReasons` | All valid reasons don't trigger errors, `StopReason` is populated |

Max steps and truncation behavior is tested in `internal/chat/loop_maxsteps_test.go`:

| Test | Verifies |
|------|----------|
| `TestAgentMaxStepsExceeded` | Agent returns `ErrMaxStepsExceeded` after reaching limit, with accumulated messages |
| `TestAgentCompletesWithinMaxSteps` | Agent completes normally when final response arrives before limit |
| `TestAgentTruncatedMaxTokens` | Agent returns `ErrResponseTruncated` for `max_tokens`, partial messages preserved |
| `TestAgentTruncatedLength` | Agent returns `ErrResponseTruncated` for `length`, partial messages preserved |
| `TestAgentNoTruncationOnEndTurn` | Agent does not return `ErrResponseTruncated` for `end_turn` |

Automatic retry is tested in `internal/chat/retry_test.go`,
`internal/chat/loop_retry_test.go`, and
`internal/chat/providers/base_retry_test.go`, the edges where a stream stops in
`internal/chat/loop_salvage_test.go`, and the session's half of the resume — the
`Continue` part, its numbering and echo — in
`internal/session/session_task_test.go`:

| Test | Verifies |
|------|----------|
| `TestIsRetryable` | The class rule on both sides: an unregistered 5xx (550, 599, 511) is re-sent, 501/505/525/526 are not, and 4xx only where the code itself asks again; a cancel is never retried; a deadline is decided by where it came from — the transport's dial or resolver deadline is re-sent, a bare sentinel is not; a transport failure is retried, including an errno the classifier does not name, while a bad certificate, an https URL answered by plain HTTP, a name that does not resolve and an error that never reached the transport are not |
| `TestRetryReason` | The user-facing notice text: 425, 429, the gateway family, 529, the class's generic wording for an unregistered 5xx, the one wording every connection failure shares, and the two stream failures — ended early (nothing recorded) and was cut off (a cut step being resumed) |
| `TestRetryDelay` | Exponential backoff, `Retry-After` wins, both capped (no overflow) |
| `TestAgentRetriesTransientThenSucceeds` | 429 then 503 then success: 3 calls, 2 notices with correct numbering |
| `TestAgentRetriesConnectionFailure` | `failed to send request: Post "...": EOF`, `readfrom ...: write ...: use of closed network connection` and a dial timeout are all retried and announced as `provider connection failed` |
| `TestAgentCallerDeadlineIsNotRetried` | The other half of the deadline rule: the same dial timeout with an expired caller deadline is reported as `context.DeadlineExceeded`, one call, no notice |
| `TestAgentCanceledConnectionFailureIsNotRetried` | A cancel that beats the connection error is reported as `context.Canceled`, with no re-send and no notice |
| `TestAgentCancelOnLastAttemptReportsCancellation` | A cancel landing on the last attempt is reported as `context.Canceled` too, not as the transport error the spent budget ended on |
| `TestAgentRetriesStreamThatRecordedNothing` | A stream error from an attempt that recorded nothing is re-sent and announced as `provider stream ended early`, with the step announced once — and the error is a bare `io.EOF`, which the classifier alone would refuse |
| `TestAgentRetriesStreamWithBoundariesForUnopenedBlocks` | Boundaries for blocks the stream never opened (the OpenAI shape) leave the record empty, so the attempt is still re-sent — the gate asks the record, not whether an event arrived |
| `TestAgentResumesStreamThatDiedAfterContent` | A stream error after a block was opened is resumed, not re-sent: the continuation carries the salvage and the boundary's `Continue` last, the step is announced a second time, one notice names the cut stream, and the partial answer appears exactly once |
| — | Without a `Prepare` boundary there is no one to make the next request well-formed, so the cut stream is surfaced in the provider's own words: no continuation, no notice, no pre-stream prefix. **No test pins this** — the one that did was dropped when the three step loops became one, and the property is stated in `chat.Prepare`'s doc rather than held by anything |
| `TestAgentResumeLeavesAnUnfinishedToolCallOut` | A tool call whose block opened and whose arguments never completed is neither re-sent nor recorded: the continuation does not carry it, so this is also what makes the gate ask about blocks rather than parts |
| `TestAgentResumeSendsWhatTheCallerAllows` | The agent never invents the continuation's trailing part: a salvage ending on the tool result the model asked for is sent as it stands |
| — | The same shape with no caller to resume for: surfaced, never re-sent. Also unpinned, for the same reason |
| `TestAgentResumeStopsWhenTheBudgetIsSpent` | A step that keeps being cut spends the resume budget and reports the provider's error unchanged |
| `TestAgentResumesEmptyStep` | A step the provider reported as finished with nothing in it is resumed by the agent alone — no caller hook — with the identical request, announced as `provider answered nothing` |
| `TestAgentResumesStepThatOnlyReasoned` | Reasoning with no answer is resumed through the caller's boundary: the thinking stays in the record once, and the continuation's request ends on `Continue` |
| `TestTruncatedStepWithNothingInItReportsTheLimit` | `length` with nothing in it reports `ErrResponseTruncated`, not the missing answer |
| `TestAgentResumeCannotOutrunTheStepBudget` | A continuation spends a step like any other: on the last step the task reports the stream's error rather than `ErrMaxStepsExceeded` |
| `TestAgentResumeCanceledDuringBackoff` | A cancel during the resume's wait stops before the next request (`context.Canceled`) |
| `TestAgentDoesNotResumeAfterACallbackFailure` | An adapter write that failed is not the provider's doing, and no continuation is attempted — the gate is the marker, not "content arrived" |
| `TestStreamKeepsAStepThatCompletedBeforeTheStreamFailed` | An error after the step's terminal event is its epilogue, not its verdict: the step lands, its tool call still runs and pairs, and the task goes on instead of leaving a complete answer behind a failure |
| `TestAgentDoesNotResumeAStepThatCompleted` | The same rule where the epilogue would be resumed: no `Continue` after a finished answer, no second request, no notice |
| `TestAgentRetriesStreamBreakUntilTheBudgetIsSpent` | A stream that keeps dying with the record empty spends the budget and reports the provider's error unchanged |
| `TestRunTaskResumesACutStream` | The session half: a cut step mid-task is resumed without the user — `Continue` is appended at the boundary, numbered and echoed under the ID the adapter holds, the resume is announced as a notice, and the task ends with no error |
| `TestAgentRetriesExhausted` | A provider that keeps answering 429 stops after `1+maxRetries` calls and surfaces the `*APIError` |
| `TestAgentDoesNotRetryPermanentError` | A 401 is not retried |
| `TestAgentRetriesUnregisteredServerError` | A 550 is re-sent like the 500 it stands for: 2 calls, 1 notice, the task recovers, and the notice says `provider returned a server error (status 550)` |
| `TestAgentRetryCanceledDuringBackoff` | A cancel during the wait stops before the next request (`context.Canceled`) |
| `TestParseRetryAfter` / `TestDoRequestReturnsTypedAPIError` | Provider parses `Retry-After` (seconds and HTTP-date) and returns a typed `*chat.APIError` |
| `TestStreamMessagesConnectionClosedBeforeResponseIsRetryable` | A server that closes the connection without responding produces an error `chat.IsRetryable` accepts — over a real socket, not a hand-built error |
| `TestStreamMessagesPeerGoneWhileSendingBodyIsRetryable` | The same peer event while the request body is still going out — small body (`EOF`) and whole-conversation body (the field's `use of closed network connection`) both stay retryable, over a real socket |
| `TestStreamMessagesConnectionRefusedIsRetryable` | A provider that is not listening yet — a local server mid-restart — produces a refused connect `chat.IsRetryable` accepts, over a real socket |
| `TestStreamMessagesDialTimeoutIsRetryable` | The field's `dial tcp …: i/o timeout` reaches `chat.IsRetryable` as transient — a real dialer whose deadline is already past, so no packet is sent |

## Error Message Construction (`fmt.Errorf` Chaining)

When wrapping errors with `fmt.Errorf("...: %w", ...)`, each layer must add **only** the information it knows that lower layers do not. Never repeat information already present in the wrapped error.

### Principle

**Each layer adds what the layer below doesn't have. Never repeat.**

### Layer Responsibilities

| Layer | Knows | Adds | Why |
|-------|-------|------|-----|
| Transport (HTTP/stdio) | wire-level failure | `write: connection reset` | Transport doesn't know server name |
| `sendRequest` | request failure | `no transport` / `marshal params: ...` / `ctx.Err()` | Callers always wrap with server name |
| `stateError` | state info | `not ready (state=5)` / `server connection lost` | Callers always wrap with server name |
| adapter (handshake) | how the handshake ended | `handshake: <error>` — a transport failure is passed through as it arrived — or `protocol version mismatch: server returned "X", configured "Y"` | Doesn't know server name |
| `Connect` | connection failure | `already connecting` / `not ready` | Callers always wrap with server name |
| `connectServer` | server name (non-OAuth) | `"server": <error>` | Lower layer (`Connect`) doesn't include it |
| `connectOAuth` | server name (OAuth steps) | `"server": pkce: <error>` | Lower layer (auth) doesn't include it |
| `connectWithOAuthToken` | server name + reconnect | `"server": connect after auth: <error>` | Lower layer (`Connect`) doesn't include it |
| `listAllPages` | op name + server name | `"server": list tools: <error>` | Lower layer didn't include either |
| `CallTool` | tool name + server name | `"server": call greet: <error>` | Lower layer didn't include either |
| `discoverCapabilities` | nothing new | passes `err.Error()` directly | Lower layer already has server name + op name |
| `session_loop` | it's an MCP error | `MCP: <error>` | Lower layer is MCP-agnostic |

### Rule of Thumb

- **Lower layers** (transport, `sendRequest`, adapter, `stateError`, `Connect`): Never include server name. They don't know it, or their callers always add it.
- **Middle layers** (`connectServer`, `connectWithOAuthToken`, `listAllPages`, `CallTool`): Add server name + operation context. The lower layer has neither.
- **Upper layers** (`discoverCapabilities`, `session_loop`): Add only what's new. The lower layer already has server name.

### Examples

#### Good: MCP Handshake Error

```
adapter          protocol version mismatch: server returned "2024-11-05", configured "2025-11-25"
↓
negotiateAndHandshake   handshake: <above>
↓
Connect          returns directly (no wrapping)
↓
connectServer  "embedded": <above>
↓
session_loop     MCP: <above>
```

```
MCP: "embedded": handshake: protocol version mismatch: server returned "2024-11-05", configured "2025-11-25"
```

Each piece of information appears exactly once.

#### Good: List Tools with Canceled Context

```
sendRequest      context canceled
↓
listAllPages     "db": list tools: <above>
↓
discoverCapabilities   passes through
↓
session_loop     MCP: <above>
```

```
MCP: "db": list tools: context canceled
```

Server name is added exactly once, by `listAllPages`.

#### Good: CallTool with State Error

```
stateError       not ready (state=5)
↓
CallTool         "my-server": call greet: <above>
```

```
MCP: "my-server": call greet: not ready (state=5)
```

#### Good: Non-OAuth Connect Failure

```
stateError       not ready (state=5)
↓
Connect          returns directly (no wrapping)
↓
connectServer  "my-server": <above>
```

```
MCP: "my-server": not ready (state=5)
```

#### Good: Connect after Auth Failure

```
stateError       not ready (state=5)
↓
Connect          returns directly (no wrapping)
↓
connectWithOAuthToken  "my-server": connect after auth: <above>
```

```
MCP: "my-server": connect after auth: not ready (state=5)
```

### Anti-patterns

```go
// ❌ BAD: Upper layer repeats what lower layer already said ("handshake" twice)
return fmt.Errorf("%q: handshake: %w", c.config.Name, err)
// Lower layer already says "handshake: ..."
// Result: "server": handshake: handshake: ...

// ❌ BAD: Upper layer repeats operation name that lower layer already added
Error: fmt.Sprintf("list tools: %v", err)
// Lower layer (listAllPages) already says list tools: ...
// Result: list tools: "server": list tools: ...

// ❌ BAD: sendRequest adds server name, but every caller adds it too
return fmt.Errorf("%q: no transport", c.config.Name)
// All callers (listAllPages, CallTool, etc.) wrap with server name
// Result: "server": list tools: "server": no transport  (double)

// ❌ BAD: Caller doesn't wrap with server name + operation context
return c.stateError(op)
// stateError no longer includes server name
// Result: not ready...  (missing "server": and "list tools:" context)
```

### Checklist

When writing `fmt.Errorf("...: %w", ...)`, ask:

1. **What new information does this layer know?** (e.g. server name, operation name, protocol version)
2. **Is that information already in the wrapped error?** If yes, omit it.
3. **Will every caller of this function wrap with the same info?** If yes, don't add it here — let callers do it.
4. **Can the user understand the error without this layer's context?** If no, add it — but only the new piece.
