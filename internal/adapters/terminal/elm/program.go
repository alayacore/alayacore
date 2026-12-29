package elm

// Program: the event loop that drives the TUI — Update/Cmd dispatch, ticks,
// rendering, and terminal lifecycle. This is module 3 of the self-built TUI
// stack (see docs/tui-architecture.md).
//
// The loop mirrors Bubble Tea's event loop (its tea.go), minus the cell-buffer
// renderer: messages arrive from the input reader and from
// commands, special messages (QuitMsg/SuspendMsg/BatchMsg/sequenceMsg/
// ScreenSizeMsg) are handled internally, everything else goes
// to model.Update. After every Update the view is rendered through
// Screen.Render (raw passthrough; skipped when content and cursor are
// unchanged). Terminal cleanup (alt screen exit + raw mode restore) happens
// in Run's defer, so panics and errors always restore the terminal.

import (
	"fmt"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alayacore/alayacore/internal/adapters/terminal/screen"

	"github.com/alayacore/alayacore/internal/adapters/terminal/termio"
)

// Msg contains data from the result of an I/O operation. Messages trigger the
// update function.
//
// Msg is a sealed interface: only types in this package that declare isMsg can
// be a message. That is deliberate — after the input refactor the loop carries
// only input events and asynchronous facts, and a value a component reports is
// a Result (see result.go), not a message. Sealing means an unhandled message is
// a compile-time impossibility rather than a silent drop in Update's default.
type Msg interface{ isMsg() }

// Cmd is an I/O operation that returns a message when it's complete. If
// it's nil it's considered a no-op.
type Cmd func() Msg

// Model contains the program's state as well as its core functions.
type Model interface {
	// Init is the first function that will be called. It returns an
	// optional initial command.
	Init() Cmd

	// Update is called when a message is received.
	Update(Msg) (Model, Cmd)

	// View renders the program's UI after every Update.
	View() View
}

// View represents the terminal view rendered after each Update.
type View struct {
	// Content is the screen content of the view, written verbatim to the
	// terminal (raw passthrough mode).
	Content string

	// ScreenCursor, when not nil, shows the real terminal cursor at the given
	// position (X, Y are cell coordinates relative to the frame's top-left
	// corner). A visible real cursor is required for IME on-the-spot
	// preedit rendering and candidate-window anchoring.
	ScreenCursor *screen.Cursor

	// AltScreen puts the program in the alternate screen buffer.
	AltScreen bool

	// Raw is the passthrough mode used by this application: content is
	// written verbatim so the terminal soft-wraps it natively.
	Raw bool

	// FullScreen marks content that soft-wraps to exactly the screen
	// height (the viewport is padded with blank rows, every base row spans
	// the terminal width, and the live edge, the input box and the status
	// bar fill the remaining rows — the short CUP-anchored rows among them
	// are capped to the width rather than padded, see positionedRows). Such
	// frames can be rendered by overwriting without clearing the screen first (ED2) — the full-width rows cover any
	// previous content, eliminating the clear-then-redraw flicker. Views
	// that do not fill the screen (loading, errors) leave it false and
	// keep the clearing render path.
	FullScreen bool

	// ReportFocus enables focus reporting (FocusMsg/BlurMsg).
	ReportFocus bool
}

// NewView is a helper function to create a View with the given content.
func NewView(s string) View {
	return View{Content: s}
}

// Quit is a special command that tells the program to exit.
func Quit() Msg { return QuitMsg{} }

// QuitMsg signals that the program should quit.
type QuitMsg struct{}

// InputEndedMsg tells the model that the keyboard's reader has ended, so no
// keystroke will arrive again. It is not a request to quit: what the program
// does about it is the model's, and the loop keeps running until the model says
// otherwise. A model that wants to leave on this returns elm.Quit from it.
type InputEndedMsg struct{}

// SignalQuitMsg tells the model that a signal ended the program's input, and
// carries which one. The loop does not quit on it: a signal means the work in
// flight should stop, and stopping it is the session's to do, so the model is
// told and the loop keeps running until the session's terminal frame arrives —
// the same exit every other path takes. The signal is carried because the exit
// status reports it, and only the model can hand that to whoever reads it.
type SignalQuitMsg struct {
	Signal os.Signal
}

// Suspend is a special command that tells the program to suspend.
// The loop releases the terminal (exit alt screen, restore cooked mode),
// suspends the process group (Ctrl-Z), and re-acquires the terminal on
// SIGCONT — see exec.go / exec_unix.go.
func Suspend() Msg { return SuspendMsg{} }

// SuspendMsg signals the program should suspend.
type SuspendMsg struct{}

// ForceRepaintMsg is an internal message that asks the program to clear
// its frame caches (Program.lastView and Screen caches) and immediately
// repaint the current model. It is the modern equivalent of the old
// `\x1b[0m` content-suffix trick — that approach appended an "invisible"
// SGR reset to the frame content to force the Program/Screen identity
// checks to fail, which worked but caused two diff renders per Ctrl-R
// (one for adding the suffix, one for removing it on the next toggle).
//
// ForceRepaintCmd returns this message from a Cmd dispatched by the event
// loop, so the Program can clear caches and call render synchronously.
type ForceRepaintMsg struct{}

// ForceRepaintCmd returns a Cmd that, when dispatched by the event loop,
// clears the frame caches and forces a full repaint of the current view.
// Use it from a model when the view content has not changed but the
// underlying terminal state requires a redraw (Ctrl-R, terminal reset,
// garbage on screen, etc.).
func ForceRepaintCmd() Cmd {
	return func() Msg { return ForceRepaintMsg{} }
}

// BatchMsg is a message used to perform a bunch of commands concurrently.
type BatchMsg []Cmd

// Batch performs a bunch of commands concurrently with no ordering
// guarantees about the results.
func Batch(cmds ...Cmd) Cmd {
	return compactCmds[BatchMsg](cmds)
}

// sequenceMsg runs commands one at a time, in order.
type sequenceMsg []Cmd

// Sequence runs the given commands one at a time, in order.
func Sequence(cmds ...Cmd) Cmd {
	return compactCmds[sequenceMsg](cmds)
}

// compactCmds ignores nil commands and returns the most direct command
// possible (nil for none, the single command itself, or a batch/sequence).
func compactCmds[T interface {
	Msg
	~[]Cmd
}](cmds []Cmd) Cmd {
	var valid []Cmd
	for _, c := range cmds {
		if c != nil {
			valid = append(valid, c)
		}
	}
	switch len(valid) {
	case 0:
		return nil
	case 1:
		return valid[0]
	default:
		return func() Msg { return T(valid) }
	}
}

// Tick produces a command that fires once after the given duration.
func Tick(d time.Duration, fn func(time.Time) Msg) Cmd {
	t := time.NewTimer(d)
	return func() Msg {
		ts := <-t.C
		t.Stop()
		for len(t.C) > 0 {
			<-t.C
		}
		return fn(ts)
	}
}

// escSequenceTimeout is how long the input loop waits for more bytes after
// an incomplete escape sequence (e.g. a lone ESC) before resolving it. It is
// the loop's timer, not a function of one read: the loop keeps reading while a
// sequence is outstanding and starts this clock over on every byte, so it
// measures silence rather than the gap between two reads (program_keys.go →
// readKeys).
const escSequenceTimeout = 50 * time.Millisecond

// Program runs a Model.
type Program struct {
	tty    *termio.TTY
	parser *KeyParser
	screen *screen.Screen

	// msgs carries everything the loop acts on except the keyboard: command
	// results, ticks, resize reports, display writes. inputMsgs carries decoded
	// keyboard input alone, so the loop can prefer it (run). The split exists
	// because input is the highest-priority thing a TUI handles: while input and
	// everything else shared one channel, a burst of output could fill the buffer
	// and block the input loop's delivery, delaying a keystroke behind messages
	// nobody is waiting on. A program with no input source (every test that drives
	// the loop by hand) leaves inputMsgs nil, and a nil channel is simply never
	// ready.
	msgs      chan Msg
	inputMsgs chan Msg

	width, height int

	mu       sync.Mutex
	lastView *View // content/cursor of the last rendered frame

	// Input parking (program_keys.go): while the terminal is released — the
	// editor handoff, Ctrl-Z — the input loop parks so a foreground child gets
	// every keystroke, and no read of ours is left pending on the terminal.
	// inputPaused is the request; parkedCh is the loop's acknowledgement;
	// resumeCh wakes it again; inputStopped says the loop is gone for good, which
	// is what the teardown waits for before closing the terminal — and what the
	// event loop ends on, because a program whose only reader has stopped can
	// never be given another keystroke (run).
	keys         keySource
	inputPaused  atomic.Bool
	parkedCh     chan struct{}
	resumeCh     chan struct{}
	inputStopped chan struct{}
}

// Run starts the TUI program: opens the TTY, enters raw mode and the alt
// screen, drives the model, and restores the terminal before returning.
func Run(model Model) (Model, error) {
	tty, err := termio.Open()
	if err != nil {
		return model, err
	}
	if err = tty.MakeRaw(); err != nil {
		return model, fmt.Errorf("terminal: enter raw mode: %w", err)
	}
	// The input source is negotiated next: it is the step that decides whether
	// this program can read the keyboard at all, and nothing should be written
	// to the terminal before that is known.
	input, err := newKeyReader(tty)
	if err != nil {
		_ = tty.Restore()
		return model, err
	}

	p := &Program{
		tty:          tty,
		parser:       &KeyParser{},
		screen:       screen.New(tty.Out()),
		keys:         input,
		msgs:         make(chan Msg, 64),
		inputMsgs:    make(chan Msg, 64),
		parkedCh:     make(chan struct{}, 1),
		resumeCh:     make(chan struct{}, 1),
		inputStopped: make(chan struct{}),
	}
	p.width, p.height = p.screen.Size()

	if err := p.screen.Start(); err != nil {
		_ = tty.Restore()
		return model, err
	}

	// Restore the terminal on every exit path (including panics), then
	// release the file handles (they may be /dev/tty or CONIN$/CONOUT$
	// opened by OpenTTY — not the process's own stdin/stdout, which Close
	// leaves alone).
	defer func() {
		// Stop reading before anything else. The input loop is the only thing
		// that can hold a read on the terminal, and the teardown is about to
		// hand that terminal back: it writes the sequences that leave the
		// alternate screen, restores the console mode, and closes the file.
		// Closing a file waits in Go for a read still in flight on it — and a
		// console read waits for input — so skipping this step is how quitting
		// ends up waiting for a keystroke before the shell gets its prompt
		// back. See program_keys.go.
		p.stopKeys()
		_ = p.screen.Stop()
		_ = tty.Restore()
		_ = tty.Close()
	}()

	return p.run(model)
}

// run is the main loop, factored out so tests can drive the program with an
// injected message channel (Program{msgs: ch}).
//
//nolint:gocyclo // message dispatch over many Msg types; each case is a simple handler call
func (p *Program) run(model Model) (Model, error) {
	ctxDone := make(chan struct{})
	defer close(ctxDone)

	if p.keys != nil {
		// Input reader: the one place bytes become messages.
		go p.readKeys(ctxDone)
	}
	if p.tty != nil {
		// Signal watcher (quit, and the resize signal where one exists).
		go p.watchSignals(ctxDone)
	}

	// Initial command and first render.
	cmd := model.Init()
	if cmd != nil {
		go p.dispatch(cmd, ctxDone)
	}

	// Apply the initial window size BEFORE the first render: the first
	// frame (loading screen) is then sized to the real terminal instead of
	// the adapter's pre-TTY guess (adapter.go measures stdout, which may
	// not be the TTY Run opened).
	if p.tty != nil {
		var sizeCmd Cmd
		model, sizeCmd = model.Update(ScreenSizeMsg{Width: p.width, Height: p.height})
		if sizeCmd != nil {
			go p.dispatch(sizeCmd, ctxDone)
		}
	}
	p.render(model)

	// A local, not the field: once the reader has ended this stops selecting on
	// it, and nil-ing the field would take the one thing stopKeys waits for.
	inputStopped := p.inputStopped

	for {
		// Input first, without blocking: a keystroke must not wait behind a
		// backlog of output messages. Drain what is already queued, then wait
		// on both channels — inputMsgs is nil in a program with no input
		// source, and a nil channel is never ready, so this folds to the
		// plain msgs wait there.
		select {
		case msg, ok := <-p.inputMsgs:
			if !ok {
				return model, nil // a closed channel ends the loop
			}
			m, quit, err := p.handleMsg(model, msg, ctxDone)
			if quit || err != nil {
				return m, err
			}
			model = m
			continue
		default:
		}

		var msg Msg
		var ok bool
		select {
		case msg, ok = <-p.inputMsgs:
		case msg, ok = <-p.msgs:
		case <-inputStopped:
			// The reader is gone, which ends the input and not the program: a task
			// the user asked for may still be running. The model is told and decides
			// — see docs/tui.md#session-commands for who owns the exit.
			//
			// Dropping this case is what keeps the loop from spinning, since a closed
			// channel is ready forever and would win every round. The field stays:
			// stopKeys waits on it, and only this loop stops caring.
			inputStopped = nil
			m, quit, err := p.handleMsg(model, InputEndedMsg{}, ctxDone)
			if quit || err != nil {
				return m, err
			}
			model = m
			continue
		}
		if !ok {
			// A closed channel ends the loop, as `for range` did before the
			// input split. Without this a closed channel would deliver a zero
			// (nil) message forever: a busy loop in production, and a fatal
			// unknown message under test.
			return model, nil
		}
		m, quit, err := p.handleMsg(model, msg, ctxDone)
		if quit || err != nil {
			return m, err
		}
		model = m
	}
}

// handleMsg applies one message to the model. quit is true when the message
// ended the program (QuitMsg); err is non-nil when Update or View panicked.
//
// Factored out of run so that both of the loop's channels — input and
// everything else — go through exactly one dispatch.
func (p *Program) handleMsg(model Model, msg Msg, ctxDone <-chan struct{}) (m Model, quit bool, err error) {
	// One recover for the whole dispatch. A panic in Update and a panic in
	// View are the same failure — a programming error in the model — and both
	// are equally fatal to the frame the loop is building, so both are
	// reported the same way: as the error Run returns, which adapter.Start
	// prints after the terminal is back in cooked mode. Letting either
	// through would spray a Go stack over the terminal instead, which on a
	// slow line is a screenful of text nobody can read. It never resumes the
	// loop: a model that panics in View panics on every frame, so the error
	// ends the program.
	phase := "Update"
	defer func() {
		if r := recover(); r != nil {
			m, quit, err = model, false, fmt.Errorf("terminal: panic in %s: %v", phase, r)
		}
	}()
	// renderNow is the loop's only way into View, and it names the phase for
	// the recover above (a View panic reported as "panic in Update" would
	// point at the wrong half of the model).
	renderNow := func(model Model) {
		phase = "View"
		p.render(model)
	}

	switch msg := msg.(type) {
	case QuitMsg:
		return model, true, nil
	case SuspendMsg:
		// Ctrl-Z: release the terminal, stop the process group, and
		// re-acquire on SIGCONT (no-op without a real TTY).
		p.suspend()
		renderNow(model)
		return model, false, nil
	case execMsg:
		// Editor handoff: run the command in the foreground with the
		// terminal released, then re-acquire and repaint.
		p.exec(msg, ctxDone)
		renderNow(model)
		return model, false, nil
	case BatchMsg:
		go p.execBatch(msg, ctxDone)
		return model, false, nil
	case sequenceMsg:
		go p.execSequence(msg, ctxDone)
		return model, false, nil
	case ForceRepaintMsg:
		// Clear the frame caches so the next render is a full
		// clear+repaint instead of a no-op identity-skip. Replaces
		// the old `\x1b[0m` content-suffix trick — that approach
		// made the view bytes differ to defeat the same-content
		// check, which forced two diff renders per toggle. The
		// synchronous cache clear here triggers exactly one
		// clear+repaint and leaves the view content untouched.
		p.forceRepaint()
		renderNow(model)
		return model, false, nil
	case ScreenSizeMsg:
		p.width, p.height = msg.Width, msg.Height
		p.screen.Resize(msg.Width, msg.Height)

	case TickMsg:
		// The model's heartbeat is also where the terminal size is
		// re-read; see refreshSize.
		p.refreshSize()
	}

	next, cmd := model.Update(msg)
	if cmd != nil {
		go p.dispatch(cmd, ctxDone)
	}
	renderNow(next)
	return next, false, nil
}

// dispatch runs a command in a goroutine and delivers its result message.
func (p *Program) dispatch(cmd Cmd, ctxDone <-chan struct{}) {
	msg := cmd()
	if msg == nil {
		return
	}
	select {
	case p.msgs <- msg:
	case <-ctxDone:
	}
}

// execBatch runs a batch of commands concurrently.
func (p *Program) execBatch(cmds BatchMsg, ctxDone <-chan struct{}) {
	var wg sync.WaitGroup
	for _, cmd := range cmds {
		if cmd == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.execOne(cmd, ctxDone)
		}()
	}
	wg.Wait()
}

// execSequence runs commands one at a time, in order.
func (p *Program) execSequence(cmds sequenceMsg, ctxDone <-chan struct{}) {
	for _, cmd := range cmds {
		if cmd == nil {
			continue
		}
		msg := cmd()
		switch msg := msg.(type) {
		case BatchMsg:
			p.execBatch(msg, ctxDone)
		case sequenceMsg:
			p.execSequence(msg, ctxDone)
		default:
			if msg != nil {
				select {
				case p.msgs <- msg:
				case <-ctxDone:
					return
				}
			}
		}
	}
}

// execOne runs a single command and delivers its result.
func (p *Program) execOne(cmd Cmd, ctxDone <-chan struct{}) {
	msg := cmd()
	if msg == nil {
		return
	}
	select {
	case p.msgs <- msg:
	case <-ctxDone:
	}
}

// suspend suspends the program (Ctrl-Z): release the terminal, stop the
// process group, and re-acquire on SIGCONT. Without a real TTY (tests) it
// is a no-op — there is nothing to release and SIGTSTP would stop the test
// runner.
func (p *Program) suspend() {
	if p.tty == nil {
		return
	}
	if err := p.releaseTerminal(); err != nil {
		return
	}
	suspendProcess()
	_ = p.acquireTerminal()
}

// watchSignals handles SIGINT/SIGTERM (quit) and SIGWINCH (resize) — the
// platform signal sets live in signals_unix.go / signals_windows.go.
func (p *Program) watchSignals(ctxDone <-chan struct{}) {
	sig := p.signalChannel()
	defer signal.Stop(sig)
	for {
		select {
		case <-ctxDone:
			return
		case s := <-sig:
			if s == p.resizeSignal() {
				// Only the event is handled here; p.width/p.height belong to
				// the loop (see run, case ScreenSizeMsg). Writing them from
				// this goroutine would put a second, unsynchronized writer on
				// the values Program.refreshSize compares against — and a
				// stale compare is how one resize ends up sending two
				// ScreenSizeMsg, each forcing a full repaint.
				w, h := p.screen.Size()
				select {
				case p.msgs <- ScreenSizeMsg{Width: w, Height: h}:
				case <-ctxDone:
					return
				}
				continue
			}
			// Told, not told to leave: quitting here would take the session
			// with it before the task in flight could be stopped or written
			// down. See SignalQuitMsg.
			select {
			case p.msgs <- SignalQuitMsg{Signal: s}:
			case <-ctxDone:
				return
			}
		}
	}
}

// refreshSize re-reads the terminal size and queues a ScreenSizeMsg when it
// changed. It runs from the model's tick (see run), which makes it the resize
// source on platforms with no resize signal: Windows has none at all
// (signals_windows.go → resizeSignal returns nil, and a pseudo console does not
// deliver one either), so without this the layout keeps the size measured at
// startup for the whole session, however much the window is dragged.
//
// It is also a safety net where SIGWINCH exists: that path is
// watchSignals' business, and both converge here on the same two facts
// (p.width/p.height and the screen caches), so a missed signal costs one frame
// rather than the rest of the session.
//
// The send is non-blocking because the caller is the loop that drains p.msgs:
// a full buffer would otherwise deadlock the program against itself. On a drop
// the tracked size is deliberately left alone, so the next tick still sees a
// difference and retries. Leaving it updated would swallow the change with no
// ScreenSizeMsg and no cache clear, and the display would keep laying out the
// old width forever.
//
// The cost is measured rather than assumed: about 200ns and zero allocations
// per quiet tick, ioctl included (BenchmarkRefreshSizeUnchanged, against a real
// pty — program_resize_cost_bench_test.go). At a 250ms tick that is roughly 1µs
// of CPU per second of running the UI. Which is why this is not hidden behind an
// "only where there is no resize signal" branch: the branch would save a
// rounding error and add a second path through the same state.
func (p *Program) refreshSize() {
	w, h := p.screen.Size()
	if w == p.width && h == p.height {
		return
	}
	select {
	case p.msgs <- ScreenSizeMsg{Width: w, Height: h}:
		p.width, p.height = w, h
	default:
	}
}

// render renders the given model's view. It is a no-op when the content and
// cursor are unchanged since the last frame.
func (p *Program) render(model Model) {
	v := model.View()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastView != nil &&
		p.lastView.Content == v.Content &&
		screen.SameCursor(p.lastView.ScreenCursor, v.ScreenCursor) &&
		p.lastView.AltScreen == v.AltScreen &&
		p.lastView.Raw == v.Raw &&
		p.lastView.FullScreen == v.FullScreen {
		return
	}
	_ = p.screen.Render(v.Content, v.ScreenCursor, v.FullScreen)
	last := v
	p.lastView = &last
}
