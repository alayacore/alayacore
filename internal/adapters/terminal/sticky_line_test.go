package terminal

// Tests for the sticky window line.
//
// While a window taller than the viewport is scrolled through, its own line
// (marker + label + timestamp) stays pinned to screen row 0 for as long as
// any of its body is still visible below. The pinned row DISPLACES the body
// row that would have been at the top of the screen, so the frame still
// spends exactly viewportHeight rows and the document geometry
// (lineHeights/totalLines) is not involved at all — the two properties this
// file exists to keep true: the displaced row, and "the pin is a
// screen-space composite, not a document row".
//
// The cost of the pin is part of its contract, not an implementation detail.
// The pinned row carries a count of the window's hidden lines — the one
// viewport-dependent thing on any row — so it is memoized on that count: a
// frame that does not move the viewport re-reads it and pays nothing at all
// (TestStickyPinAddsNoAllocations), a frame that moves the viewport by a row
// rebuilds that one row and nothing else
// (TestStickyPinCostIsIndependentOfTheWindowSize).

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
)

// stickyFixture returns a width-40 buffer holding one tall unfolded window
// whose ten body rows are individually identifiable ("row00" … "row09"),
// plus a folded window after it. Ten body rows at viewport height 4 give
// room for every boundary case below.
func stickyFixture() *WindowBuffer {
	wb := NewWindowBuffer(40, DefaultStyles())
	var body strings.Builder
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&body, "row%02d\n", i)
	}
	wb.AppendOrUpdate(tagAssistantText, "tall", strings.TrimSuffix(body.String(), "\n"))
	wb.AppendOrUpdate(tagUserText, "after", "next message")
	return wb
}

// stickyRows renders the buffer at the given scroll offset and viewport
// height and returns the plain rows of the fragment.
func stickyRows(t *testing.T, wb *WindowBuffer, yOffset, height int) []string {
	t.Helper()
	wb.SetViewportPosition(yOffset, height)
	return strings.Split(stripANSI(wb.GetAll(-1, false)), "\n")
}

// windowLine is the tall window's own line as the fixture renders it.
func windowLine(t *testing.T, wb *WindowBuffer) string {
	t.Helper()
	wb.SetViewportPosition(0, 1) // row 0 of the document, unpinned
	row := firstRow(wb.GetAll(-1, false))
	if !strings.HasPrefix(stripANSI(row), unfoldArrow+" ASSISTANT") {
		t.Fatalf("fixture: row 0 = %q, want the window's own line", stripANSI(row))
	}
	return row
}

// TestStickyPinDisplacesTheTopBodyRow is the core of the behavior: with the
// window's own line scrolled off, it is drawn at screen row 0 and the body
// row that would have been there is dropped — the reader loses one row of
// content, not one row of frame.
func TestStickyPinDisplacesTheTopBodyRow(t *testing.T) {
	wb := stickyFixture()
	own := windowLine(t, wb)

	// Offset 0: the line is in its natural place, body starts at row00.
	rows := stickyRows(t, wb, 0, 4)
	want := []string{stripANSI(own), "row00", "row01", "row02"}
	if got := strings.Join(rows, "|"); got != strings.Join(want, "|") {
		t.Errorf("unpinned rows:\n  got:  %q\n  want: %q", rows, want)
	}

	// Offset 1: the line would be gone; instead it is pinned and row00 —
	// the row that would have been at screen row 0 — is displaced.
	rows = stickyRows(t, wb, 1, 4)
	want = []string{stripANSI(own), "row01", "row02", "row03"}
	if got := strings.Join(rows, "|"); got != strings.Join(want, "|") {
		t.Errorf("pinned rows:\n  got:  %q\n  want: %q", rows, want)
	}
	if strings.Contains(strings.Join(rows, "|"), "row00") {
		t.Errorf("the displaced row must not be on screen twice: %q", rows)
	}

	// The pinned row is followed by a hard newline, never soft-joined into
	// the body row beneath it (those rows can be continuations of one long
	// line, and a full-width row would then swallow one).
	if got := stripANSI(wb.GetAll(-1, false)); !strings.HasPrefix(got, stripANSI(own)+"\n") {
		t.Errorf("the pinned line must end its own row: %q", got)
	}
}

// TestStickyPinEntersAndLeavesAtTheRightBoundaries pins the transitions: the
// pin appears as soon as the viewport top is inside the window and stays until
// the window is entirely above the viewport. There is no "orphan" offset in
// between: when the pin has displaced the window's LAST body row it is the
// whole of the window on screen, and the window's own row is exactly what the
// row above the next window should be.
func TestStickyPinEntersAndLeavesAtTheRightBoundaries(t *testing.T) {
	wb := stickyFixture()
	own := stripANSI(windowLine(t, wb))
	const h = 3

	// The document: [0] window line, [1..10] row00..row09, [11] the unfolded
	// user prompt's line, [12] its content.
	cases := []struct {
		yOffset   int
		wantFirst string
		why       string
	}{
		{0, own, "the line is in its natural place"},
		{1, own, "the line is cut off: pinned"},
		{9, own, "still pinned: body rows remain below it"},
		{10, own, "the pin has displaced the window's last body row: it is the whole of the window"},
		{11, unfoldArrow + " USER PROMPT", "the window is entirely above the viewport: the next window's line"},
	}
	for _, tc := range cases {
		rows := stickyRows(t, wb, tc.yOffset, h)
		if len(rows) != h {
			t.Errorf("y=%d: %d rows, want %d (the frame height)", tc.yOffset, len(rows), h)
		}
		if !strings.HasPrefix(rows[0], tc.wantFirst) {
			t.Errorf("y=%d: row 0 = %q, want it to start with %q — %s", tc.yOffset, rows[0], tc.wantFirst, tc.why)
		}
		if strings.Contains(strings.Join(rows, "|"), own) && tc.yOffset >= 11 {
			t.Errorf("y=%d: the pinned line must be gone once the window scrolled past: %q", tc.yOffset, rows)
		}
	}
}

// TestStickyPinStandsAloneWhenItTakesTheLastBodyRow: at the offset where the
// pin displaces the window's LAST body row, the pin is the whole of the window
// on screen. The row that would have been there is gone — not replaced by a
// blank one, because the frame's row budget is fixed and the pin already spent
// it — and the next window follows immediately.
//
// That offset is also the one scroll position where the pin is the only place
// a cursor can appear: windowFragment recolors a window's row 0, and row 0 here
// is the row the viewport top scrolled past. So the pin is what keeps the
// cursor visible, and this test asks for both facts at once.
func TestStickyPinStandsAloneWhenItTakesTheLastBodyRow(t *testing.T) {
	styles := DefaultStyles()
	wb := stickyFixture()
	own := stripANSI(windowLine(t, wb))

	rows := stickyRows(t, wb, 10, 3)
	if len(rows) != 3 {
		t.Fatalf("rows at the window's last body row: got %d, want 3 (the frame height): %q", len(rows), rows)
	}
	if rows[0] != own {
		t.Errorf("row 0 = %q, want the window's own line %q", rows[0], own)
	}
	// The next window follows the pin immediately: no displaced row, and no
	// blank row standing in for the one the pin spent.
	if !strings.HasPrefix(rows[1], unfoldArrow+" USER PROMPT") {
		t.Errorf("row 1 = %q, want the next window's own line", rows[1])
	}
	if rows[2] != "next message" {
		t.Errorf("row 2 = %q, want its content", rows[2])
	}
	if strings.Contains(strings.Join(rows, "|"), "row09") {
		t.Errorf("the displaced last body row must not be drawn under the pin: %q", rows)
	}

	// Under the cursor the whole pin takes the selection register.
	idx, _ := wb.LookupID("tall")
	pinned := firstRow(wb.GetAll(idx, false))
	if got, want := styleRun(pinned, "ASSISTANT"), cursorLineStyle(styles).Render("ASSISTANT"); got != want {
		t.Errorf("the lone pin must carry the cursor's register:\n  got:  %q\n  want: %q", got, want)
	}
	if got, want := styleRun(pinned, "row09"), ""; got != want {
		t.Errorf("the displaced body row must not appear even under the cursor: %q", pinned)
	}
	if plain := firstRow(wb.GetAll(-1, false)); strings.Contains(plain, cursorLineStyle(styles).Render("ASSISTANT")) {
		t.Errorf("the pin must not be highlighted when the cursor is elsewhere: %q", plain)
	}
}

// TestStickyPinIsScreenSpaceOnly: rendering with the pin must not touch the
// document geometry. lineHeights drives viewport clipping, scroll clamping
// and every cursor-position calculation; a pin that changed it would make
// all of those depend on the scroll position.
func TestStickyPinIsScreenSpaceOnly(t *testing.T) {
	wb := stickyFixture()
	wb.SetViewportPosition(0, 4)
	_ = wb.GetAll(-1, false)

	heights := append([]int(nil), wb.lineHeights...)
	total := wb.GetTotalLines()
	start, end := wb.GetWindowLineRange(0)

	for _, y := range []int{1, 2, 5, 9, 10, 11, 20} {
		wb.SetViewportPosition(y, 4)
		_ = wb.GetAll(-1, false)
		if got := wb.lineHeights; strings.Trim(fmt.Sprint(got), "[]") != strings.Trim(fmt.Sprint(heights), "[]") {
			t.Fatalf("y=%d: lineHeights changed: %v → %v", y, heights, got)
		}
		if got := wb.GetTotalLines(); got != total {
			t.Fatalf("y=%d: totalLines = %d, want %d", y, got, total)
		}
		if s, e := wb.GetWindowLineRange(0); s != start || e != end {
			t.Fatalf("y=%d: window 0 range = [%d,%d), want [%d,%d)", y, s, e, start, end)
		}
	}
}

// stickyWideFixture is the same tall window at a width with room for the
// label, the hidden-line count and the timestamp — 80 cells, where the
// narrow fixture above drops the count (see
// TestPinnedAnnotationYieldsToTheTimestamp). Body rows are "row000" …
// "row039" so a rendered row names itself.
func stickyWideFixture() *WindowBuffer {
	return stickyWideFixtureWith(40, nil)
}

// stickyWideFixtureWith builds it behind `before` folded steps, for the
// question of what the count is counted against.
func stickyWideFixtureWith(body int, before []string) *WindowBuffer {
	wb := NewWindowBuffer(80, DefaultStyles())
	for i, id := range before {
		_ = i
		wb.AppendOrUpdate(tagAssistantReasoning, id, "step")
	}
	var b strings.Builder
	for i := 0; i < body; i++ {
		fmt.Fprintf(&b, "row%03d\n", i)
	}
	wb.AppendOrUpdate(tagAssistantText, "tall", strings.TrimSuffix(b.String(), "\n"))
	pinCreatedAt(wb)
	return wb
}

// TestPinnedRowCountsItsOwnHiddenLines: the count on the pinned row is THIS
// window's hidden lines — it tracks the scroll position inside the message
// and knows nothing about how much transcript is above it.
func TestPinnedRowCountsItsOwnHiddenLines(t *testing.T) {
	var before []string
	for i := 0; i < 60; i++ {
		before = append(before, fmt.Sprintf("step%02d", i))
	}
	cases := []struct {
		name   string
		before []string
	}{
		{"the first window in the session", nil},
		{"behind 60 folded steps", before},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wb := stickyWideFixtureWith(40, tc.before)
			idx, _ := wb.LookupID("tall")
			winStart, _ := wb.GetWindowLineRange(idx)
			for _, k := range []int{1, 2, 5, 17} {
				// The viewport top sits k rows into the message.
				rows := stickyRows(t, wb, winStart+k, 10)
				want := fmt.Sprintf("%d lines hidden", k)
				if k == 1 {
					want = "1 line hidden" // singular, like the live edge's "1 line hidden"
				}
				if !strings.Contains(rows[0], want) {
					t.Errorf("viewport %d rows into the message: row 0 = %q, want %q",
						k, rows[0], want)
				}
				// …and the rows above it are the ones it counted.
				if !strings.Contains(strings.Join(rows, "|"), fmt.Sprintf("row%03d", k)) {
					t.Errorf("viewport %d rows in: the body should start one row below the "+
						"displaced row: %q", k, rows)
				}
			}

			// The line in its natural place is not pinned and carries no count.
			rows := stickyRows(t, wb, winStart, 4)
			if strings.Contains(rows[0], "lines hidden") {
				t.Errorf("an unpinned row must not count anything: %q", rows[0])
			}
		})
	}
}

// TestPinnedAnnotationYieldsToTheTimestamp pins the order the right-hand
// metadata yields in: the count is drawn only when the timestamp is drawn
// and there is room for both, and a row too narrow for both keeps the
// timestamp rather than trading it for the count. The label — what
// identifies the message — is never the thing that gives way.
func TestPinnedAnnotationYieldsToTheTimestamp(t *testing.T) {
	const count = "1 line hidden"
	firstWithCount, sawTimestamp := 0, false
	for width := 12; width <= 90; width++ {
		wb := NewWindowBuffer(width, DefaultStyles())
		wb.AppendOrUpdate(tagAssistantText, "tall", "row00\nrow01\nrow02\nrow03")
		pinCreatedAt(wb)
		rows := stickyRows(t, wb, 1, 3)
		row := rows[0]

		if !strings.Contains(row, "ASSISTANT") {
			t.Fatalf("width %d: the label must always survive: %q", width, row)
		}
		hasCount := strings.Contains(row, count)
		hasTimestamp := strings.HasSuffix(strings.TrimRight(row, " "), pinnedTime.Format(timestampLayout))
		switch {
		case hasCount && !hasTimestamp:
			t.Errorf("width %d: the count was drawn without its anchor, the timestamp: %q", width, row)
		case hasTimestamp && !hasCount && firstWithCount == 0:
			sawTimestamp = true
		case hasCount && firstWithCount == 0:
			firstWithCount = width
		}
		// The two fields are separated by the UI's field separator, one
		// space each side — never glued to the count, never doubled.
		if hasCount {
			want := count + " | " + pinnedTime.Format(timestampLayout)
			if !strings.HasSuffix(strings.TrimRight(row, " "), want) {
				t.Errorf("width %d: the pinned row should end with %q, got %q", width, want, row)
			}
		}
		if cellwidth.Width(row) > width {
			t.Errorf("width %d: row = %d cells: %q", width, cellwidth.Width(row), row)
		}
		if hasTimestamp && cellwidth.Width(row) != width {
			t.Errorf("width %d: a row with a timestamp is right-aligned to the edge, got %d cells: %q",
				width, cellwidth.Width(row), row)
		}
	}
	if firstWithCount == 0 {
		t.Fatal("the count never fit: the widths below do not reach the layout's threshold")
	}
	if !sawTimestamp {
		t.Errorf("no width showed the timestamp without the count — the priority order was not exercised")
	}
	if firstWithCount <= 12 {
		t.Errorf("the count appeared at width %d, which cannot hold label + count + timestamp", firstWithCount)
	}
	t.Logf("label + '%s | ' + timestamp first fit at width %d", count, firstWithCount)
}

// TestPinnedCountIgnoresTheWindowCursor: the pinned row's "<n> lines hidden"
// is a measurement, not a name, so it takes the chrome register in both
// registers — the cells it paints are the same ones with the cursor on the
// row and away from it, so moving the pointer over the pin repaints the label
// and the timestamp and leaves the count alone. It is the one field of the
// row that does not answer to the cursor; the " | " beside it is the other.
// What the chrome register buys the mark's shape is docs/tui.md's, under
// "Cursor highlight".
func TestPinnedCountIgnoresTheWindowCursor(t *testing.T) {
	const count = "3 lines hidden"
	styles := DefaultStyles()
	wb := stickyWideFixture()
	pinCreatedAt(wb)
	idx, _ := wb.LookupID("tall")
	winStart, _ := wb.GetWindowLineRange(idx)

	wb.SetViewportPosition(winStart+3, 8)
	row := firstRow(wb.GetAll(idx, false))
	if got, want := styleRun(row, "ASSISTANT"), cursorLineStyle(styles).Render("ASSISTANT"); got != want {
		t.Errorf("the label should take the cursor's register:\n  got:  %q\n  want: %q", got, want)
	}
	timestamp := pinnedTime.Format(timestampLayout)
	if got, want := styleRun(row, timestamp), cursorLineStyle(styles).Render(timestamp); got != want {
		t.Errorf("the timestamp should take the cursor's register:\n  got:  %q\n  want: %q", got, want)
	}
	if got, want := styleRun(row, "|"), chromeLine(styles).Render("|"); got != want {
		t.Errorf("the separator should take the chrome register under the cursor:\n"+
			"  got:  %q\n  want: %q", got, want)
	}
	if got, want := styleRun(row, count), chromeLine(styles).Render(count); got != want {
		t.Errorf("the count should take the chrome register under the cursor:\n"+
			"  got:  %q\n  want: %q", got, want)
	}

	// The same pinned row with the cursor elsewhere: the count's cells are
	// unchanged, which is the property, not an expectation about which style
	// it is.
	plainRow := firstRow(wb.GetAll(-1, false))
	if in, out := styleRun(row, count), styleRun(plainRow, count); in != out {
		t.Errorf("the count changed when the cursor arrived:\n  under the cursor: %q\n  away:             %q", in, out)
	}
	if got, want := styleRun(plainRow, "|"), chromeLine(styles).Render("|"); got != want {
		t.Errorf("the separator should take the chrome register on the plain row too:\n"+
			"  got:  %q\n  want: %q", got, want)
	}
}

// frameCost is what one scrolling frame costs: the objects it allocates and
// the bytes it asks the heap for. The two catch different regressions — a
// count that re-measures or re-wraps anything allocates once per body row,
// and a composite that copies the window's rows makes one allocation sized
// by the body — so a test of "one row, not the window" needs both.
type frameCost struct {
	allocs, bytes uint64
}

// measureScrollStep prices a scroll step inside a window with the given
// number of body rows: the viewport moves down one row, which rebuilds the
// pinned row and nothing else, and the frame is rendered.
//
// This is AllocsPerRun's measurement written out, because the bytes are not
// available through it and both numbers must come from the same window of
// steps. Like AllocsPerRun it warms every cache first and reads only
// process-wide MemStats around the measured steps.
//
// It reports the cheapest of a few samples rather than one: MemStats counts
// the whole process, so ambient work — a GC worker, a goroutine another test
// left behind — can only ever ADD to the counters, never take away. The
// minimum is therefore the best estimate of what the frame itself costs, and a
// single noisy sample cannot lift it.
func measureScrollStep(body int) frameCost {
	wb := stickyWideFixtureWith(body, nil)
	idx, _ := wb.LookupID("tall")
	winStart, _ := wb.GetWindowLineRange(idx)
	_ = wb.GetTotalLines()

	// A range both bodies support: a position that saturates at the
	// document's end would compare a moving viewport against a clamped
	// still one, and measure the clamp.
	lo, hi := winStart+5, winStart+20
	y := lo
	step := func() {
		y++
		if y > hi {
			y = lo
		}
		wb.SetViewportPosition(y, 10)
		_ = wb.GetAll(-1, false)
	}
	// Warm every cache: the first render of a window, and the first pinned
	// row for a position, are not the frame this contract is about.
	for i := 0; i < 3; i++ {
		step()
	}
	step()

	const runs, samples = 200, 3
	var best frameCost
	for i := 0; i < samples; i++ {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for j := 0; j < runs; j++ {
			step()
		}
		runtime.ReadMemStats(&after)
		sample := frameCost{
			allocs: (after.Mallocs - before.Mallocs) / runs,
			bytes:  (after.TotalAlloc - before.TotalAlloc) / runs,
		}
		if i == 0 {
			best = sample
			continue
		}
		best.allocs = min(best.allocs, sample.allocs)
		best.bytes = min(best.bytes, sample.bytes)
	}
	return best
}

// TestStickyPinCostIsIndependentOfTheWindowSize: scrolling through a pinned
// window pays for one row — not for the window's body. A count that
// re-measured or re-wrapped anything would make a 400-row message cost ten
// times a 40-row one.
//
// The two measurements are compared against bounds rather than equality: the
// counts come from process-wide MemStats, and dividing the totals by the run
// count turns a stray allocation into a ±1 difference. The slack covers what
// survives the cheapest-of-three sampling in measureScrollStep, and is still
// orders of magnitude below both regressions: 360 more body rows at one
// allocation a row is hundreds of allocations, and copied rows at text.VisualLine's
// 24 bytes are ~8 KB a frame. (cellwidth_test.go's cuts and
// cluster_structural_test.go's walks trade the same way.)
func TestStickyPinCostIsIndependentOfTheWindowSize(t *testing.T) {
	requireQuietAllocMeasurement(t)

	small, large := measureScrollStep(40), measureScrollStep(400)
	t.Logf("a scroll step costs %d allocations / %d bytes with a 40-row body, %d / %d with a 400-row one",
		small.allocs, small.bytes, large.allocs, large.bytes)
	const slackAllocs, slackBytes = 2, 1024
	allocs := int64(large.allocs) - int64(small.allocs)
	if allocs > slackAllocs || allocs < -slackAllocs {
		t.Errorf("a scrolling pinned frame allocated %d with a 40-row body and %d with a 400-row one — "+
			"the cost must be one row, not the window", small.allocs, large.allocs)
	}
	if grew := int64(large.bytes) - int64(small.bytes); grew > slackBytes {
		t.Errorf("a scrolling pinned frame asked for %d more bytes with a 400-row body than a 40-row one "+
			"(%d vs %d) — the cost must be one row, not the window", grew, small.bytes, large.bytes)
	}
}

// TestStickyPinAddsNoAllocations is the cost contract in test form: once the
// pinned row has been built for a position, the pin is a read of that row
// plus one write into the fragment, so it must allocate exactly as much as
// the same viewport with the line in its natural place. A per-frame rebuild
// (Style.Render), a re-measure (cellwidth.Width) or a copied row slice would all
// show up here. Both widths are measured: at 80 the pinned row carries the
// count, so this also pins that the count's memo — not its absence — is what
// keeps the frame free.
func TestStickyPinAddsNoAllocations(t *testing.T) {
	requireQuietAllocMeasurement(t)

	for _, width := range []int{40, 80} {
		t.Run(itoa(width)+" columns", func(t *testing.T) {
			wb := NewWindowBuffer(width, DefaultStyles())
			var body strings.Builder
			for i := 0; i < 10; i++ {
				fmt.Fprintf(&body, "row%02d\n", i)
			}
			wb.AppendOrUpdate(tagAssistantText, "tall", strings.TrimSuffix(body.String(), "\n"))
			wb.AppendOrUpdate(tagUserText, "after", "next message")

			render := func(y int) func() {
				return func() {
					wb.SetViewportPosition(y, 4)
					_ = wb.GetAll(-1, false)
				}
			}
			// Warm every cache first: the first render of a window is not the
			// frame this contract is about.
			render(0)()
			render(1)()

			plain := testing.AllocsPerRun(50, render(0)) // the line in its natural place
			pinned := testing.AllocsPerRun(50, render(1))
			if pinned > plain {
				t.Errorf("the pin allocated %v per frame, the same viewport without it %v — "+
					"the pin must add nothing", pinned, plain)
			}
		})
	}
}

// TestStickyPinFollowsTheWindowCursor: the pinned row is the window's own line, so
// when the cursor is on that window it is the highlighted variant — the
// selected window's line stays visible while its body scrolls. The marker
// stays dim; the label carries the highlight.
func TestStickyPinFollowsTheWindowCursor(t *testing.T) {
	styles := DefaultStyles()
	wb := stickyFixture()
	wb.SetViewportPosition(1, 4)
	pinCreatedAt(wb)

	cursorRow := firstRow(wb.GetAll(0, false))
	if !strings.HasPrefix(cursorRow, chromeLine(styles).Render(unfoldArrow)+" ") {
		t.Errorf("the pinned row should keep the marker in the chrome register: %q", cursorRow)
	}
	if !strings.Contains(cursorRow, cursorLineStyle(styles).Render("ASSISTANT")) {
		t.Errorf("with the cursor on the scrolled window its pinned label should be highlighted: %q", cursorRow)
	}
	// …and only then: with the cursor elsewhere the pinned row is the plain
	// one.
	other, _ := wb.LookupID("after")
	plainRow := firstRow(wb.GetAll(other, false))
	if plainRow != firstRow(wb.GetAll(-1, false)) {
		t.Errorf("the pinned row must not be highlighted when the cursor is on another window: %q", plainRow)
	}
}

// TestStickyPinUnderAutoFollow: while auto-following a long streamed answer
// the viewport sits at the bottom of it, so the pin is active for the whole
// generation — the newest content stays visible at the bottom, and the
// window's name stays visible at the top.
func TestStickyPinUnderAutoFollow(t *testing.T) {
	wb := NewWindowBuffer(40, DefaultStyles())
	wb.AppendOrUpdate(tagAssistantText, "a1", strings.TrimSuffix(strings.Repeat("streamed answer line\n", 6), "\n"))
	dm := NewDisplayModel(wb, DefaultStyles()).WithHeight(4).updateContent()

	if !dm.shouldFollow() {
		t.Fatal("fixture: a fresh display follows")
	}
	rows := strings.Split(stripANSI(dm.View().Content), "\n")
	if !strings.HasPrefix(rows[0], unfoldArrow+" ASSISTANT") {
		t.Errorf("auto-followed stream should keep the window's line pinned: %q", rows[0])
	}
	if got := strings.TrimRight(rows[len(rows)-1], " "); got != "streamed answer line" {
		t.Errorf("the newest line must stay visible at the bottom, got %q", got)
	}
	// A delta that widens the answer keeps both properties.
	wb.AppendOrUpdate(tagAssistantText, "a1", "\nand one more line")
	dm = dm.updateContent()
	rows = strings.Split(stripANSI(dm.View().Content), "\n")
	if !strings.HasPrefix(rows[0], unfoldArrow+" ASSISTANT") {
		t.Errorf("after a delta the line should still be pinned: %q", rows[0])
	}
	if got := strings.TrimRight(rows[len(rows)-1], " "); got != "and one more line" {
		t.Errorf("the newest line must be visible after the delta, got %q", got)
	}
}
