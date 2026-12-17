package terminal

// The periodic chain has exactly one owner.
//
// Update answers elm.TickMsg with another tickCmd, and that is the whole of the
// 250ms heartbeat: one chain, started by Init. A second producer of elm.TickMsg
// therefore becomes a second, permanent chain — which is what every submit used
// to do. submitCommand and friends arm a one-shot tick 50ms out (scheduleTick),
// so the user sees the result of submitting without waiting for the next beat;
// while that one-shot was a elm.TickMsg, handleTick answered it with another
// tickCmd, so the chain count grew by one per submit and never shrank. Measured
// on the real loop before the split: one extra elm.TickMsg took the rate from 4.0/s
// to 8.0/s, four took it to 20.0/s.
//
// The fix is structural rather than defensive — elm.SubmitTickMsg runs the same work
// (tickWork) and schedules nothing — so what these tests pin is the shape: only
// elm.TickMsg may come back with a command that arms another beat.

import (
	"testing"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
)

// TestOnlyTickMsgArmsTheChain is the invariant, in two assertions.
func TestOnlyTickMsgArmsTheChain(t *testing.T) {
	m := newTerminalForUpdateStatusTest(NewTerminalOutput(DefaultStyles()))
	m.screenWidth, m.screenHeight = 80, 24
	m.display = m.display.WithHeight(24)

	if _, cmd := m.Update(elm.TickMsg{}); cmd == nil {
		t.Error("elm.TickMsg must arm the next beat: without it the periodic chain stops")
	}

	if _, cmd := m.Update(elm.SubmitTickMsg{}); cmd != nil {
		t.Error("elm.SubmitTickMsg must not arm a beat: a submit would add a second, permanent 250ms chain")
	}
}

// TestScheduleTickIsNotATickMsg pins the producer side: scheduleTick is the one
// command whose result used to be a elm.TickMsg.
func TestScheduleTickIsNotATickMsg(t *testing.T) {
	cmd := scheduleTick()
	if cmd == nil {
		t.Fatal("scheduleTick must return a command")
	}
	msg := cmd()
	if _, isTick := msg.(elm.TickMsg); isTick {
		t.Fatal("scheduleTick delivers elm.TickMsg: handleTick would answer it with another beat, so every submit leaves a chain behind")
	}
	if _, ok := msg.(elm.SubmitTickMsg); !ok {
		t.Fatalf("scheduleTick delivers %T, want elm.SubmitTickMsg", msg)
	}
}
