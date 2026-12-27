# Getting Started

## Quick Start

```sh
alayacore
```

On first run, AlayaCore auto-creates a default model config at `~/.alayacore/model.conf`: one entry per wire protocol — Chat Completions, Responses, Anthropic and Gemini — each with the `reasoning-0/1/2` blocks its provider takes, and placeholder API keys. Open the file and replace a key with your own, or edit it to point at your preferred provider; see [configuration.md](configuration.md) for the full format.

## First Steps

1. **Start a conversation** — Type a prompt and press `Enter`. The agent will stream a response.
2. **Give it a task** — Try `"read main.go and explain what this project does"`. The agent will use the `read` tool (or search with `rg` through the shell tool first), then answer.
3. **Switch models** — Press `Ctrl+P` to open the model selector. Type to filter or press `Tab` to the list, then `Enter` to select; `Ctrl+R` reloads the config.
4. **Save your session** — Type `:save my-session.alaya` or press `Ctrl+S`.

## Cross-Platform Support

AlayaCore runs on Linux, macOS, and Windows. The `shell` tool automatically detects the best available shell on startup:

| OS | Detection order |
|----|----------------|
| **Linux / macOS** | bash → zsh → sh |
| **Windows** | pwsh → powershell → cmd |

The interface itself depends on the terminal, not the OS: it writes ANSI
sequences, which every modern emulator renders. On Windows the app enables
sequence processing on the console when it starts, so `cmd.exe` and PowerShell
work as well as Windows Terminal — with two documented exceptions (multi-line
paste, cursor shape) in [Windows Consoles](tui.md#windows-consoles). Where the
terminal cannot be used at all, run a plain-text adapter (`--plainio`,
`--terseio`, `--rawio`).

The tool description is dynamically adapted so the LLM knows which shell syntax to use. You can override the detection with the `ALAYACORE_SHELL` environment variable:

```sh
# Force PowerShell Core (must be a known shell name)
export ALAYACORE_SHELL=pwsh

# Use zsh
export ALAYACORE_SHELL=zsh
```

The value is matched against the known shells by name or binary, and a value that cannot be used — a typo, or a shell that is not installed — is not swallowed: startup prints a warning naming the accepted shells and detection proceeds without the override, because the alternative is the model writing one shell's syntax while you believe it has another.

## CLI Flags

| Flag | Default | Description |
|------|---------|-------------|
| `--config-path` | `~/.alayacore/` | Config directory path (contains `model.conf`, `runtime.conf`, `mcp.conf` (optional, see [mcp.md](mcp.md)), `themes/`) |
| `--model` | *(none)* | Model name to activate (must exist in `model.conf`). Highest priority — overrides session file frontmatter and runtime config. |
| `--system` | *(none)* | Extra system prompt text. Repeatable: `--system "rule 1" --system "rule 2"` |
| `--skill` | *(none)* | Path to a **container** of skills: every immediate subdirectory with a `SKILL.md` is loaded. Repeatable for several containers — not one flag per skill, and the first one listed wins a name collision. Relative and `~` paths are resolved at startup. |
| `--session` | *(none)* | Path to session file for loading/saving conversations. A leading `~` or `~/` expands to your home directory; `~user/…` is not expanded (this program can only resolve its own) |
| `--proxy` | *(none)* | Proxy URL. Supports `http://`, `https://`, `socks5://`, and `socks5h://` schemes |
| `--max-steps` | `0` (no limit) | Maximum number of agent loop iterations per prompt. When set to 0 (the default), the agent loops until the model produces a final response. Exceeding this limit raises an error — use `:continue` to retry. |
| `--tool-timeout` | `0` (no limit) | Maximum duration in seconds for one tool call — every built-in tool and every MCP tool alike. When set to 0 (the default), a call runs until it finishes or is canceled. It ends a call that exits when its context is done; one blocked **inside** a file system call cannot be interrupted and holds the step until you cancel — see [what it does not do](tool-execution.md#what-the-tool-timeout-does-not-do). The limit is stated in the result of the call it stops — `Command timed out. (30s)` — never in a tool description: a description is prompt prefix, so a startup flag written into it would cost the provider's cached prefix a full re-write whenever it changed. |
| `--auto-summarize` | `0` (disabled) | Enable auto-summarization at given threshold percentage (e.g. `--auto-summarize=65`, 0 = disabled). Must be 0-100: above 100 the threshold could never be reached, so an out-of-range value is rejected at startup instead of silently disabling the feature. The usable ceiling is **below** 100 where the provider rejects a request whose `prompt + max-tokens` exceeds `context-limit`: there the threshold has to stay under `(context-limit - max-tokens) / context-limit` (see [context-tracking.md](context-tracking.md)). |
| `--reasoning-level` | `1` (normal) | Startup reasoning level: `0`=off, `1`=normal, `2`=max. Explicitly provided values win over the session file's saved `reasoning-level`; without the flag the saved value (or default) is used. Equivalent to running `:reasoning-level-set <level>` at startup. |
| `--tool-confirm` | *(none)* | Comma-separated tool `names` that require user confirmation before execution (e.g. `--tool-confirm shell,write`). Not compatible with `--terseio` |
| `--builtin-tools` | *(shell, read)* | Comma-separated built-in tool `names` to enable. Unspecified enables `shell` and `read` — read because it is the only built-in tool that returns media; the full set is `--builtin-tools=shell,read,edit,write`. Empty (`--builtin-tools=`) disables all built-in tools. |
| `--no-delta` | `false` | Disable the streaming delta frames (`Ax`, `Af`, `Uf`); use complete frames only. Reduces wire overhead when the adapter does not need streaming previews. |
| `--no-markdown` | `false` | Disable markdown rendering by default — new assistant text windows start in raw mode. Per-window toggling with `r` still works. |
| `--plainio` | `false` | Plain stdin/stdout mode — interactive use without a TUI (full transcript output). One mode flag per run: `--plainio`, `--terseio` and `--rawio` are mutually exclusive, and combining two exits `2` |
| `--terseio` | `false` | Read all of stdin as one prompt (or one command if it starts with `:`) and print only the final answer (stdout stays clean; errors go to stderr). Incompatible with `--tool-confirm` |
| `--rawio` | `false` | Raw frame stdin/stdout mode — pipe frames directly between agent and controlling process. Mutually exclusive with `--terseio`/`--plainio` |
| `--debug-log` | `""` | Debug log directory (`.` = CWD, or any path; omitted = disabled). Enables both API and MCP debug logging. Each run writes its own `*-<n>.log`; once 1000 are present the oldest is reused, so a long-lived directory stays bounded instead of blocking the next start. |
| `--version` | — | Print the core version and the adapter protocol version (`message version`, the number a session file's frontmatter and the first frame carry — see [architecture.md](architecture.md#session-persistence)), one per line, and exit |
| `--help` | — | Print help and exit |

## Examples

```sh
# Interactive session with default config
alayacore

# Custom config directory (must contain model.conf, runtime.conf, themes/)
alayacore --config-path ./my-config

# Override active model (must match a name in model.conf)
alayacore --model "OpenAI GPT-4o"

# Session persistence
alayacore --session ~/sessions/refactor.alaya

# Skills — one flag per container; each loads every skill directory under it
alayacore --skill ./skills                    # ./skills/inspect-image, ./skills/pdf, …
alayacore --skill misc/samples/skills         # the bundled sample

# Behind a proxy
alayacore --proxy http://127.0.0.1:7890

# Plain IO — interactive plain-text session on any terminal (no TUI)
alayacore --plainio

# Terse IO — pipe a whole prompt, get ONLY the final answer
echo "what is 2+2?" | alayacore --terseio > answer.txt
```

## Next Steps

- **[Configuration](configuration.md)** — Set up multiple models, API keys, and themes
- **[Terminal UI](tui.md)** — Learn the keybindings and commands
- **[Plain IO Mode](plainio.md)** — Use AlayaCore without a terminal UI
- **[Terse IO Mode](terseio.md)** — Read all stdin as one prompt or command; print only the final answer
- **[Raw IO Mode](rawio.md)** — Control AlayaCore programmatically via raw frames
- **[Skills System](skills.md)** — Extend the agent with custom skill packages
