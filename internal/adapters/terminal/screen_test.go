package terminal

import (
	"bytes"
	"errors"
	"image/color"
	"io"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
	"github.com/alayacore/alayacore/internal/adapters/terminal/screen"
)

// The synchronized-update markers every frame is wrapped in (Screen.Render;
// docs/tui.md → Line Wrapping). They are spelled as literals rather than read
// from the ansi package, so the wire form is pinned by this test instead of by
// the library both sides get it from.
const (
	syncBegin = "\x1b[?2026h"
	syncEnd   = "\x1b[?2026l"
)

// assertSyncFrame requires out to be exactly one synchronized update — the
// wrapper every frame carries.
func assertSyncFrame(t *testing.T, out string) {
	t.Helper()
	if !strings.HasPrefix(out, syncBegin) || !strings.HasSuffix(out, syncEnd) {
		t.Fatalf("frame must be one synchronized update, got %q", out)
	}
	if strings.Count(out, syncBegin) != 1 || strings.Count(out, syncEnd) != 1 {
		t.Fatalf("a frame must carry exactly one synchronized-update pair, got %q", out)
	}
}

// unwrapSync is assertSyncFrame plus the frame body, for the byte-level
// assertions below.
func unwrapSync(t *testing.T, out string) string {
	t.Helper()
	assertSyncFrame(t, out)
	return out[len(syncBegin) : len(out)-len(syncEnd)]
}

// TestScreenRenderRaw verifies the raw render output byte sequence:
// ED2 + home + content + absolute CUP for the cursor.
func TestScreenRenderRaw(t *testing.T) {
	var buf bytes.Buffer
	s := screen.New(&buf)

	cur := screen.NewCursor(3, 5)
	err := s.Render("line1\nline2", cur, false)
	if err != nil {
		t.Fatal(err)
	}

	out := unwrapSync(t, buf.String())
	if !strings.HasPrefix(out, "\x1b[2J\x1b[H") {
		t.Errorf("non-full-screen render should start with ED2+home, got %q", out[:min(len(out), 20)])
	}
	if !strings.Contains(out, "line1\r\nline2") {
		t.Errorf("render should emit CRLF for newlines (raw mode has no ONLCR), got %q", out)
	}
	if strings.Contains(out, "line1\nline2") {
		t.Errorf("render must not emit bare LF newlines in raw mode, got %q", out)
	}
	if !strings.Contains(out, "\x1b[6;4H") {
		t.Errorf("render should position cursor with absolute CUP (row 6, col 4), got %q", out)
	}
	if !strings.Contains(out, "\x1b[?25h") {
		t.Errorf("render should show cursor, got %q", out)
	}
}

// TestScreenRenderWrapsEveryFrameInASynchronizedUpdate pins the wrapper on each
// path Render can take — the clear-first frame, the steady row diff, and the
// first frame that does not clear. The last of those is why this is a table: the
// frame harness never reaches it, so nothing else covers it. Each frame carries
// a changed row with an overlay layer over base content: the composite the
// wrapper exists for.
func TestScreenRenderWrapsEveryFrameInASynchronizedUpdate(t *testing.T) {
	const overlay = "base row\n\x1b[3;5Hoverlay row"
	cases := []struct {
		name  string
		frame func(t *testing.T) string
	}{
		{"clear first", func(t *testing.T) string {
			var buf bytes.Buffer
			s := screen.New(&buf)
			if err := s.Render(overlay, nil, true); err != nil {
				t.Fatal(err)
			}
			return buf.String()
		}},
		{"steady row diff", func(t *testing.T) string {
			var buf bytes.Buffer
			s := screen.New(&buf)
			if err := s.Render("base row\nmore\n", nil, true); err != nil {
				t.Fatal(err)
			}
			buf.Reset()
			if err := s.Render(overlay, nil, true); err != nil {
				t.Fatal(err)
			}
			return buf.String()
		}},
		{"first frame without a clear", func(t *testing.T) string {
			// An empty full-screen frame takes the clear path and leaves
			// lastContent empty with the fill mode set — the state the
			// no-clear default branch is reached from.
			var buf bytes.Buffer
			s := screen.New(&buf)
			if err := s.Render("", nil, true); err != nil {
				t.Fatal(err)
			}
			buf.Reset()
			if err := s.Render(overlay, nil, true); err != nil {
				t.Fatal(err)
			}
			return buf.String()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := tc.frame(t)
			assertSyncFrame(t, out)
			if len(out) == len(syncBegin)+len(syncEnd) {
				t.Fatal("frame wrote nothing between the markers")
			}
		})
	}
}

// shortWriter accepts only its first keep bytes of each write and reports no
// error — a partial write with nothing to signal it. Set ok and the same
// writer accepts whole frames into buf, which is how one Screen is carried
// past a failed write to the retry that follows it.
type shortWriter struct {
	keep int
	ok   bool
	buf  bytes.Buffer
}

func (w *shortWriter) Write(p []byte) (int, error) {
	if !w.ok {
		return min(w.keep, len(p)), nil
	}
	return w.buf.Write(p)
}

// TestScreenRenderShortWriteIsAnError pins the frame state against a partial
// write. The terminal would be holding a truncated frame; if Render read that as
// success it would also move lastContent forward, and no later frame could
// notice the rows that never arrived — they would stay missing until a full
// repaint. The write is checked instead, so the frame is simply written again.
func TestScreenRenderShortWriteIsAnError(t *testing.T) {
	w := &shortWriter{keep: 4}
	s := screen.New(w)
	if err := s.Render("content", nil, true); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Render through a partial write = %v, want io.ErrShortWrite", err)
	}

	// Nothing was recorded for the failed frame, so this render is the
	// clear-first path rather than a diff against rows the terminal never got.
	w.ok = true
	if err := s.Render("content", nil, true); err != nil {
		t.Fatal(err)
	}
	if out := unwrapSync(t, w.buf.String()); !strings.HasPrefix(out, "\x1b[2J") {
		t.Errorf("a frame that failed to write must not be diffed against; want a full frame, got %q", out)
	}
}

// TestScreenRenderFullScreenNoClear locks the flicker-free overlay render
// path: consecutive full-screen frames overwrite without ED2, but the
// first frame (fill-mode change) clears once so no previous content can
// leak through.
func TestScreenRenderFullScreenNoClear(t *testing.T) {
	var buf bytes.Buffer
	s := screen.New(&buf)

	// First full-screen frame: mode change from unknown → clears once.
	if err := s.Render("row1\r\nrow2\r\n", nil, true); err != nil {
		t.Fatal(err)
	}
	out := unwrapSync(t, buf.String())
	if !strings.HasPrefix(out, "\x1b[2J\x1b[H") {
		t.Errorf("first full-screen render should clear (mode change), got %q", out)
	}

	// Subsequent full-screen frames: no clearing (flicker-free) and only
	// the CHANGED row is repainted (row diff), not the whole frame.
	buf.Reset()
	if err := s.Render("row1\r\nrow2\r\nCHANGED", nil, true); err != nil {
		t.Fatal(err)
	}
	out = unwrapSync(t, buf.String())
	if strings.Contains(out, "\x1b[2J") {
		t.Errorf("steady full-screen render must not clear the screen, got %q", out)
	}
	if !strings.HasPrefix(out, "\x1b[?25l") {
		t.Errorf("steady frame must hide the cursor before painting, got %q", out)
	}
	if !strings.Contains(out, "\x1b[3;1HCHANGED") {
		t.Errorf("steady frame should repaint only the changed row, got %q", out)
	}
	if strings.Contains(out, "row1") || strings.Contains(out, "row2") {
		t.Errorf("unchanged rows must not be rewritten, got %q", out)
	}
}

// TestScreenRenderOverlayResidueCleanup locks the one-frame ED2 fallback:
// a frame that previously drew CUP overlay rows but no longer does must
// clear the residue.
func TestScreenRenderOverlayResidueCleanup(t *testing.T) {
	var buf bytes.Buffer
	s := screen.New(&buf)

	// Overlay frame: base + CUP-positioned rows.
	overlayFrame := "base row\n\x1b[10;20Hoverlay row"
	if err := s.Render(overlayFrame, nil, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "\x1b[10;20H") {
		t.Fatalf("overlay frame should contain CUP rows, got %q", buf.String())
	}
	first := unwrapSync(t, buf.String())
	if !strings.HasPrefix(first, "\x1b[2J") {
		t.Fatalf("first full-screen frame should clear once (mode change), got %q", first)
	}

	// Second overlay frame: same mode, no clearing, and only the NEW base
	// row is repainted — the unchanged overlay CUP row is not rewritten.
	buf.Reset()
	if err := s.Render(overlayFrame+"\nmore", nil, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "\x1b[2J") {
		t.Fatalf("steady full-screen frame should not clear, got %q", buf.String())
	}
	if strings.Contains(buf.String(), "\x1b[10;20H") {
		t.Fatalf("unchanged overlay row must not be rewritten (row diff), got %q", buf.String())
	}
	if !strings.Contains(buf.String(), "\x1b[11;1Hmore") {
		t.Fatalf("new base row should be repainted in place, got %q", buf.String())
	}

	// Next frame has no overlay rows — must clear once (ED2) to erase residue.
	buf.Reset()
	if err := s.Render("base row\n", nil, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "\x1b[2J") {
		t.Errorf("frame after overlay must clear once for residue, got %q", buf.String())
	}

	// Subsequent frames without overlays go back to clear-free rendering.
	buf.Reset()
	if err := s.Render("base row\n", nil, true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "\x1b[2J") {
		t.Errorf("steady full-screen frames must not clear, got %q", buf.String())
	}
}

// TestScreenTabRepaintsOnlyChangedRows locks the Tab-focus flicker fix at
// the Screen level: when only the overlay's focus-dependent rows change,
// the steady frame repaints exactly those rows (row diff) — never the
// whole frame — and the cursor is hidden before any painting (so an
// incrementally painting terminal never shows it traveling with the text).
func TestScreenTabRepaintsOnlyChangedRows(t *testing.T) {
	m := newTestTerminal()
	m = m.openModelSelector()
	tab := elm.KeyPressMsg(keys.Key{Code: keys.KeyTab})

	v1 := m.View()
	buf := &bytes.Buffer{}
	s := screen.New(buf)
	if err := s.Render(v1.Content, v1.ScreenCursor, true); err != nil {
		t.Fatal(err)
	}
	buf.Reset()

	mm, _ := m.Update(tab)
	m = mm.(Terminal)
	v2 := m.View()
	if err := s.Render(v2.Content, v2.ScreenCursor, true); err != nil {
		t.Fatal(err)
	}
	out := unwrapSync(t, buf.String())

	if strings.Contains(out, "\x1b[2J") {
		t.Errorf("steady Tab frame must not clear the screen, got %q", out)
	}
	if !strings.HasPrefix(out, "\x1b[?25l") {
		t.Errorf("cursor must be hidden before painting, got %q", out)
	}
	// Unchanged rows must not be rewritten: the overlay title row and the
	// base content stay untouched on Tab.
	if strings.Contains(out, "Model Selector") {
		t.Errorf("unchanged overlay title row must not be rewritten, got %q", out)
	}
	// Only the focus-dependent rows change: the help bar swaps to the
	// list-focus hints.
	if !strings.Contains(out, "navigate") || !strings.Contains(out, "search") {
		t.Errorf("changed help row should be repainted, got %q", out)
	}
}

// TestScreenRenderNoNewlinePassthrough verifies content without newlines is
// written verbatim (no CRLF conversion needed).
func TestScreenRenderNoNewlinePassthrough(t *testing.T) {
	var buf bytes.Buffer
	s := screen.New(&buf)
	if err := s.Render("plain content", nil, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "plain content") {
		t.Errorf("content should be written verbatim, got %q", buf.String())
	}
	if strings.Contains(buf.String(), "\r") {
		t.Errorf("no-newline content should not gain CR, got %q", buf.String())
	}
}

// TestScreenRenderNoCursor verifies the cursor is hidden when nil.
func TestScreenRenderNoCursor(t *testing.T) {
	var buf bytes.Buffer
	s := screen.New(&buf)
	if err := s.Render("content", nil, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "\x1b[?25l") {
		t.Errorf("render without cursor should hide it, got %q", buf.String())
	}
}

// TestScreenRenderSkipIdentical verifies unchanged content+cursor skips the
// write entirely.
func TestScreenRenderSkipIdentical(t *testing.T) {
	var buf bytes.Buffer
	s := screen.New(&buf)
	cur := screen.NewCursor(0, 0)
	if err := s.Render("same", cur, true); err != nil {
		t.Fatal(err)
	}
	first := buf.String()
	if err := s.Render("same", cur, true); err != nil {
		t.Fatal(err)
	}
	if buf.String() != first {
		t.Errorf("identical render should be skipped, got %q", buf.String()[len(first):])
	}
	// ScreenCursor position change must re-render.
	cur2 := screen.NewCursor(1, 0)
	if err := s.Render("same", cur2, true); err != nil {
		t.Fatal(err)
	}
	if buf.String() == first {
		t.Error("cursor position change should re-render")
	}
	// FullScreen mode change must re-render.
	if err := s.Render("same", cur2, false); err != nil {
		t.Fatal(err)
	}
	if buf.String() == first {
		t.Error("FullScreen change should re-render")
	}
}

// TestScreenRenderCursorStyle verifies cursor shape/color encoding.
func TestScreenRenderCursorStyle(t *testing.T) {
	var buf bytes.Buffer
	s := screen.New(&buf)

	cur := screen.NewCursor(0, 0)
	cur.Shape = screen.CursorBlock
	cur.Blink = false
	cur.Color = color.RGBA{R: 0x12, G: 0x34, B: 0x56, A: 0xff}

	if err := s.Render("x", cur, true); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "\x1b]12;#123456\x07") {
		t.Errorf("render should set cursor color #123456, got %q", out)
	}
	if !strings.Contains(out, "\x1b[2 q") {
		t.Errorf("render should set steady block cursor style (2 q), got %q", out)
	}
}

// TestScreenStartStop verifies alt screen + paste/focus mode sequences.
func TestScreenStartStop(t *testing.T) {
	var buf bytes.Buffer
	s := screen.New(&buf)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"\x1b[?1049h", // alt screen
		"\x1b[?2004h", // bracketed paste
		"\x1b[?1004h", // focus reporting
		"\x1b[?25l",   // hide cursor
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Start() missing %q, got %q", want, out)
		}
	}
	if !strings.Contains(out, screen.MouseReportingOff) {
		t.Errorf("Start() must task mouse reporting off, got %q", out)
	}
	buf.Reset()
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	out = buf.String()
	for _, want := range []string{
		"\x1b[?2004l", // reset paste
		"\x1b[?1004l", // reset focus
		"\x1b[?25h",   // show cursor
		"\x1b[?1049l", // leave alt screen
	} {
		if !strings.Contains(out, want) {
			t.Errorf("Stop() missing %q, got %q", want, out)
		}
	}
	if !strings.Contains(out, screen.MouseReportingOff) {
		t.Errorf("Stop() must leave mouse reporting off, got %q", out)
	}
}

// TestMouseReportingOffResetsEveryEncoding pins the exact set of modes Start and
// Stop clear. A host reports the mouse in whichever encoding the mode that is
// set names, so dropping one reset re-opens the leak for that encoding — and the
// visible symptom (the parameters of a report typed into the prompt) looks
// nothing like the one-line omission that caused it.
func TestMouseReportingOffResetsEveryEncoding(t *testing.T) {
	for _, want := range []string{
		"\x1b[?9l",    // X10
		"\x1b[?1000l", // normal (report on press/release)
		"\x1b[?1001l", // highlight
		"\x1b[?1002l", // button-event (report on drag)
		"\x1b[?1003l", // any-event (report on every motion)
		"\x1b[?1005l", // UTF-8 extended
		"\x1b[?1006l", // SGR extended
		"\x1b[?1015l", // urxvt extended
		"\x1b[?1016l", // SGR-pixel extended
	} {
		if off := screen.MouseReportingOff; !strings.Contains(off, want) {
			t.Errorf("screen.MouseReportingOff missing %q, got %q", want, off)
		}
	}
}

// TestScreenResizeForcesRedraw verifies Resize invalidates the frame.
func TestScreenResizeForcesRedraw(t *testing.T) {
	var buf bytes.Buffer
	s := screen.New(&buf)
	if err := s.Render("same", nil, true); err != nil {
		t.Fatal(err)
	}
	first := buf.String()
	s.Resize(100, 50)
	if err := s.Render("same", nil, true); err != nil {
		t.Fatal(err)
	}
	if buf.String() == first {
		t.Error("Resize should force a full redraw")
	}
}

// TestColorHex verifies the image/color → #rrggbb conversion.
func TestColorHex(t *testing.T) {
	hex, ok := screen.ColorHex(color.RGBA{R: 0xab, G: 0xcd, B: 0xef, A: 0xff})
	if !ok || hex != "#abcdef" {
		t.Errorf("ColorHex = %q, %v; want #abcdef, true", hex, ok)
	}
}
