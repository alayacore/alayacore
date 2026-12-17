package terminal

// The attachment picker edits a path, so where it thinks a segment starts and
// ends has to be the operating system's rule, not a hard-coded slash. These
// tests run on both the Unix and the Windows build: the cases below use '/' (a
// separator on both) and paths assembled with filepath, so what they pin holds
// wherever they run. What can only mean one thing on one platform — a drive
// letter, a backslash — lives in attachment_paths_windows_test.go, which the
// Windows CI job executes.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

// TestPickerSeparatorsAreTheOperatingSystems pins the contract the rest rests
// on: the picker splits segments exactly where the os package does, which is
// also where filepath.Split, Dir and Ext split them. The test states no
// character set of its own, so it says the same thing on every platform and
// would notice drift in either direction.
func TestPickerSeparatorsAreTheOperatingSystems(t *testing.T) {
	for c := range 0x80 {
		b := byte(c)
		if got, want := isPathSep(b), os.IsPathSeparator(b); got != want {
			t.Errorf("byte %#02x (%q): picker says %v, os says %v", c, b, got, want)
		}
	}

	// isPathSep widens a byte to a rune, which is safe; converting the other way
	// truncates, and runes whose low byte is a separator would then separate
	// sections of their own name.
	for _, r := range []rune{utf8.RuneSelf, 0x12F, 0x2F5C, '中'} {
		if isPathSep(r) {
			t.Errorf("rune %#x (%q) read as a path separator", r, r)
		}
	}
}

// TestRootedTextNamesADirectory covers the half of navigateByPath's decision
// that is the same question on every platform: text that begins with a
// separator is a place, and text that does not is a term. The volume cases are
// Windows-only and live in attachment_paths_windows_test.go.
func TestRootedTextNamesADirectory(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{"", false},
		{"docs", false},
		{"a/b", false},
		{"/", true},
		{"/usr", true},
		{"/usr/", true},
		{"//server", true},
	} {
		if got := isRooted(tc.path); got != tc.want {
			t.Errorf("isRooted(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestDeletePathSegment(t *testing.T) {
	// A '|' marks the cursor. In `in` it says where Backspace was pressed from
	// (absent: the end of the value); in `want` it says where the cursor must
	// land afterwards (absent: not asserted).
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{name: "root survives", in: "/", want: "/|"},
		{name: "one segment below the root", in: "/abc", want: "/|"},
		{name: "trailing separator goes with its segment", in: "/abc/", want: "/|"},
		{name: "deeper", in: "/abc/def/", want: "/abc/|"},
		{name: "deeper, no trailing separator", in: "/abc/def", want: "/abc/|"},
		{name: "relative has no root to protect", in: "abc/def", want: "abc/|"},
		{name: "relative, first segment", in: "abc/", want: "|"},
		{name: "multi-byte segments count in runes", in: "/文档/图片/", want: "/文档/|"},
		{name: "multi-byte, no trailing separator", in: "/文档/图片", want: "/文档/|"},
		{
			// After Home or left-arrow the cursor sits mid-value and only the
			// text before it is touched. The result is not a clean path, and it
			// does not have to be: navigateByPath runs the text through
			// filepath before anything reaches the filesystem.
			name: "cursor mid-value", in: "/abc/de|f/ghi", want: "/abc/|f/ghi",
		},
		{name: "cursor at the root deletes nothing", in: "/|abc", want: "/|abc"},
		{name: "cursor inside the first segment", in: "/a|bc/def", want: "/|bc/def"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, cursor := splitCursor(tc.in)
			want, wantCaret := splitCursor(tc.want)

			aw := NewAttachmentOverlay(DefaultStyles()).Open()
			aw.FilterInput = aw.FilterInput.WithValue(value)
			if cursor >= 0 {
				aw.FilterInput = aw.FilterInput.WithCaretPos(cursor)
			}

			aw = aw.deletePathSegment()

			if got := aw.FilterInput.Value(); got != want {
				t.Errorf("deletePathSegment(%q) = %q, want %q", tc.in, got, want)
			}
			if wantCaret >= 0 && aw.FilterInput.CaretPos() != wantCaret {
				t.Errorf("deletePathSegment(%q) left the cursor at %d, want %d",
					tc.in, aw.FilterInput.CaretPos(), wantCaret)
			}
		})
	}
}

// splitCursor takes text with an optional '|' marking the cursor and returns
// the text without it plus the cursor position in runes (-1 when no marker).
func splitCursor(s string) (string, int) {
	i := strings.Index(s, "|")
	if i < 0 {
		return s, -1
	}
	return strings.Replace(s, "|", "", 1), len([]rune(s[:i]))
}

func TestDirValueOpensExactlyOneSegment(t *testing.T) {
	sep := string(filepath.Separator)
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"/", "/"},
		{"/abc", "/abc" + sep},
		{"abc", "abc" + sep},
		{"a/b", "a/b" + sep},
		{"/abc" + sep, "/abc" + sep}, // already open: do not double it
	} {
		if got := dirValue(tc.in); got != tc.want {
			t.Errorf("dirValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Every directory the picker can arrive at yields a value that is still one
	// listing away from nothing: it ends in a separator, and never two.
	for _, in := range []string{t.TempDir(), filepath.Join(t.TempDir(), "x"), t.TempDir() + sep} {
		got := dirValue(in)
		if !strings.HasSuffix(got, sep) {
			t.Errorf("dirValue(%q) = %q, want a trailing separator", in, got)
		}
		if strings.HasSuffix(got, sep+sep) {
			t.Errorf("dirValue(%q) = %q, doubled the separator", in, got)
		}
	}
}

// TestPickerListsTheDirectoryTheInputNames covers the round trip the picker
// exists for: the text in the box decides the listing, and Backspace takes the
// listing back a segment. It goes through Update, so the key wiring is covered
// too, and it uses t.TempDir, so it exercises the running platform's separator
// rule against a real directory.
func TestPickerListsTheDirectoryTheInputNames(t *testing.T) {
	root := t.TempDir()
	docs := filepath.Join(root, "docs")
	if err := os.Mkdir(docs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	wantRoot := filepath.Clean(root)

	aw := NewAttachmentOverlay(DefaultStyles()).Open()
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(root))
	aw = aw.updateFiltered()

	if got := filepath.Clean(aw.currentDir); got != wantRoot {
		t.Fatalf("input %q lists %q, want %q", dirValue(root), got, wantRoot)
	}

	// Two characters: the last component becomes a filter over the listing.
	aw, _ = aw.Update(elm.KeyPressMsg{Text: "d", Code: 'd'})
	aw, _ = aw.Update(elm.KeyPressMsg{Text: "o", Code: 'o'})
	if names := entryNames(aw.filtered); len(names) != 1 || names[0] != "docs" {
		t.Fatalf("filtered by the typed segment = %v, want [docs]", names)
	}
	if got := filepath.Clean(aw.currentDir); got != wantRoot {
		t.Fatalf("filtering moved the listing to %q, want %q", got, wantRoot)
	}

	// Plain Backspace deletes one character, as the field beneath always has:
	// "do" loses the "o", and the listing stays where it was.
	aw, _ = aw.Update(elm.KeyPressMsg{Text: "backspace", Code: keys.KeyBackspace})
	if want := dirValue(root) + "d"; aw.FilterInput.Value() != want {
		t.Errorf("after Backspace the input holds %q, want %q", aw.FilterInput.Value(), want)
	}

	// Ctrl+W deletes the whole segment. It is fed from the bytes a terminal
	// actually sends, so wire form, parser and binding are covered together.
	killSegment := parseKeyBytes(t, []byte{0x17}, keyCtrlW)
	aw, _ = aw.Update(killSegment)
	if got := aw.FilterInput.Value(); got != dirValue(root) {
		t.Errorf("after Ctrl+W the input holds %q, want %q", got, dirValue(root))
	}
	if names := entryNames(aw.filtered); len(names) != 2 {
		t.Errorf("after Ctrl+W the listing is %v, want both entries of %q", names, wantRoot)
	}

	// Another one removes the temp directory's own segment. What is left must
	// still be a directory the picker can list — never an empty box.
	aw, _ = aw.Update(killSegment)
	if aw.FilterInput.Value() == "" {
		t.Fatal("Ctrl+W emptied a rooted path; the picker has nothing to list")
	}
	if info, err := os.Stat(aw.currentDir); err != nil || !info.IsDir() {
		t.Errorf("after two Ctrl+Ws the picker lists %q, which is not a directory", aw.currentDir)
	}
}

// TestNavigatingSelectsTheNewListingsFirstRow pins the landing after a directory
// changes hands. A row number is an index into the listing on screen, so carrying
// it across a navigation selects an arbitrary row of a list the reader has not
// seen yet — on Windows, at a volume root, that row can be another drive. Within
// one directory the same number does mean something, which the second half checks.
func TestNavigatingSelectsTheNewListingsFirstRow(t *testing.T) {
	// Both directories hold more rows than the index below, so a selection that
	// fails to reset is reported at the value rather than hidden by a clamp.
	from, to := t.TempDir(), t.TempDir()
	for _, dir := range []string{from, to} {
		for _, name := range []string{"alpha", "beta", "gamma"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	aw := NewAttachmentOverlay(DefaultStyles()).Open()
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(from))
	aw = aw.updateFiltered()
	aw.SelectedIdx = 2

	aw.FilterInput = aw.FilterInput.WithValue(dirValue(to))
	aw = aw.updateFiltered()

	if got, want := aw.SelectedIdx, firstContentRow(aw.entries); got != want {
		t.Errorf("navigating left the selection on row %d, want the new listing's first content row %d", got, want)
	}

	// Typing is not navigating: the row the reader is on is kept while the list
	// narrows around it.
	aw.SelectedIdx = 1
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(to) + "a")
	aw = aw.updateFiltered()
	if got := aw.SelectedIdx; got != 1 {
		t.Errorf("typing moved the selection from row 1 to row %d, want it kept", got)
	}
}

// TestPickerReopensWhereItWas pins the picker's memory of the last directory, so a
// second attachment from the same place is not a walk back down to it. The memory
// is the process's and dies with it; a directory that no longer exists falls back to
// the working directory rather than leaving the picker listing nothing.
func TestPickerReopensWhereItWas(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "photo.png"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	aw := NewAttachmentOverlay(DefaultStyles()).Open()
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(dir))
	aw = aw.updateFiltered()
	// A fragment typed after the directory belongs to that visit, not the next one.
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(dir) + "pho")
	aw.State = FilteredListClosed // what picking a file does before the close

	aw = aw.Open()

	if got, want := filepath.Clean(aw.currentDir), filepath.Clean(dir); got != want {
		t.Errorf("reopened listing %q, want %q", got, want)
	}
	if got, want := aw.FilterInput.Value(), dirValue(dir); got != want {
		t.Errorf("reopened with %q in the box, want %q", got, want)
	}

	// The remembered directory is gone by the next open: fall back to where the
	// program started rather than open on a listing that is not there.
	wantCwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	aw = aw.Open()
	if got, want := filepath.Clean(aw.currentDir), filepath.Clean(wantCwd); got != want {
		t.Errorf("after the directory was removed the picker lists %q, want %q", got, want)
	}
}

// TestCtrlUKillsToTheRootAndKeepsIt pins the floors of the two backward kills
// against each other: ^U deletes more than ^W, so it cannot leave the box less
// anchored than ^W would — the character ^W refuses to delete is not the one ^U
// gets to delete.
func TestCtrlUKillsToTheRootAndKeepsIt(t *testing.T) {
	// t.TempDir is rooted on every platform, so the value below has a root to
	// keep: "/" on Unix, `C:\` on Windows.
	root := t.TempDir()
	wantRoot := filepath.VolumeName(root) + string(filepath.Separator)

	aw := NewAttachmentOverlay(DefaultStyles()).Open()
	aw.FilterInput = aw.FilterInput.WithValue(dirValue(root) + "docs")
	aw = aw.updateFiltered()

	// Ctrl+U is a control byte, not a chord a test may spell: parsing it covers
	// the wire form with the binding, as the ^W cases above do.
	killToRoot := parseKeyBytes(t, []byte{0x15}, keyCtrlU)
	aw, _ = aw.Update(killToRoot)

	if got := aw.FilterInput.Value(); got != wantRoot {
		t.Errorf("Ctrl+U left %q in the box, want %q", got, wantRoot)
	}
	if got, want := filepath.Clean(aw.currentDir), filepath.Clean(wantRoot); got != want {
		t.Errorf("after Ctrl+U the picker lists %q, want %q", got, want)
	}

	// At the root there is nothing left to delete, so a second one is inert:
	// what the segment delete refuses to remove, this does not remove either.
	aw, _ = aw.Update(killToRoot)
	if got := aw.FilterInput.Value(); got != wantRoot {
		t.Errorf("a second Ctrl+U left %q, want %q still", got, wantRoot)
	}
}

// TestNoDeleteRemovesThePathRoot pins the rule the whole edit set keeps, from the
// direction a new binding would break it: nothing deletes the root. Backspace and
// ^H are one action in two bytes, Delete is the same character from the other side
// of the caret, and the two kills stop where they stop.
func TestNoDeleteRemovesThePathRoot(t *testing.T) {
	root := t.TempDir()
	wantRoot := filepath.VolumeName(root) + string(filepath.Separator)
	rootRunes := len([]rune(wantRoot))

	for _, tc := range []struct {
		name  string
		value string
		caret int // -1: at the end of the value
		key   elm.KeyMsg
		want  string
	}{
		// At the root there is nothing left to take: the root is what the box
		// keeps so that it still names a directory.
		{"backspace at the root", wantRoot, -1, parseKeyBytes(t, []byte{0x7f}, keyBackspace), wantRoot},
		{"ctrl+h at the root", wantRoot, -1, parseKeyBytes(t, []byte{0x08}, keyCtrlH), wantRoot},
		{"delete at the root", wantRoot, 0, elm.KeyPressMsg{Code: keys.KeyDelete}, wantRoot},
		{"ctrl+w at the root", wantRoot, -1, parseKeyBytes(t, []byte{0x17}, keyCtrlW), wantRoot},
		{"ctrl+u at the root", wantRoot, -1, parseKeyBytes(t, []byte{0x15}, keyCtrlU), wantRoot},

		// Above it the same keys are the field's again: one character, whichever
		// side of the caret it is on.
		{"backspace inside the path", wantRoot + "docs", -1, parseKeyBytes(t, []byte{0x7f}, keyBackspace), wantRoot + "doc"},
		{"delete inside the path", wantRoot + "docs", rootRunes, elm.KeyPressMsg{Code: keys.KeyDelete}, wantRoot + "ocs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			aw := NewAttachmentOverlay(DefaultStyles()).Open()
			aw.FilterInput = aw.FilterInput.WithValue(tc.value)
			if tc.caret >= 0 {
				aw.FilterInput = aw.FilterInput.WithCaretPos(tc.caret)
			}
			aw = aw.updateFiltered()

			aw, _ = aw.Update(tc.key)

			if got := aw.FilterInput.Value(); got != tc.want {
				t.Errorf("left %q in the box, want %q", got, tc.want)
			}
		})
	}
}

// parseKeyBytes turns the bytes a terminal sends into the single key press they
// decode to, so the picker tests ride the same path the keyboard does. It fails
// if the bytes decode to anything other than `want`, which is what keeps the
// binding honest about the wire form rather than about a hand-built Key.
func parseKeyBytes(t *testing.T, seq []byte, want keys.Chord) elm.KeyMsg {
	t.Helper()
	var p elm.KeyParser
	msgs := p.Parse(seq)
	if len(msgs) != 1 {
		t.Fatalf("%q parsed to %d messages, want one key press", seq, len(msgs))
	}
	kp, ok := msgs[0].(elm.KeyPressMsg)
	if !ok {
		t.Fatalf("%q parsed to %T, want KeyPressMsg", seq, msgs[0])
	}
	if got := kp.Chord(); got != want {
		t.Fatalf("%q reads as %q, want %q", seq, got, want)
	}
	return kp
}

// TestAutocompleteDirFollowsTheListing checks that accepting a directory from
// the list is relative to the directory on screen, not to whatever text the box
// happens to hold.
func TestAutocompleteDirFollowsTheListing(t *testing.T) {
	root := t.TempDir()
	docs := filepath.Join(root, "docs")
	if err := os.Mkdir(docs, 0o755); err != nil {
		t.Fatal(err)
	}

	aw := NewAttachmentOverlay(DefaultStyles()).Open()
	aw.currentDir = filepath.Clean(root)
	aw.FilterInput = aw.FilterInput.WithValue("stale text")
	aw = aw.autocompleteDir("docs")

	if want := dirValue(docs); aw.FilterInput.Value() != want {
		t.Errorf("input after accepting docs/ = %q, want %q", aw.FilterInput.Value(), want)
	}
	if got, want := filepath.Clean(aw.currentDir), filepath.Clean(docs); got != want {
		t.Errorf("listing moved to %q, want %q", got, want)
	}
}

func entryNames(entries []fileEntry) []string {
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.name
	}
	return names
}
