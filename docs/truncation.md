# Tool Output Truncation

How AlayaCore handles large outputs from tools to stay within context budgets.

## Strategy

| Tool | Behavior | File Pattern |
|------|----------|--------------|
| `read-file` | Truncates at 64KB with metadata header; lines above 1MB are truncated and marked; media files above 16MB (`tools.MaxMediaBytes`) are reported instead of read | N/A (in-memory) |
| `execute-command` | Saves to file | `cmd-*.txt` |
| `search-content` | Saves to file when over 64KB or `max-lines` (`0` = no line limit) | `search-*.txt` |
| MCP tools (`tools/call`, `{server}-read-resource`, `{server}-get-prompt`) | Text capped at 64KB with a truncation note; parts after it dropped; a blob above 16MB (`tools.MaxMediaBytes`) is described instead of attached | N/A (in-memory) |

Output size is bounded in **memory** as well as in what the model sees. A tool
stream is kept in RAM only up to the 64KB budget; beyond that it spills to a
scratch file and the remainder streams to disk, so a command that prints
gigabytes cannot grow the process — previously the cap decided what the model
saw but not what alayacore allocated, and a non-terminating producer (with the
default unlimited `--command-timeout`) would run until the OOM killer ended the
session.

## read-file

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
  `execute-command` (e.g. `cut -c`)
- The 64KB budget is enforced even when the *first* line is larger: it is cut
  to the budget rather than emitted whole
- An empty result is explained rather than left ambiguous, so the agent cannot
  mistake a bad index for an empty file and overwrite it:
  `[start-line 99 is past the end of the file (3 lines); no content to read]`
  or `[file is empty — 0 lines]`
- Media files (image/video/audio/document) are embedded as base64 and
  cannot be truncated: files above 16MB (`tools.MaxMediaBytes`) are reported with a size-limit
  message instead of being read

## execute-command

Command output larger than 64KB is saved to a temp file:

```
Output (5000 lines, 194.2KB) saved to: /tmp/alayacore-1234567890/cmd-12345.txt
Use read-file to access specific sections.
```

Or with error:
```
Exit Code: 1
Output (5000 lines, 194.2KB) saved to: /tmp/alayacore-1234567890/cmd-12345.txt
Use read-file to access specific sections.
```

Or with a stop this tool caused — a `--command-timeout` expiry, or a cancellation:
```
Exit Code: 130
Command timed out. (30s)
Output (5000 lines, 194.2KB) saved to: /tmp/alayacore-1234567890/cmd-12345.txt
Use read-file to access specific sections.
```

- Agent uses `read-file` with line ranges to access specific sections
- Same behavior for canceled/timed out commands
- The reason line is part of the output layout, so the saved file opens with the same header the result did — the model reads the same explanation whether it sees the message or reads the file back
- The exit status alone cannot say *why* a command was stopped (a timeout looks like any signal kill: 128+signal on Unix, 1 on Windows), which is what the reason line is for; `Exit Code: 1` above is a command that failed on its own and gets no reason line. See [tool-execution.md](tool-execution.md#what-the-model-sees-when-a-tool-fails)
- A timeout also names the limit it hit — `(30s)` is `--command-timeout` as configured, rendered by `shell.FormatDuration` (`30s`, `5m`, `300ms`). That number is stated here, at the stop, and **not** in the tool description: the description is prompt prefix, so a value a startup flag sets would invalidate the provider's cached prefix every time the flag changed. The same spelling appears in `search-content`'s error text (`timed out (30s): context deadline exceeded`), so the limit reads the same whichever tool it stopped
- Exit code semantics differ by platform: on Windows, canceled/timed-out commands report exit code `1` (set by `TerminateJobObject`/`taskkill`); on Unix, a `SIGKILL`-terminated command reports `137` (128+9). See [architecture.md](architecture.md) for details.

## search-content

Search results exceeding `max-lines` **or 64KB** (whichever comes first) are saved to a temp file. `max-lines` follows the same "0 = no limit" convention as `--command-timeout` / `--max-steps`: omitted or `0` means no line cap (only the 64KB byte cap remains); a positive value caps how many matching lines are returned inline.

```
Search found 500 matching lines (194.2KB). Results saved to: /tmp/alayacore-1234567890/search-12345.txt
Use read-file to access specific matches.
```

- Agent uses `read-file` to access the full results from the saved file
- A run that hit an error and kept going is still a result: ripgrep exits 2 for an unreadable subdirectory beside readable ones and writes everything it could read to stdout, so the matches are delivered and the warning is added beside them rather than replacing them. Only a run with nothing on stdout is an error.

  ```
  Search found 500 matching lines (194.2KB). Results saved to: /tmp/alayacore-1234567890/search-12345.txt
  Use read-file to access specific matches.
  [Warning: the search was incomplete — ripgrep reported rg: /project/locked: Permission denied (os error 13)]
  ```

  The same line is appended to the saved file, for the reason the command section above gives: the file is what a model reads back through `read-file`, and a list of matches that does not say the tree was only partly read is a false negative at the point it is consulted.
- Searches run under the same global timeout as `execute-command` (`shell.DefaultCommandTimeout`, default: no limit); timed-out and canceled searches are distinguished, and a timed-out search names the limit in its error text (`timed out (30s): context deadline exceeded`) — the same fact `execute-command` puts in its header, since the tool description carries no timeout

## MCP tools

An MCP result is text a remote server chose, and the text is re-sent on every
later turn, so a `tools/call` — and equally the injected reads
`{server}-read-resource` and `{server}-get-prompt` — may add at most 64KB of
text per call (`maxToolResultText`, the budget `read-file` applies). The text
part that crosses the budget is cut on a rune boundary and says so; the parts
after it are dropped:

```
[MCP tool output truncated: 64KB of 200KB shown]
```

Media is never truncated, only described: an image, audio, or embedded resource
over 16MB (`tools.MaxMediaBytes`) becomes a note in place of the attachment —
`[image content from db omitted: 20000000 bytes exceeds the 16MB media limit]`
— in the same shape for a top-level part of `tools/call` and for a blob inside a
resource read. [mcp.md](mcp.md#what-a-read-may-cost) states the rule where the
injected tools are listed.

## Temp File Location

Each process gets its own directory under the system temp directory, created atomically by `os.MkdirTemp`:

```
/tmp/alayacore-1234567890/cmd-*.txt
/tmp/alayacore-1234567890/search-*.txt
```

The random suffix guarantees no collisions between concurrently running `alayacore` instances. The returned path is absolute, so `read-file` can access it regardless of the current working directory.

Oversized streams also use a scratch file in the same directory while they are
being read (`tool-output-*.tmp`). It holds the part of the stream beyond the
64KB in-memory budget and is **deleted when the tool call finishes** — only the
`cmd-*.txt` / `search-*.txt` result file, which the agent was pointed at, is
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
