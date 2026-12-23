package terminal

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/adapters/terminal/text"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

func visibleLength(s string) int {
	return Width(s)
}

func TestCtrlOOpensEditor(t *testing.T) {
	terminal := testTUI()

	msg := elm.KeyPressMsg(keys.Key{
		Code: 'o',
		Mod:  keys.ModCtrl,
	})

	model, cmd := terminal.Update(msg)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	if cmd == nil {
		t.Fatal("Update returned nil command - should return editor command")
	}
}

func TestCtrlOWithExistingContent(t *testing.T) {
	terminal := testTUI()
	terminal.promptBox = terminal.promptBox.WithValue("existing input text")

	msg := elm.KeyPressMsg(keys.Key{
		Code: 'o',
		Mod:  keys.ModCtrl,
	})

	model, cmd := terminal.Update(msg)
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	if cmd == nil {
		t.Fatal("Update returned nil command - should return editor command")
	}

	if terminal.promptBox.Value() != "existing input text" {
		t.Errorf("Input should retain existing text before editor opens, got '%s'", terminal.promptBox.Value())
	}
}

func TestEditorFinishedMsg(t *testing.T) {
	terminal := testTUI()

	msg := elm.EditorFinishedMsg{
		Action:  elm.EditorActionUpdateInput,
		Content: "test content from editor",
		Err:     nil,
	}

	model, _ := terminal.Update(msg)
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	inputValue := terminal.promptBox.Value()
	if inputValue != "test content from editor" {
		t.Errorf("Expected exact content in input, got '%s'", inputValue)
	}
}

// TestEditorEmptyBufferClearsThePrompt: the file is the prompt. Saving an empty
// buffer in $EDITOR is a request to clear the draft, and it is the only way to
// do that for a multi-line one in one edit; ignoring an empty result (which this
// did) left the old text in place and read as "my editor did nothing".
func TestEditorEmptyBufferClearsThePrompt(t *testing.T) {
	terminal := testTUI()
	terminal.promptBox = terminal.promptBox.WithValue("a draft, emptied in the editor")

	model, _ := terminal.Update(elm.EditorFinishedMsg{
		Action:  elm.EditorActionUpdateInput,
		Content: "",
		Err:     nil,
	})
	terminal = model.(Terminal)

	if got := terminal.promptBox.Value(); got != "" {
		t.Errorf("prompt = %q, want empty: what the editor saved is the prompt", got)
	}
}

func TestEditorFinishedMsgWithWhitespace(t *testing.T) {
	terminal := testTUI()

	msg := elm.EditorFinishedMsg{
		Action:  elm.EditorActionUpdateInput,
		Content: "  content with leading and trailing spaces  \n",
		Err:     nil,
	}

	model, _ := terminal.Update(msg)
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	// Should preserve leading/trailing spaces but strip trailing newlines.
	if terminal.promptBox.Value() != "  content with leading and trailing spaces  " {
		t.Errorf("Expected to preserve spaces but strip trailing newline, got '%s'", terminal.promptBox.Value())
	}
}

func TestEditorFinishedMsgWithMultipleTrailingNewlines(t *testing.T) {
	terminal := testTUI()

	msg := elm.EditorFinishedMsg{
		Action:  elm.EditorActionUpdateInput,
		Content: "content with multiple trailing newlines\n\n\n",
		Err:     nil,
	}

	model, _ := terminal.Update(msg)
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	// All trailing newlines should be stripped.
	if terminal.promptBox.Value() != "content with multiple trailing newlines" {
		t.Errorf("Expected to strip all trailing newlines, got '%s'", terminal.promptBox.Value())
	}
}

func TestEditorFinishedMsgMultiline(t *testing.T) {
	terminal := testTUI()

	msg := elm.EditorFinishedMsg{
		Action:  elm.EditorActionUpdateInput,
		Content: "line1\nline2\nline3",
		Err:     nil,
	}

	model, _ := terminal.Update(msg)
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	// Multi-line content should be stored directly in the input value.
	if terminal.promptBox.Value() != "line1\nline2\nline3" {
		t.Errorf("Expected multi-line content preserved in input, got '%s'", terminal.promptBox.Value())
	}
}

func TestEditorFinishedMsgWithError(t *testing.T) {
	terminal := testTUI()
	terminal.promptBox = terminal.promptBox.WithValue("original content")

	msg := elm.EditorFinishedMsg{
		Action:  elm.EditorActionUpdateInput,
		Content: "",
		Err:     fmt.Errorf("editor failed"),
	}

	model, cmd := terminal.Update(msg)

	// Execute the cmd to get the elm.DisplayErrorMsg
	if cmd != nil {
		// cmd() returns a elm.DisplayErrorMsg; feed it back through Update
		// so the error write happens on the event loop (consistent with
		// real runtime behavior).
		result := cmd()
		if result != nil {
			model, _ = model.Update(result)
			terminal = model.(Terminal)
		}
	}

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	if terminal.promptBox.Value() != "original content" {
		t.Errorf("Input should remain unchanged on error, got '%s'", terminal.promptBox.Value())
	}

	displayContent := terminal.out.WindowBuffer().GetAll(-1, false)
	if displayContent == "" {
		t.Error("Expected error message in display")
	}
}

// TestEditorSelectionOrder pins the platform's preference list, in order: "first
// one that exists" is only as good as the list, and the two files are one
// declaration per OS.
func TestEditorSelectionOrder(t *testing.T) {
	want := []string{"editor", "vi", "nvi", "vim"}
	if runtime.GOOS == "windows" {
		want = []string{"vim", "notepad"}
	}
	if !slices.Equal(defaultEditors, want) {
		t.Errorf("defaultEditors = %v, want %v on %s", defaultEditors, want, runtime.GOOS)
	}

	// And whatever it picked came out of that list. The comparison strips the
	// executable extension: LookPath answers `vim.exe` on Windows and `vim`
	// everywhere else, and the same name has to satisfy both.
	editor := getEditorCommand("")
	if editor == "" {
		t.Fatal("expected an editor to be found")
	}
	if os.Getenv("EDITOR") != "" {
		return // $EDITOR names its own command; nothing to compare against.
	}
	base := filepath.Base(editor)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	if !slices.Contains(defaultEditors, base) {
		t.Errorf("picked %q (base %q), want one of defaultEditors (%v)", editor, base, defaultEditors)
	}
}

// TestEditorContentCarriedInMessage verifies the editor content travels in
// the elm.EditorStartMsg (not on the shared *Editor): two opens in a row must
// each carry their own content — a regression guard for the shared-mutable
// e.content field, which could be clobbered by a second open before the
// first temp file was created.
func TestEditorContentCarriedInMessage(t *testing.T) {
	t.Setenv("EDITOR", "vi")
	e := NewEditor()

	msgA := e.Open("content A")()
	startA, ok := msgA.(elm.EditorStartMsg)
	if !ok {
		t.Fatalf("open A produced %T, want elm.EditorStartMsg", msgA)
	}
	if startA.Content != "content A" {
		t.Errorf("open A content = %q, want %q", startA.Content, "content A")
	}

	msgB := e.Open("content B")()
	startB, ok := msgB.(elm.EditorStartMsg)
	if !ok {
		t.Fatalf("open B produced %T, want elm.EditorStartMsg", msgB)
	}
	if startB.Content != "content B" {
		t.Errorf("open B content = %q, want %q", startB.Content, "content B")
	}
	// The first message must not have been clobbered by the second open.
	if startA.Content != "content A" {
		t.Errorf("first message content clobbered: %q", startA.Content)
	}
}

// TestEditorCreateTempFileContent verifies the temp file is written with
// exactly the content passed at open time.
func TestEditorCreateTempFileContent(t *testing.T) {
	e := NewEditor()
	name, err := e.createTempFile("hello editor")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(name)

	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hello editor" {
		t.Errorf("temp file content = %q, want %q", data, "hello editor")
	}
}

// writeSpacePathProgram writes a program under a directory with a space in its
// name and returns its path. The shape is a Windows install under
// "C:\Program Files", but the splitter it exercises is the shared one: a path
// with a space has to stay whole on every OS (a mac app bundle, a home
// directory named "My Programs"). LookPath is what decides a whole editor
// value is a program, so the file has to be one it accepts: an exec bit on
// Unix, a PATHEXT extension on Windows. Its contents are never run.
func writeSpacePathProgram(t *testing.T) string {
	t.Helper()
	name := "vim"
	if runtime.GOOS == "windows" {
		name = "vim.exe"
	}
	dir := filepath.Join(t.TempDir(), "Program Files", "Vim", "vim91")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, name)
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

// TestSplitEditorCmdPathWithSpaces: $EDITOR is usually a path, and the spaces
// in a directory name are part of the executable, not argument separators — on
// any OS. A value that names a program as it stands is the program, quoted or
// not.
func TestSplitEditorCmdPathWithSpaces(t *testing.T) {
	exe := writeSpacePathProgram(t)

	for _, editorCmd := range []string{
		exe,             // `set EDITOR=C:\Program Files\...` — the spaces stay in the value
		`"` + exe + `"`, // and the quoted spelling, whose quotes `set` keeps in the value
	} {
		cmd, args := splitEditorCmd(editorCmd)
		if cmd != exe {
			t.Errorf("splitEditorCmd(%q) cmd = %q, want %q", editorCmd, cmd, exe)
		}
		if len(args) != 0 {
			t.Errorf("splitEditorCmd(%q) args = %v, want none", editorCmd, args)
		}
	}
}

// TestEditorOpenKeepsPathWithSpacesWhole: the same value through Open — the
// path reaches EditorStartMsg as one EditorCmd, which is what gets exec'd.
func TestEditorOpenKeepsPathWithSpacesWhole(t *testing.T) {
	exe := writeSpacePathProgram(t)

	for _, editorCmd := range []string{exe, `"` + exe + `"`} {
		t.Setenv("EDITOR", editorCmd)

		msg := NewEditor().Open("draft")()
		start, ok := msg.(elm.EditorStartMsg)
		if !ok {
			t.Fatalf("EDITOR=%q: open produced %T, want elm.EditorStartMsg", editorCmd, msg)
		}
		if start.EditorCmd != exe {
			t.Errorf("EDITOR=%q: EditorCmd = %q, want %q", editorCmd, start.EditorCmd, exe)
		}
		if len(start.EditorArgs) != 0 {
			t.Errorf("EDITOR=%q: EditorArgs = %v, want none", editorCmd, start.EditorArgs)
		}
	}
}

// TestSplitEditorCmdCommandLine: everything that is not a program or one quoted
// run is a command line — program first, arguments after, split at whitespace
// outside quotes. A quoted run is one token with the quotes off, backslashes
// inside it included as they are; quotes around the whole value mean the value
// they quote (what `set EDITOR="code --wait"` leaves behind).
func TestSplitEditorCmdCommandLine(t *testing.T) {
	const winPath = `C:\Program Files\Vim\vim91\vim.exe`
	tests := []struct {
		editorCmd string
		wantCmd   string
		wantArgs  []string
	}{
		{"", "", nil},
		{"code --wait", "code", []string{"--wait"}},
		{`"` + winPath + `" -u NONE -- cmd`, winPath, []string{"-u", "NONE", "--", "cmd"}},
		{`"code --wait"`, "code", []string{"--wait"}},
		{`'/opt/My Programs/vim' -f`, "/opt/My Programs/vim", []string{"-f"}},
	}
	for _, tt := range tests {
		cmd, args := splitEditorCmd(tt.editorCmd)
		if cmd != tt.wantCmd {
			t.Errorf("splitEditorCmd(%q) cmd = %q, want %q", tt.editorCmd, cmd, tt.wantCmd)
		}
		if !slices.Equal(args, tt.wantArgs) {
			t.Errorf("splitEditorCmd(%q) args = %v, want %v", tt.editorCmd, args, tt.wantArgs)
		}
	}
}

func TestRenderMultiline(t *testing.T) {
	// Style.Render already styles each line of a multi-line string separately
	// (see style.go and TestStyleRenderPerLineReset, which locks the exact
	// bytes); this covers a real style from DefaultStyles rather than a raw
	// one, so a default with no SGR still renders each row.
	styles := DefaultStyles()
	style := styles.System

	text := "line1\nline2\nline3"
	result := style.Render(text)
	lines := strings.Split(result, "\n")
	if len(lines) != 3 {
		t.Fatalf("Expected 3 lines, got %d", len(lines))
	}

	hasANSI := strings.Contains(style.Render("test"), "\x1b[")
	if !hasANSI {
		t.Log("Warning: style.Render produced no ANSI codes (maybe color disabled)")
		return
	}
	for i, line := range lines {
		if !strings.Contains(line, "\x1b[") {
			t.Errorf("Line %d missing ANSI escape sequence: %q", i, line)
		}
	}
}

func TestColorizeToolMultiline(t *testing.T) {
	// Tool args render as plain text (no ANSI styling).
	value := "tool_name: first line\nsecond line\nthird line"
	result := defaultToolRender(value, "tool_name")
	lines := strings.Split(result, "\n")
	if len(lines) != 3 {
		t.Errorf("Expected 3 lines, got %d", len(lines))
	}
	// Plain output: no ANSI styling on any line.
	for i, line := range lines {
		if strings.Contains(line, "\x1b[") {
			t.Errorf("Line %d should be plain text, got %q", i, line)
		}
	}
	// The tool-name prefix must be stripped from the first line.
	if !strings.Contains(stripANSI(lines[0]), "first line") || strings.Contains(stripANSI(lines[0]), "tool_name:") {
		t.Errorf("First line should show bare args, got %q", stripANSI(lines[0]))
	}
}

func TestWrapContentPreservesANSI(t *testing.T) {
	style := NewStyle().Foreground(Color("#585b70")).Italic(true)
	styledText := style.Render("This is a long line of reasoning text that should wrap when width is limited.")

	// Test wrapping at various widths
	widths := []int{20, 40, 60}
	for _, width := range widths {
		t.Run(fmt.Sprintf("width-%d", width), func(t *testing.T) {
			wrapped := text.WrapContent(styledText, width)
			lines := strings.Split(strings.TrimSuffix(wrapped, "\n"), "\n")
			if len(lines) == 0 {
				t.Fatal("No lines after wrapping")
			}
			// Each line should contain ANSI escape sequence
			for i, line := range lines {
				t.Logf("Line %d: %q", i, line)
				if !strings.Contains(line, "\x1b[") {
					t.Errorf("Line %d missing ANSI escape sequence after wrapping at width %d: %q", i, width, line)
				}
				if !strings.HasPrefix(line, "\x1b[") {
					t.Errorf("Line %d does not start with ANSI escape sequence: %q", i, line)
				}
				if !strings.HasSuffix(line, "\x1b[0m") && !strings.HasSuffix(line, "\x1b[m") {
					t.Errorf("Line %d does not end with reset sequence: %q", i, line)
				}
			}
		})
	}
}

func TestCtrlCClearsInput(t *testing.T) {
	terminal := testTUI()
	terminal.promptBox = terminal.promptBox.WithValue("test input text")

	// Press Ctrl+C while in input window
	terminal = terminal.focusPrompt()
	msg := elm.KeyPressMsg(keys.Key{Code: 'c', Mod: keys.ModCtrl})

	model, cmd := terminal.Update(msg)
	terminal = model.(Terminal)

	// Should return a model and no command
	if model == nil {
		t.Fatal("Update returned nil model")
	}

	// Input should be cleared
	if terminal.promptBox.Value() != "" {
		t.Errorf("Input should be cleared after Ctrl+C in input window, got %q", terminal.promptBox.Value())
	}

	// Should not emit any command (cmd should be nil)
	if cmd != nil {
		t.Errorf("Ctrl+C in input window should not emit command, got %v", cmd)
	}
}

func TestCtrlCInDisplayWindow(t *testing.T) {
	terminal := testTUI()
	terminal.promptBox = terminal.promptBox.WithValue("test input text")

	// Press Ctrl+C while in display window
	terminal = terminal.focusDisplay()
	msg := elm.KeyPressMsg(keys.Key{Code: 'c', Mod: keys.ModCtrl})

	model, cmd := terminal.Update(msg)
	terminal = model.(Terminal)

	// Should return a model and no command
	if model == nil {
		t.Fatal("Update returned nil model")
	}

	// Should not emit any command
	if cmd != nil {
		t.Errorf("Ctrl+C in display window should not emit command, got %v", cmd)
	}

	// Input should NOT be cleared
	if terminal.promptBox.Value() != "test input text" {
		t.Errorf("Input should NOT be cleared when Ctrl+C is pressed in display window, got %q", terminal.promptBox.Value())
	}
}

func TestCtrlGTriggersCancel(t *testing.T) {
	terminal := testTUI()
	terminal.promptBox = terminal.promptBox.WithValue("test input text")

	// Press Ctrl+G (should work regardless of focus)
	terminal = terminal.focusPrompt()
	msg := elm.KeyPressMsg(keys.Key{Code: 'g', Mod: keys.ModCtrl})

	model, cmd := terminal.Update(msg)
	terminal = model.(Terminal)

	// Should return a model and no command (just shows dialog)
	if model == nil {
		t.Fatal("Update returned nil model")
	}

	if cmd != nil {
		t.Fatal("Ctrl+G should not emit command immediately, should show confirm dialog")
	}

	// Cancel confirmation dialog should be shown
	if !terminal.confirmOverlay.IsOpen() {
		t.Fatal("Ctrl+G should open confirm overlay")
	}
	if terminal.confirmOverlay.Kind() != ConfirmCancel {
		t.Errorf("Ctrl+G should set confirm overlay kind to ConfirmCancel, got %v", terminal.confirmOverlay.Kind())
	}

	// Input should remain unchanged
	if terminal.promptBox.Value() != "test input text" {
		t.Errorf("Input should remain unchanged after Ctrl+G, got %q", terminal.promptBox.Value())
	}

	// Test confirming the dialog by pressing 'y'
	msg = elm.KeyPressMsg(keys.Key{Code: 'y'})
	model, cmd = terminal.Update(msg)
	terminal = model.(Terminal)

	// Now should emit cancel command
	if cmd == nil {
		t.Fatal("Pressing 'y' should emit cancel command")
	}

	// Cancel dialog should be closed
	if terminal.confirmOverlay.IsOpen() {
		t.Errorf("Cancel dialog should be closed after confirming")
	}
}

// The three line-editing keys vi's insert mode has, and what each deletes: one
// character, one word, one line's prefix. They are the prompt's, not the
// display's — there ^U is the half-screen scroll.
func TestPromptLineEditingKeys(t *testing.T) {
	cases := []struct {
		name  string
		start string
		keys  []keys.Key
		want  string
	}{
		{
			name:  "ctrl+h deletes a character, like backspace",
			start: "test input x",
			keys:  []keys.Key{{Code: 'h', Mod: keys.ModCtrl}},
			want:  "test input ",
		},
		{
			name:  "ctrl+w deletes the word and the blanks behind it",
			start: "test input text",
			keys:  []keys.Key{{Code: 'w', Mod: keys.ModCtrl}},
			want:  "test input ",
		},
		{
			name:  "ctrl+u deletes back to the start of the line",
			start: "test input text",
			keys:  []keys.Key{{Code: 'u', Mod: keys.ModCtrl}},
			want:  "",
		},
		{
			name:  "ctrl+u stops at a hard newline, not the buffer start",
			start: "above\nbelow",
			keys:  []keys.Key{{Code: 'u', Mod: keys.ModCtrl}},
			want:  "above\n",
		},
		{
			name:  "ctrl+w stops at a hard newline too",
			start: "above\nbelow",
			keys:  []keys.Key{{Code: 'w', Mod: keys.ModCtrl}},
			want:  "above\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			terminal := testTUI()
			terminal = terminal.focusPrompt()
			terminal.promptBox = terminal.promptBox.WithValue(tc.start).CaretEnd()

			for _, key := range tc.keys {
				model, cmd := terminal.Update(elm.KeyPressMsg(key))
				terminal = model.(Terminal)
				if cmd != nil {
					t.Fatalf("%v emitted a command: %v", key, cmd)
				}
			}
			if got := terminal.promptBox.Value(); got != tc.want {
				t.Errorf("after %v: %q, want %q", tc.keys, got, tc.want)
			}
		})
	}
}

func TestWindowBufferDeltaRouting(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	// Each block opens with its empty AX (the start frame); the fragments
	// then route into the windows those frames created.
	for _, id := range []string{"1", "2"} {
		if err := wire.WriteFrame(out, wire.TagAssistantX, wiretest.AssistantText(id, "")); err != nil {
			t.Fatalf("WriteFrame failed: %v", err)
		}
	}
	err := wire.WriteFrame(out, wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "Hello"))
	if err != nil {
		t.Fatalf("WriteFrame failed: %v", err)
	}
	err = wire.WriteFrame(out, wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", " world"))
	if err != nil {
		t.Fatalf("WriteFrame failed: %v", err)
	}
	err = wire.WriteFrame(out, wire.TagAssistantXDelta, wiretest.AssistantTextDelta("2", "Another"))
	if err != nil {
		t.Fatalf("WriteFrame failed: %v", err)
	}
	// Flush pending deltas into the windows the start frames created.
	out.FlushPendingDeltas()
	out.DrainDirty()
	windows := out.windowBuffer.AllWindows()
	if len(windows) != 2 {
		t.Errorf("Expected 2 windows, got %d", len(windows))
	}
	var win1 *Window
	for _, w := range windows {
		if w.ID == "1" {
			win1 = w
			break
		}
	}
	if win1 == nil {
		t.Fatal("Window with ID \"1\" not found")
		return
	}
	// Content should have both deltas concatenated
	// Note: content is styled with color codes; we just check containment
	if !strings.Contains(win1.RawContent(), "Hello") || !strings.Contains(win1.RawContent(), "world") {
		t.Errorf("Window content missing expected parts, got: %q", win1.RawContent())
	}
	var win2 *Window
	for _, w := range windows {
		if w.ID == "2" {
			win2 = w
			break
		}
	}
	if win2 == nil {
		t.Fatal("Window with ID \"2\" not found")
	}
}

func TestWindowBufferRendering(t *testing.T) {
	wb := NewWindowBuffer(50, DefaultStyles())
	wb.AppendOrUpdate(tagAssistantText, "test1", "Hello world")
	rendered := wb.GetAll(-1, false)
	// Check that the window's own line appears — marker, label, timestamp.
	if !strings.HasPrefix(stripANSI(rendered), "- ASSISTANT") {
		t.Errorf("Rendered output missing the window's own line: %q", rendered)
	}
	if !strings.Contains(rendered, "Hello world") {
		t.Errorf("Content not found in rendered output: %q", rendered)
	}
	wb.AppendOrUpdate(tagAssistantReasoning, "test2", "Reasoning")
	rendered2 := wb.GetAll(-1, false)
	// Should have two windows separated by newline
	if !strings.Contains(rendered2, "Hello world") || !strings.Contains(rendered2, "Reasoning") {
		t.Errorf("Both window contents not found: %q", rendered2)
	}
	idx1 := strings.Index(rendered2, "Hello world")
	idx2 := strings.Index(rendered2, "Reasoning")
	if idx1 == -1 || idx2 == -1 || idx1 >= idx2 {
		t.Errorf("Window ordering incorrect: idx1=%d, idx2=%d", idx1, idx2)
	}
}

func TestWindowBufferNonDeltaMessages(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	err := protocol.WriteSystemMsg(out, protocol.ErrorMsg{Text: "Something went wrong"})
	if err != nil {
		t.Fatalf("WriteSystemMsg failed: %v", err)
	}
	err = protocol.WriteSystemMsg(out, protocol.NoticeMsg{Text: "Notification"})
	if err != nil {
		t.Fatalf("WriteSystemMsg failed: %v", err)
	}
	windows := out.windowBuffer.AllWindows()
	if len(windows) != 2 {
		t.Errorf("Expected 2 windows for non-delta messages, got %d", len(windows))
	}
	if windows[0].ID == windows[1].ID {
		t.Errorf("Non-delta windows should have different IDs: %s", windows[0].ID)
	}
	// Ensure tags are correct (error → TagWindowSE, notify → TagWindowSN)
	if windows[0].RawTag() != TagWindowSE {
		t.Errorf("Expected SE tag, got %s", windows[0].RawTag())
	}
	if windows[1].RawTag() != TagWindowSN {
		t.Errorf("Expected SN tag, got %s", windows[1].RawTag())
	}
}

func TestWindowBufferEdgeCases(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	// A frame whose body is not a content item is not a frame this format has:
	// it is refused at the writer, so nothing arrives to be ignored. (A body that
	// is a content item but carries no history id is a different case — the frame
	// is well formed and the id is simply empty.)
	if err := wire.WriteFrame(out, wire.TagAssistantXDelta, "plain text without a content item"); err == nil {
		t.Error("writing a frame whose value is not a JSON object succeeded, want an error")
	}
	if refused := out.windowBuffer.AllWindows(); len(refused) != 0 {
		t.Errorf("Expected 0 windows after a refused frame, got %d", len(refused))
	}
	// Mixed delta and non-delta messages
	err := wire.WriteFrame(out, wire.TagAssistantX, wiretest.AssistantText("3", ""))
	if err != nil {
		t.Fatalf("WriteFrame failed: %v", err)
	}
	err = wire.WriteFrame(out, wire.TagAssistantXDelta, wiretest.AssistantTextDelta("3", "Delta"))
	if err != nil {
		t.Fatalf("WriteFrame failed: %v", err)
	}
	err = protocol.WriteSystemMsg(out, protocol.ErrorMsg{Text: "Error"})
	if err != nil {
		t.Fatalf("WriteSystemMsg failed: %v", err)
	}
	// Two windows total: the delta's and the error's, with nothing from the
	// refused frame.
	windows := out.windowBuffer.AllWindows()
	if len(windows) != 2 {
		t.Errorf("Expected 2 windows, got %d", len(windows))
	}
	if windows[0].RawTag() != tagAssistantText {
		t.Errorf("First window tag mismatch, got %s", windows[0].RawTag())
	}
	if windows[1].RawTag() != TagWindowSE {
		t.Errorf("Second window tag mismatch, got %s", windows[1].RawTag())
	}
}

func TestWindowBufferWidth(t *testing.T) {
	// Test that window width matches expected total width
	const totalWidth = 50
	wb := NewWindowBuffer(totalWidth, DefaultStyles())
	wb.AppendOrUpdate(tagAssistantText, "test", "Hello")
	pinCreatedAt(wb)
	rendered := wb.GetAll(-1, false)
	lines := strings.Split(rendered, "\n")
	if len(lines) < 2 {
		t.Fatal("No lines rendered")
	}
	// Line 0 is the window's own line: the label, and the timestamp
	// right-aligned to the window edge; the content follows it.
	topLine := lines[0]
	if !strings.HasPrefix(stripANSI(topLine), "- ASSISTANT") {
		t.Errorf("Window line missing its label: %q", topLine)
	}
	visibleLen := visibleLength(topLine)
	// Ensure total visible width matches expected total width (should be totalWidth)
	if visibleLen != totalWidth {
		t.Errorf("Window line visible width %d does not match expected total width %d", visibleLen, totalWidth)
	}
	if !strings.Contains(lines[1], "Hello") {
		t.Errorf("Content line missing: %q", lines[1])
	}
}

func TestWindowBufferWidthMatchesInput(t *testing.T) {
	widths := []int{80, 129}
	for _, terminalWidth := range widths {
		t.Run(fmt.Sprintf("width-%d", terminalWidth), func(t *testing.T) {
			// Input box total width = terminalWidth (border includes padding and border chars)
			inputTotalWidth := terminalWidth
			// Window buffer width should be same as input total width
			wb := NewWindowBuffer(inputTotalWidth, DefaultStyles())
			wb.AppendOrUpdate(tagAssistantText, "test", "Content")
			pinCreatedAt(wb)
			rendered := wb.GetAll(-1, false)
			// The opening line is line 0 and the content follows it.
			lines := strings.Split(rendered, "\n")
			if len(lines) < 2 {
				t.Fatal("No lines rendered")
			}
			topLine := lines[0]
			// The rule spans the window width, label included, so its
			// visible length should equal inputTotalWidth.
			visibleLen := visibleLength(topLine)
			t.Logf("Window line: %q", topLine)
			t.Logf("Visible length: %d, expected: %d", visibleLen, inputTotalWidth)
			if visibleLen != inputTotalWidth {
				t.Errorf("Window line visible width %d does not match input total width %d", visibleLen, inputTotalWidth)
			}
			if !strings.Contains(lines[1], "Content") {
				t.Errorf("Content line missing: %q", lines[1])
			}
		})
	}
}

func TestCtrlOOpensDisplayWindowInEditor(t *testing.T) {
	terminal := testTUI()
	terminal = terminal.focusDisplay()

	terminal.out.WindowBuffer().AppendOrUpdate(tagAssistantText, "test1", "Hello from display")

	terminal.display = terminal.display.WithWindowCursor(0)

	// ^O in the display opens the window under the pointer.
	model, cmd := terminal.Update(elm.KeyPressMsg(keys.Key{Code: 'o', Mod: keys.ModCtrl}))
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}
	if cmd == nil {
		t.Fatal("Update returned nil command - ^O in the display should open the window in $EDITOR")
	}
}

func TestCtrlODoesNothingWithNoWindow(t *testing.T) {
	terminal := testTUI()
	terminal = terminal.focusDisplay()

	// No windows in buffer
	terminal.display = terminal.display.WithWindowCursor(-1)

	model, cmd := terminal.Update(elm.KeyPressMsg(keys.Key{Code: 'o', Mod: keys.ModCtrl}))
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}
	if cmd != nil {
		t.Fatal("Update should return nil command when no window is selected")
	}
}

// TestCtrlOInThePromptEditsTheDraft: the chord lives in both panes and each opens
// its own target, so routing is what decides which. The prompt's ^O must never
// reach the display's handler — its action carries no content back — and the
// display's must never edit the draft.
func TestCtrlOInThePromptEditsTheDraft(t *testing.T) {
	terminal := testTUI().focusPrompt()
	terminal.promptBox = terminal.promptBox.WithValue("a draft")
	terminal.out.WindowBuffer().AppendOrUpdate(tagAssistantText, "test1", "Hello from display")

	model, cmd := terminal.Update(elm.KeyPressMsg(keys.Key{Code: 'o', Mod: keys.ModCtrl}))
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}
	if cmd == nil {
		t.Fatal("^O in the prompt returned no command")
	}
	start, ok := cmd().(elm.EditorStartMsg)
	if !ok {
		t.Fatalf("^O in the prompt produced %T, want elm.EditorStartMsg", cmd())
	}
	if start.Action != elm.EditorActionUpdateInput {
		t.Errorf("action = %v, want EditorActionUpdateInput (the draft, not the window)", start.Action)
	}
	if start.Content != "a draft" {
		t.Errorf("content = %q, want the prompt's draft", start.Content)
	}

	// The key is passed to input handler - we don't verify input value here
	// as that tests prompt input behavior, not the 'e' key routing
}

func TestDisplayEditorFinishedDoesNotPopulateInput(t *testing.T) {
	terminal := testTUI()
	terminal.promptBox = terminal.promptBox.WithValue("original input")

	// Simulate display editor finishing (user viewed content, then quit)
	msg := elm.EditorFinishedMsg{Action: elm.EditorActionNone, Err: nil}

	model, _ := terminal.Update(msg)
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	// Input should remain unchanged
	if terminal.promptBox.Value() != "original input" {
		t.Errorf("Input should not be modified after display editor closes, got '%s'", terminal.promptBox.Value())
	}
}

func TestDisplayEditorFinishedWithError(t *testing.T) {
	terminal := testTUI()
	terminal.promptBox = terminal.promptBox.WithValue("original input")

	// Simulate display editor finishing with error
	msg := elm.EditorFinishedMsg{Action: elm.EditorActionNone, Err: fmt.Errorf("editor failed")}

	model, _ := terminal.Update(msg)
	terminal = model.(Terminal)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	// Input should remain unchanged
	if terminal.promptBox.Value() != "original input" {
		t.Errorf("Input should not be modified after display editor error, got '%s'", terminal.promptBox.Value())
	}

	// Error should be shown in display (check window buffer has error)
	// The error is written to window buffer, we just verify input wasn't affected
}

func TestGetWindowContentWrite(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	content := "write: /path/to/file.txt\nline1\nline2\nline3"
	wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "test-id", Name: "write", Input: json.RawMessage(content)}, 0)

	result := wb.GetWindowContent(0)
	if result != content {
		t.Errorf("Expected write content with header, got: %q", result)
	}
}

func TestGetWindowContentDiff(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	// Simulate formatted diff content (what parseDiffFromFormatted produces)
	content := "edit: /path/to/file.txt\n- old line 1\n+ new line 1\n  same line\n"
	wb.HandleToolInputEvent(protocol.ToolInputData{CallID: "test-id", Name: "edit", Input: json.RawMessage(content)}, 0)

	result := wb.GetWindowContent(0)

	// Should contain path and diff markers
	if !strings.Contains(result, "edit: /path/to/file.txt") {
		t.Errorf("Expected path in diff content, got: %q", result)
	}
	if !strings.Contains(result, "- old line 1") {
		t.Errorf("Expected old line with '- ' prefix, got: %q", result)
	}
	if !strings.Contains(result, "+ new line 1") {
		t.Errorf("Expected new line with '+ ' prefix, got: %q", result)
	}
	// Unchanged line should have "  " prefix (two spaces)
	if !strings.Contains(result, "  same line") {
		t.Errorf("Expected unchanged line with '  ' prefix, got: %q", result)
	}
}

func TestGetWindowContentRegular(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	wb.AppendOrUpdate(tagAssistantText, "test-id", "Hello world")

	content := wb.GetWindowContent(0)
	if content != "Hello world" {
		t.Errorf("Expected regular content, got: %q", content)
	}
}

// TestEditorBufferLandsAsNewlines: the file a Windows editor hands back is a CRLF
// document — notepad always, and any editor configured for DOS line endings. The
// prompt has to read those as line breaks. A CR
// that survives into the value is not cosmetic: it reaches the frame verbatim, and
// the terminal acts on it as "go to column 0", painting the rest of the line over
// the start of another one.
func TestEditorBufferLandsAsNewlines(t *testing.T) {
	terminal := testTUI()

	model, _ := terminal.Update(elm.EditorFinishedMsg{
		Action:  elm.EditorActionUpdateInput,
		Content: "first line\r\nsecond line\r\n",
	})
	m, ok := model.(Terminal)
	if !ok {
		t.Fatalf("model = %T, want Terminal", model)
	}
	if got := m.promptBox.Value(); got != "first line\nsecond line" {
		t.Errorf("input value = %q, want %q", got, "first line\nsecond line")
	}
	if strings.Contains(m.View().Content, "\r") {
		t.Error("the view carries a bare CR; the frame would be painted over itself")
	}
}
