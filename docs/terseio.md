# Terse IO Mode (`--terseio`)

`--terseio` is the scripting-focused counterpart of `--plainio`: it reads
**all of stdin as a single prompt** — or, if the input starts with `:`, as a
**single command** — and prints **only the final answer** to
stdout. Everything in between — reasoning, tool calls, tool results, prompts,
notifications — is suppressed. The full conversation is still persisted in the
session file (`--session`), so follow-up invocations see the complete history
even though it was never printed.

Use it when you want a clean, pipeable answer:

```sh
echo "what is 2+2?" | alayacore --terseio
alayacore --terseio < question.txt > answer.txt
```

## Contract

| Stream | Content |
|--------|---------|
| stdin | The entire input, read until EOF, treated as **one** message. If it starts with `:`, it is **one command** (sent as a CI frame); otherwise it is **one prompt** (inner newlines preserved, trailing newlines trimmed) |
| stdout | Only the final assistant text answer (with a trailing newline) |
| stderr | Errors (`[error: ...]`), notifications (`[...]`), informative command results (e.g. `[Session saved to ...]`) |
| exit code | `0` success, `1` session or command error, `2` flag conflict (`--tool-confirm`, or a second mode flag), `130` SIGINT, `143` SIGTERM |

**`Ctrl-C`** (SIGINT) cancels the running task through the session
instead of killing the process: the task (and its tool processes) is
aborted cleanly, the buffered final answer is **discarded** (no partial
output on stdout), and the process exits `130` (128+SIGINT) — scripts
still detect the interruption by exit code. Ctrl-C during the stdin read
phase (interactive use without EOF) aborts the read; Ctrl-C after the
task finished only forces the exit code.

**SIGTERM** is caught for the same reason and does the same thing: this
adapter is not interactive, so a signal from outside means "shut down"
either way. It reports `143` (128+SIGTERM), which is what `kill` — whose
default signal it is — answers to when nothing catches it. Catching it is
what keeps the work: on the default disposition the task would not be
cancelled, the session would not write itself, and the tools it had
spawned would outlive the process in a session of their own.

Once a task is running, any SM error sets exit code `1` — including failed
persistence (auto-save, pre-summarize backup) and failed auto-summarization, which
ends the task rather than sending the oversized request. Such errors also discard
the buffered final answer: a script should retry or inspect the session file.

Errors that arrive **before** the session accepts a task are diagnostics about the
machine rather than a verdict on the run: a `model.conf` block rejected beside a
usable one, a theme file that does not parse, an MCP server that could not
connect. They are printed to stderr and change neither stdout nor the exit code —
the answer that was produced is still the answer. A configuration that cannot run
at all never reaches a task; it fails at startup with exit code `1`.

Empty stdin — and an input that holds only whitespace, which has no visible content in it to be a prompt — sends no prompt and exits `0` with empty output.

If the final assistant message contains **no text**, stdout is empty — an
intermediate text from an earlier message is never printed as if it were the
answer. A task does not end on such a message either: a step that answered nothing
is a failure, reported (and, where the caller can resume it, continued) rather than
landing as a silence — see
[error-handling.md](error-handling.md#a-step-that-answered-nothing). Use the exit
code and the session file to diagnose the remaining case, a task whose answer was
already delivered in an earlier step.

## Commands

If stdin (after trimming trailing newlines) starts with `:`, the **whole
input is sent as one command** — `:continue`, `:cancel`, `:save /tmp/x`,
`:model-set <id>`, ... all work. The command name is the text up to the
first whitespace (space, tab, or newline); the rest is the argument text,
so multi-line command input is fine:

```sh
# Retry the last prompt (after a max-steps / API error)
alayacore --terseio --session my-convo.alaya <<< ":continue"

# Save the session, then check the exit code
alayacore --terseio --session my-convo.alaya <<< ":save backup.alaya"
```

> ⚠️ **Commands and prompts cannot be combined in one invocation.** terseio
> reads all of stdin as *either* one command *or* one prompt. To run a
> prompt with a non-default reasoning level, use `--reasoning-level` instead
> of a `:reasoning-level-set` command:
>
> ```sh
> # Reasoning off for a cheap one-shot query (flag instead of :reasoning-level-set 0,
> # because ":reasoning-level-set 0" would consume stdin as the command)
> alayacore --terseio --reasoning-level 0 <<< "summarize this file"
> ```

- Command **errors** go to stderr and set exit code `1` — a failed command
  is a failure signal, so scripts can react.
- Command **successes** print informative results to stderr (e.g. `:save` →
  `[Session saved to backup.alaya]`) and stay silent for self-evident ones
  (`:cancel`) and async task commands (`:continue`, `:summarize`) whose real
  feedback is the final answer on stdout.
- `:quit` / `:q` ask the session to end — they are sent as the quit command,
  like any other command — and exit cleanly (code `0`), like in plainio.
- ⚠️ **The `:` prefix is not escapable** — a prompt that genuinely starts
  with `:` must be run via `--plainio` (or a leading space added).

> ⚠️ **`--terseio` and `--tool-confirm` are mutually exclusive.** terseio
> consumes all of stdin as the prompt/command, so tool confirmations (normally
> answered via subsequent stdin lines) could never be resolved. The
> conflict is rejected at startup with exit code `2`. Use `--plainio`
> if you need interactive tool confirmation.

## MCP

Configured MCP servers connect at startup, exactly as in the TUI and
plainio. The one prompt (or command) is sent as soon as stdin has been read:
if MCP initialization has not settled yet the session holds the prompt and
runs it as soon as it is ready, so a piped prompt is never rejected with
`state-mcp-not-ready` and nothing in the adapter waits for a frame.

When a server requires OAuth authorization, terseio runs the same automatic
callback flow as plainio (shared code): it starts a loopback callback
server, opens the browser, and submits the authorization code itself. No
stdin is needed, which is what makes the flow work in a pipe. MCP progress
and the authorization URL are written to **stderr** (stdout stays a pure
answer channel).

A server whose automatic authorization does not complete — the browser
could not be opened, or the callback wait timed out after 5 minutes — is
**declined**: terseio has nowhere to type a code, and leaving the server
pending would hang initialization forever. MCP init then settles and the
prompt runs without that server's tools. The session reports the declined
server as an MCP failure, which — like any SM error — sets exit code `1`
and discards the buffered answer; remove authorization-protected servers
from `mcp.conf`, or use `--plainio` on a terminal, if a run must not depend
on a browser. `Ctrl-C` during the wait aborts the run (exit `130`).

## Differences from `--plainio`

| | `--plainio` | `--terseio` |
|--|-------------|-------------|
| stdin | line-based prompts (backslash continuation for multi-line) | all of stdin = one prompt or one command |
| stdout | full transcript: prompts, reasoning, tool JSON, results | final answer only |
| errors | printed to stdout, never affect exit code | printed to stderr; session **and command** errors set exit code 1 |
| tool confirmations | interactive (`:tool-confirm <call-id>` / `:tool-decline <call-id>`) | rejected at startup (`--tool-confirm` conflict) |
| MCP OAuth authorization | automatic (callback server + browser) with manual fallback | automatic (callback server + browser), shared with plainio; a server that cannot be authorized automatically is declined (there is nowhere to type a code) |
| commands (`:save`, `:continue`, ...) | any line starting with `:` is a command | whole stdin starting with `:` is one command |

## Examples

```sh
# One-shot answer — the file contains ONLY the answer
echo "explain gravity in one sentence" | alayacore --terseio > answer.txt

# Multi-line prompts work naturally (no backslash continuations)
alayacore --terseio < prompt.txt

# Pipe the answer into another tool
alayacore --terseio < question.txt | jq -r .

# Multi-task: persist the conversation, print only the new answer each time
alayacore --terseio --session my-convo.alaya <<< "my name is Alice"
alayacore --terseio --session my-convo.alaya <<< "what is my name?"

# Check success without mixing diagnostics into the answer
if alayacore --terseio < question.txt > answer.txt 2> err.log; then
  echo "answer: $(cat answer.txt)"
else
  echo "failed: $(cat err.log)"
fi
```

## Notes

- **`--session`** — intermediate content (tool calls, reasoning) is saved to
  the session file once the task completes (auto-save), so a follow-up
  invocation sees the full history even though it was never printed.
- **Error recovery** — after a task error (`--max-steps`, API failure, ...)
  the script can retry without re-sending the prompt: `alayacore --terseio
  --session my-convo.alaya <<< ":continue"`. The error itself is never
  persisted into the session, so the retry is clean.
- **`--tool-confirm`** — rejected at startup (`exit 2`): terseio consumes
  stdin, so confirmations could never be answered. Use `--plainio` if you
  need interactive confirmation.
- **Ctrl-D / EOF** ends the input; the process exits after the task or
  command finishes. **Ctrl-C** exits immediately (exit code 130).
- **Not a TUI** — no terminal features are used, so it works on any terminal, including teletype,
  or in pipelines, just like `--plainio`.
