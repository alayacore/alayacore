# Tool Output Truncation

How AlayaCore handles large outputs from tools to stay within context budgets.

## Strategy

| Tool | Behavior | File Pattern |
|------|----------|--------------|
| `read` | Truncates at 64KB with metadata header; lines above 1MB are truncated and marked; media files above 16MB (`tools.MaxMediaBytes`) are reported instead of read | N/A (in-memory) |
| `shell` | Saves to file | `cmd-*.txt` |
| MCP tools (`tools/call`, `{server}-read-resource`, `{server}-get-prompt`) | Text capped at 64KB with a truncation note; parts after it dropped; a blob above 16MB (`tools.MaxMediaBytes`) is described instead of attached | N/A (in-memory) |

Output size is bounded in **memory** as well as in what the model sees. A tool
stream is kept in RAM only up to the 64KB budget; beyond that it spills to a
scratch file and the remainder streams to disk, so a command that prints
gigabytes cannot grow the process — previously the cap decided what the model
saw but not what alayacore allocated, and a non-terminating producer (with the
default unlimited `--tool-timeout`) would run until the OOM killer ended the
session.

## read

Files larger than 64KB are truncated at a line boundary with metadata:

```
[Lines 1-3375 of 10000 | 64.0KB of 760.6KB shown]

[file content...]
```

- Agent can use `start-line`/`num-lines` to read specific ranges. A range is
  paged, not exempt: it holds the same 64KB budget, and when the range is larger
  the reply says which `start-line` continues (`[Lines 1-5957 | the read stopped
  at the 64KB text budget; pass start-line=5958 to continue]`). Naming a start
  line used to be the cheap way around the budget, which put an arbitrarily large
  file into the context in one reply
- No file is created; truncation happens in-memory
- **Individual lines are capped at 1MB while scanning.** A longer line is kept up
  to the cap and the remainder is dropped without being buffered, still counting
  as one line — that is what keeps a file made of very long single lines readable
  at all, because a line has to be tokenized just to be counted, so an uncapped
  one would fail the whole read, `start-line`/`num-lines` ranges included. The 64KB budget
  is the smaller bound on what a reply carries, so a line cut by the cap is
  reported by the budget's wording — including the one case a `start-line` cannot
  reach: a first line longer than the whole budget says its remainder needs
  `shell` (e.g. `cut -c`)
- The 64KB budget is enforced even when the *first* line is larger: it is cut
  to the budget rather than emitted whole
- An empty result is explained rather than left ambiguous, so the agent cannot
  mistake a bad index for an empty file and overwrite it:
  `[start-line 99 is past the end of the file (3 lines); no content to read]`
  or `[file is empty — 0 lines]`
- Media files (image/video/audio/document) are embedded as base64 and
  cannot be truncated: a file above 16MB (`tools.MaxMediaBytes`) is reported
  instead of read — its size, the limit, and `shell` as the way through

## shell

Command output larger than 64KB is saved to a temp file:

```
Output (5000 lines, 194.2KB) saved to: /tmp/alayacore-1234567890/cmd-12345.txt
Use read to access specific sections.
```

Or with error:
```
Exit Code: 1
Output (5000 lines, 194.2KB) saved to: /tmp/alayacore-1234567890/cmd-12345.txt
Use read to access specific sections.
```

Or with a stop this tool caused — a `--tool-timeout` expiry, or a cancellation:
```
Exit Code: 130
Command timed out. (30s)
Output (5000 lines, 194.2KB) saved to: /tmp/alayacore-1234567890/cmd-12345.txt
Use read to access specific sections.
```

- Agent uses `read` with line ranges to access specific sections
- Same behavior for canceled/timed out commands
- The reason line is part of the output layout, so the saved file opens with the same header the result did — the model reads the same explanation whether it sees the message or reads the file back
- The exit status alone cannot say *why* a command was stopped (a timeout looks like any signal kill: 128+signal on Unix, 1 on Windows), which is what the reason line is for; `Exit Code: 1` above is a command that failed on its own and gets no reason line. See [tool-execution.md](tool-execution.md#what-the-model-sees-when-a-tool-fails)
- A timeout also names the limit it hit — `(30s)` is `--tool-timeout` as configured, rendered by `FormatDuration` (`30s`, `5m`, `300ms`). That number is stated here, at the stop, and **not** in the tool description: the description is prompt prefix, so a value a startup flag sets would invalidate the provider's cached prefix every time the flag changed.
- Exit code semantics differ by platform: on Windows, canceled/timed-out commands report exit code `1` (set by `TerminateJobObject`/`taskkill`); on Unix, a `SIGKILL`-terminated command reports `137` (128+9). See [architecture.md](architecture.md) for details.

## MCP tools

An MCP result is text a remote server chose, and the text is re-sent on every
later turn, so a `tools/call` — and equally the injected reads
`{server}-read-resource` and `{server}-get-prompt` — may add at most 64KB of
text per call (`maxToolResultText`, the budget `read` applies). The text
part that crosses the budget is cut on a rune boundary and says so; the parts
after it are dropped:

```
[MCP tool output truncated: 64KB of 200KB shown]
```

Media is never truncated, only described: an image, audio, or embedded resource
over 16MB (`tools.MaxMediaBytes`) is replaced in place by the sentence
`tools.MediaOverLimitNote` builds — what it is, its size, that base64 cannot be
cut down, and that it was NOT delivered and must not be described — for a
top-level part of `tools/call` and for a blob inside a resource read alike. It is
the same sentence `read` uses for a file over the limit; the one line each adds is
what its own caller can do about it, and only the reader of a file it chose can
ask for a smaller one. [mcp.md](mcp.md#what-a-read-may-cost) states the rule where the
injected tools are listed.

## Temp File Location

Each process gets its own directory under the system temp directory, created atomically by `os.MkdirTemp`:

```
/tmp/alayacore-1234567890/cmd-*.txt
```

The random suffix guarantees no collisions between concurrently running `alayacore` instances. The returned path is absolute, so `read` can access it regardless of the current working directory.

Oversized streams also use a scratch file in the same directory while they are
being read (`tool-output-*.tmp`). It holds the part of the stream beyond the
64KB in-memory budget and is **deleted when the tool call finishes** — only the
`cmd-*.txt` result file, which the agent was pointed at, is
left behind.

**Cleanup:**
- Automatic on normal exit (`tools.Cleanup()` in `main.go`)
- The OS typically cleans system temp on reboot
- For immediate cleanup of stray directories:
  ```bash
  rm -rf /tmp/alayacore-*/
  ```

## Related

- [Context Tracking](context-tracking.md) — How context tokens are tracked across API calls
- [Error Handling](error-handling.md) — `max_tokens` truncation vs. errors
