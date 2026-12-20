package terminal

// ShellHandler shows a call's workdir as a "workdir = …" line of its own,
// under the command, drawn in the muted color and not bold — the layout
// docs/tui.md → "Tool Result Separator" describes. These tests pin that
// layout and its style, and the lines a rule that matched "workdir = …" in the
// text would get wrong.

import (
	"strings"
	"testing"
)

const (
	testWorkDir = "/home/me/skills/weather"
	testCommand = "./scripts/fetch.sh"
)

// testCallDisplay is what ShellHandler formats for a call naming
// testWorkDir: the command block and the annotation as its own field.
func testCallDisplay() ToolCallDisplay {
	return ToolCallDisplay{Block: "shell: " + testCommand + "\n", Annotation: dirMarker(testWorkDir)}
}

// newDirWindow builds a shell window from a formatted call, through the same
// entry point output.go uses.
func newDirWindow(t *testing.T, styles *Styles, display ToolCallDisplay) (*WindowBuffer, int) {
	t.Helper()
	wb := NewWindowBuffer(120, styles)
	wb.handleToolCall("t1", "shell", display, 0)
	wb.HandleToolOutput("t1", "ok", false, 0)
	idx, ok := wb.LookupID("t1")
	if !ok {
		t.Fatal("tool window not found")
	}
	return wb, idx
}

// rowFor returns the rendered row whose visible text is exactly want.
func rowFor(rendered, want string) (string, bool) {
	for _, line := range strings.Split(rendered, "\n") {
		if stripANSI(line) == want {
			return line, true
		}
	}
	return "", false
}

// TestShellDirMarkerOnItsOwnLine: the annotation is a row of its own, muted
// (System, not bold), and the command's row is plain and does not carry it.
func TestShellDirMarkerOnItsOwnLine(t *testing.T) {
	styles := DefaultStyles()
	wb, idx := newDirWindow(t, styles, testCallDisplay())
	wb.ToggleFold(idx)
	rendered := wb.GetAll(-1, false)

	commandRow, ok := rowFor(rendered, testCommand)
	if !ok {
		t.Fatalf("no row holding the command alone; the annotation must not trail it:\n%q", stripANSI(rendered))
	}
	if strings.Contains(commandRow, "\x1b[") {
		t.Errorf("the command's row must be plain body text, got %q", commandRow)
	}

	annotationRow, ok := rowFor(rendered, dirMarker(testWorkDir))
	if !ok {
		t.Fatalf("no row holding the annotation alone:\n%q", stripANSI(rendered))
	}
	if want := styles.System.Render(dirMarker(testWorkDir)); annotationRow != want {
		t.Errorf("the annotation's row should take the muted color (no bold):\n  got:  %q\n  want: %q", annotationRow, want)
	}
}

// TestShellDirMarkerDimsUnderOverlay: with Dimmed styles both rows
// carry the dim color (the annotation's row dims with the muted System it
// takes) rather than the annotation's escapes leaving its row bright.
func TestShellDirMarkerDimsUnderOverlay(t *testing.T) {
	styles := DefaultStyles().Dimmed()
	wb, idx := newDirWindow(t, styles, testCallDisplay())
	wb.ToggleFold(idx)
	rendered := wb.GetAll(-1, false)

	commandRow, _ := rowFor(rendered, testCommand)
	if want := styles.Body.Render(testCommand); commandRow != want {
		t.Errorf("the command's row should carry the dim body color:\n  got:  %q\n  want: %q", commandRow, want)
	}
	annotationRow, _ := rowFor(rendered, dirMarker(testWorkDir))
	if want := styles.System.Render(dirMarker(testWorkDir)); annotationRow != want {
		t.Errorf("the annotation's row should carry the dim color:\n  got:  %q\n  want: %q", annotationRow, want)
	}
}

// TestShellNoWorkdirStaysPlain: the common case is untouched — a call
// with no workdir has one argument line and it carries no SGR at all.
func TestShellNoWorkdirStaysPlain(t *testing.T) {
	wb, idx := newDirWindow(t, DefaultStyles(), ToolCallDisplay{Block: "shell: ls -la\n"})
	wb.ToggleFold(idx)

	for _, line := range strings.Split(wb.GetAll(-1, false), "\n") {
		if strings.Contains(stripANSI(line), "ls -la") && strings.Contains(line, "\x1b[") {
			t.Fatalf("a command with no workdir must render plain, got %q", line)
		}
	}
}

// TestShellDirMarkerNotInFoldedRow: the folded row summarizes the command
// without the call's annotation, so the annotation appears when the window is
// unfolded — the placement docs/tui.md → "Tool Result Separator" records,
// pinned so it is not taken for a bug and "fixed".
func TestShellDirMarkerNotInFoldedRow(t *testing.T) {
	wb, _ := newDirWindow(t, DefaultStyles(), testCallDisplay())

	folded := wb.GetAll(-1, false)
	if !strings.Contains(stripANSI(folded), testCommand) {
		t.Fatalf("the folded row should summarize the command, got %q", stripANSI(folded))
	}
	if strings.Contains(stripANSI(folded), "workdir") {
		t.Errorf("the folded row summarizes the command only, got %q", stripANSI(folded))
	}
}

// TestDirMarkerOnlyStyledForShell: another tool's content that contains a
// "workdir = …" line of its own (write writing a document, say) is not shell,
// so the renderer does not color it. This is the same guard that keeps
// write's "- "/"+ " lines from being colored as a diff
// (TestWindow_WriteContentStaysPlain).
func TestDirMarkerOnlyStyledForShell(t *testing.T) {
	styles := DefaultStyles()
	tr := &toolRenderer{name: "write", display: ToolCallDisplay{Block: "write: /tmp/x.md\nsee the note\n" + dirMarker("/tmp")}}
	for _, l := range mustLines(t, tr, styles) {
		if strings.Contains(l.Text, "\x1b[") {
			t.Fatalf("write content must stay plain, got %q", l.Text)
		}
	}
}

// TestDirMarkerLayoutIsExact pins the cases a rule that matched "workdir = …"
// in the text would get wrong: a command whose own text contains "workdir ="
// is never the annotation, and with no workdir there is no annotation at all.
func TestDirMarkerLayoutIsExact(t *testing.T) {
	styles := DefaultStyles()
	handler := &ShellHandler{}

	// A command that echoes "workdir = /x" itself: a text-matching rule cannot
	// tell it from the annotation. Here there is no annotation field, so nothing
	// on the command's row carries SGR.
	display := handler.FormatCall([]byte(`{"command":"echo workdir = /x"}`))
	wb, idx := newDirWindow(t, styles, display)
	wb.ToggleFold(idx)
	rendered := wb.GetAll(-1, false)
	commandRow, ok := rowFor(rendered, "echo workdir = /x")
	if !ok {
		t.Fatalf("no row holding the command alone:\n%q", stripANSI(rendered))
	}
	if strings.Contains(commandRow, "\x1b[") {
		t.Errorf("a command that merely looks like the annotation must stay plain, got %q", commandRow)
	}

	// The same command WITH a workdir: the command's own text stays plain, and
	// only the annotation's line takes the muted color.
	display = handler.FormatCall([]byte(`{"command":"echo workdir = /x","workdir":"/tmp"}`))
	wb, idx = newDirWindow(t, styles, display)
	wb.ToggleFold(idx)
	rendered = wb.GetAll(-1, false)
	commandRow, ok = rowFor(rendered, "echo workdir = /x")
	if !ok {
		t.Fatalf("no row holding the command alone:\n%q", stripANSI(rendered))
	}
	if strings.Contains(commandRow, "\x1b[") {
		t.Errorf("the command's own workdir = text must stay plain, got %q", commandRow)
	}
	annotationRow, _ := rowFor(rendered, dirMarker("/tmp"))
	if want := styles.System.Render(dirMarker("/tmp")); annotationRow != want {
		t.Errorf("the annotation's row should take the muted color:\n  got:  %q\n  want: %q", annotationRow, want)
	}
}

// TestDirMarkerStyledWhenCommandIsEmpty: a degenerate call with no command
// still draws the annotation on its own muted line — the layout does not
// depend on the command being there.
func TestDirMarkerStyledWhenCommandIsEmpty(t *testing.T) {
	styles := DefaultStyles()
	for _, command := range []string{"", "   "} {
		display := (&ShellHandler{}).FormatCall([]byte(`{"command":"` + command + `","workdir":"` + testWorkDir + `"}`))
		wb, idx := newDirWindow(t, styles, display)
		wb.ToggleFold(idx)
		if rendered := wb.GetAll(-1, false); !strings.Contains(rendered, styles.System.Render(dirMarker(testWorkDir))) {
			t.Errorf("command %q: the annotation should still be muted on its own line:\n  got: %q", command, rendered)
		}
	}
}

// TestShellCommandUnfoldsItsOwnLines: a multi-line command is drawn line for
// line when the window is unfolded, and the annotation keeps its own muted
// row under all of them. The folded row keeps the one-line summary a shell row
// has always shown — the whole command, breaks spelled \n — and no annotation.
func TestShellCommandUnfoldsItsOwnLines(t *testing.T) {
	styles := DefaultStyles()
	display := (&ShellHandler{}).FormatCall([]byte(
		`{"command":"for i in 1 2; do\necho $i\ndone","workdir":"/tmp"}`,
	))
	wb, idx := newDirWindow(t, styles, display)

	folded := wb.GetAll(-1, false)
	if want := `for i in 1 2; do\necho $i\ndone`; !strings.Contains(stripANSI(folded), want) {
		t.Errorf("the folded row should summarize the command on one line, want %q in:\n%q", want, stripANSI(folded))
	}
	if strings.Contains(stripANSI(folded), "workdir") {
		t.Errorf("the folded row should not show the Annotation:\n%q", stripANSI(folded))
	}

	wb.ToggleFold(idx)
	rendered := wb.GetAll(-1, false)
	for _, want := range []string{"for i in 1 2; do", "echo $i", "done"} {
		row, ok := rowFor(rendered, want)
		if !ok {
			t.Fatalf("no row holding %q:\n%q", want, stripANSI(rendered))
		}
		if strings.Contains(row, "\x1b[") {
			t.Errorf("the command row %q must be plain body text, got %q", want, row)
		}
	}
	annotationRow, ok := rowFor(rendered, dirMarker("/tmp"))
	if !ok {
		t.Fatalf("no row holding the Annotation:\n%q", stripANSI(rendered))
	}
	if want := styles.System.Render(dirMarker("/tmp")); annotationRow != want {
		t.Errorf("the annotation's row should take the muted color:\n  got:  %q\n  want: %q", annotationRow, want)
	}
}

// TestShellCommandKeepsLiteralBackslashN: the two characters the command
// itself contains — a backslash and an n — stay two characters on one row;
// nothing turns a command's literal \n into a line break.
func TestShellCommandKeepsLiteralBackslashN(t *testing.T) {
	display := (&ShellHandler{}).FormatCall([]byte(`{"command":"printf 'a\\nb'"}`))
	wb, idx := newDirWindow(t, DefaultStyles(), display)
	wb.ToggleFold(idx)
	rendered := wb.GetAll(-1, false)
	if _, ok := rowFor(rendered, `printf 'a\nb'`); !ok {
		t.Errorf("the command's literal backslash-n should stay on one row:\n%q", stripANSI(rendered))
	}
}

// TestShellAnnotationReplacedWithTheInput: an update without a workdir drops
// the annotation that came with the previous input — the block and the
// annotation are one value, replaced together.
func TestShellAnnotationReplacedWithTheInput(t *testing.T) {
	styles := DefaultStyles()
	wb, idx := newDirWindow(t, styles, testCallDisplay())
	wb.ToggleFold(idx)

	wb.handleToolCall("t1", "shell", ToolCallDisplay{Block: "shell: ls\n"}, 0)
	rendered := wb.GetAll(-1, false)
	if strings.Contains(stripANSI(rendered), "workdir") {
		t.Errorf("the annotation outlived the input it came with:\n%q", stripANSI(rendered))
	}
	row, ok := rowFor(rendered, "ls")
	if !ok {
		t.Fatalf("no row holding the replacement command:\n%q", stripANSI(rendered))
	}
	if strings.Contains(row, "\x1b[") {
		t.Errorf("the replacement command must stay plain body text, got %q", row)
	}
}
