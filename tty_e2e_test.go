//go:build linux

// End-to-end checks against the built binary, driven over a real pty.
//
// Everything else in this tree that tests input talks to internals: a parser fed
// a byte slice, a model fed a message. This file talks to the program the way a
// terminal does — bytes in one end, the painted frame back out the other — and
// asks the only question a user can ask: is the text I pasted on the screen?
//
// That distance is the point. Three of the defects behind this file were invisible
// to reasoning about the code, because the code was correct about the thing it was
// written to do: `InputField` was right that an unfocused box ignores input,
// `consumeEscape` was right that an unterminated introducer is held, and the
// printable fast path was right that `utf8.DecodeRune` reports what it reports.
// What was wrong each time was an assumption about who would set something — the
// focus, the rest of a sequence, the rest of a character — and only the running
// program can say what a user ends up seeing.
//
// It also caught a wrong measurement: the first sweep of the blur matrix appeared
// to show that only a paste arriving within a few hundred ms of the blur was lost.
// The program had not finished starting — closing the MCP-init overlay runs
// restoreFocusAfterConfirm → focusPrompt, which undid the blur under the test. See
// settled(); assert against an idle frame or assert nothing.
//
// Linux-only, and deliberately so: on Windows the program reads console events and
// a test has no console to hand it, and macOS names its pty nodes differently.
// Skipped under -short, because it spawns a process and waits on paint timing.
package main_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The bytes a terminal sends. Named because the assertions are about them and a
// test that spells 0x1b inline is a test that has to be re-decoded every time.
var (
	pasteStart = []byte("\x1b[200~")
	pasteEnd   = []byte("\x1b[201~")
	focusOut   = []byte("\x1b[O") // window loses OS focus (DEC 1004)
	focusIn    = []byte("\x1b[I")
	promptMark = "Enter your prompt" // the placeholder, proof the prompt is on screen
)

// tty is one run of the program on a pty.
//
// cmd and master are written once, in startProgram, before the pump goroutine
// is started, and are never reassigned afterwards. pump reads them without a
// lock on that basis alone: a field that is only ever read concurrently is not
// a race. close is idempotent through closeOnce rather than by nulling those
// fields, so nothing ever writes them again.
type tty struct {
	cmd    *exec.Cmd
	master *os.File
	// controlling says startProgramOn made the slave this program's controlling
	// terminal. It is kept so that the one thing that must not happen with such a
	// pty — taking the terminal away to see whether the program notices — is
	// refused where it is attempted (takeTerminalAway) instead of being
	// rediscovered from a puzzling exit status.
	controlling bool

	closeOnce sync.Once

	// pumpStop ends the pump goroutine and pumpDone says it has ended; stopPump is
	// the guarded way to ask, because a second close of a channel panics.
	//
	// The pump can be *stopped* at all because it polls with a timeout instead of
	// blocking in a read, and one case depends on that. A read in flight on a pty
	// master keeps the master open — closing a file waits in Go for a read in
	// flight on it (the fact TTY.Close is written around) — and a read on a pty
	// master waits for the program. So closing the master with the pump inside one
	// would close nothing, leave the slave alive, and make "the terminal went away"
	// unobservable. takeTerminalAway is the case that needs it.
	pumpStop     chan struct{}
	pumpDone     chan struct{}
	pumpStopOnce sync.Once

	// mu guards buf, the pump goroutine's write end and the test's read end.
	mu  sync.Mutex
	buf []byte
}

// pumpPollTimeout bounds how long one poll of the pump waits for output, in the
// milliseconds unix.Poll counts in. Output costs nothing — poll returns as soon as
// there is any — so this bounds only how long a stop request takes to be seen.
const pumpPollTimeout = 20

// startProgram opens a pty, launches the binary on its slave side as a session
// leader with that slave as its controlling terminal, and pumps the master into
// memory. The plumbing is spelled out because the alternative is a dependency:
// /dev/ptmx, the slave number, unlocking it, and TIOCSCTTY are what a terminal
// emulator does at startup, and golang.org/x/sys/unix (already required) is enough.
func startProgram(tb *testing.T, binary string) *tty {
	return startProgramOn(tb, binary, true)
}

// startProgramWithoutCTTY launches the binary on a pty that is not its controlling
// terminal. The slave is still its stdin and stdout — the program cannot tell the
// difference until something hangs the terminal up — but nothing asks for it to be
// the session's terminal, and that is the only half this file varies (Setctty).
// The shape is what a driver gives its child when it treats a pty as a pair of
// descriptors and never calls TIOCSCTTY; what it buys here is the absence of one
// signal: closing a master hangs the terminal up, and a hung-up terminal sends
// SIGHUP to the foreground process group of the session it belongs to, which is a
// session this pty does not have. A check that wants the program to decide for
// itself cannot use the other pty: the kernel would decide, and the assertion would
// be about the kernel.
func startProgramWithoutCTTY(tb *testing.T, binary string) *tty {
	return startProgramOn(tb, binary, false)
}

// startProgramOn is the shared body of the two launchers: one pty, one session to
// run the program in, and the master pumped into memory.
func startProgramOn(tb *testing.T, binary string, controlling bool) *tty {
	tb.Helper()

	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		tb.Skipf("no pty available (%v); this check needs /dev/ptmx", err)
	}
	num, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		master.Close()
		tb.Fatalf("TIOCGPTN: %v", err)
	}
	// The unlock takes a pointer to an int, not the int: IoctlSetInt passes its
	// value as the ioctl argument and the kernel reads that address (EFAULT).
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		tb.Fatalf("TIOCSPTLCK: %v", err)
	}
	slavePath := fmt.Sprintf("/dev/pts/%d", num)
	slave, err := os.OpenFile(slavePath, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		tb.Fatalf("opening %s: %v", slavePath, err)
	}
	w := unix.Winsize{Row: 24, Col: 80}
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &w); err != nil {
		tb.Fatalf("TIOCSWINSZ: %v", err)
	}

	cmd := exec.Command(binary)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	// Setsid is what a terminal does for its shell: a new session, so the program's
	// process group is its own. Setctty then makes the slave that session's
	// controlling terminal, which is the half startProgramWithoutCTTY leaves out —
	// and the only half this file varies. (exec refuses Setctty together with
	// Foreground; the program never needs to be the session's foreground process to
	// read its own stdin.)
	cmd.SysProcAttr = &unix.SysProcAttr{Setsid: true, Setctty: controlling}
	cmd.Env = []string{"TERM=xterm-256color", "LINES=24", "COLUMNS=80", "HOME=" + tb.TempDir()}
	if err := cmd.Start(); err != nil {
		slave.Close()
		master.Close()
		tb.Fatalf("starting %s: %v", binary, err)
	}
	// The parent's copy goes now that the child has its own: leaving it open would
	// keep the master from ever reporting EOF when the program exits.
	slave.Close()

	t := &tty{
		cmd:         cmd,
		master:      master,
		controlling: controlling,
		pumpStop:    make(chan struct{}),
		pumpDone:    make(chan struct{}),
	}
	tb.Cleanup(t.close)
	go t.pump()

	if !t.waitFor([]byte(promptMark), 15*time.Second) {
		t.close()
		tb.Fatalf("the TUI never painted the prompt; first bytes back: %q", first(t.out(), 400))
	}
	// Every case here measures a program at rest, and that is part of the check
	// rather than a convenience. Without the wait, a paste arrives while the
	// prompt is still loading — and against the pre-fbd3dbae binary that alone was
	// enough to lose it, which is a fact about the old gate, not about the menu.
	t.settled(tb, 800*time.Millisecond, 10*time.Second)
	return t
}

// pump copies everything the program writes into memory, one polled turn at a
// time. It polls rather than blocking in a read so that it can be stopped between
// turns; see the field comment for what depends on that.
func (t *tty) pump() {
	defer close(t.pumpDone)
	pfd := []unix.PollFd{{Fd: int32(t.master.Fd()), Events: unix.POLLIN}}
	chunk := make([]byte, 4096)
	for {
		// Read only what this poll reported ready, never on a stale answer: a read
		// on a pty master blocks until the program writes, and this goroutine has to
		// stay stoppable. EINTR is why the condition is n rather than an error check
		// of its own — a signal (Go's preemption among them) leaves poll's results
		// unwritten, and reading on those is exactly the block this avoids. The turn
		// still ends at the stop check below.
		n, err := unix.Poll(pfd, pumpPollTimeout)
		if err != nil && err != unix.EINTR {
			return
		}
		if err == nil && n > 0 {
			read, rerr := t.master.Read(chunk)
			if read > 0 {
				t.mu.Lock()
				t.buf = append(t.buf, chunk[:read]...)
				t.mu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
		select {
		case <-t.pumpStop:
			return
		default:
		}
	}
}

// stopPump ends the pump goroutine and waits for it, so that afterwards no read of
// its is in flight on the master.
func (t *tty) stopPump() {
	t.pumpStopOnce.Do(func() { close(t.pumpStop) })
	<-t.pumpDone
}

// takeTerminalAway makes the program's terminal go away, the way a driver that
// disappears does: the master is closed, and the slave's reads end. The pump is
// stopped first — a read in flight on a pty master holds the master open, so
// closing it there closes nothing — and that ordering is the whole of this method.
func (t *tty) takeTerminalAway(tb *testing.T) {
	tb.Helper()
	if t.controlling {
		// A controlling terminal ends the program for us: closing the master hangs
		// it up, and the kernel sends SIGHUP to the foreground process group — so
		// the program dies whether or not it noticed anything. A check built on
		// that is a check of Linux, and its exit status (a signal, not 0) says so
		// only to somebody who already knows. Refused here, where the mistake is.
		tb.Fatalf("this pty is the program's controlling terminal: use startProgramWithoutCTTY for a check about the program noticing its input is gone")
	}
	t.stopPump()
	if err := t.master.Close(); err != nil {
		tb.Fatalf("closing the pty master: %v", err)
	}
}

// close stops the program and releases the pty. Both the test body and its
// cleanup call it, so the work is guarded by closeOnce: the second caller does
// nothing.
func (t *tty) close() {
	t.closeOnce.Do(func() {
		if t.cmd != nil && t.cmd.Process != nil {
			_ = t.cmd.Process.Signal(os.Interrupt)
			done := make(chan struct{})
			go func() { _, _ = t.cmd.Process.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = t.cmd.Process.Kill()
			}
		}
		if t.master != nil {
			// Stop the pump before letting go of the master: with a read still in
			// flight, Close returns without closing anything (see the field
			// comment), and the descriptor would outlive the test.
			t.stopPump()
			t.master.Close()
		}
	})
}

// exitsWithin waits for the program to end on its own, returning the state it
// ended in, or false when it is still running at the deadline. It reaps the
// process, so a later close finds nothing left to signal.
func (t *tty) exitsWithin(tb *testing.T, limit time.Duration) (*os.ProcessState, bool) {
	tb.Helper()
	done := make(chan struct{})
	go func() {
		_ = t.cmd.Wait() // an exit nobody asked for still has a state to report
		close(done)
	}()
	select {
	case <-done:
		return t.cmd.ProcessState, true
	case <-time.After(limit):
		return nil, false
	}
}

// send writes bytes as the terminal side. chunk > 0 delivers in fixed-size
// writes, which is what puts a read boundary *inside* a sequence rather than
// around it — the difference the cut-marker check depends on.
func (t *tty) send(tb *testing.T, data []byte, chunk int) {
	tb.Helper()
	if chunk <= 0 {
		if _, err := t.master.Write(data); err != nil {
			tb.Fatalf("writing to the pty: %v", err)
		}
		return
	}
	for i := 0; i < len(data); i += chunk {
		end := min(i+chunk, len(data))
		if _, err := t.master.Write(data[i:end]); err != nil {
			tb.Fatalf("writing chunk %d of the pty stream: %v", i/chunk, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (t *tty) out() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.buf...)
}

func (t *tty) waitFor(needle []byte, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if bytes.Contains(t.out(), needle) {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// settled waits until the painted frame stops changing, so the program is idle.
//
// Without this, a blur test measures startup. The program's own loading path
// closes the MCP-init overlay with restoreFocusAfterConfirm, which calls
// restoreFocus and re-focuses the prompt — silently undoing the `ESC [ O` a test
// just sent. The first version of the matrix here missed that and concluded that
// the blur only affected a few hundred ms; against a settled frame the effect was
// permanent, and the earlier reading was simply not a measurement of what it
// claimed to be.
//
// There is no return value. Whether the frame went quiet is reported by the log
// line below, and no caller can act on it: a case that has not settled has to
// assert against the bytes it has anyway, because the alternative is a test that
// skips itself whenever the machine is slow.
func (t *tty) settled(tb *testing.T, quiet time.Duration, cap time.Duration) {
	tb.Helper()
	var last []byte
	stable := time.Duration(0)
	deadline := time.Now().Add(cap)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		out := t.out()
		if bytes.Equal(out, last) {
			stable += 100 * time.Millisecond
		} else {
			stable = 0
		}
		last = out
		if stable >= quiet {
			return
		}
	}
	tb.Logf("frame never went quiet within %v; blur-dependent assertions may be weakened", cap)
}

func (t *tty) paste(tb *testing.T, content []byte) {
	tb.Helper()
	t.send(tb, append(append(append([]byte(nil), pasteStart...), content...), pasteEnd...), 0)
}

// buildProgram compiles the binary under test, once per run. ALAYACORE_BIN points
// the check at an existing build instead — which is how these assertions were
// shown to fail against the commits before the fixes rather than merely to pass
// against this one.
func buildProgram(tb *testing.T) string {
	tb.Helper()
	if pre := os.Getenv("ALAYACORE_BIN"); pre != "" {
		abs, err := filepath.Abs(pre)
		if err != nil {
			tb.Fatalf("ALAYACORE_BIN=%s: %v", pre, err)
		}
		if _, err := os.Stat(abs); err != nil {
			tb.Fatalf("ALAYACORE_BIN: %v", err)
		}
		return abs
	}
	dir := tb.TempDir()
	bin := filepath.Join(dir, "alayacore")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		tb.Fatalf("building the program under test: %v\n%s", err, out)
	}
	return bin
}

func first(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	return b[:n]
}

// TestEndToEndOverPty is the set of things a user of this program can do to a
// paste, each judged by whether the pasted text ends up on the screen.
func TestEndToEndOverPty(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns the built binary and waits on paint timing")
	}
	binary := buildProgram(t)

	// 1. The report's shape. A terminal's context menu blurs the window, and the
	//    paste that menu hands back arrives inside the blur — at menu-dwell
	//    lengths, because reading a menu and finding "Paste" takes seconds. The
	//    blur gate, when it existed, was permanent, so every dwell lost it.
	//
	//    "exactly once" is asked behaviorally: one more character must land at
	//    the end of a single copy. Counting the marker in the byte stream cannot
	//    say that, because every repaint writes the line again.
	for _, dwell := range []time.Duration{0, 500 * time.Millisecond, 2 * time.Second} {
		t.Run(fmt.Sprintf("paste after %v of menu blur", dwell), func(t *testing.T) {
			mark := []byte(fmt.Sprintf("BLUR%v", dwell))
			th := startProgram(t, binary)
			th.send(t, focusOut, 0)
			time.Sleep(dwell)
			th.paste(t, mark)
			landed := th.waitFor(mark, 3*time.Second)
			th.send(t, focusIn, 0)
			time.Sleep(200 * time.Millisecond)
			th.send(t, []byte("Q"), 0)
			single := th.waitFor(append(append([]byte(nil), mark...), 'Q'), 3*time.Second)
			doubled := th.waitFor(append(append([]byte(nil), mark...), mark...), 600*time.Millisecond)
			if !landed || !single || doubled {
				t.Errorf("pasted text on screen: landed=%v single-copy=%v doubled=%v", landed, single, doubled)
			}
			th.close()
		})
	}

	// 2. A read boundary inside the closing marker. The program reads at most
	//    inputReadSize bytes at a time (program_keys_unix.go); 6 + 245 = 251, so
	//    the 256-byte read stops five bytes into `ESC [ 201 ~`. That head is
	//    indistinguishable from paste content, and writing it into the content is
	//    a paste that never closes — which then takes the keystrokes behind it
	//    down the same hole. Hence the second assertion, which is the one that
	//    matters: the keyboard has to come back.
	t.Run("paste whose end marker is cut by the read boundary", func(t *testing.T) {
		th := startProgram(t, binary)
		content := []byte(strings.Repeat("y", 239) + "CUT-OK")
		stream := append(append(append([]byte(nil), pasteStart...), content...), pasteEnd...)
		th.send(t, stream, 256)
		landed := th.waitFor([]byte("CUT-OK"), 3*time.Second)
		th.send(t, []byte("Z"), 0)
		keys := th.waitFor([]byte("CUT-OKZ"), 3*time.Second)
		if !landed {
			t.Error("the cut paste never reached the screen")
		}
		if !keys {
			t.Error("the keystroke after the cut paste never reached the screen: the parser is still holding a paste")
		}
		th.close()
	})

	// 3. A terminal reply the program never asked for, split one byte per read.
	//    Its body is exactly the text that must not reach the prompt, and an
	//    introducer resolved early makes the rest of the reply arrive as typing.
	t.Run("reply split one byte per read leaves nothing behind", func(t *testing.T) {
		th := startProgram(t, binary)
		reply := []byte("\x1b]11;rgb:1e1e/1e1e/1e1e\x07")
		th.send(t, reply, 1)
		time.Sleep(500 * time.Millisecond)
		out := string(th.out())
		for _, body := range []string{"rgb:1e1e", "11;rgb"} {
			if strings.Contains(out, body) {
				t.Errorf("the reply's body reached the screen as %q", body)
			}
		}
		th.paste(t, []byte("AFTER-REPLY"))
		if !th.waitFor([]byte("AFTER-REPLY"), 3*time.Second) {
			t.Error("the paste behind the split reply never reached the screen")
		}
		th.close()
	})

	// 4. The path that worked all along: a plain bracketed paste of a short
	//    block, no menu, no blur. Here so that a future change cannot satisfy 1–3
	//    by treating every paste as an error case that happens to print.
	t.Run("an ordinary paste still works", func(t *testing.T) {
		th := startProgram(t, binary)
		th.paste(t, []byte("MIDDLE-CLICK-OK"))
		if !th.waitFor([]byte("MIDDLE-CLICK-OK"), 3*time.Second) {
			t.Error("the paste never reached the screen")
		}
		th.close()
	})

	// 5. A multi-byte character cut by the read boundary.
	//
	//    Cases 1–4 all deliver ASCII, and the paste cases are doubly insulated:
	//    a bracketed paste accumulates bytes and decodes once at the end, so no
	//    boundary inside it can split a character. Typed text has neither
	//    protection. The program reads at most inputReadSize bytes at a time, so a
	//    burst of CJK longer than that puts a boundary inside a character's
	//    encoding as a matter of course — and utf8.DecodeRune reports an
	//    incomplete encoding and an invalid byte the same way, (RuneError, 1). The
	//    printable fast path read that as "invalid byte" and emitted a keypress for
	//    it, so every byte of one character became its own U+FFFD in the field.
	//
	//    One byte at a time is the delivery that cannot dodge the split: a
	//    single-byte write never completes a three-byte character, so this holds at
	//    any read size the program chooses. What it proves is narrow and stated
	//    narrowly — the built binary over a real pty does not corrupt a user's CJK
	//    into replacement characters. The exhaustive claim, that every read size
	//    from one byte up gives the messages the same bytes read at once give, is
	//    TestParseIsInvariantToReadBoundaries, and it is the one that can afford to
	//    be exhaustive.
	t.Run("a multi-byte character cut by the read boundary", func(t *testing.T) {
		th := startProgram(t, binary)
		// 102 runes, 306 bytes: past inputReadSize, so the real batch boundary
		// falls inside the text as well as the artificial one-byte delivery.
		text := strings.Repeat("你好世界中文", 17)
		th.send(t, []byte(text), 1)
		if !th.waitFor([]byte("你"), 3*time.Second) {
			t.Error("none of the typed text reached the screen")
		}
		th.settled(t, 500*time.Millisecond, 5*time.Second)
		if bytes.Contains(th.out(), []byte("\uFFFD")) {
			t.Error("a character split across reads reached the screen as U+FFFD: the parser is not holding an incomplete encoding")
		}
		th.close()
	})

	// 6. A terminal that goes away ends the program.
	//
	//    A TUI with no input stream has no session left to drive, and the read is
	//    where it finds out. The unit half of this is
	//    TestProgramExitsWhenItsInputSourceEnds — a source that ends ends the loop
	//    — and what this case adds is the rest of the way out: raw mode, the
	//    alternate screen, and the model's teardown, over a real pty.
	//
	//    The pty is deliberately not the program's controlling terminal, because a
	//    controlling one would end the program for us: closing the master hangs the
	//    terminal up, and the kernel sends SIGHUP to the foreground process group
	//    of the session that terminal belongs to. A test that passed on that would
	//    be asserting that the kernel works.
	//
	//    What the failure looks like is worth stating, because nothing else here
	//    would notice it: the reader gone, no message that could ever arrive, and
	//    the tick chain still arming — a process painting into a terminal whose
	//    other end nobody holds, for as long as the machine is up.
	t.Run("a terminal that disappears ends the program", func(t *testing.T) {
		th := startProgramWithoutCTTY(t, binary)
		th.takeTerminalAway(t)

		state, ended := th.exitsWithin(t, 5*time.Second)
		if !ended {
			t.Fatal("the program outlived its terminal")
		}
		// Not the orderly end a signal gets. Nothing asked for this exit: the
		// terminal went, a task may have been canceled to get here, and the work
		// did not run to its end. Zero would claim otherwise, and with the terminal
		// gone there is nowhere to print the difference — the status is the only
		// channel left.
		if code := state.ExitCode(); code == 0 {
			t.Errorf("the program exited 0 when its terminal went away, want a status that says it was not asked for")
		}
	})
}

// A signal to the terminal ends it, and says so on the status.
//
// The terminal runs in raw mode, so Ctrl-C is a byte and never a SIGINT: every
// signal this process receives came from outside it. That makes the exit a
// request somebody made, but not one the user made through the UI — and the work
// in flight is canceled to get here, so 0 would claim a task ran to its end.
//
// What the status cannot show is the other half, that the session was given the
// chance to write itself. That half is why the signal no longer sends QuitMsg
// straight to the loop: the task is canceled and the input is ended first, and
// the program leaves on the session's own terminal frame.
func TestSignalEndsTheTerminalWithItsCode(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns the built binary and waits on paint timing")
	}
	binary := buildProgram(t)

	for _, tc := range []struct {
		name string
		sig  syscall.Signal
		want int
	}{
		{"SIGINT", syscall.SIGINT, 130},
		{"SIGTERM", syscall.SIGTERM, 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			th := startProgram(t, binary)
			time.Sleep(2 * time.Second) // let it reach the event loop

			if err := th.cmd.Process.Signal(tc.sig); err != nil {
				t.Fatalf("sending %v: %v", tc.sig, err)
			}
			state, ended := th.exitsWithin(t, 15*time.Second)
			if !ended {
				t.Fatal("the program outlived the signal")
			}
			if code := state.ExitCode(); code != tc.want {
				t.Errorf("exited %d on %v, want %d", code, tc.sig, tc.want)
			}
		})
	}
}
