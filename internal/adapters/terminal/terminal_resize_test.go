package terminal

import (
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/cellwidth"
	"github.com/alayacore/alayacore/internal/theme"
)

// TestTerminalResizeWindowCursorValidation tests that the window cursor is properly
// validated when the terminal is resized.
func TestTerminalResizeWindowCursorValidation(t *testing.T) {
	output := NewTerminalOutput(DefaultStyles())
	input := nopWriteCloser{}
	terminal := NewTerminal(Options{
		Out: output, Input: input,
		Width: 80, Height: 24,
		Theme: theme.DefaultTheme(), ThemeName: "theme-dark",
	})

	output.windowBuffer.AppendOrUpdate(tagAssistantText, "window-1", "Content 1")
	output.windowBuffer.AppendOrUpdate(tagAssistantText, "window-2", "Content 2")
	output.windowBuffer.AppendOrUpdate(tagAssistantText, "window-3", "Content 3")

	terminal.display = terminal.display.WithWindowCursor(1)
	if terminal.display.GetWindowCursor() != 1 {
		t.Errorf("Expected cursor at 1, got %d", terminal.display.GetWindowCursor())
	}

	// Simulate a resize event
	resizeMsg := elm.ScreenSizeMsg{
		Width:  120, // Wider terminal
		Height: 40,  // Taller terminal
	}

	model, _ := terminal.Update(resizeMsg)
	terminal, ok := model.(Terminal)
	if !ok {
		t.Fatalf("Expected *Terminal, got %T", model)
	}

	// ScreenCursor should still be valid
	cursor := terminal.display.GetWindowCursor()
	if cursor < 0 || cursor >= 3 {
		t.Errorf("ScreenCursor %d is out of valid range [0, 2] after resize", cursor)
	}
}

// TestTerminalResizeUpdatesDisplayContent tests that display content is
// immediately re-rendered when the terminal is resized (fixes blank display bug).
func TestTerminalResizeUpdatesDisplayContent(t *testing.T) {
	output := NewTerminalOutput(DefaultStyles())
	input := nopWriteCloser{}
	terminal := NewTerminal(Options{
		Out: output, Input: input,
		Width: 80, Height: 24,
		Theme: theme.DefaultTheme(), ThemeName: "theme-dark",
	})

	longContent := "This is a long line of text that will wrap differently depending on the terminal width"
	output.windowBuffer.AppendOrUpdate(tagAssistantText, "window-1", longContent)
	pinCreatedAt(output.windowBuffer)

	terminal.display = terminal.display.updateContent()
	initialView := terminal.display.View()
	initialContent := initialView.Content

	// Simulate a resize to a narrower width
	resizeMsg := elm.ScreenSizeMsg{
		Width:  40, // Narrower terminal
		Height: 24,
	}

	model, _ := terminal.Update(resizeMsg)
	terminal, ok := model.(Terminal)
	if !ok {
		t.Fatalf("Expected *Terminal, got %T", model)
	}

	resizedView := terminal.display.View()
	resizedContent := resizedView.Content

	// The content should have been re-rendered with the new width
	// Verify that the content changed (it should be re-wrapped at the narrower width)
	if resizedContent == initialContent {
		t.Errorf("Expected content to change after resize")
	}

	// Verify the window's opening line spans the new, narrower width. The
	// rule carries the window's label, so this measures the row instead of
	// looking for a magic run of dashes.
	if first := firstRow(stripANSI(resizedContent)); cellwidth.Width(first) != 40 {
		t.Errorf("opening line width after resize = %d, want 40: %q", cellwidth.Width(first), first)
	}
	if first := firstRow(stripANSI(initialContent)); cellwidth.Width(first) != 80 {
		t.Errorf("opening line width before resize = %d, want 80: %q", cellwidth.Width(first), first)
	}

	// Verify the window buffer width was updated
	if output.windowBuffer.Width() != 40 {
		t.Errorf("Expected window buffer width to be 40, got %d", output.windowBuffer.Width())
	}
}
