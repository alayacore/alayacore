package elm

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/adapters/terminal/keys"
	"github.com/alayacore/alayacore/internal/adapters/terminal/screen"
)

// fakeModel is a minimal Model for driving the event loop in tests.
type fakeModel struct {
	initCmd Cmd
	updates []Msg
	views   []string
	panicOn any
}

func (m *fakeModel) Init() Cmd { return m.initCmd }

func (m *fakeModel) Update(msg Msg) (Model, Cmd) {
	m.updates = append(m.updates, msg)
	if m.panicOn != nil {
		if _, isQuit := msg.(QuitMsg); !isQuit && msgType(msg) == msgType(m.panicOn) {
			panic("boom")
		}
	}
	return m, nil
}

func (m *fakeModel) View() View {
	m.views = append(m.views, "frame")
	return NewView(strings.Join(m.views, "\n"))
}

// msgType returns a comparable type identifier for a message.
func msgType(v any) string { return fmt.Sprintf("%T", v) }

// newTestProgram builds a Program with an injected message channel and a
// buffer-backed screen.
func newTestProgram(msgs chan Msg) (*Program, *bytes.Buffer) {
	var buf bytes.Buffer
	return &Program{
		msgs:   msgs,
		screen: screen.New(&buf),
	}, &buf
}

// backlogMsg is an output message with no special handling: it exists to fill
// the loop's general channel so a priority test has something to be ahead of.
type backlogMsg struct{ seq int }

// TestInputIsDrainedBeforeOutputBacklog pins the reason input has its own
// channel: a keystroke must not wait behind messages nobody is waiting on. A
// backlog is queued on the general channel first, then a key on the input
// channel; if the loop did not prefer input, the key would be delivered last.
func TestInputIsDrainedBeforeOutputBacklog(t *testing.T) {
	const backlog = 8
	msgs := make(chan Msg, backlog+1)
	inputMsgs := make(chan Msg, 1)
	p, _ := newTestProgram(msgs)
	p.inputMsgs = inputMsgs
	m := &fakeModel{}

	for i := 0; i < backlog; i++ {
		msgs <- backlogMsg{seq: i}
	}
	inputMsgs <- KeyPressMsg(keys.Key{Code: 'j'})
	msgs <- QuitMsg{}

	if _, err := p.run(m); err != nil {
		t.Fatal(err)
	}

	if len(m.updates) != backlog+1 {
		t.Fatalf("the loop processed %d messages, want %d: %#v", len(m.updates), backlog+1, m.updates)
	}
	if _, ok := m.updates[0].(KeyPressMsg); !ok {
		t.Fatalf("update[0] = %T, want the KeyPressMsg: input arrived behind the output backlog", m.updates[0])
	}
}

// handoverModel records the messages the loop delivers and quits on QuitMsg. It
// reports on a channel rather than by filling a slice, because the loop is still
// writing the model while a test would be reading it.
type handoverModel struct{ got chan Msg }

func (m *handoverModel) Init() Cmd { return nil }

func (m *handoverModel) Update(msg Msg) (Model, Cmd) {
	select {
	case m.got <- msg:
	default: // a model that is not being watched yet still works
	}
	if _, quit := msg.(QuitMsg); quit {
		return m, Quit
	}
	return m, nil
}

func (m *handoverModel) View() View { return NewView("frame") }

// TestProgramHandsOverWhenItsInputSourceEnds pins what the loop does when the
// keyboard's reader is gone for good. A read ends with an error for one reason —
// the terminal is no longer there; in raw mode Ctrl-D is a byte, not EOF — and no
// input can ever arrive again. That ends the input, not the program: a task the
// user asked for may still be running, and it is work that can finish, so the
// loop tells the model and keeps going rather than deciding here. Leaving on the
// reader was the old behavior, and it discarded that work — see
// docs/tui.md#session-commands for who owns the exit.
func TestProgramHandsOverWhenItsInputSourceEnds(t *testing.T) {
	msgs := make(chan Msg, 1)
	p, _ := newTestProgram(msgs)
	input := newFakeKeys()
	close(input.tokens) // the next read is io.EOF, the way a terminal that is gone reads
	p.keys, p.parser, p.inputStopped = input, &KeyParser{}, make(chan struct{})
	got := make(chan Msg, 4)
	m := &handoverModel{got: got}

	done := make(chan error, 1)
	go func() {
		_, err := p.run(m)
		done <- err
	}()

	// The model is told, and the loop is still there to act on it.
	select {
	case msg := <-got:
		if _, ok := msg.(InputEndedMsg); !ok {
			t.Fatalf("first message = %T, want InputEndedMsg", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the loop never told the model its input had ended")
	}
	select {
	case err := <-done:
		t.Fatalf("the loop left when its input ended (err=%v) — the session decides when the work is done", err)
	case <-time.After(200 * time.Millisecond):
	}

	// It leaves when the model says so, which is how the session's terminal frame
	// ends it.
	msgs <- QuitMsg{}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the loop did not leave when the model quit")
	}
}

// TestProgramExitsWhenMsgsCloses pins the graceful exit the input split must not
// have removed: a closed channel ends the loop, instead of delivering a zero
// (nil) message forever — a busy loop in production, a fatal unknown message
// under test.
func TestProgramExitsWhenMsgsCloses(t *testing.T) {
	msgs := make(chan Msg, 1)
	p, _ := newTestProgram(msgs)
	m := &fakeModel{}

	done := make(chan error, 1)
	go func() {
		_, err := p.run(m)
		done <- err
	}()
	close(msgs)

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return when its message channel closed")
	}
}

// TestProgramUpdateAndQuit verifies messages reach Update and QuitMsg ends the
// loop.
func TestProgramUpdateAndQuit(t *testing.T) {
	msgs := make(chan Msg, 4)
	p, _ := newTestProgram(msgs)
	m := &fakeModel{}

	go func() {
		msgs <- KeyPressMsg(keys.Key{Code: 'j'})
		msgs <- ScreenSizeMsg{Width: 100, Height: 40}
		msgs <- QuitMsg{}
	}()

	if _, err := p.run(m); err != nil {
		t.Fatal(err)
	}

	if len(m.updates) != 2 {
		t.Fatalf("expected 2 updates, got %d: %#v", len(m.updates), m.updates)
	}
	if _, ok := m.updates[0].(KeyPressMsg); !ok {
		t.Errorf("update[0] = %T, want KeyPressMsg", m.updates[0])
	}
	ws, ok := m.updates[1].(ScreenSizeMsg)
	if !ok || ws.Width != 100 || ws.Height != 40 {
		t.Errorf("update[1] = %#v, want ScreenSizeMsg{100,40}", m.updates[1])
	}
}

// TestProgramCmdResult verifies a command returned by Update is dispatched
// and its result message is fed back into Update.
func TestProgramCmdResult(t *testing.T) {
	msgs := make(chan Msg, 4)
	p, _ := newTestProgram(msgs)
	m := &cmdModel{resultCh: make(chan int, 1)}

	done := make(chan error, 1)
	go func() { _, err := p.run(m); done <- err }()

	msgs <- cmdTrigger{}
	select {
	case result := <-m.resultCh:
		if result != 42 {
			t.Errorf("cmd result = %d, want 42", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cmd result not delivered within 2s")
	}
	msgs <- QuitMsg{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type cmdTrigger struct{}

type cmdResultMsg int

// cmdModel returns a command from Update that delivers a cmdResultMsg.
type cmdModel struct {
	result   int
	resultCh chan int
}

func (m *cmdModel) Init() Cmd { return nil }

func (m *cmdModel) Update(msg Msg) (Model, Cmd) {
	switch msg := msg.(type) {
	case cmdTrigger:
		return m, func() Msg { return cmdResultMsg(42) }
	case cmdResultMsg:
		m.result = int(msg)
		m.resultCh <- m.result
		return m, nil
	}
	return m, nil
}

func (m *cmdModel) View() View { return NewView("v") }

// TestProgramBatchSequence verifies Batch and Sequence command execution.
func TestProgramBatchSequence(t *testing.T) {
	msgs := make(chan Msg, 8)
	p, _ := newTestProgram(msgs)

	var mu sync.Mutex
	var order []string
	ran := make(chan string, 8)

	run := func(name string) Msg {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
		ran <- name
		return batchResult{name}
	}

	batchCmd := Batch(
		func() Msg { return run("b1") },
		func() Msg { return run("b2") },
	)
	seqCmd := Sequence(
		func() Msg { return run("s1") },
		func() Msg { return run("s2") },
	)

	m := &cmdMapModel{cmds: map[string]Cmd{"batch": batchCmd, "seq": seqCmd}}

	done := make(chan error, 1)
	go func() { _, err := p.run(m); done <- err }()

	msgs <- cmdTrigger{} // batch
	for i := 0; i < 2; i++ {
		<-ran
	}
	msgs <- seqTrigger{} // sequence
	for i := 0; i < 2; i++ {
		<-ran
	}
	msgs <- QuitMsg{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if len(order) != 4 {
		t.Fatalf("expected 4 command executions, got %d: %v", len(order), order)
	}
	got := map[string]bool{}
	for _, o := range order {
		got[o] = true
	}
	for _, want := range []string{"b1", "b2", "s1", "s2"} {
		if !got[want] {
			t.Errorf("command %q never ran: %v", want, order)
		}
	}
	// Sequence must run in order (s1 before s2).
	si, sj := -1, -1
	for i, o := range order {
		if o == "s1" {
			si = i
		}
		if o == "s2" {
			sj = i
		}
	}
	if si == -1 || sj == -1 || si > sj {
		t.Errorf("sequence not in order: %v", order)
	}
}

type batchResult struct{ name string }
type seqResult struct{}
type seqTrigger struct{}

// cmdMapModel dispatches commands by trigger type.
type cmdMapModel struct {
	cmds map[string]Cmd
}

func (m *cmdMapModel) Init() Cmd { return nil }

func (m *cmdMapModel) Update(msg Msg) (Model, Cmd) {
	switch msg.(type) {
	case cmdTrigger:
		return m, m.cmds["batch"]
	case seqTrigger:
		return m, m.cmds["seq"]
	case batchResult, seqResult:
		return m, nil
	}
	return m, nil
}

func (m *cmdMapModel) View() View { return NewView("v") }

// TestProgramTick verifies Tick delivers a message after the duration.
func TestProgramTick(t *testing.T) {
	msgs := make(chan Msg, 4)
	p, _ := newTestProgram(msgs)

	m := &tickModel{}
	m.mu.Lock()
	m.ticked = 0
	m.mu.Unlock()

	done := make(chan error, 1)
	go func() { _, err := p.run(m); done <- err }()

	start := time.Now()
	msgs <- tickTrigger{}
	if err := waitFor(t, func() bool { return m.tickedCount() > 0 }); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	msgs <- QuitMsg{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if elapsed < 20*time.Millisecond {
		t.Errorf("tick fired too early: %v", elapsed)
	}
}

type tickTrigger struct{}
type tickDone struct{}

type tickModel struct {
	mu     sync.Mutex
	ticked int
}

func (m *tickModel) tickedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ticked
}

func (m *tickModel) Init() Cmd { return nil }

func (m *tickModel) Update(msg Msg) (Model, Cmd) {
	switch msg.(type) {
	case tickTrigger:
		return m, Tick(30*time.Millisecond, func(_ time.Time) Msg { return tickDone{} })
	case tickDone:
		m.mu.Lock()
		m.ticked++
		m.mu.Unlock()
		return m, nil
	}
	return m, nil
}

func (m *tickModel) View() View { return NewView("v") }

// waitFor polls cond until it is true or times out.
func waitFor(t *testing.T, cond func() bool) error {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fmt.Errorf("condition not met within 2s")
}

// TestProgramRender verifies the loop renders the model's view.
func TestProgramRender(t *testing.T) {
	msgs := make(chan Msg, 4)
	p, buf := newTestProgram(msgs)
	m := &fakeModel{}

	go func() {
		msgs <- KeyPressMsg(keys.Key{Code: 'j'})
		msgs <- QuitMsg{}
	}()

	if _, err := p.run(m); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(buf.String(), "frame") {
		t.Errorf("expected rendered frame in output, got %q", buf.String())
	}
}

// TestProgramPanicRecovery verifies a panic in Update returns an error
// instead of crashing the process.
func TestProgramPanicRecovery(t *testing.T) {
	msgs := make(chan Msg, 4)
	p, _ := newTestProgram(msgs)

	m := &fakeModel{panicOn: panicMsg{}}

	go func() {
		msgs <- panicMsg{}
		msgs <- QuitMsg{}
	}()

	_, err := p.run(m)
	if err == nil {
		t.Fatal("expected error from panic, got nil")
	}
	if !strings.Contains(err.Error(), "panic in Update") {
		t.Errorf("unexpected error: %v", err)
	}
}

// panicViewModel panics in View, the other half of the model that handleMsg
// runs. Update keeps the receiver (a promoted fakeModel.Update would return the
// embedded model and View would then never be reached).
type panicViewModel struct{ fakeModel }

func (m *panicViewModel) Update(Msg) (Model, Cmd) { return m, nil }
func (m *panicViewModel) View() View              { panic("view boom") }

// TestProgramViewPanicRecovery verifies a panic in View is reported as an
// error too. It matters more than the Update case: View is arithmetic over
// whatever state the session put the UI in (a width it reported, a string it
// sent), so it is the half where a state nobody tested can reach a bad
// subtraction — and a panic there used to escape the loop entirely, killing the
// process with a Go stack instead of the one-line error adapter.Start prints.
func TestProgramViewPanicRecovery(t *testing.T) {
	msgs := make(chan Msg, 4)
	p, _ := newTestProgram(msgs)

	// handleMsg directly: run would panic on its own first render before the
	// loop ever delivered a message, which is a startup failure rather than
	// the per-frame path this covers.
	_, _, err := p.handleMsg(&panicViewModel{}, KeyPressMsg(keys.Key{Code: 'j'}), nil)
	if err == nil {
		t.Fatal("expected error from a panic in View, got nil")
	}
	if !strings.Contains(err.Error(), "panic in View") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestProgramSuspendNoTTYIsNoop verifies SuspendMsg does not end the loop
// and is handled internally (never delivered to Update). Without a real TTY
// the suspend is a no-op — releaseTerminal would otherwise stop the test
// runner with SIGTSTP.
func TestProgramSuspendNoTTYIsNoop(t *testing.T) {
	msgs := make(chan Msg, 4)
	p, _ := newTestProgram(msgs)
	m := &fakeModel{}

	go func() {
		msgs <- SuspendMsg{}
		msgs <- KeyPressMsg(keys.Key{Code: 'j'})
		msgs <- QuitMsg{}
	}()

	if _, err := p.run(m); err != nil {
		t.Fatal(err)
	}
	// SuspendMsg is handled internally and not delivered to Update.
	if len(m.updates) != 1 {
		t.Errorf("expected 1 update (key only), got %d: %#v", len(m.updates), m.updates)
	}
}
