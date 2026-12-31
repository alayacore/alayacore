# Context Token Tracking

How AlayaCore tracks conversation context size across LLM API calls and providers.

## Overview

`ContextTokens` in `Session` tracks the current conversation's total context size (input + output + cache) as reported by the LLM provider. It is used for:

- Displaying context usage in the status bar (e.g. `2.1K/128K 1.7%`)
- Triggering auto-summarization when context exceeds the configured percentage of `context-limit` (set via `--auto-summarize`, e.g. `--auto-summarize=65`)

## Data Flow

```
Provider API response
  → Provider extracts usage (InputTokens, OutputTokens, CacheReadTokens, CacheCreationTokens)
    → Provider emits StreamEvent{Usage: ...}
      → Loop.streamEvents merges partial usage into stepUsage
        → Loop reports StepDone{Parts: the whole conversation, Usage: stepUsage}
          → session.sendEvent(contentsEvent{Contents: t.full})
            → session.sendEvent(contextTokensEvent{Tokens: sum(usage)})
              → handleTaskEvent in run() goroutine
                → Contents = the published conversation
                → ContextTokens = InputTokens + OutputTokens + CacheReadTokens + CacheCreationTokens (overwrite, only if non-zero)
```

Context tracking is handled by the `handleTaskEvent` method in `session_loop.go`, which processes `contextTokensEvent` events from the task goroutine:

```go
case contentsEvent:
	s.Contents = e.Contents

case contextTokensEvent:
	if e.Tokens > 0 {
		s.ContextTokens = e.Tokens
	}
```

The sum happens once, where the step is finished: `contextTokens(usage)` adds the
four buckets and the event carries the total, so `run()` overwrites with a number
rather than recomputing one.

Two events per finished step, in this order. `contentsEvent` carries the whole
conversation — not the step's new parts — so `run()` stores what it is given and
keeps no offset of its own; `contextTokensEvent` carries only the count, and
arrives after it, so the status bar broadcast that follows always reports against
a conversation that already includes the step.

Together they give `:save` during a running task every step completed so far.
The authoritative final message state is still returned separately as the task's
last event on task completion, which replaces `Contents` wholesale.

- **Overwrite (`Store`), not accumulate (`Add`).** Each API call's `InputTokens` already represents the *entire conversation history* sent in that request. Accumulating would double-count. `OutputTokens` is included because the model's `context-limit` is a combined input+output window, and the latest output is part of the conversation that will be sent in the next request.
- **Guard against zero reports.** Some OpenAI-compatible providers may omit the `usage` field from SSE chunks entirely — they simply never send a chunk containing `"usage": {"prompt_tokens": N, ...}`. Go's `json.Unmarshal` leaves absent fields at their zero values, so the parsed `Usage` struct arrives as all zeros. Without the guard, this would reset `ContextTokens` to 0, breaking auto-summarization and the status bar display. The `if newContext > 0` check preserves the last known good value.
- **Only the last step's value matters.** For multi-step tool call loops, each step re-sends the full history (plus new messages). The last step has the most complete count.
- **Cross-goroutine communication.** The task goroutine sends usage via typed events on `taskEventCh`; the `run()` goroutine owns the authoritative `ContextTokens` and updates it via `handleTaskEvent`. The task-start check (`shouldAutoSummarize`) reads that copy, which is safe because the task's result — and with it the end of its events — is the last thing on that one channel, so `run()` has handled every usage event before the next task can start. The **mid-task** check does not read it: `processPrompt` keeps a task-local copy fed by the same step callbacks and never touches `s.ContextTokens`, which `run()` is concurrently rewriting. Both feed the one predicate `exceedsAutoSummarizeThreshold`.
- **Cache tokens are additive.** Anthropic reports `InputTokens` as the non-cached portion; `CacheReadTokens` and `CacheCreationTokens` are separate. The sum gives the true context size. Responses and Gemini report a total that already includes the cached count, so each provider subtracts it before storing (see "Provider Differences") — the four buckets stay disjoint either way, which is what makes the sum one total rather than a double count.

## Multi-Step Tool Calls

When the loop runs multiple steps (tool call → tool result → next step), `handleTaskEvent` is called once per step via `contextTokensEvent`. Each call overwrites `ContextTokens` with that step's full-context measurement (input + output + cache):

```
Step 1 (tool call):     InputTokens=500, OutputTokens=100, CacheRead=8000 → ContextTokens = 8600
Step 2 (tool response): InputTokens=900, OutputTokens=200, CacheRead=8000 → ContextTokens = 9100  ← final, correct value
```

The last step's value is always the most accurate because it includes all prior tool results and the latest output.

## Provider Differences

### Anthropic Protocol

Reports usage across multiple SSE events (`message_start`, `message_delta`, `message_stop`). The provider merges partial values: `InputTokens` and cache tokens come from `message_start`, `OutputTokens` from `message_delta`. If one event omits a field, the value from a prior event survives.

`InputTokens` = non-cached portion only. Cache tokens (`CacheReadTokens`, `CacheCreationTokens`) are separate and added together with `OutputTokens` in `handleTaskEvent` for the true context size.

### OpenAI Protocol

Reports usage in a **single SSE chunk** with `prompt_tokens` (full context, cache already included) and `completion_tokens`. No separate cache fields.

**This is a single point of failure.** If the provider never sends a chunk containing `"usage"`, the parsed `Usage` struct stays at all zeros. Some providers intermittently omit the usage chunk. The `newContext > 0` guard in `handleTaskEvent` prevents resetting `ContextTokens` to 0.

### Responses Protocol

The usage for the whole step arrives once, on `response.completed`: `input_tokens` includes `input_tokens_details.cached_tokens`, and `output_tokens` includes `output_tokens_details.reasoning_tokens`. Both totals are inclusive where the domain's buckets are disjoint, so the provider splits them — cached subtracted out of input and reported as `CacheReadTokens`, reasoning left inside `OutputTokens`.

### Gemini Protocol

`usageMetadata` rides every chunk and is cumulative, so the provider keeps the last one. `promptTokenCount` includes `cachedContentTokenCount`, and `candidatesTokenCount` leaves `thoughtsTokenCount` out — so the cached count is subtracted and the thought count added. `OutputTokens` therefore counts thinking on this protocol too, as it does on the other three.

## Model Switching and Token Count Changes

When switching models (e.g. Anthropic → OpenAI), the reported context size may change even though the conversation history is unchanged. This is expected — **different providers use different tokenizers**.

### Example

| Step | Protocol | ContextTokens | API Reported (input, output, cache) |
|------|----------|--------------|-------------|
| Prompt 1, Step 1 (tool) | `anthropic-messages` | 1199 | input=4, output=50, cache_read=1145 |
| Prompt 1, Step 2 (answer) | `anthropic-messages` | 2218 | input=973, output=100, cache_read=1145 |
| Model switch | → `openai-chat-completions` | *(unchanged)* | — |
| Prompt 2, Step 1 (tool) | `openai-chat-completions` | 2123 | prompt_tokens=2073, completion_tokens=50 |
| Prompt 2, Step 2 (answer) | `openai-chat-completions` | 2417 | prompt_tokens=2317, completion_tokens=100 |

The apparent "drop" from 2218 to 2123 after model switch is the difference in tokenization between the two models. The full conversation was sent correctly.

Note that `ContextTokens` now includes `OutputTokens`, so the values differ from the earlier documentation version where only input+cache were tracked.

## Auto-Summarization (`--auto-summarize`)

When `--auto-summarize=N` is set (N = 1–100), the conversation is summarized
whenever the measured context reaches N% of `context-limit`. The check runs at
two points, both *before* a request is sent:

1. **At the start of a task** — `runTaskNormal` (a prompt) and `runTaskContinue`
   (`:continue`) call `shouldAutoSummarize()` before the task's own input is
   appended. This compacts a completed conversation before the next task begins.
2. **Before each step of a running task** — the walk's `chat.Prepare` boundary
   checks before every loop step. This compacts a *long single task* (many
   tool calls) mid-flight, instead of letting it run past the limit.

Both use the same predicate (`exceedsAutoSummarizeThreshold`) and the same
operation (`summarizeContents`) — one rule, one implementation, two call sites.

A summarize call is an internal helper of whichever task invoked it — not a task
start of its own — so it does not emit task-step events: a compaction between steps
must not reset the displayed step to 1 or blank the speed readout.

### Mid-task compaction and tool results

A step boundary always ends with a paired `assistant(tool_use)` and the
`tool_result` answering it. The summarize prompt is appended **after** that tool
result and the request is sent, so the model reads the result — and the whole
task — and folds them into the summary. The compacted history then replaces the
conversation, and the task continues from it. Nothing is discarded without the
model having seen it.

The replacement ends on the assistant summary. That would be the one request in
the session that ends on an assistant message, which Anthropic rejects outright —
that shape is *prefill*, and its current models answer a 400 — and which, on a
model that still accepts one, means "continue this assistant message", where the
model may keep writing the summary instead of resuming the work. So the task is
ended on a user part instead: the user's own steering words when any are waiting
(they go last anyway — see
[architecture.md](architecture.md#steering--a-prompt-that-arrives-mid-task)),
otherwise a synthetic `Continue`, the resume word `runTaskContinue` uses. That
trailing part is appended, numbered, echoed and published like any other part
added at a step boundary (`finalizeUserParts`), so its history ID resolves in
`Contents` from the moment the adapter is shown it.

Two mechanical requirements make this valid:

- **`chat.Prepare`** (`internal/chat`) lets a caller hand the walk a replacement
  history at the top of any step; returning the history unchanged leaves it
  as it was.
- **`groupForAnthropic`** (`internal/chat/providers`) treats a tool result and a
  following user text as one user message, so a summarize prompt appended after a
  tool result does not become two consecutive user messages.

The boundary has a second job, with a fixed order relative to compaction:
**steering** (see [architecture.md](architecture.md#steering--a-prompt-that-arrives-mid-task)).
A prompt that arrives while a task is running is spliced in at a step boundary
too, and it must be spliced *after* a compaction replacement — a compaction
replaces the history wholesale, so words appended before it would vanish from
`Contents` while the adapter kept the history ID it was shown.

A summarize is a `summarizeCall`, not a `userPrompt` (see `promptKind` in
`internal/session/session_task.go`), and it is never given a `Prepare` boundary at
all: `processPrompt` passes one for a task only, so the steering queue
is not reachable from one, at any of its steps. That is not bookkeeping: a summarize
drives the same multi-step tool loop as a task, but its history is a copy that
either replaces the conversation or is thrown away, so words spliced into it would
be consumed by a request whose result nobody keeps. And there is no exception on
the other side: a summarize that **fails** is a call that did not land, so
whatever was queued during it is dropped with it, by the same rule that governs a
failed task (see
[architecture.md](architecture.md#steering--a-prompt-that-arrives-mid-task)).

The replacement is published (`contentsEvent`) so `:save` during the
task writes the compacted history — the same one the model is running on.

### When the model writes no summary text

A summarize is answered by the same model that drives the task, so it can end
without text — reasoning its way to "now write it" and stopping there. The
summarize asks **once more**: the original request, with one
user part (`summarizeRetryPrompt`) saying the last reply carried no summary text
and asking for the text, with no tools. One retry, not a loop; a second textless
reply fails the summarize and the task ends as described under Limits.

That "wrote no text" reply is a step with no answer, which no task may end on
either (docs/error-handling.md → "A Step That Answered Nothing"). The loop reports
it as `chat.ErrNoAnswer` and does not re-send it; continuing a step is the caller's
move, and this call has no hook to make the next request well-formed. So the error
arrives at once, and the summarize answers it with the retry below — the corrective
prompt is this call's own `:continue`.

The failed attempt's response is deliberately **not** carried. The summarize
runs near the window's ceiling, and putting that response back would make the
retry larger than the request that just fit — the oversized request the
threshold exists to prevent (see Limits). The cost is that the model thinks
again, and a tool the failed attempt ran is not carried either; the retry
forbids tools, which is what keeps it from running one again.

Text is read from the response's final step (the parts after its last tool
result), and every non-whitespace text part there is kept. Block layout belongs
to the provider, so an answer may precede the reasoning that produced it. Text
before the last tool result is a preamble to that tool call, never the summary;
whitespace alone is not a summary.

### Limits

- The trigger reads the **last reported usage**, which is one tool result short
  of the request the next step will send — the exact count is only known once
  that request returns — so the compaction fires a little late, by about one
  tool result.
- The threshold's ceiling is **not 100%**. Where the provider requires
  `prompt + max-tokens <= context-limit` — rejecting an over-limit request
  instead of truncating it, which is what fails the summarize request itself —
  the request can be sent only while the context stays under
  `context-limit - max-tokens` — with the default model config
  (`context-limit: 1048576`, no `max-tokens`, so the built-in 131072) that
  ceiling is 87.5%, so a threshold of 90 has no room for the overshoot above
  and every summarize fails with a 400 (`prompt + max_tokens exceeds the
  context`). Keep the threshold below `(context-limit - max-tokens) / context-limit`.
- A window of **262144 or less must name its own `max-tokens`**: the built-in
  131072 is calibrated for a 1M context, and on a smaller window it takes half or
  more of the room the prompt needs, putting the ceiling above within reach of
  ordinary thresholds.
- Compaction is **fail-closed**: if the summarize request fails, the task ends
  rather than continuing on the uncompressed history (reported as a system
  error). The request that would follow is the one the threshold exists to
  prevent. The room that is left may carry the task to its end anyway — that is
  what this rule costs — but the constraint the user set would otherwise be
  broken in silence, and where the provider enforces `prompt + max-tokens` the
  failure is attributed to the summarize rather than to the request it failed to
  prevent. Recovery is the user's to choose: raise `context-limit`, lower
  `max-tokens`, `:fork`, or start a new session.
- Every compaction writes a pre-summarize backup first, and the filename carries
  sub-second precision, so a task that compacts more than once never overwrites
  an earlier backup.

## Manual Summarization (`:summarize`)

The `:summarize` command is a **task command** — it runs in a task goroutine and can be canceled with `:cancel`. It is the only way to reduce context usage manually when auto-summarize is disabled.

### What it does

1. Appends the summarize prompt to the conversation history: five sections —
   **Task**, **Done**, **State**, **Blocked**, **Next** — under the rules that
   make the result usable as a replacement. It has to stand on its own (nothing
   else of this conversation survives), nothing unverified may read as done, the
   user's wording for requirements and constraints is carried forward verbatim,
   and an approach that was tried and rejected is kept with its reason. The
   wording is `internal/session/summarize_prompt.md` (embedded by `embed.go`) —
   one source, so this page does not restate it.
2. Calls the LLM to generate the summary
3. **Replaces the entire conversation history** with the summary, preceded by the user message it answers (the summary request) — the summary is an assistant message, so a task has to come in front of it
4. Resets `ContextTokens` to the summary's output token count via a second `contextTokensEvent` (the value the summarize's own steps published describes the OLD context, and is now wrong)

### ⚠️ Event ordering

During summarization, two task events are sent to the `run()` goroutine:
1. `contextTokensEvent` from `processPrompt` — sets `ContextTokens` to the full old-context token count
2. a second `contextTokensEvent` from `summarize` — corrects `ContextTokens` to the summary size

Both are sent by the same goroutine sequentially, and the FIFO channel guarantees the correction is processed last, so `ContextTokens` ends up at the correct value.

### ⚠️ Important caveats

- **Destructive** — The conversation history is replaced by the summary. Previous tasks are lost. Only run `:summarize` when you're confident the summary captures everything needed.
- **One-shot** — There is no undo. Consider saving the session first (`:save`) if you might need the full history later.

### When to use

- **Auto-summarize is disabled** — Run it manually when the status bar shows high context usage.
- **Before switching tasks** — Summarize a completed task before starting a new one to keep context focused.
- **Before `:model-set`** — Different models use different tokenizers. Summarizing first ensures the new model receives a concise, consistent input.

## Related

- `shouldAutoSummarize()` / `exceedsAutoSummarizeThreshold()` — triggers when `ContextTokens >= ContextLimit * threshold / 100` (threshold set via `--auto-summarize`, e.g. `--auto-summarize=65`; 0 = disabled). Called at task start and, via the walk's `Prepare` boundary, before each step of a running task.
- `processPrompt`'s `Prepare` boundary — the mid-task trigger: `compactForContinuation` summarizes and hands the compacted history back to the loop for the rest of the task.
- `runTaskSummarize()` / `summarizeContents()` (in `session_task.go`) — sends the summarize prompt via `processPrompt`, then replaces conversation history with the summary and resets `ContextTokens` to the summary's output token count via a second `contextTokensEvent`
- `contextTokensEvent` — sets `ContextTokens`. Sent once per finished step from the provider's usage, and once more after a successful summarization to override the stale value that walk published
- `groupForAnthropic` — groups a tool result and a following user text into one user message (Anthropic wire rule; keeps a post-tool-result summarize prompt from splitting into two user messages)
- `SwitchModel()` — writes the model in force: its provider, its `context-limit` and its name. A step asks for that state at its boundary, so the threshold it compares against is the window of the model the step is about to run on, even if a switch landed while the last step was streaming. The loop is not part of a switch: `ensureLoop()` builds it from the session's own tools, prompt and step budget.
- `sessionMeta.ContextTokens` — persisted to session file frontmatter so the status bar shows the correct context usage immediately after loading a session
