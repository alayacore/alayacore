package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/tools/shell"
)

// ExecuteCommandInput is the input of the execute-command tool. It is exported
// because the terminal adapter formats a tool call from it.
type ExecuteCommandInput struct {
	Command string `json:"command" jsonschema:"required" jsonschema_desc:"Command to execute"`
	WorkDir string `json:"workdir" jsonschema_desc:"Directory to run the command in: absolute, or relative to the current working directory. Omit it to run in the current directory. Each call starts in the current directory again - this does not persist between calls."`
}

func NewExecuteCommandTool() llm.Tool {
	return llm.NewTool(
		"execute-command",
		// The description is the shell's syntax fragment and nothing else on
		// purpose: it is prompt prefix, so anything that varies with a startup
		// flag here would invalidate the provider's cache. The command timeout
		// is stated in the result of the command it stops — see timeoutSuffix.
		shell.Detect().PromptFragment,
	).
		WithSchema(llm.MustGenerateSchema(ExecuteCommandInput{})).
		WithExecute(llm.TypedExecute(executeCommand)).
		WithExecuteStreaming(llm.TypedExecuteStreaming(executeCommandStreaming)).
		Build()
}

// resolveWorkDir turns the workdir argument into the directory a command runs
// in.
//
// An empty argument means the process's own directory, which is what this tool
// did before the argument existed and what a command that names no directory
// must keep doing. A relative argument is resolved against that same directory,
// because that is how every other path-taking tool reads a path.
//
// The directory has to exist, and has to be one. Left to exec, a bad directory
// surfaces as a failed command carrying the shell's own complaint, which reads
// to the model as though the command ran and broke; checked here, it says what
// actually went wrong and the command never starts.
func resolveWorkDir(workDir string) (string, error) {
	if workDir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			// No answer for the working directory: let the child inherit
			// whatever the process itself has, which is what cmd.Dir = "" does.
			return "", nil
		}
		return cwd, nil
	}

	abs, err := filepath.Abs(workDir)
	if err != nil {
		return "", fmt.Errorf("workdir %q cannot be resolved: %w", workDir, err)
	}

	info, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("workdir %q does not exist", workDir)
		}
		return "", fmt.Errorf("workdir %q cannot be used: %w", workDir, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("workdir %q is not a directory", workDir)
	}
	return abs, nil
}

// runCommand builds and runs the shell command, writing stdout and stderr
// to the provided writers. dir is the working directory returned by
// resolveWorkDir. It returns the exit code and the error from cmd.Wait (nil on
// clean exit).
func runCommand(ctx context.Context, args ExecuteCommandInput, dir string, stdout, stderr io.Writer) (int, error) {
	// An empty command is a caller error, not a shell no-op. A model that sends
	// the wrong argument name — "cmd" for the required "command", say — would
	// otherwise run `bash -c ""`, get a cheerful "Command completed successfully
	// (no output)", and believe its command ran while nothing happened.
	if strings.TrimSpace(args.Command) == "" {
		return 0, fmt.Errorf("execute-command: the `command` argument is required (it was empty; an empty command is not run)")
	}

	detectedShell := shell.Detect()

	// Only wrap the context with a deadline when a timeout is configured;
	// 0 = no limit (commands run until they finish or the surrounding
	// context is canceled).
	execCtx := ctx
	if shell.DefaultCommandTimeout > 0 {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithTimeout(ctx, shell.DefaultCommandTimeout)
		defer cancel()
	}

	baseCmd := detectedShell.BuildCmd(detectedShell.ResolvedBinary(), args.Command)
	//nolint:gosec // G204: Command from user input is intentional
	cmd := exec.CommandContext(execCtx, baseCmd.Path, baseCmd.Args[1:]...)
	cmd.Dir = dir

	devNull, err := shell.OpenDevNull()
	if err != nil {
		return 0, fmt.Errorf("failed to open null device: %w", err)
	}
	defer devNull.Close()
	cmd.Stdin = devNull

	cmd.Stdout = stdout
	cmd.Stderr = stderr
	shell.SetDetachFlags(cmd)

	// job is this command's own process-tree handle (Windows only; nil on
	// Unix), captured by Cancel instead of looked up from a package global:
	// tool calls run concurrently, so a second execute-command starting while
	// this one is in flight must not become the job a cancel of this call
	// terminates. An atomic because exec's context watcher may call Cancel at
	// any moment after Start, including before the handle is stored.
	var job atomic.Pointer[shell.Job]
	cmd.Cancel = func() error {
		if j := job.Load(); j != nil {
			return j.Terminate()
		}
		if cmd.Process == nil {
			return nil
		}
		return shell.SignalProcessGroup(cmd.Process)
	}
	cmd.WaitDelay = 2 * time.Second

	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("failed to start command: %w", err)
	}

	if j := shell.AssignJob(cmd.Process); j != nil {
		job.Store(j)
		defer func() { _ = j.Close() }()
	}

	execErr := cmd.Wait()

	exitCode := shell.ExitCodeFromError(execErr)
	if exitCode == -1 && cmd.ProcessState != nil {
		exitCode = shell.ExitCodeFromProcessState(cmd.ProcessState)
	}

	// The command context — not exec.Cmd's error — is the authority on why the
	// child stopped. The per-call timeout is a deadline on execCtx, so a
	// timeout surfaces from cmd.Wait as a signal-kill error ("signal: killed"),
	// while execCtx.Err() is context.DeadlineExceeded. Classifying here, where
	// that context is in scope, is what lets a timeout be reported as one; a
	// caller holding only the parent ctx sees Err()==nil on the timeout path
	// and cannot tell a timeout from an outward kill.
	switch {
	case errors.Is(execCtx.Err(), context.DeadlineExceeded):
		execErr = fmt.Errorf("%w: %w", ErrTimeout, context.DeadlineExceeded)
	case errors.Is(execCtx.Err(), context.Canceled):
		execErr = fmt.Errorf("%w: %w", ErrCanceled, execCtx.Err())
	}

	return exitCode, execErr
}

func executeCommand(ctx context.Context, args ExecuteCommandInput) ([]llm.ContentPart, error) {
	dir, err := resolveWorkDir(args.WorkDir)
	if err != nil {
		return nil, err
	}

	stdout, stderr := newCapture(maxToolTextBytes), newCapture(maxToolTextBytes)
	defer stdout.Close()
	defer stderr.Close()

	exitCode, execErr := runCommand(ctx, args, dir, stdout, stderr)
	return handleCommandOutput(stdout, stderr, exitCode, execErr)
}

// ============================================================================
// Streaming execution (ephemeral Uf preview snapshots)
// ============================================================================

const (
	// previewTickInterval is the minimum interval between preview frames.
	previewTickInterval = 100 * time.Millisecond
	// maxPreviewLen caps each preview snapshot line length.
	maxPreviewLen = 4096
)

// lineSnapshot maintains a current-line preview snapshot from a byte
// stream, honoring '\n' (line completion) and '\r' (progress-bar rewrite,
// deferred so CRLF line endings are not mistaken for rewrites).
type lineSnapshot struct {
	tail      strings.Builder
	lastLine  string
	crPending bool
}

func (ls *lineSnapshot) write(p []byte) {
	for _, b := range p {
		switch b {
		case '\n':
			ls.lastLine = ls.tail.String()
			if len(ls.lastLine) > maxPreviewLen {
				ls.lastLine = truncateAtRuneBoundary(ls.lastLine, maxPreviewLen)
			}
			ls.tail.Reset()
			ls.crPending = false
		case '\r':
			ls.crPending = true
		default:
			if ls.crPending {
				ls.tail.Reset()
				ls.crPending = false
			}
			ls.tail.WriteByte(b)
		}
	}
	if ls.tail.Len() > maxPreviewLen {
		s := ls.tail.String()
		ls.tail.Reset()
		ls.tail.WriteString(truncateAtRuneBoundary(s, maxPreviewLen))
	}
}

// truncateAtRuneBoundary keeps the last maxLen bytes of s, adjusted to a
// UTF-8 rune boundary so the preview never ends on a broken character
// (e.g. progress-bar block glyphs █ split across the cut).
func truncateAtRuneBoundary(s string, maxLen int) string {
	cut := len(s) - maxLen
	for cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut++
	}
	return s[cut:]
}

// trimIncompleteTail returns s without a trailing partial character: the first
// bytes of a sequence whose remaining bytes have not arrived yet.
//
// "Not arrived yet" and "never will be UTF-8" are different questions, and
// utf8.FullRuneInString is the function that tells them apart — a short but so
// far well-formed sequence is not a full rune, while bytes that cannot continue
// a character however they go on are one. The first are held back, because the
// next read finishes them. The second are returned, because holding them would
// hold them forever. decodePrintable draws the same line on the input side.
func trimIncompleteTail(s string) string {
	for i := 1; i <= utf8.UTFMax && i <= len(s); i++ {
		if !utf8.RuneStart(s[len(s)-i]) {
			continue
		}
		if utf8.FullRuneInString(s[len(s)-i:]) {
			return s
		}
		return s[:len(s)-i]
	}
	return s
}

// text returns the snapshot: the current line, or the most recently
// completed line when the current line is empty.
//
// The tail is trimmed of a trailing partial character rather than the tail being
// kept whole, because a read boundary can fall inside one and a preview is a
// view: the bytes stay in the tail for the next read to complete, and what is
// held back is only what this view would otherwise have to show as U+FFFD, since
// every byte that leaves this package goes out through a json.Marshal that
// replaces ill-formed ones. lastLine is not trimmed — its bytes have all
// arrived, so a partial character there can never be completed and holding it
// would drop it for good. A child that ends its output mid-character still says
// so in the result, which carries its bytes unrepaired.
func (ls *lineSnapshot) text() string {
	text := trimIncompleteTail(ls.tail.String())
	if text == "" {
		return ls.lastLine
	}
	return text
}

// streamingWriter captures tool output for the authoritative result
// (UF) while emitting ephemeral preview snapshots via onDelta (Uf).
// Shared by execute-command and search-content.
// The preview is a single line: the current line of the most recently
// written stream (stdout or stderr), falling back to the other stream.
// Write/WriteErr are called concurrently from exec's stdout/stderr copy
// goroutines — the shared flush state (dirty, lastTick, lastSent,
// lastWriter, onDelta) is protected by mu. Each authoritative capture is
// written by exactly one of those goroutines, so it needs no lock of its
// own (capture is not safe against two concurrent writers).
type streamingWriter struct {
	mu      sync.Mutex   // guards dirty, lastTick, lastSent, lastWriter, onDelta calls
	buf     *capture     // authoritative stdout (UF), bounded memory
	errBuf  *capture     // authoritative stderr (UF), bounded memory
	onDelta func(string) // preview callback (Uf); may be nil
	out     lineSnapshot // stdout preview snapshot
	err     lineSnapshot // stderr preview snapshot

	lastWriter byte // 0 = none, 1 = stdout, 2 = stderr (most recent)
	lastSent   string
	lastTick   time.Time
	dirty      bool
}

func newStreamingWriter(onDelta func(string)) *streamingWriter {
	return newStreamingWriterWith(onDelta, maxToolTextBytes)
}

// newStreamingWriterWith takes the memory budget explicitly rather than reading
// the constant, because the capture and the formatter that later compares against
// the budget have to agree: hardcoding it here would let them drift the moment it
// changes.
func newStreamingWriterWith(onDelta func(string), maxBytes int) *streamingWriter {
	return &streamingWriter{
		onDelta: onDelta,
		buf:     newCapture(maxBytes),
		errBuf:  newCapture(maxBytes),
	}
}

// Close releases any spill files the captures created.
func (w *streamingWriter) Close() {
	w.buf.Close()
	w.errBuf.Close()
}

func (w *streamingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if err != nil {
		return n, err
	}
	w.out.write(p)
	w.lastWriter = 1
	w.dirty = true
	if w.onDelta != nil && time.Since(w.lastTick) >= previewTickInterval {
		w.flushPreviewLocked()
	}
	return n, nil
}

// WriteErr captures stderr: authoritative bytes go to errBuf, while the
// current line feeds the stderr preview snapshot.
func (w *streamingWriter) WriteErr(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.errBuf.Write(p)
	if err != nil {
		return n, err
	}
	w.err.write(p)
	w.lastWriter = 2
	w.dirty = true
	if w.onDelta != nil && time.Since(w.lastTick) >= previewTickInterval {
		w.flushPreviewLocked()
	}
	return n, nil
}

// errWriter adapts streamingWriter to io.Writer for cmd.Stderr.
type errWriter struct{ w *streamingWriter }

func (ew errWriter) Write(p []byte) (int, error) { return ew.w.WriteErr(p) }

// flushPreview emits the latest combined snapshot if it changed since
// the last emission. Safe to call after cmd.Wait() (no concurrent writers).
func (w *streamingWriter) flushPreview() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.flushPreviewLocked()
}

// flushPreviewLocked emits the latest combined snapshot. Must be called
// with mu held.
func (w *streamingWriter) flushPreviewLocked() {
	if !w.dirty || w.onDelta == nil {
		return
	}
	w.dirty = false
	w.lastTick = time.Now()
	text := w.combinedPreview()
	if text == w.lastSent {
		return
	}
	w.lastSent = text
	w.onDelta(text)
}

// combinedPreview returns the preview line of the most recently written
// stream (stdout or stderr), falling back to the other stream when the
// preferred one has no content yet.
func (w *streamingWriter) combinedPreview() string {
	if w.lastWriter == 2 {
		if text := w.err.text(); text != "" {
			return text
		}
		return w.out.text()
	}
	if text := w.out.text(); text != "" {
		return text
	}
	return w.err.text()
}

func executeCommandStreaming(ctx context.Context, args ExecuteCommandInput, onDelta func(string)) ([]llm.ContentPart, error) {
	dir, err := resolveWorkDir(args.WorkDir)
	if err != nil {
		return nil, err
	}

	sw := newStreamingWriter(onDelta)
	defer sw.Close()
	exitCode, execErr := runCommand(ctx, args, dir, sw, errWriter{sw})
	sw.flushPreview() // command finished — emit the final snapshot

	return handleCommandOutput(sw.buf, sw.errBuf, exitCode, execErr)
}

// ErrCanceled and ErrTimeout classify why a tool stopped early. Tools used to
// return bare prose ("Canceled", "timed out"), which callers could only match
// with string comparison — and the capitalized variant was already dead
// weight, kept only because history once keyed off it. Sentinels let the agent
// layer branch with errors.Is, and they are what commandHeader reads to say
// the reason in the result the model sees — the exit status cannot, so a stop
// that skips this classification is a stop the model is left to guess at.
var (
	ErrCanceled = errors.New("canceled")
	ErrTimeout  = errors.New("timed out")
)

// commandHeader returns the lines that explain why the command stopped: the
// child's own exit status when it left one, followed by the reason when this
// tool is the one that ended it.
//
// The exit status alone cannot carry that second line. A stop this tool caused
// reaches cmd.Wait as an ordinary signal kill — 128+signal on Unix, 1 on
// Windows — indistinguishable from any other kill, so "Exit Code: 130" states a
// number the model has no way to read as a timeout. Rendering the reason here,
// beside the sentinels it comes from, keeps the explanation next to the
// classification instead of leaving it to be reconstructed from a number.
//
// A timeout's line also carries the limit that fired — "Command timed out.
// (30s)" — because the tool description no longer states it (see timeoutSuffix).
//
// An empty header means the streams speak for themselves: a clean exit, or a
// failure this tool did not classify — where the error text is what
// inlineCommandOutput falls back to, and only when the streams left nothing to
// show.
func commandHeader(exitCode int, execErr error) string {
	var b strings.Builder
	if exitCode > 0 {
		fmt.Fprintf(&b, "Exit Code: %d\n", exitCode)
	}
	switch {
	case errors.Is(execErr, ErrTimeout):
		b.WriteString("Command timed out." + timeoutSuffix() + "\n")
	case errors.Is(execErr, ErrCanceled):
		b.WriteString("Command canceled.\n")
	}
	return b.String()
}

// timeoutSuffix states the limit that ended a command, appended to the reason:
// " (30s)". It is empty when no limit is configured — a timeout sentinel cannot
// legitimately arrive then, since runCommand installs a deadline only when
// DefaultCommandTimeout > 0, and "no limit" is not a duration to report.
//
// Reading the package var is what makes the number the right one: a tool's
// context carries no other deadline (nothing in the agent, the session or the
// adapters installs one — only the MCP client bounds its own requests), so a
// DeadlineExceeded reaching this point is the limit this variable set.
//
// The number lives here, in the result, rather than in the tool description
// because the description is prompt prefix: a startup flag spelled there cost
// the provider's cached prefix a full re-write whenever it changed, and bought
// the model a limit it could not yet apply. Stated at the stop, it is exactly
// what the model needs to decide its next move — retry smaller, or accept the
// limit. search-content reports the same suffix through its error text, so the
// limit reads the same whichever tool it stopped.
func timeoutSuffix() string {
	if shell.DefaultCommandTimeout <= 0 {
		return ""
	}
	return fmt.Sprintf(" (%s)", shell.FormatDuration(shell.DefaultCommandTimeout))
}

func handleCommandOutput(stdout, stderr *capture, exitCode int, execErr error) ([]llm.ContentPart, error) {
	// Decided once, here, so that everything this command's result becomes —
	// the inline text, the saved-file message, and the saved file itself —
	// reports the same reason for the same stop.
	header := commandHeader(exitCode, execErr)

	// The common case: nothing spilled to disk and the formatted output still
	// fits the budget, so it goes back inline.
	if !stdout.spilled() && !stderr.spilled() {
		if output := formatCommandOutput(stdout, stderr, header); len(output) <= maxToolTextBytes {
			return inlineCommandOutput(output, execErr)
		}
	}
	return handleLargeCommandOutput(stdout, stderr, header, execErr)
}

func inlineCommandOutput(output string, execErr error) ([]llm.ContentPart, error) {
	if execErr != nil {
		if output == "" {
			// Nothing to show and nothing classified to name: the error is all
			// there is to say (a command that could not be started, say). A
			// timeout or a cancellation is already a header line in the output,
			// because its exit status would not have said so.
			output = execErr.Error()
		}
		return []llm.ContentPart{&llm.TextPart{Text: output}}, execErr
	}
	if output == "" {
		return []llm.ContentPart{&llm.TextPart{Text: "Command completed successfully (no output)"}}, nil
	}
	return []llm.ContentPart{&llm.TextPart{Text: output}}, nil
}

// handleLargeCommandOutput saves the full output to a file and reports the
// path. Unlike the previous implementation it never materializes the whole
// output: sizes and line counts come from the captures, and the file is
// written by streaming the in-memory prefix followed by the spill.
//
// The message is built from the same header the file opens with, so a model
// that reads the file instead of the message is told why the command stopped
// in the same words — which is the case that matters, since it is the large
// output the model has to read back through read-file.
func handleLargeCommandOutput(stdout, stderr *capture, header string, execErr error) ([]llm.ContentPart, error) {
	filePath, err := saveCommandOutput(stdout, stderr, header)
	if err != nil {
		// No file: fall back to the in-memory prefix rather than discarding a
		// whole command's output because the temp directory is unusable.
		note := fmt.Sprintf("\n\n[Output was %s and could not be saved to a file (%v); the text above is only its first %s.]",
			describeSize(stdout.size()+stderr.size()), err, describeSize(int64(maxToolTextBytes)))
		return inlineCommandOutput(formatCommandOutput(stdout, stderr, header)+note, execErr)
	}

	totalLines := stdout.lineTotal() + stderr.lineTotal()

	msg := header
	msg += fmt.Sprintf(
		"Output (%d lines, %s) saved to: %s\nUse read-file to access specific sections.",
		totalLines, describeSize(stdout.size()+stderr.size()), filePath,
	)
	if stdout.truncated() || stderr.truncated() {
		msg += "\n[Warning: part of the output could not be written to disk and was dropped.]"
	}

	if execErr != nil {
		return []llm.ContentPart{&llm.TextPart{Text: msg}}, execErr
	}
	return []llm.ContentPart{&llm.TextPart{Text: msg}}, nil
}

// writeCommandOutput is the single definition of the command output layout.
// formatCommandOutput and the saved file must never disagree, so both go
// through here — including the header, which is why it arrives already
// rendered (commandHeader) rather than as an exit code each caller would have
// to interpret for itself.
//
// With no header and nothing on stderr, the output is rendered as it is on
// success: a lone stream needs no label. The failure is stated by the part
// (IsError) and the error the caller returns, not by the layout — which is why
// nothing here looks at an exit status. There isn't one to look at.
//
// includeSpill selects the full stream (for the file) or the in-memory part
// only (for an inline string). Rendering the inline form straight from
// writeOut would copy a spilled stream back into a strings.Builder — on the
// path where saving to disk just failed, which is exactly the disk-full case
// where the spill is largest. That would reintroduce the unbounded allocation
// this code exists to prevent.
func writeCommandOutput(w io.Writer, stdout, stderr *capture, header string, includeSpill bool) error {
	if header == "" && stderr.size() == 0 {
		return stdout.emit(w, includeSpill)
	}

	if header != "" {
		if _, err := io.WriteString(w, header); err != nil {
			return err
		}
	}
	if stdout.size() > 0 {
		if _, err := io.WriteString(w, "STDOUT:\n"); err != nil {
			return err
		}
		if err := stdout.emit(w, includeSpill); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return err
		}
	}
	if stderr.size() > 0 {
		if _, err := io.WriteString(w, "STDERR:\n"); err != nil {
			return err
		}
		return stderr.emit(w, includeSpill)
	}
	return nil
}

// saveCommandOutput streams the formatted command output to a file in this
// process's temp directory and returns its path.
func saveCommandOutput(stdout, stderr *capture, header string) (string, error) {
	f, err := createProcTmpFile("cmd-*.txt")
	if err != nil {
		return "", err
	}
	path := f.Name()

	if werr := writeCommandOutput(f, stdout, stderr, header, true); werr != nil {
		f.Close()
		os.Remove(path)
		return "", werr
	}
	if cerr := f.Close(); cerr != nil {
		os.Remove(path)
		return "", cerr
	}
	return path, nil
}

// formatCommandOutput renders the inline (memory-bounded) form of the output.
func formatCommandOutput(stdout, stderr *capture, header string) string {
	var b strings.Builder
	_ = writeCommandOutput(&b, stdout, stderr, header, false) // strings.Builder never fails
	return b.String()
}

// describeSize renders a byte count for tool messages.
func describeSize(b int64) string {
	if b >= 1024*1024 {
		return fmt.Sprintf("%.1fMB", float64(b)/(1024*1024))
	}
	return fmt.Sprintf("%.1fKB", float64(b)/1024)
}
