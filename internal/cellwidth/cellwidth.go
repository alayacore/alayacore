package cellwidth

// ============================================================================
// Cell arithmetic — one table, one file
// ============================================================================
//
// Every number that answers "how many terminal cells?" or "cut this string
// at N cells" comes out of this file, from one table: displaywidth's, with
// its options constructed here. Two things follow from that, and both are
// pinned by cellwidth_test.go.
//
//  1. Measuring and cutting cannot disagree. They used to: rows were sized
//     with ansi.StringWidth and cut with uniseg's cluster widths, and the two
//     tables give different cell counts for some single clusters — measured
//     on 4193 codepoints of the two, 237 of them printable; a keycap
//     ("1" + U+FE0F + U+20E3) is 1 cell to uniseg and 2 to displaywidth. A
//     4-cell budget was then filled with what measured 5 cells, and the row
//     overflowed by one: the folded summary that pushed the next row
//     right, the wrapped line that ate a frame column. One table for both
//     halves makes that class of bug unrepresentable.
//
//  2. The environment cannot retune the layout. charmbracelet/x/ansi reads
//     RUNEWIDTH_EASTASIAN in its own package init and, when it says true,
//     charges East-Asian-Ambiguous glyphs (│ ─ … — · • ↓ ∞) two cells
//     instead of one. That switch is unexported and already applied by the
//     time any code of ours runs (an init in this package, or an
//     os.Unsetenv in main, is too late — measured), so the only way to own
//     the number is to hold our own Options. We pin EastAsianWidth=false:
//     the app draws Ambiguous glyphs one cell wide, which is what every
//     mainstream terminal does by default. The residual exposure — a user
//     who configures the terminal itself to draw them two cells wide — is
//     the limitation recorded in constants.go's glyph policy, waiver 2, and
//     no width table can help with it.
//
//  3. Breaking cannot disagree with measuring either. The breakers live here
//     too (Hardwrap, Keep/Drop/Cut); nothing in the adapter
//     calls x/ansi's any more, and its word wrapper went with the Style block
//     width that was the only way to reach it. That is a fix, not tidiness:
//     x/ansi's breakers walk BYTES and form a grapheme cluster only when the
//     lead byte is non-ASCII, so a cluster that starts with an ASCII character
//     is billed one cell plus whatever its tail measures. A keycap ("1" +
//     U+FE0F + U+20E3) is 1 cell to ansi.Hardwrap and 2 to this table, to
//     ansi.StringWidth and to the terminal — so the wrapper handed back rows
//     WIDER than the budget it was given, and a row the layout charged one
//     terminal row to took two. Everything below it landed a row low, which is
//     what put transcript text on the live edge's row and kept it there until a
//     full repaint. cellwidth_test.go's budget and greediness tests are the check;
//     screen_repaint_invariant_test.go holds the frame-level consequence.
//
//  4. Nothing here materializes a list of clusters. Every question this file
//     and the input chain ask of a string — how wide, what is the widest
//     cluster, where does the prefix that fits end, where does the suffix that
//     fits begin, which cluster is this position in — is a fold, so it is
//     answered by walking (Walk) and stopping when the answer is known.
//     The list form was here once, and it made each of those questions cost
//     O(len(s)) in time and ~120 B per cluster in garbage: a folded window's
//     one-row summary was 100μs and half a megabyte on a 2 KB message, and a
//     keystroke at the end of a long prompt line was ~1 ms and ~4 MB. Both are
//     measured in docs/internal/virtual-rendering-performance.md, and both are
//     pinned by allocation-count tests (TestCutsCostTheCutNotTheString,
//     TestLineQueriesCostOneEncoding) so the shape cannot come back quietly.
//     A cut returns a copy of what it kept rather than a substring of its
//     input: the folded summary is cached on the window, and a 30-cell prefix
//     must not hold the whole message alive behind it.
//
// With RUNEWIDTH_EASTASIAN set, x/ansi's copy of the options bills East-Asian-
// Ambiguous glyphs (│ ─ … — · • ↓ ∞) two cells. Nothing here reads that copy,
// so the variable cannot move a row; double-width-ambiguous stays an
// unsupported terminal configuration (constants.go, glyph policy; docs/tui.md)
// because it is a question about what the host draws, which no table answers.

import (
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/clipperhouse/displaywidth"
)

// widthModel is the one set of width options the adapter measures with.
// EastAsianWidth is pinned false (see 2 above). ControlSequences stays false:
// escape handling is done by ansi.Strip first, so the table only ever sees text.
// displaywidth's own handling of introducers would need the second option for the
// 8-bit C1 forms, and it disagrees with both the stripper and the terminal there —
// measured on "a" + 0x9B + "[m b", the terminal draws 6 cells, this table bills 6,
// and ansi.Strip bills 4. One implementation of escape removal, in the place that
// also cuts, is what keeps Measure and Cut from parting company; HasEscape says why
// the gate around it has to be exactly as wide as it is.
var widthModel = &displaywidth.Options{EastAsianWidth: false}

// ASCIICells is the cell count of one ASCII byte: a printable byte draws one
// cell, a control draws none. OffASCIIRoute is what entitles a caller to apply
// this byte by byte instead of cluster by cluster — Measure applies it to a
// sum and Walk to a row, and both come through these two, so the width a
// measurement reports and the width a cutter charges cannot diverge.
//
// TestCellWidthAgreesWithTheTableOnASCII is the check on the rule itself: over
// every ASCII byte, every pair of the awkward ones, and the sequences where
// segmentation is known not to be per-byte, the byte-wise answer is the answer
// the width table gives.
func ASCIICells(b byte) int {
	if b > 0x1f {
		return 1
	}
	return 0
}

// OffASCIIRoute reports whether b takes a string off the byte-wise route: a
// byte above 0x7E can be part of a multi-byte rune, and ESC and DEL introduce
// an escape sequence whose bytes are not drawn. Either way one byte is not one
// cluster, so the string has to be segmented.
func OffASCIIRoute(b byte) bool {
	return b > 0x7e || b == 0x1b || b == 0x7f
}

// asciiWidth returns the cells s draws, or -1 when s is not measurable byte by
// byte. One pass answers both, because the byte that disqualifies s is a byte
// the sum has to look at anyway — and a caller that would otherwise ask
// plainASCIIFast and then Measure is asking for two passes over the same
// string.
func asciiWidth(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		b := s[i]
		if OffASCIIRoute(b) {
			return -1
		}
		n += ASCIICells(b)
	}
	return n
}

// Measured is a string together with the facts about the WHOLE of it that a
// cutter needs before it can take a piece out: the cells it draws, which of the
// two walking routes it takes, and whether it carries an escape sequence (which
// sends the cut to the escape-aware breaker, because a cut row is still
// styled).
//
// All three are a pass over the string to find out, and the summary paths ask
// for them more than once per frame — a folded row is a head and a tail of the
// same message, so measuring per cut walked a 128 KB message four times over
// before it drew two thirds of one row. Measure answers once; Head, Tail and
// Walk spend the answer.
type Measured struct {
	s      string
	cells  int
	ascii  bool // plain ASCII, no escape: one byte is one cluster
	escape bool // carries an escape introducer: cut with the escape-aware breaker
}

// Measure gathers what the cutters need. Plain ASCII — transcript prose, table
// cells, window labels, and the whole content of a text window — is priced by
// the same byte loop that establishes it carries no escape, so the common case
// is one pass and no segmentation. Everything else goes to the table, after
// ansi.Strip when there is an escape in it.
func Measure(s string) Measured {
	if s == "" {
		return Measured{}
	}
	if w := asciiWidth(s); w >= 0 {
		return Measured{s: s, cells: w, ascii: true}
	}
	if HasEscape(s) {
		return Measured{s: s, cells: widthModel.String(ansi.Strip(s)), escape: true}
	}
	return Measured{s: s, cells: widthModel.String(s)}
}

// Text returns the string this measurement was taken of.
func (m Measured) Text() string { return m.s }

// Cells returns the cell width measured for the whole string.
func (m Measured) Cells() int { return m.cells }

// Priced is a Measured for text whose cell count the caller already has, from
// the byte-wise route (ASCIICells, one byte at a time — see OffASCIIRoute for
// what entitles a caller to use it). The summary paths keep that count beside
// growing content rather than measuring the whole of it again per frame, and
// what they cut must come out where a measured string's cut would.
func Priced(text string, cells int) Measured {
	return Measured{s: text, cells: cells, ascii: true}
}

// Walk calls fn once per grapheme cluster of the measured string, in order,
// taking the route Measure already chose rather than deciding again. The
// package-level Walk is the same walk for a caller holding a string rather than
// a measurement; both reach the same two routes, so the clusters a cut sees are
// the clusters a measurement priced.
func (m Measured) Walk(fn func(text string, cells int) bool) {
	if m.s == "" {
		return
	}
	if m.ascii {
		walkASCIIBytes(m.s, fn)
		return
	}
	walkClusters(m.s, fn)
}

// Width returns the number of terminal cells s occupies. ANSI/ECMA-48
// escape sequences are not drawn and count for nothing, tabs and newlines
// count for nothing (callers unfold tabs before measuring — see
// expandTabs), and a grapheme cluster is measured whole.
//
// A caller that also cuts s should measure it once and use Measured.Head /
// Measured.Tail rather than pay for this a second time.
func Width(s string) int {
	return Measure(s).cells
}

// HasEscape reports whether s may contain an escape sequence: a 7-bit
// introducer (ESC, DEL) or a C1 control encoded as UTF-8 (U+0080-U+009F).
// Cheap because it only looks for the introducers, never parses them.
//
// A LONE byte in 0x80..9F is deliberately not one. Such a byte is not UTF-8 — in a
// well-formed string a C1 control is the two-byte form this does look for, and a
// bare 0x80..0x9F is a continuation with no lead — and no terminal in UTF-8 mode
// reads it as an introducer either: tmux 3.7c draws it as one U+FFFD of one cell
// and draws the bytes after it as text (sanitize_test.go has the cursor columns and
// the pane bytes). Recognizing it here would put ordinary CJK prose on the escape
// route, since 文 ends in 0x87 and … contains 0x80.
//
// That is load-bearing, because HasEscape is the gate on ansi.Strip and Strip does
// read a lone C1 as an introducer: on "a" + 0x9B + "[m b" it removes three bytes
// the terminal draws and bills 4 cells where the terminal drew 6. The gate keeps
// Strip off exactly the inputs Strip is wrong about. Content is also repaired on
// its way into a Window, so a lone C1 cannot reach here from one (sanitize.go); the
// gate is what made the width right before that, and what keeps it right for a
// caller measuring a string that never went through a Window.
func HasEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		switch b := s[i]; b {
		case 0x1b, 0x7f:
			return true
		default:
			// C1 controls in UTF-8 are the two-byte sequences C2 80..9F.
			if b == 0xc2 && i+1 < len(s) && s[i+1] >= 0x80 && s[i+1] <= 0x9f {
				return true
			}
		}
	}
	return false
}

// breakerModel is widthModel with ECMA-48 sequences recognized as clusters of
// their own. Width strips escapes with ansi.Strip and measures the rest;
// the breakers below have to KEEP them (a cut row is still styled), so they
// walk the same string with each escape folded into one zero-width cluster
// instead. Both routes reach displaywidth's table with EastAsianWidth pinned
// false, which is the whole point: the number a breaker charges is the number
// Width reports and the number the terminal draws.
//
// ControlSequences8Bit is off, and turning it on is a measured mistake rather
// than a matter of taste. Width removes escapes with ansi.Strip, which
// recognizes a raw C1 byte (0x80-0x9F) as an introducer; HasEscape, the guard
// that decides whether to strip, recognizes only the UTF-8 form (C2 80..9F), so
// a raw C1 byte is never stripped and Width bills it as the visible
// characters it then looks like. With the 8-bit option on, this walker instead
// folds the raw sequence into one zero-width cluster — and the two disagree,
// measured on "a" + 0x9B + "[m b": Width 6, walker 4, so Hardwrap
// returned a 5-cell row for a 3-cell budget. With it off the walker agrees with
// Width on all three forms a C1 can arrive in (raw byte 6/6, UTF-8 encoded
// 5/5, and 7-bit CSI 2/2), which is the property this file exists to hold.
// TestWalkCellsAgreesWithCellWidth covers all three.
//
// Agreeing with each other is necessary and not sufficient, so the three were also
// put to a terminal: tmux 3.7c draws 6 cells for the raw form, 5 for the UTF-8 one
// and 2 for a 7-bit CSI, which is what both routes already said. The measurements
// and the harness are in sanitize_test.go. Content is repaired on its way into a
// Window as well, so the raw form cannot reach a row from one; the agreement is
// what makes measuring anything else — a label, a dialog, a string a test built —
// safe too.
var breakerModel = &displaywidth.Options{
	EastAsianWidth:   false,
	ControlSequences: true,
}

// Walk calls fn once per grapheme cluster of s, in order: the cluster's
// text and the cells it draws. An escape sequence arrives as one cluster of
// zero cells, so a caller copies it verbatim and the budget is untouched.
//
// fn returns false to stop the walk. That is what lets a caller whose answer
// is a prefix — Take, and the input chain's "which cluster is the caret
// in" — cost its answer instead of the string: the walk ends at the budget
// rather than at the end of s. A caller that wants the whole string returns
// true from every call.
//
// Two speeds, one meaning. Plain ASCII with no escape in it is walked byte by
// byte — each byte its own cluster, priced by ASCIICells — which is the answer
// the table gives without paying for the walk. That is the common case
// (transcript prose), and it is what keeps a full re-wrap of a long document at
// the speed it had before the breakers moved onto this file's table —
// BenchmarkFullWrap and BenchmarkWrapContent are the two that would show it.
// Everything else goes through the table.
//
// This is the only cluster primitive the adapter has. Nothing materializes a
// []cluster: every caller wants a sum, a max, a prefix, a suffix or one
// position, and all five are folds. Building the list first made each of them
// O(len(s)) in time and ~120 B per cluster in garbage, which is how a folded
// window's one-row summary came to cost 100μs and half a megabyte on a 2 KB
// message (docs/internal/virtual-rendering-performance.md).
func Walk(s string, fn func(text string, cells int) bool) {
	if s == "" {
		return
	}
	if plainASCIIFast(s) {
		walkASCIIBytes(s, fn)
		return
	}
	walkClusters(s, fn)
}

// walkASCIIBytes is the byte-wise route. plainASCIIFast — or Measure, which
// asks the same question — has established that every byte is its own cluster,
// so this emits one per byte, priced by ASCIICells, and never segments.
func walkASCIIBytes(s string, fn func(text string, cells int) bool) {
	for i := 0; i < len(s); i++ {
		if !fn(s[i:i+1], ASCIICells(s[i])) {
			return
		}
	}
}

// walkClusters is the table route: segmentation runs forward through
// breakerModel, which folds an escape sequence into one zero-width cluster so
// that a cut row keeps its styling.
func walkClusters(s string, fn func(text string, cells int) bool) {
	it := breakerModel.StringGraphemes(s)
	for it.Next() {
		if !fn(it.Value(), it.Width()) {
			return
		}
	}
}

// linesFit reports whether every '\n'-separated line of s already measures at
// most width cells. It is Hardwrap' early-out, and the reason a call with
// nothing to break costs one measuring pass instead of a rebuilt string — the
// common case, since wrapVisualLines hands it one original line at a time and
// most of them fit.
func linesFit(s string, width int) bool {
	for line := range strings.SplitSeq(s, "\n") {
		if Width(line) > width {
			return false
		}
	}
	return true
}

// plainASCIIFast reports whether s can be walked byte by byte — the same
// question asciiWidth answers, asked by a caller that wants the walk rather
// than the sum (Walk emits a cluster per byte here).
func plainASCIIFast(s string) bool {
	for i := 0; i < len(s); i++ {
		if OffASCIIRoute(s[i]) {
			return false
		}
	}
	return true
}

// Hardwrap breaks s at cluster boundaries so that every line measures at
// most width cells — the cells Width reports, which are the cells the
// terminal draws. Escapes are carried through unbroken and charge nothing; a
// newline in s ends the line without being charged.
//
// One row can still exceed the budget: a single cluster wider than width
// cannot be broken, so it gets a line to itself (a CJK glyph in a 1-cell
// column). It is emitted rather than dropped, and it is the only exception —
// WidestCluster is how a caller asks whether one is in play.
func Hardwrap(s string, width int) string {
	if width < 1 || s == "" {
		return s
	}
	if linesFit(s, width) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + len(s)/width + 8)
	hardwrapWalk(s, width, &b, nil)
	return b.String()
}

// HardwrapWidths is Hardwrap together with the width of each row it
// produced: the i'th entry appended to cells is the cells the i'th '\n'-separated
// row of the result draws, so the count is always one more than the result's
// newline count.
//
// The widths cost nothing to keep. The walk charges cells per cluster in order to
// find the breaks, and cur is the running total it charges them to — reading it at
// a break is the width of the row that just ended. A caller that has to know a
// row's width should therefore ask here rather than measure the row afterwards,
// which is what the frame does when it pads a row for the terminal to soft-wrap:
// counted once per row built, instead of measured once per row drawn per frame,
// and without the copy that measuring a styled row makes (Width strips its
// escapes first).
//
// cells is the scratch to append into, so a caller wrapping many lines in a loop
// pays for one slice instead of one per line; pass cells[:0]. What it holds on
// entry is not read, and it is truncated here when the first pass turns out to
// have described s's own lines rather than the rows a break produces.
//
// Unlike Hardwrap this cannot stop at the first line that does not fit, since
// a caller wants every row's width — which is why Hardwrap keeps asking
// linesFit, whose whole job is the yes/no question it can answer early.
//
// The two are deliberately not one function, and the reason is measured rather than
// a preference. Merging them means either collecting widths no caller asked for or
// threading a pointer that may be nil through the walk; the first was built and
// priced, and it costs BenchmarkWrapContent 2,040 B and 8 allocations per call
// where it now has none, and 2.05μs where it now takes 1.37μs. The fit pass appends
// a width per line whether or not anything reads it, and that benchmark's hundred
// lines all already fit, so the merged form allocates a slice of widths for rows it
// never broke. What the two share is the break rule, and that is single-sourced in
// hardwrapWalk; what is duplicated is four lines of builder around it.
// TestHardwrapWidthsMatchTheRowsItBroke pins the two drivers to each other, and a
// pair pinned by a differential is not the hazard a wrapper delegating to its own
// body is: these two can disagree, so comparing them says something.
func HardwrapWidths(s string, width int, cells []int) (string, []int) {
	if s == "" {
		return s, append(cells, 0)
	}
	if width < 1 {
		// Nothing to break at, so the rows are s's own lines. A caller that asked
		// for widths still gets them.
		for line := range strings.SplitSeq(s, "\n") {
			cells = append(cells, Width(line))
		}
		return s, cells
	}
	// Deciding that every line already fits measures every line, so in the case
	// where nothing is broken the widths are in hand and the walk never runs.
	fit := true
	for line := range strings.SplitSeq(s, "\n") {
		w := Width(line)
		cells = append(cells, w)
		if w > width {
			fit = false
		}
	}
	if fit {
		return s, cells
	}
	// Something has to break, so those were the widths of s's lines and not of the
	// rows the break produces.
	cells = cells[:0]
	var b strings.Builder
	b.Grow(len(s) + len(s)/width + 8)
	hardwrapWalk(s, width, &b, &cells)
	return b.String(), cells
}

// hardwrapWalk writes s to b, broken at cluster boundaries so that no row exceeds
// width cells, and appends each row's width to cells when cells is not nil. It is
// the break rule, in one place: Hardwrap and HardwrapWidths differ only
// in whether they keep what the walk counted.
//
// The row-end bookkeeping is spelled out at each of the three places a row ends
// rather than closed over in a helper. A closure that reads and a walk that writes
// the same cur forces cur onto the heap, and then every cluster of every row pays
// a pointer indirection for a counter that was a register — measured, on
// BenchmarkWrapContent, as 19% of the walk for no allocation saved.
func hardwrapWalk(s string, width int, b *strings.Builder, cells *[]int) {
	cur := 0
	Walk(s, func(text string, w int) bool {
		if w == 0 {
			// An escape (kept, uncharged) or a control. Only a newline ends
			// the line.
			if text == "\n" {
				if cells != nil {
					*cells = append(*cells, cur)
				}
				b.WriteByte('\n')
				cur = 0
				return true
			}
			b.WriteString(text)
			return true
		}
		// Break only when the line already carries something. An unbreakable
		// cluster — a CJK glyph in a 1-cell column — then gets a line to
		// itself instead of an empty line ahead of it, which is what keeps
		// the row count equal to the cluster count.
		if cur > 0 && cur+w > width {
			if cells != nil {
				*cells = append(*cells, cur)
			}
			b.WriteByte('\n')
			cur = 0
		}
		b.WriteString(text)
		cur += w
		return true
	})
	if cells != nil {
		*cells = append(*cells, cur)
	}
}

// Keep returns the leading clusters of s whose total is at most n cells,
// never splitting a cluster. Escape sequences are kept wherever they appear,
// including past the cut: dropping an SGR reset there would let the cut row's
// color bleed into whatever the terminal draws next. n <= 0 yields the escapes
// alone.
func Keep(s string, n int) string {
	if s == "" {
		return ""
	}
	if Width(s) <= n {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	used := 0
	done := false
	Walk(s, func(text string, cells int) bool {
		if cells == 0 && escapeCluster(text) {
			b.WriteString(text)
			return true
		}
		// A character that draws nothing (a tab) belongs to the prefix only
		// while the budget is not yet spent, which is the rule Drop
		// mirrors — so the two halves meet at one boundary and add back up.
		if done || (cells == 0 && used >= n) || used+cells > n {
			done = true
			return true // keep walking: the escapes behind the cut are kept
		}
		b.WriteString(text)
		used += cells
		return true
	})
	return b.String()
}

// Drop returns s without the leading clusters that fill n cells — the
// complement of Keep, so Keep(s, n) and Drop(s, n) partition s
// at one cluster boundary. Escapes on both sides of the cut are kept: the ones
// before it carry the pen state the surviving text was styled with.
func Drop(s string, n int) string {
	if s == "" || n <= 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	dropped := 0
	Walk(s, func(text string, cells int) bool {
		if cells == 0 && escapeCluster(text) {
			b.WriteString(text)
			return true
		}
		// Once the budget is spent — exactly, or by a cluster that
		// straddles it — everything that follows is kept. Marking the budget
		// spent rather than adding a flag keeps the rule one expression, and
		// the straddling cluster is kept whole: a cut never splits one.
		if dropped >= n || dropped+cells > n {
			dropped = n
			b.WriteString(text)
			return true
		}
		dropped += cells
		return true
	})
	return b.String()
}

// escapeCluster reports whether a zero-cell cluster is an ECMA-48 sequence
// rather than an ordinary character that draws nothing. Only a sequence travels
// with both halves of a cut — it is the pen state, and losing the reset past a
// cut bleeds color into the next row. A tab or a control character belongs to
// whichever side of the boundary it sits on, so the two halves still add up to
// the string they came from.
//
// Not HasEscape, which also answers true for DEL. DEL is a control character,
// not an introducer: keeping it in both halves would duplicate it.
func escapeCluster(text string) bool {
	if text == "" {
		return false
	}
	if text[0] == 0x1b {
		return true
	}
	// A C1 control arrives as its two-byte UTF-8 form, C2 80..9F.
	return text[0] == 0xc2 && len(text) > 1 && text[1] >= 0x80 && text[1] <= 0x9f
}

// Cut returns the run of s that occupies cells [left, right), measured
// with this file's table. It is the replacement for ansi.Cut: same shape
// (left inclusive, right exclusive, escapes preserved), same numbers as
// Width. right <= left yields "".
func Cut(s string, left, right int) string {
	if s == "" || right <= left {
		return ""
	}
	if left <= 0 {
		return Keep(s, right)
	}
	return Drop(Keep(s, right), left)
}

// RuneBoundary moves a byte offset in s back to the start of the rune it may
// have landed inside, so that s[:RuneBoundary(s, i)] is whole characters and
// s[RuneBoundary(s, i):] is too. i is clamped to [0, len(s)]; len(s) is
// already a boundary.
//
// This exists because the renderers slice a line at offsets computed from the
// pieces the line was BUILT from, and a truncation between building and
// slicing moves every piece after the cut. An offset that lands inside a
// multi-byte rune puts half a UTF-8 sequence on the wire, which a terminal
// draws as nothing or as a replacement glyph — a hole in the middle of a row —
// and which the width table then bills as one cell per stray byte, so the row
// also stops fitting the budget the layout reserved for it.
func RuneBoundary(s string, i int) int {
	i = min(max(i, 0), len(s))
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// Take returns the leading clusters of s whose total width is at most
// cells, dropping from the end rather than splitting a cluster or
// overrunning the budget. cells <= 0 yields "".
//
// The walk stops at the budget, so this costs the cut and not the string: a
// 30-cell head of a 128 KB message is 30 cells of work and one small
// allocation. The result is a copy of that prefix rather than s[:n] for the
// same reason — the folded summary that asks for it is cached on the window,
// and a 30-cell substring would keep the whole message alive behind it.
//
// s is expected to be plain text — the adapter's window and table content,
// which is styled later by the render layer. A styled string is still cut
// correctly (grapheme clustering cannot tell an escape from text, so such a
// string is handed to the escape-aware cutter instead), but the clustering
// guarantee does not cover it.
func Take(s string, cells int) string {
	// The guard stays here rather than only in head: a caller with no room
	// left must not pay for measuring the string it cannot use.
	if cells <= 0 || s == "" {
		return ""
	}
	return Measure(s).Head(cells)
}

// head is Take with the measurement already in hand — the same cut,
// without a second pass over the whole string to price it. A caller that takes
// a head and a tail of one string measures once and asks for both.
func (m Measured) Head(cells int) string {
	if cells <= 0 || m.s == "" {
		return ""
	}
	// Fast path: the whole string already fits. No walk.
	if m.cells <= cells {
		return m.s
	}
	if m.escape {
		return Keep(m.s, cells)
	}
	used, end := 0, 0
	m.Walk(func(text string, w int) bool {
		if used+w > cells {
			return false
		}
		used += w
		end += len(text)
		return true
	})
	return strings.Clone(m.s[:end])
}

// Tail returns the trailing clusters of s whose total width is at most
// cells, dropping whole clusters from the front so the result stays
// right-anchored. cells <= 0 yields "". See Take on plain text, and on
// why the answer is a copy.
//
// A suffix cannot be found from its own end — segmentation runs forward — so
// this is one pass over s that stops at the first cluster boundary whose
// remainder fits the budget. The pass allocates nothing; only the tail it
// returns is allocated.
//
// The budget is a ceiling on both routes, which is what makes the pair
// trustworthy: a cluster that straddles it is dropped, not kept, exactly as
// Take drops it. (Routing the styled case through Drop got this
// wrong, because Drop' own contract is the opposite — it and Keep
// partition a string, so it keeps the straddler. A styled row of 2-cell
// clusters asked for a 3-cell tail and got 4, which is the row-one-too-low
// class of bug this file exists to make unrepresentable.) Escapes still travel
// with the tail on both sides of the cut: dropping the SGR reset that preceded
// it would repaint everything after the row.
func Tail(s string, cells int) string {
	// The guard stays here rather than only in tail, for the reason Take
	// gives: no room means nothing to measure.
	if cells <= 0 || s == "" {
		return ""
	}
	return Measure(s).Tail(cells)
}

// tail is Tail with the measurement already in hand.
//
// Segmentation runs forward, so in general a suffix cannot be found from its
// own end: the walk drops clusters off the front until what remains fits the
// budget, and "what remains" is the total minus what was dropped. Plain ASCII
// is the exception — there one byte is one cluster, so the cut is found by
// counting back from the end, which costs the budget rather than the message.
// A folded summary is one row taken off the end of a whole transcript, and
// locating that row used to cost a walk of the transcript on every frame:
// measured on 128 KB, 185μs for the walk against 1μs to count back 41 cells.
// TestTailCutsAgreeAcrossRoutes holds the backward route to the forward one.
func (m Measured) Tail(cells int) string {
	if cells <= 0 || m.s == "" {
		return ""
	}
	if m.cells <= cells {
		return m.s
	}
	if m.ascii {
		used, start := 0, len(m.s)
		for start > 0 {
			w := ASCIICells(m.s[start-1])
			if used+w > cells {
				break // would overrun the budget: drop this cluster and all before it
			}
			used += w
			start--
		}
		return strings.Clone(m.s[start:])
	}
	if m.escape {
		remaining := m.cells
		var b strings.Builder
		b.Grow(len(m.s))
		m.Walk(func(text string, cw int) bool {
			switch {
			case cw == 0 && escapeCluster(text):
				b.WriteString(text) // pen state, kept on both sides of the cut
			case remaining > cells:
				remaining -= cw // still too much above the cut: drop this cluster
			default:
				b.WriteString(text)
			}
			return true
		})
		return b.String()
	}
	remaining, start := m.cells, 0
	m.Walk(func(text string, cw int) bool {
		if remaining <= cells {
			return false
		}
		remaining -= cw
		start += len(text)
		return true
	})
	return strings.Clone(m.s[start:])
}

// WidestCluster returns the width of the widest single grapheme cluster
// in plain s — the narrowest cell budget s can be broken into without
// dropping content. A cluster wider than the space available cannot be shown at all.
func WidestCluster(s string) int {
	best := 0
	Walk(s, func(_ string, cells int) bool {
		if cells > best {
			best = cells
		}
		return true
	})
	return best
}
