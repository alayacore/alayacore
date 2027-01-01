package terseio

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/alayacore/alayacore/internal/app"
	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// answerOutput implements io.Writer. It parses frames, buffers the
// text of the CURRENT assistant message (dropping earlier messages when a
// new history ID starts), and prints it to stdout exactly once when the
// task completes — but only if the final message actually contains text
// (reasoning-only or tool-call-only final messages produce empty stdout).
// Everything else — reasoning, tool calls/results, prompts, media — is
// suppressed; errors, notifications, and informative command results go
// to stderr so stdout stays a pure answer channel.
//
// stderr and the exit code answer two different questions, and the split matters:
// stdout/exit code say what this invocation produced, stderr says what the
// session and its configuration had to report along the way. A startup diagnostic
// (a rejected model block beside a usable one, a theme that does not parse, an
// MCP server that could not connect) belongs to the second and not the first; see
// applySystemMsg.
//
// Concurrency: frames arrive on one goroutine — the session's writeLoop — and
// that is not what the mutex is for. Two others reach this struct while a write
// is still running: the adapter, because the terminal frame is marked inside the
// write that carries it, so Closed wakes and FlushFinal has to wait; and the MCP
// auth flow, which reports from its own goroutine through diagnostic. One mutex
// covers everything below it, which is why none of these fields is atomic.
type answerOutput struct {
	stdout io.Writer
	stderr io.Writer

	mu  sync.Mutex // protects every field below it
	dec wire.Decoder

	// inProgress tracks the task system-message state. The final text is
	// flushed on the true→false edge.
	inProgress bool
	// taskStarted records that the session has accepted a task (its first task
	// SM with in-progress true). It is the line between a diagnostic and a
	// failure: see applySystemMsg.
	taskStarted bool
	// hasError is set on any SM error; drives the exit code.
	hasError bool
	// errorClosed guards errorCh: the flag is what keeps the second error from
	// closing a channel the first one already closed.
	errorClosed bool
	errorCh     chan struct{}

	finalText    strings.Builder
	finalTextID  string
	finalFlushed bool

	// lastMsgHasText reports whether the CURRENT (i.e. last) assistant
	// message contains text. It is set on every AX/Ax frame and reset on every
	// UF (tool result) — tool results always close the message group, so the
	// next AX/AF frame starts a new message. On flush,
	// an empty value means the final message had no text (e.g. reasoning-
	// only) and the stale buffer from an earlier message must NOT print.
	lastMsgHasText bool

	// closed is marked when the session's terminal frame arrives (SM
	// "session", state "closed"). The adapter's Start waits on it instead of
	// holding a session handle: the frame is the session's own announcement,
	// and it is written after everything else, so nothing has to be inferred
	// from a stream ending.
	closed *app.Latch

	// MCP hooks, injected by the adapter. mcpAuthRequired starts the
	// automatic OAuth flow for a server; onMCPConnected stops a flow whose
	// server connected by another path; onMCPDone stops every flow when MCP
	// init settles. They are invoked from inside handleSystemFrame (under
	// mu), so they must not block: mcpauth.Flow's methods only do
	// bookkeeping and hand off to their own goroutines.
	mcpAuthRequired func(server, url string)
	onMCPConnected  func(server string)
	onMCPDone       func()
}

func newAnswerOutput(stdout, stderr io.Writer) *answerOutput {
	return &answerOutput{
		stdout:  stdout,
		stderr:  stderr,
		errorCh: make(chan struct{}),
		closed:  app.NewLatch(),
	}
}

// Closed returns a channel closed once the session's terminal frame has been
// parsed.
func (o *answerOutput) Closed() <-chan struct{} { return o.closed.Done() }

// diagnostic writes a fully formatted progress line to stderr under the
// output lock, so the MCP auth goroutine and the frame parser cannot
// interleave a line.
//
// It is handed to mcpauth.New rather than called here: the flow reports from
// its own goroutine, and this is the one place that goroutine writes.
func (o *answerOutput) diagnostic(format string, args ...any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fmt.Fprintf(o.stderr, format, args...)
}

// Write parses and buffers complete frames from p.
func (o *answerOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	o.dec.Feed(p)
	fatal := o.processBufferLocked()
	if fatal != nil {
		// The stream is finished. Say so on stderr under the lock (as diagnostic
		// does), then hand the error back so the session stops writing.
		fmt.Fprintf(o.stderr, "[error: %v]\n", fatal)
	}
	o.mu.Unlock()
	if fatal != nil {
		return 0, fatal
	}
	return len(p), nil
}

// ErrorChannel returns a channel that is closed when a TagSystemMsg of
// type "error" is received. It can be used in a select to react to errors
// without a dedicated goroutine.
func (o *answerOutput) ErrorChannel() <-chan struct{} {
	return o.errorCh
}

// HasError returns true if any TagSystemMsg with type "error" was ever received.
func (o *answerOutput) HasError() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.hasError
}

// FlushFinal prints the buffered final answer to stdout, at most once.
// Thread-safe: takes the mutex, so it is safe from the adapter goroutine
// after the session's terminal frame and from any other caller. No-op after an
// error (the buffer is discarded), if already flushed, or if the final message
// contained no text (the buffer then holds stale text from an earlier
// intermediate message — printing it would be wrong).
func (o *answerOutput) FlushFinal() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.flushFinalLocked()
}

// flushFinalLocked is the mutex-free core of FlushFinal. Must be called
// with o.mu held — e.g. from handleSystemFrame, which runs inside
// processBufferLocked under the mutex (taking the mutex there would deadlock).
func (o *answerOutput) flushFinalLocked() {
	if o.finalFlushed {
		return
	}
	o.finalFlushed = true
	if !o.lastMsgHasText {
		return
	}
	text := o.finalText.String()
	if text != "" {
		fmt.Fprintln(o.stdout, text)
	}
}

// discardFinalLocked drops any buffered text so a partial answer is never
// printed after an error. Must be called under the mutex.
func (o *answerOutput) discardFinalLocked() {
	o.finalTextID = ""
	o.finalText.Reset()
	o.finalFlushed = true
}

// processBufferLocked handles every complete frame in the decoder and returns the error
// that finished the stream, if any. Must be called with o.mu held.
func (o *answerOutput) processBufferLocked() error {
	for {
		tag, value, err := o.dec.Next()
		if err != nil {
			if errors.Is(err, wire.ErrIncomplete) {
				return nil
			}
			return err
		}
		o.handleTag(tag, value)
	}
}

func (o *answerOutput) handleTag(tag, value string) {
	switch tag {
	case wire.TagAssistantXDelta:
		if d, ok := protocol.DecodeContent(value); ok && d.Type == protocol.TypeText {
			o.lastMsgHasText = true
			o.bufferFinalTextLocked(d.ID, d.Text)
		}

	case wire.TagAssistantX:
		// Delta mode: AX carries empty content (already streamed via Ax);
		// --no-delta: AX carries the full text. Buffering both is safe.
		if d, ok := protocol.DecodeContent(value); ok && d.Type == protocol.TypeText {
			o.lastMsgHasText = true
			o.bufferFinalTextLocked(d.ID, d.Text)
		}

	case wire.TagAssistantFDelta, wire.TagAssistantF,
		wire.TagUserFDelta, wire.TagUserX:
		// Reasoning (AX with type "reasoning"), tool calls, and user
		// content are never part of the final answer. Suppressed.

	case wire.TagUserF:
		// A tool result closes the current assistant message group: the
		// next AX/AF frame belongs to a new message. Resetting here
		// ensures a final message without text (e.g. reasoning-only)
		// never flushes the previous message's intermediate text.
		o.lastMsgHasText = false

	case wire.TagSystemMsg:
		o.handleSystemFrame(value)

	case wire.TagCommandOut:
		o.handleCommandOut(value)

	default:
		// tool-confirm and anything else: suppressed. tool-confirm can
		// never arrive: --tool-confirm is rejected at startup (main.go).
	}
}

// handleCommandOut processes a CO (Command Output) frame — the reply to a
// CI the adapter sent (stdin starting with ":").
//
// Errors are rendered to stderr and drive the exit code: a failed command
// IS a failure signal in scripting mode (unlike plainio, where command
// errors are normal interaction and never affect the exit code).
//
// Successful results render human-readable feedback for informative
// commands (save, fork, ...) and stay silent for self-evident or async
// ones (cancel, continue, summarize, ...) — for async task commands the
// real feedback is the final answer flushed on the task SM. The command
// name is correlated from the CI the adapter sent (CO carries only the ID).
func (o *answerOutput) handleCommandOut(value string) {
	var msg protocol.CmdResultMsg
	if err := json.Unmarshal([]byte(value), &msg); err != nil {
		return
	}
	if msg.IsError {
		var errObj protocol.CmdError
		if json.Unmarshal(msg.Result, &errObj) == nil && errObj.Text != "" {
			fmt.Fprintf(o.stderr, "[error: %s]\n", errObj.Text)
			o.hasError = true
			if !o.errorClosed {
				o.errorClosed = true
				close(o.errorCh)
			}
		}
		return
	}
	name, _ := terseCommands.Name(msg.CommandID)
	text := commands.RenderResult(name, msg.Result)
	if text != "" {
		fmt.Fprintf(o.stderr, "[%s]\n", text)
	}
}

// bufferFinalTextLocked accumulates the current assistant text message. A new
// history ID means a new message — the previous one was intermediate
// (e.g. "I'll check that..."), so it is dropped: only the LAST text
// message survives. Must be called under the mutex.
func (o *answerOutput) bufferFinalTextLocked(id, content string) {
	if id == "" {
		return
	}
	if o.finalTextID != id {
		o.finalTextID = id
		o.finalText.Reset()
	}
	o.finalText.WriteString(content)
}

// handleSystemFrame processes a TagSystemMsg frame.
//   - error: rendered to stderr. Once a task has been accepted the buffered
//     answer is discarded (a partial answer is never printed) and the exit
//     code machinery is triggered; before that the error is a startup
//     diagnostic and does neither.
//   - notice: rendered to stderr (diagnostics must not pollute stdout).
//   - task: on the in-progress true→false edge, the final answer is flushed.
//
// The payload is decoded by protocol as the type its envelope names, so this
// adapter holds no copy of an SM shape: a field renamed on the session's side is
// a compile error in the case below rather than a zero value that silently
// changes what terseio prints or how it exits.
func (o *answerOutput) handleSystemFrame(value string) {
	env, err := protocol.ParseSystemMsg(value)
	if err != nil {
		return
	}
	msg, derr := protocol.DecodeSystemMsg(env)
	if derr != nil {
		return
	}
	o.applySystemMsg(msg)
}

// applySystemMsg renders one decoded system message.
//
// A nil msg is a type this build does not know, which is not a failure: the SM
// vocabulary grows without breaking readers. The types with nothing for a
// stdout-is-only-the-answer adapter (model, theme, reasoning, tool-confirm-request, …)
// fall through the same way.
func (o *answerOutput) applySystemMsg(msg protocol.SystemMsg) {
	switch m := msg.(type) {
	case protocol.ErrorMsg:
		fmt.Fprintf(o.stderr, "[error: %s]\n", m.Text)

		// An error before the session has accepted a task is a diagnostic about
		// the machine, not a verdict on this run: a block in model.conf that was
		// rejected beside a usable one, a theme file that does not parse, an MCP
		// server that could not connect. It is reported — stderr is the
		// diagnostic channel — and only that.
		//
		// Failing the invocation over it would make a successful question look
		// like a broken script: stdout empty, exit code 1, the answer thrown away
		// by the same discard that exists so a half-streamed answer is never
		// mistaken for a finished one. A configuration that cannot run at all
		// never gets this far — it fails at startup with exit code 1 — so
		// reaching a task means a usable session was built, and what it produced
		// is what this process produced.
		if !o.taskStarted {
			return
		}

		o.hasError = true
		// Never print a partial answer after an error.
		o.discardFinalLocked()
		if !o.errorClosed {
			o.errorClosed = true
			close(o.errorCh)
		}

	case protocol.NoticeMsg:
		fmt.Fprintf(o.stderr, "[%s]\n", m.Text)

	case protocol.SteeringMsg:
		if m.Text == "" {
			return
		}
		if m.Phase == protocol.SteeringRefused {
			fmt.Fprintf(o.stderr, "[error: %s]\n", m.Text)
		} else {
			fmt.Fprintf(o.stderr, "[%s]\n", m.Text)
		}

	case protocol.TaskMsg:
		if m.InProgress {
			// From here on every SM error is this run's: the task exists, so a
			// failure in it is a failure of the answer stdout would carry.
			o.taskStarted = true
		}
		if o.inProgress && !m.InProgress {
			// Task finished: print the final answer. Called under o.mu
			// (inside processBufferLocked), so use the locked core directly.
			o.flushFinalLocked()
		}
		o.inProgress = m.InProgress

	case protocol.MCPMsg:
		o.handleSystemMCP(m)

	case protocol.SessionMsg:
		// The session's terminal frame: everything the session had to say has
		// been written, so this is where the adapter stops waiting and leaves.
		// "ready" is deliberately not interpreted — nothing here waits for
		// readiness any more (a prompt sent too early is held by the session).
		if m.State == protocol.SessionStateClosed {
			o.closed.Mark()
		}
	}
}

// handleSystemMCP processes an "mcp" system message — MCP init progress.
// Progress goes to stderr (stdout stays a pure answer channel);
// "auth-required" starts the adapter-injected automatic OAuth flow, and
// "connected"/"done" stop flows that are no longer needed.
func (o *answerOutput) handleSystemMCP(m protocol.MCPMsg) {
	switch m.Status {
	case protocol.MCPStatusConnecting:
		o.mcpStatus("connecting %q", m.Server)
	case protocol.MCPStatusConnected:
		o.mcpStatus("connected %q", m.Server)
		if o.onMCPConnected != nil {
			o.onMCPConnected(m.Server)
		}
	case protocol.MCPStatusFailed:
		o.mcpStatus("failed %q: %s", m.Server, m.Text)
	case protocol.MCPStatusAuthRequired:
		o.mcpStatus("server %q requires authorization", m.Server)
		if o.mcpAuthRequired != nil {
			o.mcpAuthRequired(m.Server, m.URL)
		}
	case protocol.MCPStatusAuthRunning:
		o.mcpStatus("waiting for authorization for %q…", m.Server)
	case protocol.MCPStatusDone:
		// Natural completion, or :mcp-skip — stop any running flow.
		if o.onMCPDone != nil {
			o.onMCPDone()
		}
	}
}

// mcpStatus writes one MCP progress line to stderr. Called under o.mu
// (from handleSystemFrame).
func (o *answerOutput) mcpStatus(format string, args ...any) {
	fmt.Fprintf(o.stderr, "\n[mcp: "+format+"]\n", args...)
}
