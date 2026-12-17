package terminal

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/wire"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
)

// mediaBadges builds one badge per kind with no detail: the form every media
// kind but a video takes, and the form a video takes when it carries no
// settings of its own.
func mediaBadges(kinds ...string) []mediaBadge {
	badges := make([]mediaBadge, len(kinds))
	for i, kind := range kinds {
		badges[i] = mediaBadge{Label: wire.MediaLabel(kind)}
	}
	return badges
}

// TestUserPromptMediaAndTextHaveNoDividerRow pins the media/text boundary:
// the badge block sits DIRECTLY above the user's text with no "───" row
// between them. The block is header material (default color, bold, a label per
// kind) and the text is plain body, so the boundary already reads without
// a rule; the divider stays reserved for joins that would otherwise read as
// one continuous run (two text parts, a tool window's arguments versus its
// result).
//
// The second case is the bug the divider used to carry: the rule was written
// BEFORE the first non-empty text part was found, so an all-blank text block
// under media rendered a rule with nothing under it.
func TestUserPromptMediaAndTextHaveNoDividerRow(t *testing.T) {
	media := mediaBadges(wire.KindImage, wire.KindAudio)

	ur := &userRenderer{textParts: []string{"what are these?"}, mediaParts: media}
	lines, count := ur.BuildInner(80, false, DefaultStyles())
	if len(lines) != 2 {
		t.Fatalf("media + text rows = %d, want 2 (badge row + text row): %q",
			len(lines), stripANSI(text.JoinVisualLines(lines)))
	}
	if count != len(lines)+1 {
		t.Errorf("lineCount = %d, want len(lines)+1 = %d", count, len(lines)+1)
	}
	if got, want := stripANSI(text.JoinVisualLines(lines)), "📷 Image  🎵 Audio\nwhat are these?"; got != want {
		t.Errorf("media + text:\n  got  %q\n  want %q", got, want)
	}

	// A part that arrived is drawn, blank or not: a message that reached the
	// transcript empty is something the reader can see and ask about. What the
	// boundary above is about still holds — the FIRST text part carries no rule
	// before it, so the badges are not separated from their own message.
	blank := &userRenderer{textParts: []string{"   "}, mediaParts: mediaBadges(wire.KindImage)}
	lines, _ = blank.BuildInner(80, false, DefaultStyles())
	if got, want := stripANSI(text.JoinVisualLines(lines)), wire.MediaLabel(wire.KindImage)+"\n   "; got != want {
		t.Errorf("media + blank text:\n  got  %q\n  want %q", got, want)
	}
	if got := stripANSI(text.JoinVisualLines(lines)); strings.Contains(got, Separator) {
		t.Errorf("a blank text block must not leave a dangling %q row, got %q", Separator, got)
	}
}

// TestUserPromptLongSingleLineSoftWraps is a regression test for the
// user echo window: a long SINGLE user line must use the same soft-wrap
// pipeline as the assistant text window — its continuation rows join
// without '\n' (the terminal soft-wraps them). Earlier, BuildInner
// pre-passed the text through text.WrapContent, which inserted hard '\n' at
// wrap points; text.WrapVisualLines then mistook those '\n' for original-line
// breaks and produced hard-wrapped output, so a terminal selection
// copied broken chunks instead of the original sentence.
// TestUserPromptKeepsItsFirstLineIndentation is the shape of a pasted prompt: the
// window echoes the part as it arrived — the same bytes the model was given, which
// is what `$EDITOR` showed — and a body that trims it is showing something else. The
// fixtures carry no trailing newline because a frame's text has none: the submit path
// drops the line endings a draft collects at its end (`parseSubmission`), so what
// arrives is the text with its indentation and nothing after it.
func TestUserPromptKeepsItsFirstLineIndentation(t *testing.T) {
	for _, tt := range []struct{ name, part, want string }{
		{"leading tab", "\tif x {\n\t\treturn\n\t}", strings.Repeat(" ", text.TabWidth) + "if x {\n" + strings.Repeat(" ", 2*text.TabWidth) + "return\n" + strings.Repeat(" ", text.TabWidth) + "}"},
		{"leading spaces", "    y := 1", "    y := 1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ur := &userRenderer{textParts: []string{tt.part}}
			lines, _ := ur.BuildInner(80, false, DefaultStyles())
			if got := stripANSI(text.JoinVisualLines(lines)); got != tt.want {
				t.Errorf("body = %q, want %q", got, tt.want)
			}
		})
	}

	// A part that holds nothing but whitespace is drawn as the blank it is, not
	// skipped: what arrived is what the reader sees, and an empty message nobody
	// can see is one nobody can report.
	ur := &userRenderer{textParts: []string{"   "}}
	if got, want := stripANSI(text.JoinVisualLines(func() []text.VisualLine { l, _ := ur.BuildInner(80, false, DefaultStyles()); return l }())), "   "; got != want {
		t.Errorf("a whitespace-only part drew %q, want %q", got, want)
	}
}

func TestUserPromptLongSingleLineSoftWraps(t *testing.T) {
	original := strings.Repeat("word ", 25)
	ur := &userRenderer{textParts: []string{original}}
	lines, _ := ur.BuildInner(40, false, DefaultStyles())
	if len(lines) == 0 {
		t.Fatal("BuildInner returned no visual lines")
	}

	// Joined projection: must NOT contain a hard newline — the single
	// line's soft-wrap continuations join without '\n', so a terminal
	// selection restores the original text verbatim. The wrapper keeps a
	// trailing space where the original had one, so both sides are trimmed
	// before the comparison (as the AT regression test does).
	joined := text.JoinVisualLines(lines)
	if strings.Contains(joined, "\n") {
		t.Fatalf("user prompt soft-wrap broken — hard newlines in joined content: %q", joined)
	}
	if got := strings.TrimRight(joined, " "); got != strings.TrimRight(original, " ") {
		t.Errorf("long line must copy back intact:\n  got:  %q\n  want: %q", got, original)
	}

	// Continuation rows must carry Cont=true so the viewport pads them
	// to the box width (the soft-wrap break must land at the visual
	// boundary, never mid-cell).
	if len(lines) < 2 {
		t.Fatalf("expected at least 2 visual rows for a 125-char line at width 40, got %d", len(lines))
	}
	if !lines[1].Cont {
		t.Errorf("row 1 should be a soft-wrap continuation (Cont=true), got Cont=%v: %q",
			lines[1].Cont, lines[1].Text)
	}
	if w := cellwidth.Width(strings.TrimRight(joined, " ")); w != 124 {
		t.Errorf("joined display width = %d, want 124 (25 words × 5 cells − trailing space)", w)
	}
}

// TestUserPromptMultiLineContentStaysMultiLine verifies the
// complementary guarantee: when the user text has REAL hard newlines
// (multiple text parts joined by "───", or a single part with '\n'
// inside), each original line stays a separate visual row with hard
// separators — terminal selection copies the original multi-line
// structure back.
func TestUserPromptMultiLineContentStaysMultiLine(t *testing.T) {
	ur := &userRenderer{
		textParts: []string{"line one", "line two", "line three"},
	}
	lines, _ := ur.BuildInner(80, false, DefaultStyles())

	// 3 text parts separated by "───" → 5 visual rows:
	//   line one / --- / line two / --- / line three
	if len(lines) != 5 {
		t.Fatalf("expected 5 visual rows (3 parts + 2 separators), got %d: %q",
			len(lines), text.JoinVisualLines(lines))
	}
	for i, l := range lines {
		if l.Cont {
			t.Errorf("row %d should be a fresh original line (Cont=false), got Cont=true: %q", i, l.Text)
		}
	}
	joined := stripANSI(text.JoinVisualLines(lines))
	want := "line one\n───\nline two\n───\nline three"
	if joined != want {
		t.Errorf("multi-part content:\n  got:  %q\n  want: %q", joined, want)
	}
}

// TestSoftWrappedWindowEndsOnAHardRowBoundary pins what happens at the row
// a soft-wrapping window ends on, now that no closing rule follows it. The
// window's last row is the tail of its last original line — usually a
// continuation row, and short (the fragment's last row is never padded to
// the width, so a selection carries no trailing spaces). The next window
// must therefore start on a NEW row: renderVirtual writes a hard '\n'
// between window fragments, and that newline is what keeps the next
// window's opening row out of the previous window's soft-wrap run.
//
// This is the invariant the user window's bottom rule used to provide by
// being a Cont=false row (see the box removal in Window.Render); the rule
// is gone, the boundary is not.
func TestSoftWrappedWindowEndsOnAHardRowBoundary(t *testing.T) {
	wb := NewWindowBuffer(40, DefaultStyles())
	wb.AppendOrUpdate(tagUserText, "u1", strings.Repeat("word ", 25))
	wb.AppendOrUpdate(tagAssistantReasoning, "ar-1", "short reasoning")
	wb.SetViewportPosition(0, 6)

	plain := stripANSI(wb.GetAll(-1, false))
	// The prompt ends in a space (it is "word " repeated) and the window echoes it as
	// it arrived: the last row is "word " and the break after it is the hard '\n'.
	boundary := "word \n" + foldArrow + " REASONING"
	if !strings.Contains(plain, boundary) {
		t.Errorf("a wrapping window must end on a hard row boundary:\n  want %q inside\n  got  %q", boundary, plain)
	}
	// The next window's row starts at column 0 of the new row — it is not
	// pulled into the previous window's soft-wrap run.
	for _, row := range strings.Split(plain, "\n") {
		if strings.HasPrefix(row, foldArrow) && strings.HasPrefix(row, " word") {
			t.Errorf("the next window must start a fresh row: %q", row)
		}
	}
}

func TestCompactMediaSummary(t *testing.T) {
	labels := mediaBadges(
		wire.KindImage,
		wire.KindAudio,
		wire.KindImage,
		wire.KindDocument,
		wire.KindAudio,
	)

	got := compactMediaSummary(labels)
	want := "📷2 🎵2 📄1"
	if got != want {
		t.Errorf("compactMediaSummary() = %q, want %q", got, want)
	}
}

func TestUserPromptFoldedMediaSummary(t *testing.T) {
	styles := DefaultStyles()
	ur := &userRenderer{
		textParts: []string{"analyze this"},
		mediaParts: mediaBadges(
			wire.KindImage,
			wire.KindAudio,
			wire.KindImage,
		),
	}

	line, cells := ur.BuildFolded(100, styles)
	want := "USER PROMPT   📷2 🎵1 analyze this"
	if got := stripANSI(line); got != want {
		t.Errorf("BuildFolded() = %q, want %q", got, want)
	}
	if wantCells := cellwidth.Width(want); cells != wantCells {
		t.Errorf("BuildFolded() cells = %d, want %d (the row's width)", cells, wantCells)
	}
}

// TestUserPromptFoldedKeepsItsIndentation is the folded half of
// TestUserPromptKeepsItsFirstLineIndentation: the body draws the part as it arrived,
// so the one-line summary of it must too. The trim that used to be here was the
// emptiness test's side effect — the same shape of bug as the body's — and it made
// the two rows of one window disagree about the same prompt.
func TestUserPromptFoldedKeepsItsIndentation(t *testing.T) {
	ur := &userRenderer{textParts: []string{strings.Repeat(" ", 3) + "if x {"}}
	line, _ := ur.BuildFolded(100, DefaultStyles())
	if got, want := stripANSI(line), "USER PROMPT      if x {"; got != want {
		t.Errorf("folded row = %q, want %q", got, want)
	}

	// The emptiness test is still a test: a part of spaces alone is no text (and no
	// media here either), so the window has no summary at all.
	blank := &userRenderer{textParts: []string{"   "}}
	if line, _ := blank.BuildFolded(100, DefaultStyles()); stripANSI(line) != "" {
		t.Errorf("a whitespace-only prompt produced a summary: %q", stripANSI(line))
	}
}

func TestUserPromptFoldedMediaOnlySummary(t *testing.T) {
	ur := &userRenderer{
		mediaParts: mediaBadges(
			wire.KindImage,
			wire.KindAudio,
			wire.KindImage,
			wire.KindVideo,
		),
	}

	line, _ := ur.BuildFolded(30, DefaultStyles())
	want := "USER PROMPT   📷2 🎵1 🎬1"
	if got := stripANSI(line); got != want {
		t.Errorf("BuildFolded() = %q, want %q", got, want)
	}
	if width := cellwidth.Width(stripANSI(line)); width > 28 {
		t.Errorf("folded media summary width = %d, want <= 28", width)
	}
}

func TestUserPromptFoldedMediaSummaryFitsAndPrioritizesMedia(t *testing.T) {
	ur := &userRenderer{
		textParts: []string{strings.Repeat("long text ", 10)},
		mediaParts: mediaBadges(
			wire.KindImage,
			wire.KindVideo,
			wire.KindAudio,
			wire.KindDocument,
		),
	}

	line, _ := ur.BuildFolded(34, DefaultStyles())
	plain := stripANSI(line)
	if !strings.Contains(plain, "📷1") {
		t.Errorf("folded media summary should retain the image badge, got %q", plain)
	}
	if width := cellwidth.Width(plain); width > 32 {
		t.Errorf("folded media summary width = %d, want <= 32", width)
	}
	if strings.Contains(plain, "\n") {
		t.Errorf("folded media summary must remain one line, got %q", plain)
	}
}
