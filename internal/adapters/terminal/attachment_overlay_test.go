package terminal

// Regression tests for the attachment window's "bare input + flush rows"
// convention: the filter input carries no "F "/"U " prompt (it is a bare
// input like the model/theme selectors), and list rows render flush left
// with no "> " marker and no indent.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

func TestAttachmentOverlayBareInputPrompt(t *testing.T) {
	styles := DefaultStyles()
	aw := NewAttachmentOverlay(styles)

	aw = aw.Open()
	if aw.FilterInput.Prompt != "" {
		t.Errorf("local mode prompt = %q, want bare input (no \"F \")", aw.FilterInput.Prompt)
	}

	aw = aw.switchToURL()
	if aw.FilterInput.Prompt != "" {
		t.Errorf("URL mode prompt = %q, want bare input (no \"U \")", aw.FilterInput.Prompt)
	}

	aw = aw.switchToLocal()
	if aw.FilterInput.Prompt != "" {
		t.Errorf("local mode prompt after switch = %q, want bare input (no \"F \")", aw.FilterInput.Prompt)
	}
}

func TestAttachmentOverlayListRowsFlushLeft(t *testing.T) {
	// The picker lists the working directory, so give it one. The package
	// directory used to be the fixture: its contents are not ours to assert
	// on, and the skip below it meant the test ran nowhere once the directory
	// was empty.
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)

	styles := DefaultStyles()
	aw := NewAttachmentOverlay(styles).Open()
	if len(aw.filtered) == 0 {
		t.Fatal("the fixture's two files should be listed")
	}

	plain := stripANSI(aw.View().Content)
	lines := strings.Split(plain, "\n")

	// Rows hang below the filter box's closing rule — the second rule in the
	// overlay — and the help bar is the last line: the list has no rules of
	// its own any more.
	rules := 0
	start := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "──") {
			rules++
			if rules == 2 {
				start = i + 1
				break
			}
		}
	}
	if start < 0 {
		t.Fatalf("could not locate the filter box's closing rule in: %q", plain)
	}
	for _, l := range lines[start : len(lines)-1] { // exclude the help bar
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, "> ") {
			t.Errorf("list row must not carry the \"> \" marker, got %q", l)
		}
		if strings.HasPrefix(l, "  ") {
			t.Errorf("list row must be flush left (no indent), got %q", l)
		}
	}
}

// TestSegmentDeleteKeyIsCtrlW pins which key deletes a path segment, and which
// does not. Plain Backspace had that job until it was moved: a box that edits a
// path is still a box, and a user correcting one mistyped letter should not lose
// the whole directory. Ctrl+W is the chord because it is a control byte — see
// the note in docs/tui.md, and the comment on the binding itself for why neither
// shift+backspace nor ctrl+backspace can be made to work here.
// Entering a directory replaces the listing under the selection. The Enter that
// navigated cannot double as the Enter that picks from the new listing; the
// user has to act again.
func TestAttachmentDirectoryNavigationDisarmsSelection(t *testing.T) {
	styles := DefaultStyles()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	aw := NewAttachmentOverlay(styles)
	aw.lastDir = dir
	aw = aw.Open()
	aw = typeInto(aw, AttachmentOverlay.Update, "sub", noKey)
	if !aw.SelectionArmed {
		t.Fatal("typing into the path box did not arm the selection")
	}

	aw, results := aw.Update(keyMsg(keyEnter))
	if len(results) != 0 || !aw.IsOpen() {
		t.Fatalf("Enter on a directory = %#v, open %v; want navigation only", results, aw.IsOpen())
	}
	if aw.SelectionArmed {
		t.Error("entering a directory left the next Enter armed")
	}

	aw, results = aw.Update(keyMsg(keyEnter))
	if len(results) != 0 || !aw.IsOpen() {
		t.Errorf("a second Enter acted on the new listing: %#v, open %v", results, aw.IsOpen())
	}
}

// Only an insertion arms the attachment picker. Backspace/Ctrl+W/Ctrl+U walk
// the path; they are navigation, not a search, and must not leave Enter armed
// for whatever the new listing happens to put first.
func TestAttachmentPathDeletionDoesNotArmSelection(t *testing.T) {
	styles := DefaultStyles()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		key  keys.Chord
	}{
		{name: "backspace", key: keyBackspace},
		{name: "ctrl+w", key: keyCtrlW},
		{name: "ctrl+u", key: keyCtrlU},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aw := NewAttachmentOverlay(styles)
			aw.lastDir = dir
			aw = aw.Open()
			before := aw.FilterInput.Value()

			aw, _ = aw.Update(keyMsg(tc.key))
			if got := aw.FilterInput.Value(); got == before {
				t.Fatalf("the path did not change: %q", got)
			}
			if aw.SelectionArmed {
				t.Error("a path deletion armed the selection")
			}

			aw, results := aw.Update(keyMsg(keyEnter))
			if len(results) != 0 || !aw.IsOpen() {
				t.Errorf("Enter after only a path deletion acted: %#v, open %v", results, aw.IsOpen())
			}
		})
	}
}

// URL mode has no list to select from: its box is the thing Enter commits, so
// a non-empty URL still submits immediately.
func TestAttachmentURLModeEnterStillSubmitsNonEmptyURL(t *testing.T) {
	styles := DefaultStyles()
	aw := NewAttachmentOverlay(styles).Open().switchToURL()

	aw, results := aw.Update(keyMsg(keyEnter))
	if len(results) != 0 || !aw.IsOpen() {
		t.Fatalf("Enter on an empty URL = %#v, open %v; want a no-op", results, aw.IsOpen())
	}

	aw = typeInto(aw, AttachmentOverlay.Update, "https://example.com/a.png", noKey)
	aw, results = aw.Update(keyMsg(keyEnter))
	if len(results) == 0 {
		t.Fatal("Enter on a non-empty URL did not attach it")
	}
	if aw.IsOpen() {
		t.Error("attaching a URL left the overlay open")
	}
}

func TestSegmentDeleteKeyIsCtrlW(t *testing.T) {
	styles := DefaultStyles()

	// Ctrl+W as the keyboard delivers it, so the binding is checked against the
	// wire form rather than a hand-built Key.
	var p elm.KeyParser
	msgs := p.Parse([]byte{0x17})
	if len(msgs) != 1 {
		t.Fatalf("0x17 parsed to %d messages, want one key press", len(msgs))
	}
	killSegment, ok := msgs[0].(elm.KeyPressMsg)
	if !ok {
		t.Fatalf("0x17 parsed to %T, want KeyPressMsg", msgs[0])
	}
	if got := killSegment.Chord(); got != keyCtrlW {
		t.Fatalf("0x17 reads as %q, want %q", got, keyCtrlW)
	}

	openWith := func(value string) AttachmentOverlay {
		aw := NewAttachmentOverlay(styles).Open()
		aw.FilterInput = aw.FilterInput.WithValue(value)
		return aw
	}

	aw := openWith("/home/wallace/projects/")
	aw, _ = aw.Update(elm.KeyPressMsg{Text: "backspace", Code: keys.KeyBackspace})
	if got := aw.FilterInput.Value(); got != "/home/wallace/projects" {
		t.Errorf("Backspace gave %q, want one character removed", got)
	}

	aw = openWith("/home/wallace/projects/")
	aw, _ = aw.Update(killSegment)
	if got := aw.FilterInput.Value(); got != "/home/wallace/" {
		t.Errorf("Ctrl+W gave %q, want the segment gone back to the separator", got)
	}

	// The *segment* delete belongs to the path box. URL text falls through to the
	// field's own Ctrl+W — readline's word kill — and a URL has no blanks, so the
	// word is the whole URL: the unit is a word, and only the path box measures it
	// in segments.
	url := openWith("").switchToURL()
	url.FilterInput = url.FilterInput.WithValue("https://example.com/a.png")
	url, _ = url.Update(killSegment)
	if got := url.FilterInput.Value(); got != "" {
		t.Errorf("Ctrl+W in URL mode gave %q, want the whole word (a URL has no blanks)", got)
	}

	list := openWith("/home/wallace/projects/")
	list.FilterInputFocused = false
	list, _ = list.Update(killSegment)
	if got := list.FilterInput.Value(); got != "/home/wallace/projects/" {
		t.Errorf("Ctrl+W with the list focused changed the text to %q, want it untouched", got)
	}
}

// TestPathDeletesAreThePathInputsAlone pins the gate both halves of the delete set
// share: away from the path input — a URL box, or the list with focus — these keys
// are the field's or nobody's, and no root floor applies.
func TestPathDeletesAreThePathInputsAlone(t *testing.T) {
	killLine := parseKeyBytes(t, []byte{0x15}, keyCtrlU)
	backspace := parseKeyBytes(t, []byte{0x7f}, keyBackspace)

	// A rooted value is the only one that tells the two rules apart: on an http
	// URL rootEnd is 0, so the path floor would delete exactly what the field's
	// kill deletes, and the test would pass without the mode gate it is here for.
	url := NewAttachmentOverlay(DefaultStyles()).Open().switchToURL()
	url.FilterInput = url.FilterInput.WithValue("/files/a.png")
	url, _ = url.Update(killLine)
	if got := url.FilterInput.Value(); got != "" {
		t.Errorf("Ctrl+U in URL mode gave %q, want the box emptied: a URL has no root to keep", got)
	}

	// The same is true of the character delete, and again only a rooted value can
	// say so: with the caret on the root, what decides is the mode gate and not
	// the floor.
	url.FilterInput = url.FilterInput.WithValue("/f").WithCaretPos(1)
	url, _ = url.Update(backspace)
	if got, want := url.FilterInput.Value(), "f"; got != want {
		t.Errorf("Backspace in URL mode left %q, want %q: a URL has no root to keep", got, want)
	}

	// With the list focused the box is not being edited, so neither half touches it.
	for _, key := range []elm.KeyMsg{killLine, backspace} {
		list := NewAttachmentOverlay(DefaultStyles()).Open()
		list.FilterInput = list.FilterInput.WithValue("/home/wallace/projects/")
		list.FilterInputFocused = false
		list, _ = list.Update(key)
		if got := list.FilterInput.Value(); got != "/home/wallace/projects/" {
			t.Errorf("%s with the list focused changed the text to %q, want it untouched", key.Chord(), got)
		}
	}
}
