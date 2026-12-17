package terminal

import (
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
)

func TestSpaceKeyTogglesFold(t *testing.T) {
	terminal := testTUI()
	terminal = terminal.focusDisplay()

	terminal.out.WindowBuffer().AppendOrUpdate(tagAssistantText, "test1", "Hello world")

	terminal.display = terminal.display.WithWindowCursor(0)

	windows := terminal.out.WindowBuffer().AllWindows()
	if len(windows) == 0 {
		t.Fatal("No windows created")
	}
	if windows[0].Folded {
		t.Error("Window should not be folded initially")
	}

	// Press Space key to fold
	msg := elm.KeyPressMsg(keys.Key{Code: ' '})

	model, cmd := terminal.Update(msg)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	// Should not emit any command (just toggles fold)
	if cmd != nil {
		t.Errorf("Space key should not emit command, got %v", cmd)
	}

	// Window should now be folded
	if !windows[0].Folded {
		t.Error("Window should be folded after pressing Space")
	}

	// Press Space again to unfold
	msg = elm.KeyPressMsg(keys.Key{Code: ' '})
	terminal.Update(msg)

	// Window should be unfolded again
	if windows[0].Folded {
		t.Error("Window should be unfolded after pressing Space again")
	}
}

func TestSpaceKeyDoesNothingInInputWindow(t *testing.T) {
	terminal := testTUI()
	terminal = terminal.focusPrompt()

	terminal.out.WindowBuffer().AppendOrUpdate(tagAssistantText, "test1", "Hello world")

	msg := elm.KeyPressMsg(keys.Key{Code: ' '})

	model, cmd := terminal.Update(msg)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	if cmd != nil {
		t.Errorf("Space key in input window should not emit command, got %v", cmd)
	}

	// The space should be passed to input handler (we don't verify input value here
	// as that tests prompt input behavior, not the space key routing)
}

func TestSpaceKeyDoesNothingWithNoWindow(t *testing.T) {
	terminal := testTUI()
	terminal = terminal.focusDisplay()

	// No windows in buffer
	terminal.display = terminal.display.WithWindowCursor(-1)

	// Press Space key
	msg := elm.KeyPressMsg(keys.Key{Code: ' '})

	model, cmd := terminal.Update(msg)

	if model == nil {
		t.Fatal("Update returned nil model")
	}

	// Should not emit any command
	if cmd != nil {
		t.Errorf("Space key with no window should not emit command, got %v", cmd)
	}

	// No windows should be created
	windows := terminal.out.WindowBuffer().AllWindows()
	if len(windows) != 0 {
		t.Errorf("Expected no windows, got %d", len(windows))
	}
}
