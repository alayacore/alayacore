//go:build !windows

package terminal

// The Unix input source's share of the parking protocol (program_keys.go). The
// protocol itself is tested against a source the test controls; what is asserted
// here is that the real source keeps the promise the protocol depends on: it
// returns from a round with nothing to read within its poll timeout, so the loop
// is between reads often enough to be parked — and once it is, the terminal is
// left alone.
//
// A pipe stands in for the terminal: it is not a tty, but this source asks a
// descriptor only whether it is readable (unix.Poll) and then reads it, and a pipe
// answers both.

import (
	"os"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/adapters/terminal/termio"
)

func TestUnixInputParksWhileSuspended(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()

	input, err := newKeyReader(termio.New(pr, pr))
	if err != nil {
		t.Fatal(err)
	}
	msgs := make(chan Msg, 16)
	p := newParkedProgram(msgs, input)
	ctxDone := make(chan struct{})
	defer close(ctxDone)
	go p.readKeys(ctxDone)

	// A keystroke while running reaches the loop.
	if _, err := pw.Write([]byte{'j'}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-msgs:
		if _, ok := msg.(KeyPressMsg); !ok {
			t.Fatalf("msg = %T, want KeyPressMsg", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("key not delivered while running")
	}

	// Parking is noticed within a poll round, not at the end of the
	// readLoopTimeout: if this slips, so does the start of every editor
	// session, and the child waits for the program's read to time out before
	// it can be given the terminal.
	start := time.Now()
	p.pauseKeys()
	if elapsed := time.Since(start); elapsed > 4*inputPollTimeout*time.Millisecond {
		t.Errorf("pauseKeys waited %v; the loop is meant to be between reads within %v",
			elapsed, time.Duration(inputPollTimeout)*time.Millisecond)
	}

	// While parked the terminal is not read: what is typed stays where a
	// foreground child can reach it.
	if _, err := pw.Write([]byte{'k'}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-msgs:
		t.Fatalf("message delivered while parked: %#v", msg)
	case <-time.After(300 * time.Millisecond):
	}

	// Resuming delivers it.
	p.resumeKeys()
	select {
	case msg := <-msgs:
		if _, ok := msg.(KeyPressMsg); !ok {
			t.Fatalf("msg = %T, want KeyPressMsg", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("key not delivered after resume")
	}
}

// TestParkGivesTheKeystrokeToTheOtherReader is the handoff guarantee with two real
// competing readers instead of a fake: a pipe, like the console input buffer, hands
// each byte to whichever reader asked first. The loop is parked exactly the way
// releaseTerminal parks it, and the read that follows stands in for the child's.
// If parking ever becomes advisory again, this program takes the child's keystroke
// — which is the Windows editor report, turned into a test.
func TestParkGivesTheKeystrokeToTheOtherReader(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()

	input, err := newKeyReader(termio.New(pr, pr))
	if err != nil {
		t.Fatal(err)
	}
	msgs := make(chan Msg, 16)
	p := newParkedProgram(msgs, input)
	ctxDone := make(chan struct{})
	defer close(ctxDone)
	go p.readKeys(ctxDone)

	// pauseKeys blocks until the loop answers, so there is nothing to wait for
	// here: the answer can only come from a loop that has stopped reading.
	p.pauseKeys()

	if _, err := pw.Write([]byte{'k'}); err != nil {
		t.Fatal(err)
	}
	// The child's read, given a deadline so that a regression reports "the program
	// took the byte" instead of hanging the test.
	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 1)
		n, err := pr.Read(buf)
		if err != nil {
			got <- "error: " + err.Error()
			return
		}
		got <- string(buf[:n])
	}()

	select {
	case msg := <-msgs:
		t.Fatalf("the parked loop delivered %v: the keystroke never reached the child", msg)
	case s := <-got:
		if s != "k" {
			t.Errorf("the child read %q, want %q", s, "k")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the child's read was never answered")
	}
}
