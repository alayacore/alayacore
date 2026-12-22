# Virtual Rendering Performance Analysis

How much a frame of the terminal display costs, what makes it cheap, and what is
still proportional to the message rather than to the viewport.

## Method

Reference machine: Intel(R) Core(TM) Ultra 9 285K, Linux amd64, Go 1.26.1.

```
go test ./internal/adapters/terminal/ -run '^$' -bench '<Name>' -benchmem -benchtime 1s -count 6
```

Quoted value is the **minimum** of those runs, because that is the one number a
benchmark run reliably reproduces; where a minimum is a lone outlier the row says
it quotes the median instead. Memory columns are the `B/op` `go test` prints;
where prose rounds to KB it divides by 1000. Rows whose benchmark is unaffected
by the frame path — the wrap, the line-range scan, the input field, the markdown
transform — carry the figures they were last taken at on this machine and move
only when their own code does.

Two traps belong beside any figure in this file.

**A benchmark that appends on every iteration grows with `-benchtime`.** Its
memory column is a function of how many iterations ran, so a `1s` run and a
`300x` run of the same benchmark are two different measurements of two different
sizes. The tables that compare such a pair pin `-benchtime Nx` and say so.

**`StopTimer` excludes setup from the timing and from nothing else.** A benchmark
that rebuilds a 128 KB buffer under `StopTimer` runs for as long as the setup
takes — about 85 seconds of wall clock per `-count` at one second of frame — and
a CPU profile taken with `-test.cpuprofile` covers the setup too, which attributes
frame cost to functions the frame never calls. Pin `-benchtime Nx` for those, and
profile a probe that builds its input once outside the loop.

## Summary

Working as designed:

- ✅ **Virtual rendering** — ~11x less time and **30x less memory** than rendering
  every window: 100 windows at viewport 30 costs 1.32μs and 3,756 B/op with the
  viewport clip, against 14.8μs and 113,104 B/op without it
  (`GetAllWithVirtual` / `GetAllWithoutVirtual`). The unclipped side is the
  noisiest benchmark in the file — it renders ~500 rows instead of 30 — so the
  ratio is only meaningful from inside one batch.
- ✅ **Incremental content append** — O(delta) per frame via
  `appendDeltaToVisualLines`, avoiding an O(n) full re-wrap: ~557x on a 26KB
  message (325 wrapped rows), 214 B against 99 KB per frame.
- ✅ **Incremental line height tracking** — `TryLineCount` from `wrappedLines`,
  no render, against the 270ns a whole `ensureLineHeights` pass with one dirty
  window costs.
- ✅ **Streaming stays under 1ms** — 1.57μs per full cycle (append + line tracking
  + viewport render) against a 250ms tick, so the frame is ~0.0006% of the
  budget.
- ✅ **Custom ScrollView** — 40 bytes of state holding the pre-clipped visible
  region; `View()` pads to the viewport height in 131ns and 4 allocs,
  `WithContent` is 0.09ns because there is no re-split.
- ✅ **Soft-wrap fragment viewport** — `renderVirtual` clips to visual lines and
  emits continuous per-window fragments (`\n` only between windows), so a
  viewport render of 100 windows costs 1.56μs (`WindowBufferGetAll`) and touches
  neither the windows outside it nor the rows of the ones inside it that are off
  screen.

Two things were not fine once, and the rules that fixed them are what the code
enforces now:

- 🔧 **A folded text window's summary row materialized every grapheme cluster of
  the message, twice, per frame**, and escaped the whole message to cut 75 cells
  out of it. At 128KB that frame cost 13.5ms and 56.8MB — 41x the time and 76x the
  memory the *same content unfolded* costs, backwards for the state whose whole
  job is to be cheap. The cutters stream now, the escape runs on the cut rather
  than on the message, and a text renderer keeps the cells its content draws and
  the line breaks in it, summed per delta, so a folded row reads a count instead
  of walking anything. The frame is **13.2μs and 134 KB**. See
  [the folded summary](#the-folded-summary-is-priced-from-counts).
- 🔧 **A frame measured every row it drew**, to decide whether an erase would
  land on the last cell it painted. The row carries its width now, and no frame
  measures anything. See
  [the frame path](#what-is-left-in-the-frame-path).

## How Streaming Works

During streaming, every `AppendFromFrame` call on a `textRenderer`:

1. Appends the delta to `contentParts` (O(1) for eventual consistency).
2. In **markdown mode** (the default for AT/AR — the terminal's window kinds for
   text and reasoning, not wire tags), plain deltas — no `|` line and content
   tail not inside an open table — take the same incremental path; deltas that
   touch a table invalidate the cache and fall back to a full re-render, because
   the table transform re-flows columns and wraps cells, so column widths and
   wrap points are whole-table properties.
3. Wraps the delta as **plain text** via `appendDeltaToVisualLines` — streaming
   content deliberately carries no styling in normal mode — so the incremental
   path has no ANSI handling and no style state. The dim Body color shown while
   an overlay is open is layered on later, when `BuildInner` returns
   (`bodyStyled`), backed by a `colored` cache so steady frames do not recolor.
4. Updates `wrappedLines` **incrementally** — only the new text is wrapped and
   appended.
5. `TryLineCount` returns `len(wrappedLines) + 1` immediately — no render needed.
   The `+1` is the window's own line, above the content; a window draws no other
   chrome.

So line tracking during streaming is always fast, not only on cache hits:

```
Streaming frame arrives → appendDeltaToVisualLines (O(delta), plain text)
TryLineCount → len(wrappedLines) + 1  (270ns for the whole ensureLineHeights pass, no render)
```

`TestIncrementalPathIsUsed` asserts that `TryLineCount` returns a valid count
after every delta append; if the incremental path breaks, it fails immediately.

Line tracking is where the O(content) half of the frame does not bite: for a
folded window it never touches the renderer at all, so it is free. What is not
free is the row drawn when that window is inside the viewport.

Markdown mode keeps the same property for ordinary text: only table-touching
deltas re-render, and plain-text streaming costs exactly what raw mode costs
(`BenchmarkMarkdownStreaming_PlainDeltas` against
`BenchmarkMarkdownStreaming_RawMode`, one allocation apart).

### When Full Re-wrap Happens

| Event | Why |
|-------|-----|
| **Terminal resize** | Width changed, all lines must be re-wrapped at the new width |
| **Theme switch** | Styles changed, all lines must be re-styled and re-wrapped |
| **First render** | No cached `wrappedLines` yet |
| **Table-touching delta** (markdown mode) | Column widths and cell wrap points are whole-table properties |
| **Markdown mode toggled** (`r`) | The wrapped-line cache is invalidated, so the next `BuildInner` re-renders from scratch |

During normal streaming of ordinary text none of these happen. A stream building
a markdown table takes the last row on every delta, which is what
`BenchmarkMarkdownStreaming_TableDeltas` prices.

## Benchmark Results

### Streaming (realistic 250ms tick)

| Metric | Value | Memory | Allocs |
|--------|-------|--------|-------:|
| Full cycle (append + line tracking + GetAll), `StreamingUpdateWithVirtualRendering` | **1.57μs** | 3,983 B | 34 |
| Incremental append only, `JustAppendUpdate` | **61ns** | 81 B | 0 |
| Small delta (append + line tracking), `StreamingSmallDelta` | **266ns** | 223 B | 5 |
| Long content append (26KB message), `AppendVsFullWrap_LongContent/incremental` | **289ns** (median, `-benchtime 300x`) | 214 B | 5 |
| Budget | < 1ms (target), 250ms (actual tick) | | |

`JustAppendUpdate` reports 81 B/op and zero allocations because those bytes are
the amortized growth of the content buffer, not an allocation per call.

### Incremental append vs full re-wrap (26KB message)

`BenchmarkAppendVsFullWrap_LongContent` holds one window with 500 repeats of a
52-character sentence — 26,000 bytes with no newline in it, which wraps to 325
rows at 80 columns (326 counted lines with the window's own). Both sides append
on every iteration, so `-benchtime` is part of the figure: **median of 6 runs at
`-benchtime 300x`**, medians rather than minima because the incremental side is
sub-microsecond, where one fast run is not a typical one.

| Operation | Time | Memory | Allocs |
|-----------|------|--------|-------:|
| **Incremental append** | **289ns** | **214 B** | **5** |
| Full re-wrap | 161μs | 99,437 B | 51 |
| **Speedup** | **~557x** | **~465x** | **~10x** |

The allocation ratio is the one to read first: what a full re-wrap allocates is
one slice per line and one per byte of content, and that is a defect rather than
a cost — see [text.WrapContent](#textwrapcontent). Without the incremental path every
streaming frame on a long response would pay that 161μs, and burst arrivals
between ticks would accumulate it.

### Streaming update end-to-end (51 windows: 50 history + 1 streaming)

`BenchmarkStreamingUpdateWithIncremental` against
`BenchmarkStreamingUpdateWithoutIncremental`: both are 51 windows at viewport 30,
and they differ in one thing — the non-incremental side invalidates the streaming
window before each append, so every iteration re-wraps it from scratch instead of
appending to `wrappedLines`. **Minimum of 3 runs at `-benchtime 200x`**, pinned
because both sides append per iteration and the non-incremental side's memory
grows with the run.

| Scenario | Time | Memory | Allocs |
|----------|------|--------|-------:|
| **Incremental (1 dirty window)** | **1.34μs** | 3,932 B | 34 |
| Full re-wrap of the streaming window | 5.23μs | 6,450 B | 68 |

Window count does not change the incremental cost, and the reason is structural
rather than empirical: `ensureLineHeights` touches the one dirty window and
`renderVirtual` only the windows the viewport overlaps, so nothing in a frame
iterates the history. A probe at 50, 100 and 400 history windows reported the
same per-frame memory and allocation count at each, with times inside run-to-run
noise.

### Virtual rendering

`BenchmarkGetAllWithVirtual` against `BenchmarkGetAllWithoutVirtual` (100
windows, viewport 30 lines). Minimum of 6 runs at `-benchtime 1s`.

| Scenario | Time | Memory | Allocs | Speedup |
|----------|------|--------|-------:|:-------:|
| `GetAll` with virtual rendering | **1.32μs** | 3,756 B | 29 | **11.2x** |
| `GetAll` without virtual rendering | **14.8μs** | 113,104 B | 14 | baseline |

Memory is the sharper claim and it does not depend on the clock: **30x less
allocated per frame**, because the clipped side builds 30 rows and the unclipped
side builds all ~500.

### Line height tracking

| Scenario | Benchmark | Time | Memory | Allocs |
|----------|-----------|------|--------|-------:|
| Incremental, one dirty window (20 windows) | `JustEnsureLineHeights` | **270ns** | 211 B | 5 |
| Incremental, one dirty window (100 windows) | `EnsureLineHeightsIncremental` | **322ns** | 249 B | 5 |
| `lineHeights` array rebuilt over 100 windows | `EnsureLineHeightsFullRebuild` | **250ns** | 0 B | 0 |
| Every window re-wrapped from scratch (50 windows, 80↔120 cols) | `WindowBufferResize` | **72.1μs** | 84,803 B | 2,050 |

`EnsureLineHeightsFullRebuild` sets `dirtyIndex = dirtyFullRebuild` but never
invalidates the windows, so every `Render` inside it hits the render cache and
the 250ns is the cost of rebuilding the height array from cached counts. A
genuine from-scratch pass is the resize row: that one invalidates, and pays a
full re-wrap per window.

### Full update cycle (delta + GetAll)

| Metric | Value | Memory | Allocs |
|--------|-------|--------|-------:|
| Delta + `GetTotalLines` + `GetAll` (incremental, 100 windows) | **1.84μs** | 6,347 B | 36 |

The full-rebuild benchmark is not a second column here: `BenchmarkFullRebuildAfterAppend`
invalidates and re-renders **one** window of ~310 characters, so it prices a
single window's full re-render, which is not what a rebuild of the buffer costs.

### Cursor movement

| Metric | Benchmark | Value | Memory | Allocs |
|--------|-----------|-------|--------|-------:|
| Single cursor move (EnsureWindowCursorVisible + updateContent) | `VirtualRenderingWindowCursorMovementSingle` | **1.87μs** | 6,248 B | 33 |
| 20 cursor moves through the buffer | `VirtualRenderingWindowCursorMovement` | **36.8μs** | 124,962 B | 660 |
| Scroll 20 steps down + 20 up | `VirtualRenderingScroll` | **60.3μs** | 176,641 B | 1,200 |

### Folded-window design (single-line fold headers)

A folded window is one marker line — `LABEL summary`, with the timestamp
right-aligned at the row's edge when there is room — instead of a bordered box
of three content rows and two rule rows. Text windows show the escaped head +
"…" + tail of the content (40/60 split of the columns), each part padded to its
column so the marker keeps its cell and the row reaches the content edge
(docs/tui.md → Folded Summary Truncation); tool windows the input's summary
(the block's first line, or a shell command flattened to one line); only
streaming delta windows use a leading "…", because there the latest chunk is what
the reader wants. The padding is what a folded row costs beyond its cuts: two width
walks over the row's own columns to find each part's remainder, and one small
allocation per padded side — which only text of two-cell characters has. ASCII cuts
fill their columns exactly, so `BenchmarkFoldedTextStreamingDelta`, which streams
ASCII, is unmoved at 56 allocs/op.

The first three rows run over one session shape — 120 windows at width 120 with a
40-row viewport, holding **100 folded windows (80 tool + 20 reasoning) and 20
unfolded ones (10 assistant + 10 user)**, which is what the fold defaults in
`WindowBuffer.AppendOrUpdate` produce. The fourth row is
`BenchmarkFoldedTextStreamingDelta/2KB/folded`, which builds its own
single-window buffer. Minimum of 6 runs at `-benchtime 1s`.

| Scenario | Value | Memory | Allocs |
|----------|------:|--------|-------:|
| `GetAll` viewport render of the whole session | **5.99μs** | 46,336 B | 11 |
| 20 cursor moves (j/k) through it | **132μs** | 927,221 B | 240 |
| Delta into a folded **tool** window (Uf preview) | **131ns** | 88 B | 2 |
| Delta into a folded **text** window, 2KB content | **3.32μs** | 5,032 B | 56 |

Why the shape is cheap where it is cheap:

- **Folded windows are O(1) to track**: `UpdateLineCountFast` returns `1`
  immediately — no wrapping, no row render, no renderer access. A tool window's
  summary shows the input (the first line, or a shell command flattened),
  which output appends never change, so its cost does not grow with the
  output.
- **No full-content wrap on fold**: `BuildFolded` wraps nothing. A text window
  still *reads* everything to cut head and tail — see
  [the folded summary](#the-folded-summary-is-priced-from-counts).
- **Cursor moves do not rebuild rows**: only the navigational element is
  restyled — the label and timestamp on the window's own line, in either fold
  state (not the tool status indicator); an error row is underlined and bold and
  keeps its color — reusing the cached
  content (`renderCursor`, `renderCache.line0Cursor`). The fold marker, the
  status indicator, the pinned row's ` | ` and its count keep their own styles:
  the marker, the indicator, the bar and the count the chrome register (dim,
  bold).
- **Fewer total lines**: one line per folded window and one row of chrome per
  unfolded window, shrinking `lineHeights` and the scrolling math proportionally.
  The 120-window session above is 190 document lines.

Folded against unfolded, on identical content, from one binary (`-benchtime
1500x`, both sides in the same run):

| Content size | Folded | Unfolded | Folded ÷ unfolded |
|---|---:|---:|---:|
| 2KB | 3.32μs, 5,032 B | 3.81μs, 8,864 B | **0.87x time**, 0.57x memory |
| 128KB | 13.2μs, 134,057 B | 13.1μs, 73,379 B | **1.00x time**, 1.8x memory |

Reasoning windows fold by default and are the ones that get long while
streaming, so time is the column that matters for them and memory is what is left
to argue about. An **unfolded** frame appends one delta to already-wrapped rows
and draws the ≤40 rows the viewport shows — O(delta + viewport), independent of
message length. A **folded** frame derives head + "…" + tail of the whole message
and joins the streaming parts into one string to read it — O(budget) in work
over the message, O(content) in the bytes it copies. Folding trades "draw forty
rows" for "summarize everything"; it wins on time and loses on memory, and the
memory is the join.

### The folded summary is priced from counts

A folded text window's row is head + "…" + tail of its content:
`textRenderer.BuildFolded` → `foldedSummary` → `headAndTailParts` → `cellwidth.Take`
(head) and `cellwidth.Tail` (tail). Two rules make that cheap enough to run on every
delta.

**The cutters stream.** Both cuts are folds over `cellwidth.Walk`, the streaming
cluster walk the wrap already used: a prefix question ends at its budget instead
of at the end of the string, and the tail is one forward pass that stops at the
first boundary whose remainder fits. Each returns its cut as a **copy**, not as
a substring of the message: the summary is cached on the window, and a 30-cell
prefix must not hold 128 KB alive. `clusters` — which returned every grapheme
cluster of a string as a slice, so keeping ~75 cells built the whole message's
cluster list twice, ~120 B of garbage per input byte — exists only in
`cellwidth_test.go` now, as the oracle the cutters are checked against. An oracle
that shares an implementation with the code under test cannot disagree with it.

**The escape runs on the cut, not on the message.** `headAndTailParts` used to
`ReplaceAll(content, "\n", "\\n")` over the entire content and then keep ~75
cells of the result. Escaping can only widen a character — a `\n` is 0 cells and
its marker is 2, a `\r` is 0 cells and is deleted, everything else keeps its
width — so the escaped text that fits a budget always sits inside the raw cut, and
cutting first and escaping the cut lands on the same boundary. `escapedWidth`
answers "would it all fit once escaped" as `cellwidth.Width(s) + 2·count("\n")`, which
needs no escaped string to exist.
`TestSummaryEscapeOrderIsEquivalent` keeps the escape-first implementation as an
oracle and runs both orders over the summary corpus at every budget from 0 to 40;
`TestTailPartsEscapeOrderIsEquivalent` does the same for `tailParts`.

**The tail cut is cluster-aligned.** `tailParts` — the tail used by the streaming
tool previews (`Af` argument deltas, `Uf` execution snapshots) — walked `[]rune`
backwards, so it split multi-rune clusters: it could return the back half of a
family emoji on the row a user watches while a command runs. It is `cellwidth.Tail`
now, cluster-aligned like every other cut in the adapter, and
`TestTailPartsNeverSplitsACluster` states the invariant (an escaped `\n` is two
clusters, so a 2-cell budget may keep only its `n`; a grapheme cluster may never
be cut).

**A renderer keeps the counts instead of re-deriving them.** The cells its
content draws and the line breaks in it are summed per delta, so "does this fit"
and which route the cuts take are answered from a number instead of a walk, and
`prepareContent`'s two scans never run for content that can be counted. The
counts are kept only while they can be kept *exactly*, which is a byte rule
rather than a judgment: every byte on the width table's byte-wise route, and none
that `prepareContent` would rewrite. There one byte is one cluster, so a delta's
cells add to the total exactly and no cluster can straddle two deltas. A
combining mark arriving in the delta after its base, a tab, a carriage return, an
escape, or any byte over 0x7E retires them for good — content only grows, so
nothing un-retires them — and they are trusted only when the bytes they cover are
the length of the content being summarized, which keeps a renderer built with its
content already in it from being priced as though it had accounted for bytes it
never saw. `summaryCounts` has one writer (`note`) and one reader predicate
(`covers`), so a cell sum cannot drift from the byte count beside it.

Twelve mutation checks were run against these rules — the counts not retired by a
tab, priced at the wrong width for a line break, lost at a fold; the escape
skipped or run before the cut — and each is caught by at least one test.

### What is left in the frame path

The **unfolded** frame is O(delta + viewport), and that is the whole of it. The
**folded** frame is O(budget) in time for content whose counts it can keep and
O(content) for content it cannot, and O(content) in bytes either way: at 128 KB
the frame is 13.2μs and 134 KB, with **97%** of those bytes in one place.

- **the join.** `rawContent()` folds the streaming delta parts into one string
  before anything can cut it. A memory profile puts 131 KB of the 134 KB there,
  and with the pricing pass gone it is most of the time too: a 13.2μs frame
  against a join measured at 19μs on its own at that size. It is a garbage problem
  first and a latency one second.

Removing the join means deriving head and tail from `contentParts` directly, and
that is deliberately not attempted: a grapheme cluster can straddle a part
boundary (a combining mark arriving in its own delta), and `prepareContent` is not
chunk-safe at all — `text.ExpandTabs` is a column state machine, so a tab's width
depends on everything before it, and an escape sequence can straddle too. The
counts sidestep that rather than solve it.

The bound is worth stating plainly, because it is the part no single measurement
shows: **assistant text and reasoning content are not capped.** `docs/truncation.md`
bounds *tool output* (64 KB in memory, then a scratch file); nothing bounds an AT
or AR window. A frame that is O(content) therefore grows for as long as the model
streams, and the total work of one long answer is quadratic in its length. At
128 KB the unfolded frame is 18μs and would stay there at 4 MB; the folded one is
13.2μs and would be ~0.4ms, because the join it still does is O(content). Both
are inside a 250ms tick, and the argument for closing the gap is about growth
rather than about any figure here. Full rebuilds are the other O(content) shape —
a resize, a theme switch or a fold toggle re-wraps every window — and
`WindowBufferResize` is the benchmark that prices one.

### GetWindowLineRange

Both rows are allocation-free; minimum of 20 runs at `-benchtime 1s`.

| Scenario | Benchmark | Time |
|----------|-----------|------|
| Single lookup (window 50 of 100) | `WindowBufferGetWindowLineRange` | **25.8ns** |
| Three lookups (50, 25, 75) | `GetWindowLineRangeCached` | **72.9ns total** |

The lookup is a scan: a window's start line is the sum of every height before it,
recomputed per call. Storing absolute positions is not an option — a window's
height changes while it streams, so a stored position goes stale the moment a
delta arrives, and the stale value would decide scroll clamping and cursor
placement. Heights are the stable quantity; positions are derived.

Derived means it scales with the transcript, which is fine until a count prefix
multiplies it: `Nj` is N presses by definition, each press asks for a line
number, so a counted motion is O(count × distance). Measured on one machine
(lookups at `-benchtime 500x`, motions at `100x`; the last row at `3x`, which is
all a 136ms operation warrants):

| Transcript | `GetWindowLineRange(last)` | one `j` | saturated `999999j` |
|---|---|---|---|
| 1 000 lines / 100 windows | 91ns | 5.1μs | 10μs |
| 10 000 lines / 1 000 windows | 0.31μs | 3.8μs | 0.21ms |
| 50 000 lines / 5 000 windows | — | 4.7μs | 3.5ms |
| 300 000 lines / 30 000 windows | 9.0μs | 16μs | **136ms** |

Read the lookup column as the per-query cost (≈0.3ns per window before it) and
the last as what a count does with it: six times the windows is thirty-nine times
the motion. A single press stays flat, because it moves the cursor one window and
the placement rule asks about that window only.
`BenchmarkCountedWindowMotion` is the row that would move if a per-press scan came
back into the motion path.

**Kept linear on purpose, with a stated trigger.** A prefix-sum table (or a
Fenwick tree) makes the lookup O(1) and the counted motion O(N); a prototype
turned the 5 000-window row from 3.9ms into 0.27ms and removes the quadratic
term, and `findWindowAtLine` — which walks the whole table twice per frame today —
becomes a binary search in the same change. Against that: a second derived array
that must stay correct across append, fold, markdown toggle, resize and theme
switch, where a stale entry is not a slow frame but a silently wrong scroll clamp.

So the trade is deferred, not dismissed, and the line is drawn by the last column:
**the table gets added when a real transcript lands in the band between the last
two rows — 50 000 lines is 3.5ms, 300 000 is 136ms — and the motion can be felt.**
The differential test (random append/fold/resize, compare every window against a
freshly summed range) is part of that change, and the benchmark above is how the
next reader tells whether the line has been crossed.

### ScrollView component

ScrollView holds the **pre-clipped visible region** (produced by `renderVirtual`)
plus the document total line count for clamping — it does not re-split or slice
content. The struct is 40 bytes.

| Metric | Benchmark | Value |
|--------|-----------|-------|
| `WithContent` (n=10 to n=10000) | `ScrollViewWithContent` | **0.09ns**, 0 allocs (stores the pre-clipped string) |
| `View()` (n=10 to n=10000) | `ScrollViewView` | **131ns**, split + padding (326 B, 4 allocs) |
| `ScrollDown(1)` | `ScrollViewScroll` | **13ns**, 0 allocs |

All four `View()` sizes report the same 326 B and 4 allocs, which is the property
the design is after: the cost does not depend on the document.

### Soft-wrap fragment rendering

`renderVirtual` performs exact viewport clipping:

- only the windows overlapping `[yOffset, yOffset+height)` are rendered
  (typically 1–3 windows);
- each window's visual lines are joined **without `\n`** and padded to the full
  width (except the last row), so the terminal soft-wraps at the simulated
  breakpoints — copy restores the original text;
- a row carries its own width (`text.VisualLine.Cells`), counted where the row was
  made: the wrap charges cells to find its breaks, and the builders that compose
  a window's own row measure the plain line they built. A frame therefore measures
  nothing to pad a row or to decide whether an erase would land on the last cell
  it drew;
- the window's own line (marker, label, timestamp) is built once, at render time,
  and only its row is swapped in the cursor's register — no style render per
  window per view;
- the sticky window line (docs/tui.md → *Sticky Window Line*) is composited in
  this same pass: the decision reuses the `winStart` the loop already computes and
  the body row it displaces is one row less to assemble. The pinned row is the
  one thing on screen that depends on where the viewport is — it carries the count
  of the window's hidden rows — so it is not `lines[0]`: it is memoized on that
  count in the window's render cache, which makes a frame that does not move the
  viewport a read and a frame that moves it by a row one row rebuild. The rebuild
  is the window line's build, not the body's:
  `TestStickyPinCostIsIndependentOfTheWindowSize` holds a 400-row message to a
  40-row one's allocations, and `TestStickyPinAddsNoAllocations` holds the
  allocation side of the read. Geometry (`lineHeights`, `totalLines`) is not
  involved, which is the point: a viewport-dependent line height would invalidate
  those caches on every scroll step.

Measured, minimum of 6 runs at `-benchtime 1s`; the 100-window conversation is at
viewport 30, the folded session is the 120-window one at viewport 40.

| Benchmark | Value |
|-----------|------:|
| `WindowBufferGetAll` | **1.56μs** |
| `WindowBufferDeltaWithGetAll` | **1.84μs** |
| `VirtualRenderingWindowCursorMovement` | **36.8μs** |
| `VirtualRenderingScroll` | **60.3μs** |
| `StreamingUpdateWithVirtualRendering` | **1.57μs** |
| `FoldedSessionGetAll` | **5.99μs** |

`FoldedSessionGetAll` is the most expensive of the six because it is the largest
frame — 40 rows at 120 columns where the others are 30 rows at 80 — and not
because folding is costly: nothing in that benchmark invalidates a window, so
every summary is read out of the window's render cache. What a summary costs to
rebuild is [the folded summary](#the-folded-summary-is-priced-from-counts).

### text.WrapContent

`text.WrapContent` is the only wrapping path in the adapter, and every line break it
makes is measured with `cellwidth.go`'s table.
`BenchmarkWrapContent` measures it on 1,760 bytes of code-like content whose
lines all already fit, wrapping to 101 rows at 60 columns:

| | Time | Memory | Allocs |
|---|---:|---:|---:|
| as it performed before the two fixes below | 21.6μs | 9,590 B | 1,772 |
| now | **1.3μs** | **0 B** | **0** |

Both rows were taken on the reference machine at `-benchtime 1s`. This input now
costs nothing, and that is the correct answer rather than a lucky one: every line
already fits, so `cellwidth.Hardwrap` returns the string it was given (`linesFit`
early-out), and the content carries no escape, so the style pass has nothing to
re-apply and returns that same string (`canRestyleNothing`). Two functions each
handing back their input is what 0 B and 0 allocs mean.

**The two fixes.** A wrapped line used to cost one `WrapWriter` construction per
original line and one allocation per byte of styled content: `WrapWriter.Write`
handed the underlying writer `[]byte{b}`, one byte at a time, because the parser
has to advance through each byte in turn. A plain single-row line cost **38**
allocations; `text.WrapVisualLines` on a 200-line message cost **7,815**. The writer
holds its byte in a field now (safe: an `io.Writer` must not retain what it is
given) and the style pass is skipped when there is nothing to re-apply, so a plain
single-row line costs 0 and the 200-line message 211 — one per line, the rows
slice `wrapRows` produces. `TestWrapVisualLinesKeepsOneWidthScratch` asserts the
slope rather than a count, because counts move and slopes do not.

**Skipping the style pass needs a condition, and it is not the obvious one.** Every
byte the writer adds beyond the ones it is given is guarded by the pen or the
hyperlink being set, and only a CSI `m` or an OSC 8 sets either, so the question
is whether the string carries an introducer — which is what `cellwidth.HasEscape` answers.
Well-formedness is *not* part of it: the writer's escape parser is byte-oriented
and reads a lone byte in `0x80..0x9F` as a C1 introducer, so
`"\x9b31m red\nacross a break"` came back restyled and a `utf8.ValidString` guard
looked load-bearing. But the parser does not decide what a terminal draws; a
terminal does. tmux 3.7c asked to draw a lone `0x9B` stores one U+FFFD and draws
the bytes after it as text — six cells for `"a" + 0x9B + "[m b"`, no color, no
control sequence entered — so there is no pen to carry across a break, and sending
such a string to the writer produced SGR sequences nothing had asked for.
`TestALoneC1ControlIsTextNotAnIntroducer` pins the case;
`TestNothingWithAnEscapeIsSkipped` covers the direction that has to hold.

**Ill-formed content is repaired on its way in.** Three components in this package
gave three different answers for the same bytes and only one of them is what a
user sees (`sanitize_test.go` has all seventeen measurements and the harness):
`"a" + 0x9B + "[m b"` draws 6 cells, and `cellwidth.Width` agrees while `ansi.Strip`
bills 4 and the escape parser sees a red foreground; `"a" + 0xF5 + "b"` draws 3
cells and `displaywidth` bills **1**, because it takes `0xF5` for the lead of a
4-byte encoding and consumes what follows. No option fixes that, because the byte
cannot appear in UTF-8 at all — and that is the observation that ends the
argument: what an ill-formed byte draws is each terminal's own error recovery, so
no width table can be right about it everywhere. The way to make one table answer
for every terminal is to stop sending bytes that need recovering from.

So content is repaired on its way into a Window. `text.SanitizeUTF8` replaces each
ill-formed run with one U+FFFD, and the four fields a renderer draws are written
only through functions that call it. The rule is the terminal's own, measured
rather than taken from a specification: a lead byte consumes the continuations
its encoding calls for whether or not they make a legal sequence, so a truncated
3-byte encoding is one replacement and three lone continuation bytes are three.
Neither `strings.ToValidUTF8` (one replacement for a whole run) nor a loop over
`DecodeRune` (a byte per error) does that. The input side reaches the same
guarantee the same way: `decodePrintable` holds a sequence a read cut short and
replaces a run that is finished but ill-formed, and a paste is repaired where a
read becomes text (`closePaste`). `TestEveryContentIngressDrawsWellFormedUTF8`
drives twelve entry points with ill-formed bytes, in both style registers at three
widths, and requires the frame to be well-formed *and* to contain a replacement.

The cost is one `utf8.ValidString` scan per append and no allocation.

### Resize performance

| Scenario | Value | Memory | Allocs |
|----------|-------|--------|-------:|
| Resize 50 windows (80↔120 cols) | **72.1μs** | 84,803 B | 2,050 |

This is the from-scratch re-wrap path: `WithWidth` invalidates every window, so
each pays a full `text.WrapContent`. Its 50 windows are unfolded text windows of 65
bytes each, the shape that pays a re-wrap per window — and 65 bytes is short
enough that the per-line cost of the style pass was most of what a window paid. A
folded window answers with the summary row instead, and the join it still does is
the subject of [what is left](#what-is-left-in-the-frame-path).

## Why rate limiting isn't needed

1. **UI refresh is polled at 250ms intervals** — data ingestion is not throttled.
2. **Render overhead is well under 0.01%** of wall time during streaming
   (1.57μs per 250ms tick ≈ 0.0006%). The one thing that ever threatened this was
   the folded text summary; it spends 0.005% now
   ([the folded summary](#the-folded-summary-is-priced-from-counts)). The caveat
   that remains is about growth rather than this figure: window content is not
   capped, so a frame costs more the longer the message it draws — see
   [what is left](#what-is-left-in-the-frame-path).
3. **`updateContent()` skips unchanged content** efficiently. The one deliberate
   exception is the executing-tool spinner refresh
   (`InvalidateRunningToolSpinners`), which invalidates pending tool windows per
   tick so the header spinner keeps rotating during silent commands; it costs a
   31ns scan and no allocations, plus the one window's row in the frame that
   follows, only while a tool executes (see
   [tool-spinner-refresh.md](tool-spinner-refresh.md)). That row is a tool
   window's, so it reads only the input summary — cheap, and independent of the
   output's size.
4. **Incremental append is O(delta)** — no quadratic accumulation for long
   responses.

## Key design decisions

### Incremental `appendDeltaToVisualLines`

`textRenderer.AppendFromFrame` appends each delta as **plain text** to
`appendDeltaToVisualLines`, which wraps only the delta and appends it to the
existing `wrappedLines` slice. That avoids re-wrapping the accumulated content,
and because streaming content carries no styling in normal mode, the incremental
path never touches ANSI — no per-tag styling, no `WrapWriter` reapplication, no
style state. The only styling exception is the overlay state: when an overlay is
open, `BuildInner` wraps the plain rows in the dim `Body` color at return time
(`bodyStyled` / `styleBodyLines`), caching the colored copy so steady frames
reuse it. All text windows (AT/AR/SN/SE) are plain, so this layered coloring
stays out of the incremental path.

Markdown mode (default for AT/AR) gates the path: deltas with a `|` line, or
arriving while the content tail is inside an open table, invalidate the
wrapped-line cache and trigger a full re-render — column widths and cell wrap
points are a whole-table property, so only the table transform needs the full
content.

Because cells wrap rather than being truncated, a table-bearing window emits more
visual rows and its per-delta re-render is correspondingly dearer than a
single-line-per-row transform was. Allocation counts are exact and repeatable, so
this table is stated in allocations (`-benchtime 200x`):

| Benchmark (allocs/op) | Value |
|---|---:|
| `MarkdownStreaming_PlainDeltas` | **128** |
| `MarkdownStreaming_RawMode` | **127** |
| `MarkdownStreaming_TableDeltas` | **6,253** |
| `RenderMarkdownTables_Large` | **3,096** |
| `RenderMarkdownTables_Small` | **90** |

What they prove: markdown-mode streaming of non-table deltas costs **exactly**
what raw mode costs, one allocation above the raw baseline, so the table path is
provably entered by nothing but table-touching deltas. The two
`RenderMarkdownTables` rows are the control — they render a table without wrapping
a window's content, so the wrap's allocation shape does not move them.

Times for these rows are not quoted deliberately: repeated `-benchtime=200x
-count=5` runs put them in a ±40% band (`RawMode` 12.4–21.9μs, `TableDeltas`
0.99–1.16ms, `Large` 0.139–0.161ms). Ratios are stable; point estimates are not.
Mind the unit when reading `TableDeltas`: one iteration is a whole 22-delta
stream (header, delimiter, 20 rows) and every delta touches a table, so an
iteration performs 22 full re-renders — its ~1.1ms is the cost of streaming an
entire table, about **51μs per delta**, or 0.021% of a tick.

### Two-tier caching

| Cache | Location | Contents | Invalidated by |
|-------|----------|----------|---------------|
| Renderer lines | `textRenderer.wrappedLines` | Wrapped plain-text lines (AT/AR) | Resize, theme change |
| Body-colored lines | `textRenderer.colored` | Dim-colored copy of `wrappedLines`, materialized only while an overlay is active (`styles.Body` carries a foreground) | Content append (`coloredDirty`), resize, theme change, blocked switch |
| Window rows | `Window.cache` | Visual lines (`lines`) each with its display width (`Cells`), the joined string and line count, the memoized cursor row and the memoized pinned row | Content append, resize, theme, receipt time (the pinned row also by the hidden-line count it carries — a scroll, not a content change) |

Renderer lines are **updated incrementally** during streaming, not invalidated. The
render cache is marked invalid on every content change and rebuilt on the next
render. The pinned row is the one entry whose *input* is the viewport: it is keyed
on the count, so a scroll that does not change the count reuses it and a scroll
that does rebuilds that row alone.

The folded text summary is the cache's thin spot, and it is worth naming because
the table reads as if every row were covered: the summary lives in the window-row
cache like anything else, so it is rebuilt only when that cache is invalidated —
but during streaming a delta invalidates it every frame, and its rebuild reads the
whole message. That is a pass now rather than a materialization, so the cache is
doing its job and the thing it caches costs what it costs to derive; the numbers
are in [the folded summary](#the-folded-summary-is-priced-from-counts).

`lineCount` lives in the render cache so `WindowBuffer` can read it with direct
field access — no interface dispatch on the hot path.

### Why `ensureLineHeights` defers full render

During streaming, `ensureLineHeights` first tries `UpdateLineCountFast` →
`TryLineCount`. If the renderer's `wrappedLines` is populated, that returns the
line count in 322ns for the whole pass, without rendering. Otherwise it calls
`Window.buildLines`, which composes the window's own row and wraps the content
into visual rows but does **not** join them — `GetAll` → `renderVirtual` clips
those rows to the viewport, and the joined string only `renderAll` and the
cursor's register want is built behind `joined()`, on first request. A resize is
the case that pays: it rebuilds every window, and joining 50 of them to count
their lines was the dearer half of it.

The deferral is also what keeps a folded window's summary out of line tracking: a
full `lineHeights` rebuild over a 100-window buffer costs 250ns and allocates
nothing (`EnsureLineHeightsFullRebuild`), because a folded window answers `1`
without a renderer call and an unfolded one answers from the count its last render
cached. Deriving the summary arrives in the frame instead, and only for the folded
windows the viewport actually shows.
