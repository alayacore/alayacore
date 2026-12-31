# Step Messages

A **step** is one LLM round trip. It contributes one or two runs of same-role
parts to the conversation history — which is what a provider groups into messages
when it builds the next request, and the only sense in which they are messages:

- an assistant run — text-only response (no tool calls)
- an assistant run followed by a tool run — tool calls followed by their results

The history itself is one flat, ordered slice of `chat.ContentPart`; there is no
message type for a step to fill in. See [vocabulary.md](vocabulary.md) → "content
part".

## Flow

1. `Loop.Step` calls the provider and processes streaming events via `streamEvents()`
2. `streamEvents()` handles all tools concurrently — a call that needs no confirmation runs at once, while one that does blocks in `Confirmer.Confirm` on its own goroutine until the answer arrives. All results are collected into one slice. It then re-orders them by ID to match the order the model made the calls, and returns them as one flat slice of content parts (`Step.Added`) — the loop assembles parts, and grouping them into a request is a provider's job (`chat.GroupByRole`, and Anthropic's own merge, which differs from it in one place).
3. `Loop.Run` appends the returned step contents to the history it owns and reports the step on a `StepDone` event carrying the conversation, its usage and its speed, then checks whether the task is done.
4. The session publishes the **whole conversation** to run() as a
   `contentsEvent`, so `:save` mid-task sees all completed steps. Publishing
   the whole thing rather than the step's new parts is what lets run() store
   what it is given instead of keeping an offset of its own. The final
   history is replaced wholesale at task completion via the task's last
   event. `Loop.Run` also returns the final contents as a convenience.
5. Loop repeats until the model responds with text only (no tool calls) or the response is truncated.

## Key details

- **The step's content parts are assembled by `chat.Loop`** (`assemble.go`) from the stream: reasoning, text and tool calls are all parts of one record, built the same way whether the step finished or was cut. `StepCompleteEvent` itself carries only usage and stop reason.
- **Tool execution** starts during streaming for all tools — a call that needs no confirmation runs at once, while one that does blocks in `Confirmer.Confirm` on its own goroutine until the answer arrives. All results flow through a shared channel and are collected in a single loop. Results are matched to their tool call by ID.
- **Result matching is strict**: `attachToolResults` requires every tool call in a finished step to have exactly one result. A call whose result never arrived — a tool that never returned — is surfaced as an error, never a nil entry in the conversation history, which would panic later in `GroupByRole`. The id the pairing is by is the assembler's: an id the provider left out or repeated is minted a fresh one before the adapter is shown anything (docs/providers.md → "Who accumulates streamed content"), so what is left for this check is an unanswered call, not an unnameable one.
- **All tool results** of a step are collected into one tool-result group in the domain history (a single run of `RoleTool` parts, ordered by `attachToolResults`). The *wire* shape is not one message everywhere: Anthropic emits a single `user` message holding N `tool_result` blocks, Gemini emits one `user` content holding N `functionResponse` parts, while the two OpenAI protocols emit N separate results (Chat Completions `role:"tool"` messages — one per `tool_call_id`, plus, when any result carried media, one promoted `user` message after them; Responses `function_call_output` items, which carry media natively). See docs/providers.md → "Tool results".
- **What a failed, canceled, or panicking step contributes:** the same record the step would have produced, assembled by the same code — reasoning and text as streamed, plus every `tool_use`/`tool_result` pair whose result arrived; calls still unanswered are dropped, since a `tool_use` without its result cannot be replayed. This is not a salvage path in the sense of a second implementation: `openai_chat_completions_salvage_parity_test.go` requires a cut step and a finished step over one stream to land identical history.
- **Why partial content is kept rather than discarded:** it is what the model emitted and what the user already watched arrive — the TUI's windows are built from the same fragments and are never removed on cancel, so dropping them leaves the display holding content that history and, after save-and-reopen, the session file do not. A bare `tool_use` with no reasoning is also a task the model never sent: `openAIConvertContents` keeps `reasoning_content` on the message rather than dropping it, because DeepSeek's documentation asks for it on a request that carries tools. Keeping a partial answer matches what `max_tokens` truncation already does — the partial text is retained, which is what lets `:continue` resume the task, and what makes the automatic resume of a stream cut mid-answer possible (see [error-handling.md](error-handling.md#a-cut-stream-is-resumed-not-re-sent)).
- **Incomplete tool calls on cancel:** messages may still end up with `tool_use` lacking a `tool_result` if a tool never returned; `cleanIncompleteToolInputs()` removes those to prevent API errors on the next request.
- **Tool result message ordering:** a step's `StepDone` carries the whole conversation, including both the assistant message (with tool calls) and the tool result message. A `ToolResult` event is for the UI only — the assembler owns message assembly, and reporting a result must not append to history a second time.
