package terminal

import (
	"testing"
)

func TestClampWindowCursor_ClampsOutOfRangeCursor(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	display := NewDisplayModel(wb, DefaultStyles())

	wb.AppendOrUpdate(tagAssistantText, "window-1", "Content 1")
	wb.AppendOrUpdate(tagAssistantText, "window-2", "Content 2")
	wb.AppendOrUpdate(tagAssistantText, "window-3", "Content 3")

	display = display.WithWindowCursor(1)
	if display.GetWindowCursor() != 1 {
		t.Errorf("Expected cursor at 1, got %d", display.GetWindowCursor())
	}

	display.windowCursor = 10

	display = display.ClampWindowCursor()

	if display.GetWindowCursor() != 2 {
		t.Errorf("Expected cursor clamped to 2 (last window), got %d", display.GetWindowCursor())
	}
}

func TestClampWindowCursor_HandlesNegativeCursor(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	display := NewDisplayModel(wb, DefaultStyles())

	wb.AppendOrUpdate(tagAssistantText, "window-1", "Content 1")
	wb.AppendOrUpdate(tagAssistantText, "window-2", "Content 2")

	display.windowCursor = -5

	display = display.ClampWindowCursor()

	if display.GetWindowCursor() != -1 {
		t.Errorf("Expected cursor clamped to -1, got %d", display.GetWindowCursor())
	}
}

func TestClampWindowCursor_HandlesEmptyBuffer(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	display := NewDisplayModel(wb, DefaultStyles())

	display.windowCursor = 5

	display = display.ClampWindowCursor()

	if display.GetWindowCursor() != -1 {
		t.Errorf("Expected cursor -1 for empty buffer, got %d", display.GetWindowCursor())
	}
}

func TestClampWindowCursor_KeepsValidCursor(t *testing.T) {
	wb := NewWindowBuffer(80, DefaultStyles())
	display := NewDisplayModel(wb, DefaultStyles())

	wb.AppendOrUpdate(tagAssistantText, "window-1", "Content 1")
	wb.AppendOrUpdate(tagAssistantText, "window-2", "Content 2")
	wb.AppendOrUpdate(tagAssistantText, "window-3", "Content 3")

	display = display.WithWindowCursor(1)

	display = display.ClampWindowCursor()

	if display.GetWindowCursor() != 1 {
		t.Errorf("Expected cursor to stay at 1, got %d", display.GetWindowCursor())
	}
}

// TestParkWindowCursorOnScreenPlacesThePointerWhereTheReaderIs is the pointer a
// focused pane gets when it has none: the bottom-most window the viewport shows.
// The transcript's last window is the answer only while following — a reader who
// scrolled back has it below the viewport, where a highlight highlights nothing
// and Space would fold a message nobody can see.
func TestParkWindowCursorOnScreenPlacesThePointerWhereTheReaderIs(t *testing.T) {
	m := press(tallTranscript(t), "\x1b[A\x1b[A\x1b[A")
	if m.GetWindowCursor() != -1 {
		t.Fatalf("window cursor = %d, want -1: scrolling the viewport does not place one", m.GetWindowCursor())
	}
	offset, follow := m.YOffset(), m.autoFollow

	m = m.ParkWindowCursorOnScreen()

	onScreen := m.windowsOnScreen()
	if len(onScreen) == 0 {
		t.Fatal("fixture shows no window; the case below would prove nothing")
	}
	if got, want := m.GetWindowCursor(), onScreen[len(onScreen)-1]; got != want {
		t.Errorf("window cursor = %d, want the bottom-most window on screen %d", got, want)
	}
	if last := m.windowBuffer.LastVisibleIndex(); m.GetWindowCursor() == last {
		t.Errorf("window cursor = the transcript's last window %d, which is below this viewport", last)
	}
	if got := m.YOffset(); got != offset {
		t.Errorf("viewport moved %d → %d: parking the pointer is not a scroll", offset, got)
	}
	if m.autoFollow != follow {
		t.Errorf("auto-follow changed %v → %v: a pointer placed where the reader is is not a departure from the live edge",
			follow, m.autoFollow)
	}
}

// TestParkWindowCursorOnScreenLeavesWhatItFinds keeps the method to its one job:
// a pointer already set, and a transcript with nothing on screen, are both left
// alone.
func TestParkWindowCursorOnScreenLeavesWhatItFinds(t *testing.T) {
	m := tallTranscript(t)
	if got := m.ParkWindowCursorOnScreen(); got.GetWindowCursor() == -1 {
		t.Error("a fresh following transcript got no pointer: its keys would have nothing to act on")
	}

	parked := press(tallTranscript(t), "kk")
	before := parked.GetWindowCursor()
	if before < 0 {
		t.Fatalf("fixture: k placed no pointer")
	}
	if got := parked.ParkWindowCursorOnScreen().GetWindowCursor(); got != before {
		t.Errorf("window cursor moved %d → %d; the method is for a pane that has none", before, got)
	}

	empty := NewDisplayModel(NewWindowBuffer(80, DefaultStyles()), DefaultStyles()).WithHeight(5)
	if got := empty.ParkWindowCursorOnScreen().GetWindowCursor(); got != -1 {
		t.Errorf("empty transcript: window cursor = %d, want -1", got)
	}
}
