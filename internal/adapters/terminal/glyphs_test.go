package terminal

// Glyph policy enforcement. docs/tui.md → "Glyphs and Terminal Width" states
// the rule; this file is what keeps it true.
//
// The scan is done with go/parser over this package's own non-test sources,
// so it cannot drift from what the adapter actually draws: a new symbol
// anywhere in the terminal adapter fails here until it is classified, and a
// symbol that stops being drawn fails until its entry goes with it.
//
// What "classified" buys us is the one thing runtime cannot detect. A
// terminal configured for double-width ambiguous characters draws an
// East-Asian-Ambiguous glyph two cells wide while every width library
// reports one. That configuration is deliberate and rare — a mainstream
// terminal draws these glyphs one cell — but no runtime query reveals which
// mode a host is in, so the guard is the choice of codepoint. The property
// is measured offline against the table this build cuts with: displaywidth
// charges an Ambiguous rune 1 or 2 cells depending on its EastAsianWidth
// option and every other rune the same in both settings, so a rune whose
// width moves is exactly the set of Ambiguous runes. (The terminal
// consequence follows from the property and has not been measured on a host
// here; see arrows_test.go for the same disclaimer.)
//
// The probe builds its own displaywidth.Options per call and mutates no
// global state, which is what makes it safe to run alongside every other
// test in this package.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/clipperhouse/displaywidth"
)

type glyphClass struct {
	// cells is what the layout reserves for the glyph, under the width
	// model the renderer measures with (cellwidth.go's table).
	cells int
	// ambiguous records "East_Asian_Width = A": a double-width-ambiguous
	// terminal draws it two cells, which is the box-drawing waiver
	// (docs/tui.md → "Glyphs and Terminal Width").
	// Every Ambiguous glyph drawn here must be listed with the reason it is
	// tolerated; anything not on the list may not be Ambiguous at all.
	ambiguous bool
	why       string
}

// drawnGlyphs is the complete set of non-ASCII characters the terminal
// adapter draws, and the verdict on each. Keep the reasons honest: an entry
// that is not Ambiguous must not claim the waiver, and vice versa — the
// test measures both.
var drawnGlyphs = map[rune]glyphClass{
	// --- Fixed-width and East-Asian Neutral. -----------------------------
	'✓':      {1, false, "tool success (tool_render.go)"},
	'✗':      {1, false, "tool failure (tool_render.go)"},
	'⠋':      {1, false, "tool spinner frame"},
	'⠙':      {1, false, "tool spinner frame"},
	'⠹':      {1, false, "tool spinner frame"},
	'⠸':      {1, false, "tool spinner frame"},
	'⠼':      {1, false, "tool spinner frame"},
	'⠴':      {1, false, "tool spinner frame"},
	'⠦':      {1, false, "tool spinner frame"},
	'⠧':      {1, false, "tool spinner frame"},
	'⠇':      {1, false, "tool spinner frame"},
	'⠏':      {1, false, "tool spinner frame"},
	'⠿':      {1, false, "status bar idle indicator — full six-dot braille cell, the union of the spinner frames"},
	'\uFFFD': {1, false, "replacement for an ill-formed run of bytes in window content (sanitize.go). It is the glyph a terminal draws for those same bytes, so repairing to it changes nothing on screen — and what it buys is that every byte the adapter emits is well-formed UTF-8, which is what makes one width table answer for every terminal"},

	// --- Box drawing: no Neutral alternative. ---------------------------
	// The whole range U+2500-U+257F is Ambiguous (measured — the frame and
	// the grid below are drawn from it), so a double-width-ambiguous
	// terminal breaks the frame regardless of which glyph is picked. The
	// alternative is an ASCII glyph set, which is a product decision
	// (docs/tui.md → "Glyphs and Terminal Width").
	'─': {1, true, "box rule: box drawing is Ambiguous through and through"},
	'│': {1, true, "markdown table vertical rule: same waiver; the help bars dropped this glyph for an ASCII pipe"},
	'┌': {1, true, "markdown table corner"},
	'┐': {1, true, "markdown table corner"},
	'└': {1, true, "markdown table corner"},
	'┘': {1, true, "markdown table corner"},
	'├': {1, true, "markdown table junction"},
	'┤': {1, true, "markdown table junction"},
	'┬': {1, true, "markdown table junction"},
	'┴': {1, true, "markdown table junction"},
	'┼': {1, true, "markdown table junction"},

	// --- Waiver 2b: typographic marks with no Neutral same-meaning pair. --
	'…': {1, true, "truncation marker; the Neutral option ⋯ (U+22EF) is mid-line, thin, and badly covered"},
	'—': {1, true, "prose dash inside a dialog message — not a column, and ASCII '-' reads as a hyphen here"},
	'∞': {1, true, "unlimited context in the model column. Candidate for the word 'none'"},

	// --- Wide by design: the media icons. --------------------------------
	// Two cells under the table this adapter measures and cuts with (they
	// are Extended_Pictographic with Emoji_Presentation=Yes), so the layout
	// reserves two. What is pinned here is that each stays a single codepoint —
	// no U+FE0F, no ZWJ, because a host may answer either with a different cell
	// count — and that nothing else in the adapter is wide.
	'📷': {2, false, "image attachment icon"},
	'🎬': {2, false, "video attachment icon"},
	'🎵': {2, false, "audio attachment icon"},
	'📄': {2, false, "document attachment icon"},
}

// TestDrawnGlyphsMatchPolicy scans this package's sources for the symbols it
// draws and holds each one to its entry in drawnGlyphs.
func TestDrawnGlyphsMatchPolicy(t *testing.T) {
	// The adapter's own files plus the packages below it: the glyphs a table
	// draws live in text/ now, and the policy covers what the UI draws wherever
	// the drawing code lives.
	drawn := map[rune][]string{}
	for _, dir := range []string{".", "text", "screen", "termio"} {
		got, err := drawnGlyphsInPackage(dir)
		if err != nil {
			t.Fatalf("scan %s: %v", dir, err)
		}
		for r, files := range got {
			for _, f := range files {
				if dir != "." {
					f = dir + "/" + f
				}
				drawn[r] = append(drawn[r], f)
			}
		}
	}

	var unclassified, stale []string
	for r, files := range drawn {
		if _, ok := drawnGlyphs[r]; !ok {
			unclassified = append(unclassified, fmt.Sprintf("%q U+%04X (EAW=%s, cells=%d) in %s",
				r, r, eastAsianClass(r), cellwidth.Width(string(r)), strings.Join(files, ", ")))
		}
	}
	for r := range drawnGlyphs {
		if _, ok := drawn[r]; !ok {
			stale = append(stale, fmt.Sprintf("%q U+%04X — classified but no longer drawn", r, r))
		}
	}
	if len(unclassified) > 0 {
		sort.Strings(unclassified)
		t.Errorf("glyphs drawn without a policy entry (classify them in glyphs_test.go, or drop them):\n  %s",
			strings.Join(unclassified, "\n  "))
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Errorf("stale glyph policy entries:\n  %s", strings.Join(stale, "\n  "))
	}

	for r, want := range drawnGlyphs {
		if _, ok := drawn[r]; !ok {
			continue // reported as stale above
		}
		g := string(r)

		// The two paths through the one table must agree: measuring the
		// glyph whole, and summing it cluster by cluster. This is the
		// invariant that replaced the cross-library check when the
		// measurement and the cut became the same table (cellwidth.go) — the
		// version of it that mattered is in cellwidth_test.go, over a corpus of
		// multi-codepoint clusters.
		cs := clusters(g)
		if len(cs) != 1 || cs[0].cells != cellwidth.Width(g) {
			t.Errorf("%q U+%04X: whole-string measure is %d cells, clustering gives %v — one table, two answers", g, r, cellwidth.Width(g), cs)
		}
		if got := cellwidth.Width(g); got != want.cells {
			t.Errorf("%q U+%04X: measures %d cells, policy reserves %d (%s)", g, r, got, want.cells, want.why)
		}
		if n := utf8.RuneCountInString(g); n != 1 {
			t.Errorf("%q U+%04X: %d codepoints, policy allows single-codepoint glyphs only", g, r, n)
		}

		// Ambiguity, measured rather than asserted from prose.
		if got := isEastAsianAmbiguous(r); got != want.ambiguous {
			if got {
				t.Errorf("%q U+%04X is East-Asian Ambiguous but is not declared as such (%s) — it needs a waiver reason in drawnGlyphs", g, r, want.why)
			} else {
				t.Errorf("%q U+%04X is claimed Ambiguous (%s) but measures one cell even in a double-width-ambiguous terminal — the waiver is stale", g, r, want.why)
			}
		}
	}
}

// TestStatusIdleGlyphIsStillCell pins the status indicator's idle state. The
// status bar draws its indicator into the FIRST cell of a row truncated to
// exactly the terminal width, so the glyph must be one cell in every terminal
// (an Ambiguous glyph there would shift the whole bar and wrap its last
// segment away) — and it is drawn from the same braille block as the spinner
// so idle and running cannot disagree about the column.
func TestStatusIdleGlyphIsStillCell(t *testing.T) {
	if statusIdleGlyph != "⠿" {
		t.Errorf("statusIdleGlyph = %q, want U+283F (braille pattern dots-123456)", statusIdleGlyph)
	}
	if isEastAsianAmbiguous([]rune(statusIdleGlyph)[0]) {
		t.Errorf("statusIdleGlyph %q is East-Asian Ambiguous — the status row is truncated to exactly the terminal width", statusIdleGlyph)
	}
	if w := cellwidth.Width(statusIdleGlyph); w != 1 {
		t.Errorf("statusIdleGlyph measures %d cells, the status row reserves 1", w)
	}
}

// isEastAsianAmbiguous moves the EastAsianWidth option and sees whether the
// rune's width moves with it. Only East_Asian_Width = A runes do; Neutral and
// Wide runes cost the same either way.
func isEastAsianAmbiguous(r rune) bool {
	narrow := (&displaywidth.Options{EastAsianWidth: false}).String(string(r))
	wide := (&displaywidth.Options{EastAsianWidth: true}).String(string(r))
	return narrow != wide
}

// drawnGlyphsInPackage returns the non-ASCII runes inside the string
// literals of dir's non-test Go files — the characters the adapter can put
// on screen. Comments and rune literals are out of scope by construction:
// go/parser hands us literal tokens, and the only non-ASCII rune literals
// in this package are in tests.
func drawnGlyphsInPackage(dir string) (map[rune][]string, error) {
	found := map[rune][]string{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fileSet := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(dir, name)
		f, err := parser.ParseFile(fileSet, path, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		runes := nonASCIIInStrings(f)
		sort.Slice(runes, func(i, j int) bool { return runes[i] < runes[j] })
		for i, r := range runes {
			if i > 0 && r == runes[i-1] {
				continue // already recorded for this file
			}
			found[r] = append(found[r], name)
		}
	}
	return found, nil
}

// nonASCIIInStrings collects the non-ASCII runes inside the string literals
// of a parsed file.
func nonASCIIInStrings(f *ast.File) []rune {
	var runes []rune
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			return true
		}
		for _, r := range s {
			if r > utf8.RuneSelf {
				runes = append(runes, r)
			}
		}
		return true
	})
	return runes
}

// eastAsianClass labels a rune's East_Asian_Width class for error messages.
func eastAsianClass(r rune) string {
	if isEastAsianAmbiguous(r) {
		return "A"
	}
	if cellwidth.Width(string(r)) == 2 {
		return "W"
	}
	return "N"
}
