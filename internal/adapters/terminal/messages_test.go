package terminal

import (
	"os"
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
)

// TestMain turns the unknown-dispatch defaults fatal for the whole package, so a
// message or result added to a sealed set without a handler fails here.
func TestMain(m *testing.M) {
	failOnUnknownDispatch = true
	os.Exit(m.Run())
}

// TestUpdateFailsOnUnhandledMessage drives Update with a message the loop
// dispatches and the model does not — QuitMsg is Program.handleMsg's, and
// Terminal.Update has no case for it. It exists to prove the sealed set plus the
// test-fatal default catch a message added without a handler, instead of
// dropping it.
func TestUpdateFailsOnUnhandledMessage(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("Update did not fail on a sealed but unhandled message")
		}
	}()
	newTestTerminal().Update(elm.QuitMsg{})
}
