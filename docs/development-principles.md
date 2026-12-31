# Development Principles

## Everything that runs is a process, and processes talk by messages

This is the shape the whole tree is built toward, and it is written here rather
than only in [architecture.md](architecture.md) because it decides questions this
file answers: what a package may call, what may be shared, and when a mutex is a
design rather than a debt.

A process owns its state. It learns things from messages. It does not call
another process's function and does not read state another process is writing.
Two consequences carry everything else: **no shared state, so no locks**, and
**nobody is called into**, so nothing interrupts a process mid-thought to demand
an answer now.

The rule is not "use goroutines". A goroutine that shares everything is worse
than no concurrency; what makes the concurrency safe is that a process owns its
state. So when a change needs a lock, ask first which process should own the
value — a lock is usually the answer to a question about ownership that has not
been asked yet.

## Adapter ↔ Session Isolation

The adapter (UI layer) and session **must be completely isolated**. They communicate exclusively through a single bidirectional frame stream (one frame per line) — no direct function calls, no shared state, no bypass. This is the rule above at the widest distance: the adapter and the session are processes, and a frame is the message.

```
┌──────────┐      frames (stdin)      ┌──────────┐
│          │ ───────────────────────▶ │          │
│ Adapter  │      UX/UE (input)       │ Session  │
│ (TUI/    │                          │          │
│  plainio/│ ◀─────────────────────── │          │
│  terseio/│                          │          │
│  rawio)  │  UX/AX/AF/UF + Ax/Af/Uf  │          │
│          │      + SM  (stdout)      │          │
└──────────┘                          └──────────┘
```

### Three Hard Rules

#### Rule 1: No direct calls from adapter to session

Adapters may reference session **types** (struct definitions) for convenience, but must never call session **functions** or **methods**.

```go
// ❌ FORBIDDEN: adapter calls a session function
path := sess.ModelConfigPath()

// ✅ OK: adapter uses wire types from the protocol layer
models := make([]protocol.ModelInfo, ...)
```

**Rationale:** A function call bypasses the frame boundary and creates hidden runtime coupling. An external adapter written in Python or Rust could never make that call — so built-in adapters shouldn't either.

#### Rule 2: The frame protocol must be complete

Every capability available to built-in adapters must be achievable through frames alone. If a feature cannot be exercised via `--rawio` (raw frame stdin/stdout), the protocol is incomplete.

| Direction | Tag | Covers |
|-----------|-----|--------|
| adapter → session (stdin) | `UX` + `UE` | User content prompts (JSON content item) |
| adapter → session (stdin) | `CE` | End of input: no more prompts (the stream stays open for commands) |
| adapter → session (stdin) | `CI` | All commands (`save`, `cancel`, `model-set`, etc.) — JSON `{command-id, name, args}` |
| adapter → session (stdin) | `UX` (`type` image/video/audio/document) | Media input |
| session → adapter (stdout) | `UX` | User content echo (with assigned history id) |
| session → adapter (stdout) | `AX` | Assistant content — text/reasoning (complete/authoritative; empty content if deltas preceded it) |
| session → adapter (stdout) | `Ax` | Assistant content (streaming deltas; absent with `--no-delta`) |
| session → adapter (stdout) | `AF`/`UF` | Tool calls and results (JSON) |
| session → adapter (stdout) | `Af` | Tool call arguments (streaming delta, partial JSON; absent with `--no-delta`) |
| session → adapter (stdout) | `Uf` | Tool result preview snapshot (ephemeral, display-only; authoritative result arrives via `UF`; absent with `--no-delta`) |
| session → adapter (stdout) | `CO` | Command results (JSON `{command-id, result, is-error}` — one per CI) |
| session → adapter (stdout) | `SM` | System state — task, model, theme, reasoning, mcp, session, error, notice, tool-confirm-request, version |

> **Note:** User content (`UX`) flows in **both** directions.
> On **stdin** they carry new user input; on **stdout** they carry the session's
> echo of that input with an assigned history ID. Adapters must handle both.

> **Note — frame order is part of the contract.** Within one assistant step,
> the reasoning content item precedes the text item, which precedes the tool
> calls (`AX` reasoning, `AX` text, `AF`), matching the order the step's content
> parts are persisted in. Adapters rely on it: the terminal creates a window per block
> as its frame arrives (positions are fixed at creation), and `--plainio` prints
> in arrival order. They do not sort by the numeric history ID — it records
> *first touch*, so it only tracks this order while providers emit in it (see
> [providers.md](providers.md) → "Complete-event order").

**Test:** If you can't do it through raw frames, don't add it to the built-in adapter either. First extend the protocol.

#### Rule 3: Wire types live in protocol; domain types live in domain packages

Types that cross the adapter/session boundary in frames are **wire types**:
they live in `internal/protocol` (e.g. `ModelInfo` for the `model-list`
message). Domain types used only inside the session (e.g. `modelConfig`) stay
in their domain package (`internal/session`). Adapters decode wire types; they
never import the session package.

That applies to every system-message payload an adapter reads, not only to
`ModelInfo`, and `protocol.DecodeSystemMsg` is the one decoder: the session
encodes a payload, an adapter switches on the decoded type, and neither keeps a
copy of the shape. Every type the `MsgType*` constants name has its payload there
and a case in the decoder; the two theme payloads carry the palette as raw JSON so
the package need not import `internal/theme` (`internal/protocol/sm.go` says why).

```
internal/protocol/  ← System-message payloads and their decoder, the protocol
                      version (MessageVersion), tool data structures, ModelInfo
internal/wire/      ← frame tags, encoding/decoding
internal/lines/     ← splitting a byte stream into lines (the frame boundary)
internal/cellwidth/ ← terminal cells: one width table, the cutters and the
                      breakers that use it (the terminal adapter's bottom layer)
internal/sse/       ← reading Server-Sent Events from a stream (both the
                      provider decoders and the MCP HTTP transport)
internal/httpx/     ← the one HTTP transport this program builds: a clone of
                      http.DefaultTransport narrowed to HTTP/1.1 (the package
                      says why)
internal/theme/     ← Theme data structures (shared with adapters)
internal/commands/  ← Command name constants (CI/CO vocabulary), the writer an
                      adapter sends a CI frame through, and the renderer for a
                      command's CO result
internal/config/    ← Key-value parsing primitives, CLI Settings (no domain types)
internal/session/   ← Domain types: modelConfig, runtimeConfig
```

This prevents circular dependencies and keeps the boundary clean. When a
type moves between packages, keep the wire JSON tags unchanged so the frame
protocol stays byte-compatible.

### When Exceptions Apply

| Scenario | Allowed? | Reason |
|----------|----------|--------|
| `internal/app/session.go` imports session | ✅ Yes | Bootstrap layer, not an adapter |
| Adapter imports session (types, constants, functions) | ❌ **No** | Use wire types from `internal/protocol` — importing session bypasses the frame boundary |
| Adapter uses command-name string literals (`"cancel"`) | ⚠️ Avoid | Use `commands.CommandNameCancel` — the shared `internal/commands` package is the single source of truth for CI/CO names |
| Adapter calls session's functions | ❌ **No** | Bypasses the frame boundary |
| Adapter calls `session.CancelTask()` (plainio/terseio/rawio, on SIGINT or SIGTERM) | ⚠️ Yes — the only such call | A *request*, not an observation: it has to work whether or not the session is reading frames, and the signal exit codes (130 for SIGINT, 143 for SIGTERM) are defined around this call rather than around a CO result. Everything an adapter *observes* comes from the wire. The terminal adapter is not a caller: it has a write end on the session's input, so it sends a `:cancel` frame like any other command |
| `rawio` waits on `session.Done()` | ⚠️ Yes | rawio interprets no frames by definition — that is its contract — so it cannot learn "the session ended" from the wire. Waiting for the session goroutine is the process-level equivalent of the exit its controlling process observes anyway |
| Session imports adapter | ❌ **Never** | One-way dependency — the session must not know adapters exist |

### Architecture Checklist

When reviewing a change, ask:

1. **Does this call a session function from an adapter?** → Move the function to a neutral package or find a frame-based approach.
2. **Can a rawio client do this?** → If not, the frame protocol needs a new message type.
3. **Does this create a reverse dependency (session → adapter)?** → Restructure immediately; this is never acceptable.
4. **Does this type cross the adapter/session boundary?** → Define the wire type in `internal/protocol` (e.g. `ModelInfo`); domain-only types stay in their domain package.

## Code Style

### Indentation: tabs, unless the format forbids them

Go is gofmt'd, and gofmt indents with **tabs** — spaces are for *alignment*
(the columns of a struct tag, a trailing comment). Every other file this repo
owns that has a choice follows the same rule:

| File | Indent | Enforced by |
|------|--------|-------------|
| `*.go` | tab | `gofmt` — `make fmt`, `make check` |
| `Makefile` recipes | tab | make's own syntax: a recipe indented with spaces is not a recipe |
| `*.sh` | tab | `misc/check-shell-style.sh` — `make check-shell-style`, `make check`, CI; `.editorconfig` tells editors the same thing |
| `*.yml` | two spaces | the exception, and not a preference: the YAML spec forbids tabs in indentation |

**Rationale:** one rule for the whole tree means no file needs a second opinion
about what an indent is. Shell is the case worth writing down, because two-space
indentation is the shell world's convention and most editors default `*.sh` to
it — an editor's default is not a decision this repo made, and a script that
keeps it reads as a style the repo never chose.

**Indent versus alignment.** An indent is a tab. Space-aligning a column *inside*
a line — gofmt's struct tags, a run of trailing comments — is alignment, and stays
spaces. A shell script here has no such construct, so in shell the leading
whitespace is tabs and nothing else: a continuation indents like any other line.
That is exactly what `check-shell-style.sh` asserts — a space anywhere in the
indent is the finding — and it is why the check does not look at trailing
whitespace or at a tab's display width: those are different complaints about
different things.

`.editorconfig` carries the rule to editors, so a new file usually arrives
already indented the way the checker expects; the checker is what happens when it
does not.

## Documentation and Comments

### One fact, one home

State a design fact **once** — in the type or function doc where it lives, or in a
single `docs/` page — and reference it by name everywhere else. A rule restated in
four comments is a rule that disagrees with itself after the next change, and the
reader cannot tell which copy is current. When the pull is to re-explain something
nearby, link instead: a symbol name, or `docs/...md#anchor`.

One deliberate exception: the MCP protocol adapters keep one file per protocol
revision, with code duplicated between revisions that happen to agree. That is
not a violation of this rule but a consequence of the protocol — the same
behavior means different things in different revisions, and the versions that
look identical today stop being so at the next revision. Folding them together is
the change that looks like cleanup and is a regression. The reasoning, and the
guards that keep the copies honest, are in
[mcp-version-strategy.md](internal/mcp-version-strategy.md).

Three corollaries:

- **Don't describe what this tree no longer has.** No paths to deleted files, no
  commit hashes in comments — the commit message is where history lives, and a
  pointer to a file that is gone is worse than none.
- **Keep a comment shorter than the code it explains.** Past roughly 20 lines it
  is a design note, not a line comment: it belongs in `docs/`, linked once.
- **Don't write what a command can tell you.** No line numbers (`cellwidth.go:NNN`),
  no line counts (`~N lines`): gofmt, a comment or a test split moves them, and
  the reader who wants the number runs the command. Say what is true of the
  design and let the number be derived.

### The code states; a comment is where the code cannot speak

A comment earns its place by saying something the code **cannot**: why this order
is load-bearing, why two identical-looking branches mean different things, why a
step that a reader expects is deliberately absent. Where the names and the shape
already carry the meaning, a comment is a second copy of the answer — and a second
copy drifts. The drift is the worse failure of the two: a missing explanation
leaves a reader looking, while a stale one is read as authoritative and sends the
next change the wrong way. A comment that disagrees with the code beside it is a
defect in its own right, fixed in the same change, and no tool here reaches it —
`misc/check-docs.sh` sees a file name, a flag and a link, not a claim.

So the questions to ask of a comment, in this order: does the code already say
this? if not, is this one line or a `docs/` page (see "One fact, one home")? and
only then, does it explain something a reader could not recover from the code at
all?

Five shapes that never earn their place, because each is a restatement rather than
a fact:

- the next line in English — `// increment the counter` above `counter++`;
- the narration of a change — what this used to be is the commit message's, and a
  comment kept for it describes code that no longer exists;
- a second copy of an argument that lives in `docs/`, where it has room and a link
  target;
- an explanation of **absent** code. A paragraph beside a gap is read by nobody and
  re-read by no one; the test that pins the absence, or the `docs/` page that
  argues it, is where that fact has a home.
- the argument against a design that does not exist. `// Named rather than a bare
  bool because…`, `// It is a type rather than a closure because…`, `// which is
  what the mutex used to give for free`. This is the hardest of the five to cut,
  because each one reads as rigor and because it answers a question no reader has
  asked yet — it is written against the author's own moment of hesitation, and the
  next reader arrives without that hesitation. It is also the first to go stale:
  the alternative it argues against is a strawman of one afternoon.

The budget is the point: comment length is paid for by the reader of every future
change, and the comments that survive are the ones carrying something the code
could not.

Counting is how you notice you are past it. Comments and code lines of a function
you just wrote, side by side: when the comments are the longer half, that is a
finding about the function, and the answer is not to trim harder. Either two things
are fused that want naming separately, or an invariant the types do not carry is
being carried in prose instead. The second is the one to say out loud rather than
quietly accept — prose is the only documentation it has, which makes it the first
thing the next change breaks, and the reason a file of type declarations can be
mostly comment without being wrong.

### A claim is checked in the change, not in the release note

A sentence about behavior goes stale in a way no tool here can see. `make check`
settles links, anchors, file names, retired names and error codes; it cannot decide
whether *"the echo trims nothing"* is true, and a claim is exactly the shape that
survives every mechanical pass. So the check has to be a step of its own, taken when
the behavior changes:

1. **Trigger.** Any commit that changes what a user can observe — a default, a
   keystroke, the text that reaches the model, what a row draws.
2. **The pass.** Grep the tree for the *words that behavior is described with* —
   `docs/`, the comments in non-test files, the doc comments on tests — and read every
   hit against the code. Minutes, and it is the only reading that asks "is this
   sentence still true".
3. **The output goes in the commit.** A `Claims:` line beside `Verified:`, naming the
   sentences, where they live, and what in the code settles them. A commit that
   changes behavior and carries no `Claims:` line is unfinished. No script reads a
   commit message and none can judge a claim, so like the rules above it, this one is
   kept by review — which is why it is written down here rather than assumed.
4. **The release note is assembled from those lines**, not read off the tree a second
   time. That is what keeps a note from *discovering* something about the release's
   own changes: anything it could find was already in a `Claims:` line.

What this cannot cover is drift in behavior the release did not touch — a page that
was wrong before this change. Those still surface while writing the note, and that is
the right place for them: they go at the top of the note as findings, marked as
already in the tree, because they are not this change's debt. What it does cover is
the debt that keeps landing on the publisher: a sentence written in the same breath as
the code, describing the one case the author had in mind, discovered at the worst
moment — when someone is about to say it is true in public.

### One concept, one name

[Vocabulary](vocabulary.md) names each concept the tree talks about — task,
prompt, step, window, overlay, caret, the two cursors — and the words it does
not allow for them. A run is always a task; its kind is `promptKind`
(`userPrompt` or `summarizeCall`), which is the distinction that used to be
carried by a second noun.

A synonym costs a reader a guess and an overload costs them a wrong one, and the
compiler sees neither, so `misc/check-terms.sh` (`make check-terms`, run in CI)
enforces the mechanical half: a retired name absent, a word confined to the file
whose subject it is, a wire value compared as a constant rather than a literal, a
command's usage line rendered rather than spelled, a retired CO error code gone
from prose and from Go literals, one English spelling. Its header lists the
rules; this page does not repeat them.

It cannot tell you a *new* synonym has appeared. That is where the rule about
stating a fact once meets the vocabulary: a new concept gets its name there, in
the same change that introduces it.

`misc/check-docs.sh` (`make check-docs`, run in CI) fails on every shape a tool
can decide exactly: a relative Markdown link that does not resolve from the file
that wrote it, a fragment naming a heading that does not exist in the file it
points at, a file named in a code span that is not in the tree, a flag name in a
code span that the program does not accept (`config.FlagNames`), and a perishable
shape in prose — a line number or a line count. It guesses at nothing else; its
header says what it leaves to review, and why. Two halves need Go rather than
shell: `misc/check-doc-anchors.go` computes heading fragments, because a heading
becomes an anchor by a Unicode transform (the Chinese headings in
`README.zh-CN.md` have anchors too) that shell cannot do honestly; and
`misc/check-doc-flags.go` asks `internal/config` which flags it registers, so the
list a page is checked against is the list the command line answers to.

A name that a rename leaves behind is the same defect in a place no link check
reaches: a comment still naming a file that was renamed out from under it, an
error code that protocol no longer declares. Those are retired names, so
`misc/check-terms.sh` carries them — see below — because what they need is a list
of what has been renamed, not a resolution rule.

### English, except the one page that is a translation

Every file in this tree is written in English. The one exception is
`README.zh-CN.md`, which is a translation of `README.md` and is Chinese because
that is what it is for — the exception is that page, not the language. A Go
comment, a checker's failure message, a doc's prose: English, whoever happens to
be reading.

A rule that lives in memory instead of in the tree fails the first time it is
inconvenient. `misc/check-msg.py` is the proof: every check in it was right and
every message it printed was Chinese, because nothing in the tree said
otherwise and nothing checked. The script was written in one sitting and read
correctly for one commit.

The boundary is prose versus data, and it is worth writing down because the rule
read literally would forbid the terminal's own tests. These are not prose in
another language; they are the thing being written about:

- a codepoint named as the subject of a sentence — `cellwidth.go` explains a
  byte range by the character whose value falls in it;
- an example input a parser is shown — `db数据库` in the MCP server-name checks,
  where the point is that a tool name cannot hold it;
- a block of sample output, and a link label pointing at the translated page;
- the glyphs the terminal tests fold, measure and position the caret against.

Deleting any of those makes the sentence vaguer and the test weaker, so the rule
is about the language a file is *written in*, not about every codepoint in it.

There is no checker for this, and that is deliberate. Telling prose from data
needs a list of the data, and this tree does not keep allowlist-shaped checks: a
check whose allowlist is the answer to every finding is one nobody keeps
updated, which is why `misc/check-docs.sh` refuses to enumerate the 105 symbol
names its sweep turned up. What a tool can decide exactly is checked —
`misc/check-terms.sh` owns the one English spelling of a concept — and the rest
is review.

### A commit message names the kind of change, not the size of the diff

`refactor` means the behavior did not change: the same wire bytes, the same
output, the same contract — only the shape of the code. Renaming a Go symbol is
a refactor. Renaming a field on the wire is not, because a peer parses those
bytes: an adapter written against the previous generation sends the old name and
reads the old shape, and after the change it cannot. That is a **breaking
change**, and the message says so — in the type, and in a `BREAKING CHANGE:`
footer stating what a peer at the previous generation must do. A large diff is
not a reason to reach for the word, and neither is the absence of a new command
or flag.

One question decides it: **could a program built against the previous generation
keep working unchanged?** If not, the commit is not a refactor.

### What a commit message looks like

The rule above says which word to reach for. This one says the shape it sits in,
because the shape is the half with no test and no rule behind it — it is carried
by the existing history alone, and a message that ignores it is wrong in a way
nothing will report.

- **Title:** `type(scope),scope: summary — clause`, then a blank line. `fix`,
  `refactor`, `docs`, `feat`, `test`, `chore`, `perf` and `remove` are the types
  in use; a new one needs a precedent first, and `lint` was tried once and is not
  one. Scopes are package paths, comma-separated, most affected first. The dash
  carries the second half — what changed *and* why it was worth it — and about
  half the history uses it. It is not decoration: a summary that lands at 89
  characters is one clause short of the range, and the clause is where it goes.
- **Length:** 90–125 characters, median 106. Shorter than that and the title is
  summarizing a diff instead of stating a change; the longest in the last sixty
  is 124.
- **Body:** filled to **85 characters** and no further — a line runs as long as
  it can without passing 85, and breaks there. Breaking early is as wrong as
  passing: a body wrapped at 70 reads as though something were being hidden from
  the reader, and it is the same failure in the other direction. The rule is one
  number and two directions, and both matter — "wrapped at 85" alone has been
  read as a ceiling, which is half of it. Prose, not bullets, and it says why —
  the same standard the comments are held to.
- **`Verified:`** then **`Claims:`**, in that order, each its own block. See
  "A claim is checked in the change, not in the release note" for what a `Claims:`
  line has to contain. A breaking change adds a `BREAKING CHANGE:` footer, which
  twelve commits carry.

None of this is enforced by anything, which is why it is written here rather than
left to be copied: a form is only as strong as the next person's attention, and
inventing a type or halving the wrap is invisible to every gate in `make check`.

The rule is not "write less" — this repo's comments explain *why*, and that is the
point. It is "do not write the same thing twice".

#### The shape is checkable, so it is checked

Every number above is a number, and a number can be measured. `misc/check-msg.py`
measures them and exits non-zero when one is out of range:

```
git log -1 --format=%B | python3 misc/check-msg.py     # a verdict on a message
python3 misc/check-msg.py --fix < message              # the same, rewrapped
```

It checks the title's type against history rather than a list, so a type with a
precedent is accepted and one without is not; it checks the length range in both
directions; it checks that no body line could have taken one more word without
passing 85, which is the early break stated as a test rather than as advice; and
it checks that `Verified:` is present and comes before `Claims:`.

**It runs before the commit, not after.** A verdict on a message that already
exists is a post-mortem: it tells you what was wrong with something you have
already published, which is the one time the answer cannot be used. Writing the
prose by hand and reading it back is how the wrap goes wrong, four times running,
because the eye cannot see that a line had room left — only a measurement can.

There is no git hook for it, and that is the arrangement rather than an oversight.
A hook lives in `.git/hooks`, which is not part of the repository, so it reaches a
clone as an absence: the gate would be real on one machine and invisible on every
other, which is a rule nobody can see being broken. The check is one command run
by hand before the commit, and that costs the same everywhere.

That is also why the fix mode lives in the same file rather than as a separate
script: the tool that reports a line broke early and the tool that fills lines to
85 are the same judgment, and implemented twice they drift, with the second copy
the one that quietly does nothing.

#### Correct, and the four ways it goes wrong

Right — the title states a change and why it was worth it, 99 characters; every
body line runs to 85; `Verified:` comes first. This is the real message of a real
commit, rewrapped by the fix mode, because the first version of it here was hand-
wrapped and failed the checker:

```
fix(session),test: the session serializes its own frames — six write paths, no lock, two goroutines

An adapter reads what it is handed as a sequence of frames, so two frames interleaved
are not two frames: they are one that cannot be parsed, and the adapter cannot tell
where the damage starts.

Two goroutines were writing. The walk reports blocks and step boundaries; each tool
call reports its own result from the goroutine it ran on. That is the design, not an
accident of it — what was missing was anyone owning the consequence.

Verified: go build, go vet and gofmt clean; go test ./... passes; golangci-lint clean
on both packages.
```

**Too short to say what changed.** The checker rejects it on length, and the
length is not bureaucracy:

```
docs(architecture): neighbors
```

34 characters, and it names a diff. A reader cannot tell whether one word in one
sentence matters, so they have to open the commit to find out — which is the work
the title exists to save.

**Wrapped early.** Nothing is out of range, so nothing complains, and that is the
danger:

```
An adapter reads what it is handed as a sequence of frames, so two frames
interleaved are not two frames: they are one that cannot be parsed, and the
adapter cannot tell where the damage starts.
```

Every line has room left. It reads as fine prose, which is exactly why it survives
review — nothing in the text says a word was withheld. The judgment is per line:
could the next word have fit? Here `interleaved` would have, on the first line.

**Past 85.** The other direction, and the one that shows:

```
An adapter reads what it is handed as a sequence of frames, so two frames interleaved are not two frames — they are one that cannot be parsed at all.
```

**The two blocks the wrong way round.** `Claims:` before `Verified:` reads as a
conclusion ahead of its evidence.

Each of these is one line of output from the checker, which is the reason they are
written here as examples rather than described: a rule about length is only
obeyed by someone who measures, and measuring is the part nobody does by hand.

## Tests

### A test that cannot fail is not a test

A `Test…` function that asserts nothing — a body that only logs a measurement, or
a doc comment wearing a test signature — costs CI time, buys nothing, and reads to
the next person as coverage. Measurements belong in `*_bench_test.go`; a design
note belongs in the type's doc comment or in `docs/`.

### A skipped test is not a passing test

There are two reasons to skip — the platform cannot run it, or a prerequisite
outside the tree is absent — and both have to be visible where it matters. A skip
in a run that was meant to be complete is coverage disappearing silently, so the
requirement is declared by **the command that starts the run**, not guessed by the
test: `make test` refuses to start when tmux is missing (the list is
`TEST_TOOLS`), and `.github/actions/test-deps/action.yml` installs exactly that.
Plain `go test ./...` skips those tests, which is what a box without it should
do, and `internal/testenv` states the rule once.

A test that read `CI` to make that decision guessed which workflow it was in, and
guessed wrong once: it reported the tests workflow as the one that installs tmux
while a release build — which declared nothing — was running it. The variable also
made `CI=1 make test` on a laptop mean something the tree never said.

A precondition that quietly invalidates the property — a library that stops
honoring the variable the test injects — fails for the same reason: the
guarantee is untested, and saying so is the point.

### Test order is not a contract

The suite passes in any order, and the workflow says so with `-shuffle=on`. Two
consequences for a test that touches process state. The fixture it reads is one it
creates — `t.TempDir`, `t.Chdir`, `t.Setenv`, never the package directory, the
real `$HOME`, or whatever `os.Args` was left as. And a global it must change is
restored, or, when restoring is not enough because something caches the value on
first read, **pinned before the window opens**: `currentUmask` reads the umask
once, and a test that narrowed the umask inside that read latched it for the rest
of the binary.

### A test reaps what it starts

A cleanup runs on a failure and on a panic, and does not run when the test binary
is killed — which is how a long run is most often stopped. So the only process a
test may start and expect to be cleaned up is a **direct child**: when the test
dies the kernel takes the other end of its terminal away, and a child whose input
is gone has nothing left to do. A **daemon** is the case that escapes, because it
leaves its parent's lifetime the moment it detaches. A test that wants one has to
hold it there itself: `internal/tmuxpane` starts tmux as a child with
`Pdeathsig`, which is the one mechanism a `kill -9` does not get to skip.

This is not tidiness for its own sake. What a stopped run leaves behind is a
process nobody can see: the caret check's leftovers were programs still painting
into panes whose server nobody could reach, four times a second, for as long as the
machine stayed up.

### A tool's output order is not a contract either

`-shuffle` reorders *tests*. It cannot find a test that is random inside one run,
which is the other way a suite reddens for no reason worth investigating. A tool
the tree shells out to may order its output by its own concurrency: ripgrep,
while it was this tree's search tool, wrote matches as its threads found them —
over the same two-file tree, `-j4` produced two distinct orders in 200 runs, and
`-j1` and a 16-thread default each produced one in 200. A test that compared two
results for equality therefore compared two coin flips — it passes a few runs
locally and reddens a 4-vCPU runner eventually.

So an assertion may name only what is a contract. The order a tool's own threads
produce is a detail, and pinning it makes a test that fails without a change
having landed. Repetition is what surfaces this class — `-count=N` — because one
pass of a nondeterministic assertion is not evidence.

### Price what the build can measure

Allocation counts come from process-wide `runtime.MemStats`, and a `-race` build
allocates on its own account mid-measurement. The cost tests therefore run in the
plain build and skip under `-race` (`cost_gate_test.go`; the standard library
makes the same split), and they compare **bounds and slopes**, never the equality
of two truncated averages — a count one allocation above its twin is noise, not a
regression. A symbol only a test calls lives beside the tests
(`window_accessors_test.go` is the worked example), where it cannot be mistaken
for the shipped surface.

Benchmarks are measurements, not gates: their numbers on a shared runner are
noise, and CI compares none of them. It does run every one **once**
(`-benchtime=1x`, `make bench`): compiling a benchmark happens with the package's
tests, but only running it finds a fixture that panics, or a case that has
quietly started skipping. That is a correctness question; the number is not.

### Run `-race` when the change could race, not because a test exists

`-race` costs about four times a plain run — the `chat` package alone is ~11s
plain and ~45s under it, and the whole tree is most of a minute against a few
seconds. Running it after every edit spends that on changes that cannot produce
what it detects, which is how a loop of small edits stops getting verified at all.

What `-race` finds is **two goroutines touching one memory without ordering**. So
it earns its cost when a change alters any of:

- a field that more than one goroutine reads or writes
- where a goroutine is started, cancelled, or waited on
- what holds a lock, and how long it is held
- a value published to another goroutine (a channel send, a closure capture, a
  slice handed out that the sender keeps appending to)

Everything else — a rename, a nil check moved, a comment, a signature, a
restructured loop with no shared state — is verified by the plain build and
`go test`. A nil dereference is a panic, and a plain run panics just as loudly.

The rule that matters is the one about **locks and hand-off**, because those are
the changes whose failure is invisible until it isn't. `chat.toolEmitter`'s mutex
is the example worth knowing: it claims each call id so two goroutines cannot
raise a result for one call, and `TestOneFramePerCallIsSafeUnderConcurrentReporters`
exists precisely because every other test in that area waits for one side before
looking at the other — so it never sees the overlap, and only a run that puts the
two writers on genuinely concurrent paths does. Touch that claim and `-race` is
the check; touch the comment above it and it is not.

When in doubt, run it before you push rather than after every edit. CI runs it
either way; the local loop does not have to.

## Releases

A release note is written **from the tree**, and the tree is read first. Every
claim in it — a flag, a default, a wire field, a limit, "nothing else moved" —
is something a user will act on without checking, because the note is the one
document read *instead of* the code.

`make check` settles the mechanical half before drafting: links, heading anchors, file
names, retired names, error codes. Whether each sentence is true is settled in the
changes that wrote them ([A claim is checked in the change, not in the release
note](#a-claim-is-checked-in-the-change-not-in-the-release-note)), so the note is
assembled from their `Claims:` lines; what no change covered — a default that moved, a
behavior a paragraph describes, one generation's "nothing else moved" — is read out of
the code, never remembered from the commit log. A note assembled from commit subjects
is a summary of what was intended; a note assembled from the tree is a statement about
what is.

**Findings go at the top.** Anything found while writing the notes that the
release would otherwise state wrongly goes *above* the draft, in its own block,
one line per finding with the file and line, each marked as introduced by this
release or already in the tree. Not a footnote, not a "by the way" at the end:

- a page still naming a retired error code, while the note's table says what it
  became;
- a table row describing an option that no longer exists;
- a sample frame in the previous generation's shape.

The person publishing is the last one who can still fix it cheaply, and they are
about to publish a document that contradicts the tree. The reason is not
tidiness: a release is when accumulated drift is read by someone who did not
write it — a user upgrading, an adapter author diffing two versions — so that is
the moment the drift is cheapest to find and most expensive to miss.
