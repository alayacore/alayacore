# Tool Execution: Concurrent, with Per-Tool Confirmation

AlayaCore runs every tool call as soon as its arguments complete, so the calls a
step makes overlap. There is no mode that queues them.

Keeping two calls from writing the same file at once is not part of that
concurrency — it is a property of the tools themselves
(see [Writes Exclude All Access, and Order
Nothing](#writes-exclude-all-access-and-order-nothing)).

Whether a call can start while later calls are still streaming is the provider's
doing, not the mode's: Anthropic closes a tool block mid-message, so there the
overlap includes the stream; the two OpenAI protocols deliver every closure
together after the stream ends, so there the overlap is only between tools; and
Gemini sends a function call whole, so each call closes as its part arrives —
several in one response overlap one another
(see [providers.md](providers.md#complete-event-order)).

## One Lifecycle Behind One Seam

The life of a single call — ask for confirmation when the tool needs it,
execute, produce the part that answers the call — lives in `chat.Loop.runToolCall`
and nowhere else. `streamEvents` owns the stream and knows nothing about how a
call is driven: it calls `runner.add(...)` when a tool block closes and
`runner.finish()` after the stream, and `newParallelToolRunner` is the single
place a call is started.

`runToolCall` reports a second value: whether the call ever ran. A call canceled
while awaiting confirmation ran nowhere and produced no side effect, so it must
stay out of history — an assistant `tool_use` without the `tool_result` that
answers it is a conversation the next request cannot build. The step settles
every call it leaves without a result, so that is one rule the step enforces
rather than one each exit path has to remember.

Anything that changes what a tool call does belongs in `runToolCall`, never in a
driver.

## How It Works

When a tool block closes, the call's own goroutine asks the loop's `Confirmer`
whether this tool has to be asked about:

1. **No confirmation needed** — `NeedsConfirm` says no, or the loop was built
   without a Confirmer, and the call runs at once.
2. **Confirmation needed** — the same goroutine blocks in `Confirm` until the
   user answers. A denial answers the call with a result saying the user
   declined; a wait that ends without an answer produces no part at all, because
   nothing ran.

Either way the result reaches the step through one channel and is attached by
tool call ID, in the order the calls were made.

## Writes Exclude All Access, and Order Nothing

Each call runs on a goroutine of its own, so a model that emits two
`edit` calls for the same file in one step runs them at once. Both are
read-modify-write operations that end in a rename, so the second rename would
silently discard the first edit — a lost update neither the model nor the user
is told about, and one the user cannot prevent, since the model chose to emit
the pair.

That is fixed in the tools, not in a driver: `edit` and `write` take a
single package-level read-write mutex (`fileMutationMu`) around their whole
mutation, so at most one in-process file mutation runs at a time — against any
reader as well as against another writer. `write` is in the same lock
chiefly to protect `edit`: a full write that landed between an edit's read
and its rename would be swallowed by that rename. The runner is unchanged and
stays concurrent; only the file writes exclude anything, and they are a few
syscalls, so nothing that matters loses parallelism.

`read` takes the read side of that lock for the length of its read, for a
reason the writers do not have. Against `edit` a reader would need no lock
at all: the commit is a rename, so it sees the old file or the new one, never a
torn one. `write`'s in-place fallback is not atomic — it is
`internal/atomicfile`'s `WriteBestEffort`, the variant that truncates the target
when the directory cannot hold a temp file, so a read inside that window returns
a prefix of the new content as if it were the whole file: shorter, plausible, and
with nothing in it to say it was cut. That is the one read-side tear a lock can
prevent, and the model could not detect it if it happened. The tool reports it
instead ("this write was not atomic"), which is the one thing it can do about a
tear it cannot prevent — and AlayaCore's own config files call `atomicfile.Write`,
which has no fallback at all: it reports the failure rather than degrade.

The lock is an `RWMutex`, and reads take the read side, because excluding reads
from a write is the entire requirement and excluding reads from each other is
not part of it. A model that reads eight files in one step still reads them in
parallel; only a writer waits for them all. Measured on this machine with eight
concurrent `read` calls, the alternative — one mutex for all three tools —
cost 2.2x on 8x8MB (21ms vs 9.7ms) and 2.4x on 8x2KB (160µs vs 67µs), all of it
pure loss. Go's `RWMutex` prefers a waiting writer over newly arriving readers,
so a run of reads cannot starve an `edit`.

The price of the read side is that a read which blocks — a FIFO, a slow network
mount — holds it while it blocks, and every mutation queues behind it (other
reads do not). Such a read already keeps the step from finishing, so nothing
that could have run is held up by it. The one read that is routinely long is a
full read of a file over the 64KB text budget: `readLargeFileTruncated` scans to
EOF so its header can report the total line count, which makes "one file's worth
of reads" the whole file. Left as is — the total is what makes the header useful,
and the fix, if it is ever wanted, is to report the count as a floor ("at least N
lines") instead of reading the rest to learn it.

It is one coarse lock rather than a map keyed by path because a path is not a
sound file identity (hard links and case-insensitive filesystems both map two
paths to one file), and the critical sections — a few syscalls for a write, one
file's worth of reads for `read` — have nothing to gain from finer
granularity.

**The lock removes interleaving; it does not impose order.** Two calls that take
it run one at a time, but which goes first is whichever the scheduler reaches
first, and a mutex has no way to say "the order the model made them in". For two
edits the gap is usually audible — when one's `old` lives in what the
other introduced, the one that ran too early fails, and the model is told. For a
`write` followed by an `edit` on the same file it is silent: the edit
reads and rewrites the pre-write content, the write then replaces the whole
file, and both calls report success while the file holds neither result. Order is
never guaranteed: calls run as their arguments arrive, so a step's calls may land
in any order.

The system prompt therefore states the order contract the model can act on:
calls made together may run concurrently and in any order, and a call that needs
another's result belongs in a later step (`systemPromptBase` in
`internal/app/app.go`). The prompt is one string, built once
at startup and handed unchanged to whichever model the session switches to, so
it promises only what holds for every model. The cost of the weak wording is
bounded and one-way: a model that would have chained a dependent call inside a
single step spends one more step instead — never a wrong result, because the
rule it follows is always safe. The wording also has to keep batching attractive, which
is why it says "batch independent calls" rather than leaving the model to infer
that one call per step is what "may run in any order" wants.

Scope: this serializes access **within this process** only. A competing write
from outside it — another instance, an editor, `git`, a sync client, or a
command the `shell` tool runs (a search with `rg` included) — is not detected and
still wins last, exactly as it would for any editor. Detecting those would need
a compare-and-swap at commit time.

## Execution Strategy

| Phase | Confirmation | Execution |
|-------|--------------|-----------|
| **During streaming** | Not needed | Goroutine per call, results appended and re-ordered by ID |
| **During streaming** | Needed | The call's own goroutine blocks in `Confirmer.Confirm` until the answer arrives, then executes |
| **Final** | — | Re-ordered by tool call ID to match LLM response order |

### Two Producers, One Window, and the Lock That Chooses

A step has two things happening at once: the model is still writing, and a tool
is still running. Three properties would be nice to have about that, and **only
two of them can hold at once**. Which two is a decision, and the code has made
it — so the third shows up as a cost, and the cost is easy to mistake for
dead weight.

| | What it means |
|---|---|
| **The step reads the model** | The loop reads the reply as it arrives and stops reading when it is done, so nothing runs a tail behind it |
| **A tool reports at once** | The moment a command finishes its answer is out, without waiting for the model to pause |
| **One writer per call** | Exactly one goroutine raises a given call's result, so no two can pick the same window |

- **Step reads the model + tool reports at once** — the choice made here. Two
  goroutines can reach for one call: the step settles a call it stopped waiting
  for, and the tool may finish a moment later with an answer of its own. So
  `chat.toolEmitter` claims each call id and the first writer wins. **The price
  is that mutex**, and `TestOneFramePerCallIsSafeUnderConcurrentReporters` is
  what holds it in place — it puts the two writers on genuinely concurrent
  paths, because every other test in the area waits for one side before looking
  at the other and so never sees the overlap.
- **Step reads the model + one writer per call** — then only the loop reports,
  and the loop is busy reading the model. A tool that finished ten seconds ago
  shows nothing until the model pauses. The price is a lagging screen.
- **Tool reports at once + one writer per call** — then something else has to
  read the model, and that reader cannot pass "I have stopped" back to the
  provider. It keeps writing into a void and hands over content nobody asked
  for. This was tried and rejected: no buffer restores it, because the delivery
  happens before the consumer decides to leave.

So a `toolEmitter` with a mutex in it is not a leftover. It is the bill for two
of the three, and the comment on the emitter says which two.

**The claim covers results. The step also closes the windows.**

A call the step settles has its result claimed, so the tool's own late answer is
dropped. Its *previews* had no such protection, and the gap was visible rather
than theoretical: a step that ends on a cancel does not wait for its calls (see
[Error Handling](#error-handling)), so a command can still be running when the
settlement answers it — and `shell` flushes its last preview after `cmd.Wait()`
returns, which on a cancel is after the process was killed. That frame arrived
after the settlement and overwrote the sentence that had answered the call with a
fragment of the output the step had given up on: a tool marked as stopped,
explaining itself with a line of whatever it printed last. Neither the reason nor
the result.

So the emitter carries a second rule, and it belongs to the step rather than to
the call: `close()` marks the step's windows final *before* the settlement raises
anything through them, and a preview raised afterwards is dropped. The settlement
is the last word about a step's windows, whichever operation would otherwise have
had it.

`preview` holds the mutex across its send to make that ordering real. A preview
has no claim to fall back on, so the mutex is the only thing that can order one
against the close — checking the flag and sending outside the lock would leave
exactly the race the rule exists to prevent, a call descheduled between the two
landing its fragment after the settlement. It buys no new blocking: every frame
the session sends is already serialized on its way to the one goroutine that owns
`Output`, so a sink that has stopped reading already stalls every producer, the
settlement included. `TestACutStepLeavesNoPreviewAfterTheSettlement` runs the case.

## Confirmation

`Confirmer.NeedsConfirm` filters which tools need user approval. When one does,
`Confirmer.Confirm` is called **per call**, from that call's own goroutine, and
it does not return until there is an answer. The session's implementation makes
a channel, registers it under the call id, writes the prompt, and waits on it
against the task's context. When the user responds via `:tool-confirm <call-id>`
or `:tool-decline <call-id>`, the session looks the channel up by id and writes
to it, which is what unblocks the call.

`Confirm` takes a context, and that is load-bearing: the wait is the call's own
goroutine, so without a context the only way a task could end while an answer was
outstanding was for the session to notice the task was over and sweep the pending
answers up behind it. Selecting on the context makes cancellation the mechanism
and the sweep a backstop.

`--tool-confirm` names the tools, and it is matched by name alone — which makes a
typo the one way this gate fails without a symptom: `--tool-confirm
serch` matches nothing, so no tool is gated and nothing says so. The
check therefore runs where the tool list is final, on the transition to a ready
session (built-in tools exist from the start; an MCP tool's name is known only
after its server has answered). A name nothing answers to is reported as a
notification, naming the name and the consequence.

Each call has its own confirm channel (buffered, capacity 1), following the same pattern used by MCP OAuth confirmation. This keeps the tool lifecycle continuous — no artificial segmentation between streaming, confirmation collection, and execution. A call's id is unique by the time the session sees it (the assembler mints one the provider left out or repeated, docs/providers.md → "Who accumulates streamed content"), so `:tool-confirm <call-id>` addresses one call. The session still refuses a second request for an id already pending: it is denied at once and never reaches the user, so an id that somehow arrives twice can neither run a call unapproved nor overwrite the first channel and strand its goroutine.

The TUI adapter processes confirmations sequentially (one dialog at a time). Other adapters can process them in parallel.

## Implementation

All results (from both confirmed and unconfirmed tools) flow through a single shared channel, which is what turns a set of senders finishing in arbitrary order into one list. That list feeds the pairing step:

```go
stepContents, incomplete := attachToolResults(stepContents, results, settledAt)
```

`attachToolResults` matches each `ToolOutputPart` to its `ToolInputPart` by ID and appends the results in call order, so the record matches the sequence the model asked for. It pairs and settles, and decides nothing: a call whose result never arrived keeps its `tool_use` and gains a `tool_result` saying it did not complete — the interruption *is* an answer, so the pairing is intact and the record agrees with the window the step closed with the same sentence. The IDs it could not answer come back to the caller, which is the only thing that knows how the step ended: a step the provider reports as finished fails on any of them, a cut step records them settled.

## Error Handling

Tool goroutines run under a **per-stream context** and are tracked with a
`WaitGroup`. If the stream fails mid-execution (provider error, callback
failure, reorder failure), `streamEvents` cancels that context and **waits
for all in-flight tool goroutines to terminate before returning**:

- A tool that is still executing (e.g. `shell`)
  is canceled via its context — no tool keeps running and no side effects
  happen after the stream has errored.
- A tool awaiting user confirmation is unblocked by the cancellation — a
  late `:tool-confirm` response can no longer execute the tool against a
  stale context, and the tool produces no result (it never executed).
- Results of tools that already **executed** are **salvaged**: `streamEvents`
  pairs each delivered result with its tool call and folds the
  `[tool_use, tool_result]` pairs into the conversation history (reported on
  the step's `StepDone` event) before returning the error, so the request that follows —
  a cut step's automatic continuation, or the user's own `:continue` — sees a
  state consistent with the side effects that happened. A tool
  that never completed (still running when the stream died, or never
  confirmed) is recorded as such: its `tool_use` stays and is answered by a
  `tool_result` naming the cause — `did not complete`, or
  `canceled by the user` when a person asked for the task to stop — the
  same sentence the window on screen is closed with. See `attachToolResults`.

So on these paths `Loop.Run` returns only once every tool goroutine has
finished, preventing goroutine leaks and post-error side effects.

**A cancel is the one exception, and it is deliberate.** When the step's caller
ends its context, `streamEvents` does not wait: a tool call blocked in a file
system call cannot be interrupted — Go has no cancellable form for one — so
waiting would mean a cancel that does not cancel, with the step, the task and
`:quit` all held open by a call nobody can stop. The step ends instead, and
the `chat.Unfinished` event reports how many calls it left without a result,
because the question that follows a cancel is whether a file may still change.
The count is calls with no result rather than calls still executing, and the
event's own doc says why it cannot be the other. Every
other way out of a step — a provider error, a panic — still waits, and the
guarantee above holds for all of them.

**A panic in a tool ends the step, not the process.** A call
runs on a goroutine of its own, where the recover in `streamEvents` — the one
that exists so a bug cannot take content the user already watched — cannot see
it, and the runtime answers an unrecovered panic by ending the process, taking
the conversation with it. So the wrapper every call goes through (`callTool`)
recovers, and the panic becomes the step's failure: `loop: panic in tool "<name>":
<value>` plus the stack, reported like any other failed step, with the usual
salvage underneath. It deliberately does not become a tool *result*: a result is
model-visible text that enters history and is re-sent on every later request, and
a stack there would follow the conversation around while telling the model
nothing it can act on. Nothing about it is retried or resumed — see
[error-handling.md](error-handling.md#a-cut-stream-is-resumed-not-re-sent), where
a failure that is this program's own is the one class neither answer covers.
`internal/chat/loop_toolpanic_test.go` runs the case.

What every call shares is the per-stream context handed to it — the tool is
still the only thing that decides what cancellation means — and the salvage
path, which the collector reaches by returning the context error.

## What the Model Sees When a Tool Fails

A tool result reaches the model as text plus an error flag: `is-error` in the
`UF` payload, Anthropic's native `tool_result.is_error`, Gemini's `error` key
inside the `functionResponse` object, and — on the two OpenAI protocols, whose
tool-result shapes have no such field — an inline `Error: ` at the start of the
content. The flag says *that* something failed and never *why*, so the reason
has to be in the text. One
question decides where a tool puts it: does the tool produce output of its own?

- **A tool that fails with nothing else to say returns `(nil, err)`**, and its
  error string becomes the result text (`newToolOutput` in
  `internal/chat/loop_execution.go`). `read`, `edit`, `write`
  and the MCP tools all take this path, so whatever they report
  reaches the model as the error's own words — `file not found: x` for `edit`,
  `canceled` or `canceled by the user` for a stop, `timed out (30s)` for a
  limit — without any of them writing that text a second time. Every tool
  classifies a stop through the one classification (`tools.StoppedBy`), so the
  sentence is the same however the call ended and whichever tool it ended in. The
  substitution is a fallback for that case, not a general error channel: it
  fires only when the result is empty, because nothing at that layer can tell
  which part of a non-empty result is output and which is the reason.
- **A tool that produces text of its own must say why it stopped in that text.**
  `shell` is the only one. A command may have printed half its output
  before it was stopped, and that output has to be shown, so its result is never
  empty and the fallback above never applies to it. It states the reason in the
  header `commandHeader` builds, because the exit status cannot: a command this
  tool stops surfaces as an ordinary signal kill (128+signal on Unix, 1 on
  Windows), indistinguishable from any other kill. The same header is written
  into the saved file when the output is large, so a model that has to read the
  full output back through `read` is told the same thing in the same words
  (see [truncation.md](truncation.md#shell)).

Both paths deliver the same fact through the same channel — the text — from
whichever layer knows it. An error surfaces the error string; `shell`, whose
result is never empty once a command has printed, writes a sentence into its
header. The limit is spelled the way `FormatDuration` renders
`--tool-timeout` — `30s`, `5m`.

### Results, Side by Side

The shapes above produce six different texts. Seeing them beats describing
them, and three of the six correct a wrong conclusion a reader would otherwise
draw:

| What happened | The text the model gets | Written by |
|---|---|---|
| The user declined the call at its confirmation prompt | `denied by the user` | the call's own lifecycle |
| A command ran, and a person stopped the task | `EXIT CODE: 130` + `canceled by the user` + the output it had printed | `shell`'s header |
| A command ran, and something else stopped it | `EXIT CODE: 130` + `canceled` + the output it had printed | `shell`'s header |
| A command ran, and hit the limit | `EXIT CODE: 130` + `timed out (10m)` + the output it had printed | `shell`'s header |
| A call never answered, and a person stopped the task | `canceled by the user` | the step's settlement |
| A call never answered, and nothing attests a person | `did not complete` | the step's settlement |

The form all six follow — sentence-case, no terminal period, no subject, a label
upper-case — and the rule that decides whether a row may name a person are
[vocabulary.md](vocabulary.md#a-stop-in-words). What this table adds is which
layer writes each.

**The exit status misleads on its own.** The three rows a command appears in
carry the same `130`, and only the sentence separates them: read the number
alone and a ten-minute limit looks like an interruption. That is the whole
reason `commandHeader` exists. The number stays anyway — it says how the process
ended and the sentence says why this tool ended it, and dropping it because a
reason now exists would make the header's shape vary with the cause, so a reader
would infer the cause from the absence of a line.

**The rows that carry output carry output; the others carry nothing.** A call
that ran has something to show. A call that never answered has nothing, so the
settlement's sentence is not a lesser version of the header — it is the whole of
what is left. Which is also why the settlement never tries to imitate one: it has
no exit status to state and no output to quote.

**Naming a person is evidence, not shape.** Ending a context says a step was
cut; it does not say by whom, and a person's cancel, a session teardown and a
failed write to the adapter all end it the same way. Only the caller knows which
happened, so only the caller can license a sentence that names one — see
`chat.userCanceled` for what the step reads, the cause a canceller attaches for
what the caller owes, and `tools.StoppedBy` for what a tool reads off the
context its call ran under.

**A denial is a different fact from a cancellation.** A denied call never ran,
so there is no side effect to explain; a canceled one may have been mid-flight,
and the step cannot tell which of its calls were. Both sentences exist so that
neither reads as a failure — a model answers a failing tool by running it again,
which is the one thing neither a refusal nor a stop wants.

## What the Tool Timeout Does Not Do

`--tool-timeout` ends a call that **exits when its context is done**. Some do,
unconditionally: `shell` kills its child, and the MCP transport stops waiting on
its server. Others do at the points where they look — a write checks before it
begins and again once it holds the mutation lock, a read checks between the lines
it reads, an edit between the chunks it processes.

What none of them can do is exit **from inside** a file system call. Go has no
cancellable form of `open`, `stat` or `write` on a regular file, so a call parked
in one does not return when the limit passes: the limit has fired and nothing is
left to observe it, and the step waiting for that call stays open.

`fileMutationMu` behaves the same way for a different reason. It is a plain
`RWMutex`, and a cancellable lock is possible — a channel-based one could select
on the context — but nothing here needs it: a cancel now ends the step, so a call
parked on the lock costs a goroutine until the lock is released rather than the
session. Building the lock would be buying back something the cancel already
gives.

Two of those places are worth naming because neither looks like one. `read` opens
the path before reading anything, so a stalled mount or a FIFO with no writer
holds the call in `open`. `shell` resolves `workdir` — a stat on the path the
model named — before the limit is installed at all, so there is no deadline for
it to fire; the default path names no directory and does not stat. The outcome is
the same in both: the step waits, and cancel ends it.

This is why cancel is the way out and the limit is not. Cancel ends the step
whatever is running and reports how many calls it left behind (see
[Error Handling](#error-handling)), so a stuck call costs a step, not the
session.

### What a stop does not say

Three things the sentences above cannot carry, each for a reason rather than by
oversight.

**It does not say who asked.** SIGINT and SIGTERM both reach the session as one
`CancelTask()` call, and both attach the cause that licenses `canceled by the
user` — so a script's `kill`, a supervisor's restart and a person's Ctrl-C are
reported alike. The attestation says a stop was requested, not by whom; telling
a daemon from a person would take a second one, and nothing today draws that
line. What each signal exits the process with is
[rawio.md](rawio.md#exit-codes).

**It does not say why the step ended.** When a provider's stream fails while a
call is running, that call's context ends and the tool reports the stop —
`canceled`. The reason is the provider's error, and it lives one layer up: it is
reported to the user, never written into a result. A person's stop *is*
distinguishable from it, because that one is attested; what is missing is the
cause of an unattested one. Supplying it would mean the step rewriting a result
the call already raised itself, and one frame per call is what keeps the window
and the record saying one thing.

**It does not interrupt a whole-file read.** `read` checks the context between
the lines of a ranged read; the full-file path reads with `io.ReadAll` and
checks nothing. A cancel during one is therefore caught by the step's
settlement rather than by the tool, and the result carries whichever sentence
the settlement chose.

## Where the Tool Timeout Is Stated

Not in a tool description. The description is part of the prompt prefix the
provider caches, so a value a startup flag sets (`--tool-timeout`) would be
spelled into the head of every request, and any change to it would cost a full
re-write of that prefix while buying the model a limit it cannot apply until it
hits one. It is stated where it is actionable instead: `timed out (30s)`
in the result of the call it stopped. That result text is paid for only when a
limit is actually reached.

The shell-dependent fragment stays. It varies with the shell the host detected
(`ALAYACORE_SHELL` overrides the detection), and that variance cannot be
removed: a model cannot write a command without knowing which syntax it is
writing. The same fragment carries the stable working-directory sentences —
"Commands already start in the current working directory. Use the workdir
argument to run in another directory; do not prepend cd." — which are the one
home of that rule (see
[architecture.md](architecture.md#current-working-directory)). The timeout
could be, because it bought nothing until it was hit — it is gone,
`shell.PromptFragment` is the whole description, and `shell_tool_test.go` pins
that: the description is byte-identical whether the limit is 0 or 30s.

## What a Tool's Text May Say

That text is the only channel, so every word in it is paid for on every call.
One rule keeps it honest: **name what failed, say what the caller cannot derive,
and nothing else.**

- **Nothing the caller sent comes back.** The arguments are in the model's own
  history, so echoing them adds bytes without adding information. `edit`
  used to append the whole `old` to a failed match — re-sending, escaped,
  a payload the model had just written, in a message whose only reader already
  knew its contents. The rule is about payloads: a single path is the exception,
  because it is what the message is *about* (see below).
- **A media result carries the media alone.** A read on an image returns the
  image and no line naming it. The path is the caller's own argument, the media
  type is inside the data URI, and every layer that has to name the media does so
  in the words its own reader needs: the terminal draws `wire.MediaLabel`
  (`📷 Image`, the label a user's attachment already carries), and each provider
  either says where the media went or that it did not arrive
  ([providers.md](providers.md)). A confirmation beside the pixels would be a
  second copy of the caller's argument, written by the tool instead of by the
  reader it belongs to.
- **What the caller could not know is stated.** This is the inverse defect, and
  the more damaging one, because silence reads as an answer. The line runs
  through *paths*. One the caller supplied is reported as supplied: the system
  prompt already states the working directory, so re-stating it resolved adds
  nothing the model cannot join itself. One the tool **chose or found** is
  reported absolutely, because only that form resolves from where the reader
  stands — a temp file's location exists only as the tool made it, and a
  symlink's target is stored relative to the link's own directory, so echoing it
  raw names a path that resolves from nowhere. What must be *stated*, rather than
  echoed, is the part of a result the caller cannot derive. The tools that take a
  path tell a dangling symlink apart from a missing file rather than reporting
  "not found" for a path that exists: `read`, `edit` and `write` say it in the
  same words, because each reads the condition from `internal/atomicfile`'s
  `Resolve` rather than deciding for itself. Only the verb is the tool's own —
  "cannot read", "cannot edit", "cannot write".
- **A refusal states the state it leaves.** The same IO failure can leave opposite
  states, and only the message tells them apart: `edit` in a read-only directory
  opened the source for reading and wrote nothing, so it adds "the file is
  unchanged", while `write`'s in-place fallback truncated the target before
  failing, so `internal/atomicfile` says the previous content is lost. Neither
  state is derivable from the failure or from the file's permissions, which look
  fine in both cases.
- **A next step is not a diagnosis.** `old not found` has several causes —
  a stale read, a mis-transcription, differing whitespace — and every one of them
  has the same remedy, so the message states the remedy (read the file, copy from
  what came back) instead of guessing at a cause. A guess that is wrong sends the
  model to fix something that was never broken.
- **A partial result is still a result.** A command that printed matches and then
  hit an unreadable subdirectory — `rg`, say, exiting 2 with the permission
  complaint on stderr and every match it could read on stdout — is not answered
  as a whole with the complaint. The output the model can check is delivered with
  the failure said beside it: `shell` prints a partial stream and a reason rather
  than nothing.
