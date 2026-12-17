# Dependencies

This document explains AlayaCore's key dependencies and why each is needed.

## Table of Contents

- [TUI Framework](#tui-framework)
- [Styling](#styling)
- [Low-level Text Processing](#low-level-text-processing)
- [Utility Libraries](#utility-libraries)

---

## TUI Framework

### Self-built TUI stack (`internal/adapters/terminal`) — Terminal UI

The terminal adapter runs on a self-hosted minimal TUI stack (see
`docs/tui-architecture.md`), replacing the former Bubble Tea + Lip Gloss
dependency:

- **`elm/` (the Elm package)** — the core: `Msg`/`Cmd`/`Model`/`View`, the
  event loop (`program.go`: `Update`/`Cmd`/`Msg` dispatch, batches and
  sequences, timers (`Tick`), quit, panic recovery — terminal always
  restored), the sealed message set and the input reader (`key_parser.go`:
  byte stream → key messages, streaming escape sequence state machine,
  bracketed paste passthrough, UTF-8), the editor handoff and Ctrl-Z suspend
  (`exec.go`)
- **`keys/` (the key vocabulary)** — `Key`, `KeyMod`, `Chord` and the key
  codes: what a key is and the identity a binding switches on, below the
  parser and the bindings that both name it
- **`termio/` (the terminal I/O package)** — TTY opening (`/dev/tty` fallback,
  `CONIN$`/`CONOUT$` on Windows), raw mode via `golang.org/x/term`, and the
  platform's sequence-processing mode via the `enterVT`/`exitVT` hooks in
  `console_unix.go` / `console_windows.go`
- **`screen/` (the screen package)** — alternate screen, cursor management, and
  the raw passthrough frame renderer, in `screen/screen.go` (frame shape and its
  wrapping in one synchronized update: [Line Wrapping](tui.md#line-wrapping))
- **`text/` (the text package)** — the wrap that keeps ANSI styles across a
  line break (`wrap.go`), tab expansion, markdown tables (`markdown.go`) and
  the edit-file line diff (`diff.go`); everything it measures and cuts comes
  from `internal/cellwidth`
- **`style.go` / `wrap.go`** — the styling layer (below); what `wrap.go` keeps
  here is the half that renders with a `Style`

The stack keeps the external interface (`adapter.go`, `OutputWriter`,
protocol layer) unchanged; the app's `Terminal.Update` message types are
self-defined (`Update`, `Cmd`, `Msg`, `ScreenSizeMsg`, ...) — see
`docs/tui-architecture.md` for the design rationale.

---

## Styling

### Self-built style layer (`style.go`, and the styled half of `wrap.go`) — Style Rendering

CSS-like style definitions for terminal text, byte-compatible with the
former Lip Gloss output (locked by `style_test.go`):

- **Style definitions**: foreground, background, bold, italic, underline,
  strikethrough; SGR generation via `github.com/charmbracelet/x/ansi`
- **Width/height helpers**: `Width()` / `Height()` for measuring rendered
  text
- **Text wrapping**: `text.WrapWriter` re-applies the active ANSI style after
  every newline, so every visual line is self-contained (the soft-wrap
  fragment pipeline depends on this)

---

## Low-level Text Processing

### `github.com/clipperhouse/displaywidth` — the one width table (direct dependency)

Every answer to "how many cells does this occupy" and every "cut this string at N cells" comes from this library, through `cellwidth.go`, from one `Options` value constructed there:

```go
// internal/cellwidth/cellwidth.go (package cellwidth)
var widthModel = &displaywidth.Options{EastAsianWidth: false}

func Width(s string) int                 // this table; byte-wise for plain ASCII
func Take(s string, cells int) string    // leading whole clusters
func Tail(s string, cells int) string    // trailing whole clusters

// Measure answers "how wide" and "which walking route" in one pass, so a caller
// that cuts one string twice prices it once. Plain ASCII never reaches the table.
func Measure(s string) Measured
func (m Measured) Head(cells int) string     // Take, measurement hoisted
func (m Measured) Tail(cells int) string     // Tail; backwards on plain ASCII

// the breakers: one escape-aware cluster walk (Walk) over the same table
func Hardwrap(s string, width int) string        // rows of at most width cells
func Keep(s string, n int) string                // leading n cells, escapes kept
func Drop(s string, n int) string                // the complement of Keep
func Cut(s string, left, right int) string       // cells [left, right)
func RuneBoundary(s string, i int) int           // a byte offset, off any split rune
```

Three properties follow, all pinned by `cellwidth_test.go`:

- **Measuring and cutting cannot disagree.** They used to: rows were sized with `ansi.StringWidth` and cut with `rivo/uniseg`'s cluster widths, and the two tables answer differently for some single clusters — a keycap (`1` + U+FE0F + U+20E3) is 1 cell to uniseg and 2 to displaywidth. A 4-cell budget then received 5 cells, and the row shifted the next one. `cellwidth_test.go` re-measures every cut at every budget and fails on an overrun; run against the previous implementation it names the keycap and the variation-selector cases.
- **Measuring and breaking cannot disagree either.** The breakers are that package's too (`cellwidth.Hardwrap`, `cellwidth.Keep`/`cellwidth.Drop`/`cellwidth.Cut`), and nothing in the adapter calls `x/ansi`'s. Its `Hardwrap`/`Cut` walk *bytes* and form a grapheme cluster only when the lead byte is non-ASCII, so they under-bill a cluster that starts with an ASCII character and hand back rows *wider than the budget they were given* — the mechanism, the on-screen consequence and the measurements are `cellwidth.go`'s header, point 3. `TestHardwrapNeverOverrunsItsBudget` and `TestWrapVisualLinesRowsFitTheBudget` hold the row-level promise; `TestViewAlwaysFillsScreen` and `screen_repaint_invariant_test.go` hold the frame-level one.
- **The environment cannot retune the layout.** `x/ansi` reads `RUNEWIDTH_EASTASIAN` in its own package `init` and, when it says true, charges East-Asian-Ambiguous glyphs (`│ ─ … — · • ↓ ∞`) two cells; nothing of ours runs early enough to undo it (an `init` in this package, or an `os.Unsetenv` in `main` — measured, both too late). Holding our own options is what makes the adapter's numbers not move. `TestCellWidthIgnoresRunewidthEastAsian` proves it by re-executing the test binary with the variable set.

Cluster boundaries come from `github.com/clipperhouse/uax29/v2/graphemes`, which displaywidth and `x/ansi` both segment with; it stays an indirect dependency. `cellwidth.Walk` reaches it through `displaywidth.Options.StringGraphemes` with the control-sequence options on, which is what lets a breaker keep an escape sequence attached to the row it sits in without a second width table.

### `github.com/charmbracelet/x/ansi` — protocol, SGR, and escape removal

Everything that speaks to the terminal. It is **not** where a line ends: every breaker and cutter is `cellwidth.go`'s (see the displaywidth section for the defect that moved them), and the word wrapper it used to provide went away with the block width that reached it (`style.go`'s note on `Style`).

**① Output sequences and SGR (`screen/screen.go`, `style.go`, `wrap.go`)** — cursor addressing and erase, alt screen, bracketed paste, focus reporting, cursor style and color, OSC-8 hyperlinks, and the SGR attribute order the styling layer is byte-compatible with. That role — not width — is why the dependency is here: every one of its production references is a sequence, a color or parsing. Counted by syntax tree rather than by grep — every `ansi.X` selector in every non-test file, with `go/ast` over `internal/` — so a mention in a comment is not counted and a symbol cannot hide. The same walk finds no reference at all to `Hardwrap`, `Wrap`, `Wordwrap`, `Cut`, `Truncate` or `TruncateLeft`, in production or in tests; `StringWidth` survives only in `TestCellWidthMatchesAnsi`, which pins this project's table against the library's.

**② Parsing the escape sequences inside a wrapped row (`text/wrap.go`)** — `ansi.Parser` reads SGR and OSC-8 as they pass through `WrapWriter`, so the active style and hyperlink can be re-emitted after every newline.

**③ Removing escapes before measuring (`cellwidth.go`)** — `cellwidth.Width` strips through `ansi.Strip`, which understands the full ECMA-48 grammar including 8-bit C1; displaywidth's own escape handling needs a second option for those and measures them differently (measured: 6 cells against 4).

**Why plain text alone cannot do the measuring**

| Scenario | `cellwidth.go` | `runewidth` alone |
|----------|--------|-------------|
| `cellwidth.Hardwrap("\033[32mHello\033[0m", 3)` | `"\033[32mHel\nlo\033[0m"` ✅ | `"\033[32mHel"` ❌ (counts ANSI as visible width) |
| `cellwidth.Keep("\033[32mHello\033[0m", 3)` | `"\033[32mHel\033[0m"` ✅ | `"\033[32mH"` ❌ (truncates mid-ANSI) |
| `cellwidth.Width("\033[32mHello\033[0m")` | `5` ✅ | `16` ❌ (counts ANSI bytes) |

Since the project processes large amounts of styled text (containing ANSI codes), escape-aware measurement is required on one side or the other. `cellwidth.Width` strips (③ above); the breakers cannot strip — a cut row is still styled — so they walk clusters with displaywidth's control-sequence options on instead. Three checks hold the routes to each other and to the library: `TestCellWidthMatchesAnsi` (against `ansi.StringWidth`), `TestCellWidthAgreesWithTheTableOnASCII` (the byte-wise ASCII route against this table, over every ASCII byte — needed because `cellwidth.Width` and `cellwidth.Walk` now price ASCII through the *same* function, which leaves `TestWalkCellsAgreesWithCellWidth` unable to catch a rule wrong for both), and `TestWalkCellsAgreesWithCellWidth` (the two routes through the same library returning one number).

### `github.com/mattn/go-runewidth` — transitive dependency only

Per-rune width lookup, with no knowledge of grapheme clusters: `❤️` (heart + variation selector) is 1 cell instead of 2, a ZWJ family emoji is 8 cells instead of 2. Wrong widths break truncation (overflow), cursor placement (off by a cell), and horizontal scrolling, so no code of ours measures with it. It stays in the build because `x/ansi` links it for its `WcWidth` methods (`StringWidthWc`, `TruncateWc`, ...), which this project never calls.

---

## Utility Libraries

### `golang.org/x/term` — Terminal Mode, Size, and Raw Mode

```go
// adapter.go — initial layout
w, h, err := term.GetSize(int(os.Stdout.Fd()))

// term_io.go — raw mode for the session
st, err := term.MakeRaw(int(t.in.Fd()))
```

The four calls the TUI cannot work without: `IsTerminal` (decide whether there
is a terminal to take over), `GetSize` (layout), `MakeRaw`/`Restore` (the
enter/exit pair around every frame). Note for Windows: its `makeRaw` also sets
`ENABLE_VIRTUAL_TERMINAL_INPUT` on the input handle, which is what made keystrokes
arrive as byte sequences when the console was read as a byte stream. It still sets
it, and `Restore` still clears it, but the program no longer depends on it: the
console is read as events and the sequences are produced here
(`console_events.go`). It does nothing at all to the output handle, which is what
`console_windows.go` is for.

### `golang.org/x/sys` — Platform Calls Below the Standard Library

Four uses, all of them the reason a plain `os`/`term` call is not enough:

- `unix.Poll` — the timeout-bounded input read (`program_keys_unix.go`), which
  is what lets the loop notice the pause request while parked.
- `windows.GetConsoleMode`/`SetConsoleMode` — ANSI sequence processing and the
  QuickEdit clear (`console_windows.go`).
- `windows.GetNumberOfConsoleInputEvents` — the count of events already queued,
  which is what lets the Windows input read return in bounded time
  (`program_keys_windows.go`). `ReadConsoleInputW` has no binding in the package,
  so that one call goes through `windows.NewLazySystemDLL`, the route the package
  takes internally.
- Windows job objects — `CreateJobObjectW`/`AssignProcessToJobObject`/
  `TerminateJobObject` through a `kernel32` lazy DLL, with `taskkill` as the
  fallback, to kill a tool's whole process tree
  (`tools/shell/terminate_windows.go`).

### `golang.org/x/net` — the SOCKS5 proxy dialer

One package is used, `golang.org/x/net/proxy`, and only for `--proxy
socks5://…` / `socks5h://…`. Nothing else in the request path comes from it: the
client is `net/http`, an HTTP or HTTPS proxy is `http.ProxyURL` (standard
library), and the transport is a clone of `DefaultTransport` narrowed to HTTP/1.1
(`internal/httpx`).

Dropping it would drop SOCKS5, which is the only way to reach a provider through
an egress that offers nothing but a SOCKS port — an SSH `-D` tunnel, a local
proxy's mixed port. The `HTTP_PROXY`/`HTTPS_PROXY` environment variables cover a
different shape and are no substitute.

### No YAML parser

A skill's `SKILL.md` frontmatter is read with the same key-value shape as
`model.conf`, runtime config, themes and MCP config — one `key: value` per line,
`#` only starting a comment at the beginning of a line, the first duplicate key
wins — implemented in `internal/skills/manifest.go`. It is not `config.ParseKeyValue`
itself: the manifest reader additionally accepts quoted values, folded (`>`) and
literal (`|`) blocks, and values continued on indented lines. A general YAML
parser was dropped with it: it rejected the unquoted colon in
`description: Use this skill when: …` (losing the skill outright) and ended
plain scalars at ` #`, advertising `description: Count # of items` to the model
as `Count` without any error. See [skills.md](skills.md#how-the-frontmatter-is-read).

`gopkg.in/yaml.v3` therefore has no place in this module's `go.mod`. The one
thing that still consults it is
[`misc/check-yaml-block-scalars.sh`](../misc/check-yaml-block-scalars.sh), which
builds it in a scratch module to re-measure the reader's block scalars against
YAML — a check that needs the module on disk or the network, which is why it is
its own Makefile target rather than part of `make check`.
