# Plain IO Mode

`--plainio` runs AlayaCore as a plain stdin/stdout process with no terminal UI — no ANSI codes, no TTY detection, so it works on any terminal, including teletype. It is designed for **interactive use without a TUI**: it shows the full conversation (echoed prompts, reasoning, tool calls, results). For scripts and pipes that only need the final answer, use [`--terseio`](terseio.md) instead.

## Input

- Each line from stdin is treated as a separate prompt, and prompts run one at a
  time. A line holding only whitespace is nothing to send, like an empty line —
  the TUI refuses such a draft out loud, a pipe has no box to clear. Interactively that means as many as you care to type; on a **pipe** it
  means the first one, because the rest arrive while it is still running (see
  the note below)
- A trailing backslash (`\`) continues the prompt on the next line:

```
This is a single \
prompt that spans two lines.
```

- **`Ctrl-D`** (EOF): closes stdin. After EOF, the program waits for the
  current task to finish, then exits with code `0` — like `:quit`,
  regardless of whether any task errored during the session.
- **`Ctrl-C`** (SIGINT): cancels the current task through the session
  (same effect as typing `:cancel`) — tool processes are aborted cleanly
  and the session **continues**, so you can keep typing prompts. When no
  task is running, it reports `[error: nothing to cancel]`. The process
  exits only via `:quit`/`:q` or Ctrl-D; it never exits via Ctrl-C.
- **SIGTERM**: unlike Ctrl-C, this asks for the process, not for the task.
  It cancels the running task, sends the `:quit` the exit already goes
  through, and leaves as `143` (128+SIGTERM) — which is what `kill`'s
  default signal answers to when nothing catches it.
- **`:quit` / `:q`**: stops reading input; the program waits for any running
  task, then exits with code `0`.

> Task errors (API failures, max steps, ...) are reported as `[error: ...]`
> and the session **continues** — plainio is interactive, so you can keep
> typing prompts after an error. Errors never terminate the session and
> never affect the exit code. Scripts that need a failure signal on task
> errors should use [`--terseio`](terseio.md).

> **⚠️ One task at a time.** Plain IO processes prompts **one at a time**
> and has no task queue. If you pipe multiple prompts into stdin, the **first**
> one starts the task; the ones that arrive while it runs are **steered** into
> it — spliced in at the next step boundary (`session/session_steering.go`) rather
> than refused — so the model sees them as one or two tasks, not as separate
> exchanges. Anything left when the task ends is delivered as the next prompt.
> Which refusal you see depends on how far along the session is:
> ```
> [error: MCP servers are still initializing or OAuth authorization is pending. Please wait for initialization to complete.]
> [error: Too many prompts are already queued for the running task; this one was not queued. Wait for it to continue, or cancel it.]
> ```
> The first is the transient one — the session has not finished starting (MCP
> init) and is already holding the prompt you sent; the second is the
> steering queue being full (more than `maxSteeringParts` parts were piped in
> behind a single task), reported as a `steering` message with phase `refused`. Interactively neither is a wall: the prompt you type
> after a task finishes is accepted normally.
> For scripting multiple questions, use `--terseio` (one message per
> invocation) or launch `alayacore --plainio` once per prompt (the process
> spawn cost is negligible).

## Output

All output is plain text with no ANSI escape codes:

| Content | Format |
|---------|--------|
| Assistant text | Printed directly |
| Reasoning | Printed directly |
| User prompts | `User: prompt` (own line; blank line after, blank line before when the previous message ended with a newline) |
| Tool calls | Raw JSON (`call-id`, name, input) |
| Tool results | Raw JSON (`call-id`, output, is-error) |
| Command results | Success: rendered from the structured result (e.g. `Session saved to <path>`); commands whose effect is self-evident (e.g. `:cancel`, `:reasoning-level-set`) are silent; failure: `[error: message]` (does not affect exit code) |
| Errors | `[error: message]` |
| Notifications | `[message]` |
| Tool confirmations | `[tool-confirm: allow tool "<call-id>" to run?]` |
| MCP init progress | `[mcp: connecting "server"]`, `[mcp: connected "server"]`, `[mcp: failed "server": error]`, `[mcp: waiting for authorization for "server"…]` |

Respond with `:tool-confirm <call-id>` to allow or `:tool-decline <call-id>` to deny.

A blank line separates messages of different types.

### MCP Support

MCP servers work the same as in the TUI: configured servers connect at
startup and their tools (and `tool-confirm` prompts) behave identically. Each
prompt is sent as soon as it is read; a prompt that arrives before MCP
initialization has settled is held by the session and runs as soon as it is
ready, so an early prompt is never rejected with `state-mcp-not-ready` and there is
nothing to retype. Commands (`:mcp-skip`, `:quit`, …) are never held.
When a server requires OAuth authorization, plainio prints the
authorization URL, starts a local callback server, and opens the browser
automatically — once you authorize, the code is submitted for you. If
the browser doesn't open, visit the printed URL and type
`:mcp-authorize <server> <code> <redirect_uri>`; use `:mcp-decline
<server>` to skip a server or `:mcp-skip` to abort MCP init. See
[OAuth](oauth.md) for the full flow.

> ⚠️ **Piped stdin cannot type a code.** When the automatic callback does
> not arrive (the browser could not be opened, or the 5-minute wait timed
> out) and stdin is not a terminal, plainio **declines** the server instead
> of printing manual commands — there is nothing to type them into. MCP
> init then settles and your prompt runs without that server's tools.
> Manual `:mcp-authorize`/`:mcp-decline` instructions are only printed on a
> terminal.

> 💡 **Just want the final answer?** Use `--terseio` instead — it reads all
> of stdin as one prompt (or one command if it starts with `:`) and prints
> only the final answer (errors to stderr).
> See [Terse IO Mode](terseio.md).

## Session Persistence

> ⚠️ A **pipe** can send one prompt per invocation (see the note above), so
> multi-step *scripting* needs saving and resuming with `--session`. Interactive
> use keeps the whole conversation in one invocation; the session file is what
> survives it.

Plain IO can persist conversations using a **session file**, just like the
TUI mode. The session file records every task (prompts, assistant replies,
tool calls, tool results) in key-value frontmatter + one frame per line.

**How it works:**

1. **Auto-save** — After each prompt completes, the conversation is
   automatically saved to the session file (a failed save is reported as
   `[error: Auto-save failed: ...]`). The file is up to date at every
   prompt boundary. During a multi-step prompt, completed steps are
   synced into the in-memory conversation and captured by a mid-task
   `:save`, but the file itself is only written at completion / on
   `:save` — not per step.
2. **Auto-restore** — When you start with the same session file, the
   previous conversation is loaded and replayed so the assistant sees
   the full history.
3. **Multiple questions, same conversation** — Each `--plainio`
   invocation adds one task to the conversation.

**Example — multi-step conversation with session persistence:**

```sh
# First prompt — creates the session file
alayacore --plainio --session my-convo.alaya <<< "my name is Alice"

# Second prompt — loads the previous conversation, appends this task
alayacore --plainio --session my-convo.alaya <<< "what is my name?"

# Third prompt — session now has 3 tasks
alayacore --plainio --session my-convo.alaya <<< "remember this fact: dogs are fluffy"
```

A session file is text: one frame per line after the key-value frontmatter, holding conversation content only (`UE`/`CE` are stream delimiters and are refused in a file, since the loader groups frames into messages by role and a delimiter is a boundary it cannot honor). `cat` shows the conversation, `grep` finds a task in it, and `cut -c3-` drops a frame's tag when you want the value on its own. `--plainio` replays the conversation instead.

## Examples

```sh
# Interactive session on any terminal (type a prompt, Ctrl-D to end)
alayacore --plainio

# Interactive session with a saved conversation
alayacore --plainio --session my-convo.alaya

# Pipe a single question (works, but --terseio is cleaner for scripts)
echo "what is 2+2?" | alayacore --plainio
```

> 💡 **Scripting or piping?** Use [`--terseio`](terseio.md) — it reads all of
> stdin as one prompt (or one command if it starts with `:`) and prints only
> the final answer (errors to stderr).
