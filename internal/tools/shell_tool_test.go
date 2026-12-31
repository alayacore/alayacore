package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/tools/shell"
)

func TestShellNormalCompletion(t *testing.T) {
	content, err := executeShell(context.Background(), ShellInput{
		Command: "echo hello",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	text := extractText(content)
	if text != "hello\n" {
		t.Errorf("expected %q, got %q", "hello\n", text)
	}
}

// A tool description is prompt prefix — it sits at the head of what the provider
// caches — so nothing a startup flag sets may be spelled into it. The tool
// timeout used to be: the description ended with "All commands are killed after
// N", which meant every run with a different --tool-timeout paid for a full
// re-write of that prefix. The description is the shell's PromptFragment —
// syntax plus the stable working-directory sentence — whatever the limit is;
// the limit itself is stated in the result of a call it stops (see
// FormatDuration).
func TestShellDescriptionCarriesNoRuntimeConfig(t *testing.T) {
	orig := ToolTimeout
	defer func() { ToolTimeout = orig }()

	ToolTimeout = 0
	unlimited := NewShellTool().Definition.Description
	ToolTimeout = 30 * time.Second
	described := NewShellTool().Definition.Description

	if described != unlimited {
		t.Errorf("the tool description changed with --tool-timeout:\n  limit 0: %q\n  limit 30s: %q", unlimited, described)
	}
	if described != shell.Detect().PromptFragment {
		t.Errorf("the description is not the shell's PromptFragment: %q", described)
	}
	for _, leak := range []string{"30s", "killed after", "without a timeout"} {
		if strings.Contains(described, leak) {
			t.Errorf("the description still carries the timeout (%q): %q", leak, described)
		}
	}
}

// TestFormatDuration pins the spelling used where a limit is reported. It is
// deliberately not Go's "5m0s": this line is paid for on every timeout, and the
// number is the one that fired, so nothing about it is rounded.
//
// Sub-second values are reachable from here and not from the command line:
// --tool-timeout takes whole seconds, so a production limit is always 0 or a
// whole number of them. The sub-second cases pin the renderer, which is the
// one that would have to change if the flag ever took a duration.
func TestFormatDuration(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{300 * time.Millisecond, "300ms"},
		{1 * time.Second, "1s"},
		{30 * time.Second, "30s"},
		{90 * time.Second, "1m30s"},
		{5 * time.Minute, "5m"},
		{1 * time.Hour, "1h"},
		{90 * time.Minute, "1h30m"},
	}
	for _, tt := range tests {
		if got := FormatDuration(tt.d); got != tt.want {
			t.Errorf("FormatDuration(%v) = %q, want %q", tt.d, got, tt.want)
		}
	}
}

// TestShellEmptyCommandIsAnError pins the failure mode a wrong argument
// name produces: a model that sends "cmd" instead of the required "command"
// leaves Command empty, and an empty command used to run `bash -c ""` — exit 0,
// no output, reported as "Command completed successfully (no output)". The model
// then believes its command ran while nothing happened. It is a caller error now,
// and the message names the argument so the next attempt uses it.
func TestShellEmptyCommandIsAnError(t *testing.T) {
	cases := []ShellInput{
		{},
		{Command: "   "},
		{WorkDir: "."},
	}
	for _, args := range cases {
		content, err := executeShell(context.Background(), args)
		if err == nil {
			t.Errorf("%+v ran; content = %q", args, extractText(content))
			continue
		}
		if !strings.Contains(err.Error(), "`command`") {
			t.Errorf("%+v: error %q should name the `command` argument", args, err)
		}
	}

	// Same guard on the streaming path: it shares runCommand.
	if _, err := executeShellStreaming(context.Background(), ShellInput{}, func(string) {}); err == nil {
		t.Error("streaming executeShellStreaming ran an empty command")
	}
}

func TestShellExitError(t *testing.T) {
	_, err := executeShell(context.Background(), ShellInput{
		Command: "exit 42",
	})
	if err == nil {
		t.Fatal("expected error for exit 42")
	}
	if err.Error() == "" {
		t.Error("expected non-empty error message")
	}
}

func TestShellCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct {
		content []chat.ContentPart
		err     error
	}, 1)
	go func() {
		content, err := executeShell(ctx, ShellInput{
			Command: "sleep 60",
		})
		done <- struct {
			content []chat.ContentPart
			err     error
		}{content, err}
	}()

	time.Sleep(500 * time.Millisecond)
	cancel()

	select {
	case res := <-done:
		if res.err == nil {
			t.Fatal("expected error for canceled command")
		}
		if !strings.HasPrefix(res.err.Error(), "canceled") {
			t.Errorf("expected message to start with 'canceled', got %q", res.err.Error())
		}
		// The reason has to be in the result text, not only in the error: the
		// error is what callers classify, the text is what the model reads.
		if text := extractText(res.content); !strings.Contains(text, "canceled") {
			t.Errorf("the model is not told the command was canceled: %q", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("command was not canceled within timeout")
	}
}

func TestShellTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := executeShell(ctx, ShellInput{
			Command: "sleep 60",
		})
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected error for timed out command")
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "canceled") && !strings.HasPrefix(msg, "timed out") {
			t.Errorf("expected message to start with 'canceled' or 'timed out', got %q", msg)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("command was not terminated within timeout")
	}
}

func TestShellConfiguredTimeoutIsErrTimeout(t *testing.T) {
	// The timeout a user actually configures is --tool-timeout, which lands
	// on the per-command context inside runCommand — not on the caller's ctx.
	// It must still be classified as ErrTimeout: the exec error alone is a
	// signal kill ("signal: killed"), indistinguishable from an outward kill.
	orig := ToolTimeout
	defer func() { ToolTimeout = orig }()
	ToolTimeout = 300 * time.Millisecond

	content, err := executeShell(context.Background(), ShellInput{
		Command: "sleep 60",
	})
	if err == nil {
		t.Fatal("expected error for a command that outlives --tool-timeout")
	}
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("error = %v, want errors.Is(err, ErrTimeout)", err)
	}
	if !strings.HasPrefix(err.Error(), "timed out") {
		t.Errorf("message = %q, want it to start with 'timed out'", err.Error())
	}
	// The classification is not only for Go callers. In real life the killed
	// command leaves an exit status of its own (130 here), so the header the
	// model reads has to carry the reason — the status cannot.
	text := extractText(content)
	if !strings.Contains(text, "timed out") {
		t.Errorf("the model is not told the command timed out: %q", text)
	}
	// The limit itself is named here, in the result, and nowhere in the tool
	// description: the description is prompt prefix, so it cannot carry a value
	// that a startup flag sets. 300ms is the value configured above, rendered
	// as configured rather than rounded.
	if !strings.Contains(text, "timed out (300ms)") {
		t.Errorf("the model is not told the limit that stopped the command: %q", text)
	}
	// The status is whatever the signal-killed process left behind (130 here,
	// 137 if it had to be killed harder), so only its presence is pinned: the
	// reason is added, not substituted.
	if !strings.Contains(text, "EXIT CODE: ") {
		t.Errorf("the exit status was dropped from the result: %q", text)
	}
}

// A caller that binds the call tighter than --tool-timeout is what stops the
// command, so the result must not name this tool's limit. The number would be
// one that never fired, and a model reading it would conclude it had a longer
// budget than the call allowed — the opposite of what it needs to decide.
func TestCallerDeadlineIsNotReportedAsTheConfiguredTimeout(t *testing.T) {
	orig := ToolTimeout
	defer func() { ToolTimeout = orig }()
	ToolTimeout = 30 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	content, err := executeShell(ctx, ShellInput{Command: "sleep 60"})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want the stop still classified as a timeout", err)
	}
	text := extractText(content)
	if !strings.Contains(text, "timed out") {
		t.Fatalf("the model is not told the command timed out: %q", text)
	}
	if strings.Contains(text, "timed out (") {
		t.Errorf("the result names a limit that did not stop the command: %q", text)
	}
}

func TestShellNoTimeoutByDefault(t *testing.T) {
	// ToolTimeout = 0 (no limit) must not impose a zero-duration
	// deadline; a 1s command should complete normally.
	orig := ToolTimeout
	defer func() { ToolTimeout = orig }()
	ToolTimeout = 0

	content, err := executeShell(context.Background(), ShellInput{
		Command: "sleep 1 && echo done",
	})
	if err != nil {
		t.Fatalf("unexpected error with no timeout: %v", err)
	}
	text := extractText(content)
	if text != "done\n" {
		t.Errorf("expected %q, got %q", "done\n", text)
	}
}

func TestShellWorkingDir(t *testing.T) {
	tmpDir := t.TempDir()

	// t.Chdir restores the working directory even when the test fails, which
	// is the half that used to go wrong: a discarded Getwd error left the
	// restore chdir("")-ing, and every later test in this binary ran out of a
	// t.TempDir() that was then deleted.
	t.Chdir(tmpDir)

	content, err := executeShell(context.Background(), ShellInput{
		Command: "pwd",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	text := extractText(content)
	if text != tmpDir+"\n" {
		t.Errorf("expected %q, got %q", tmpDir+"\n", text)
	}
}

func TestHandleCommandOutput(t *testing.T) {
	tests := []struct {
		name        string
		stdout      string
		stderr      string
		exitCode    int
		execErr     error
		wantText    string
		wantErr     bool
		wantErrText string // if non-empty, error.Error() must contain this
	}{
		{
			name:     "success with output",
			stdout:   "hello",
			stderr:   "",
			exitCode: 0,
			execErr:  nil,
			wantText: "hello",
			wantErr:  false,
		},
		{
			name:     "success no output",
			stdout:   "",
			stderr:   "",
			exitCode: 0,
			execErr:  nil,
			wantText: "Command completed successfully (no output)",
			wantErr:  false,
		},
		{
			name:     "success with stderr only",
			stdout:   "",
			stderr:   "warning",
			exitCode: 0,
			execErr:  nil,
			wantText: "STDERR:\nwarning",
			wantErr:  false,
		},
		{
			name:     "error exit 1 with stderr",
			stdout:   "",
			stderr:   "not found",
			exitCode: 1,
			execErr:  fmt.Errorf("exit status 1"),
			wantText: "EXIT CODE: 1\nSTDERR:\nnot found",
			wantErr:  true,
		},
		{
			name:     "error exit 42 no output",
			stdout:   "",
			stderr:   "",
			exitCode: 42,
			execErr:  fmt.Errorf("exit status 42"),
			wantText: "EXIT CODE: 42\n",
			wantErr:  true,
		},
		{
			name:     "error exit 1 with stdout",
			stdout:   "result",
			stderr:   "",
			exitCode: 1,
			execErr:  fmt.Errorf("exit status 1"),
			wantText: "EXIT CODE: 1\nSTDOUT:\nresult\n",
			wantErr:  true,
		},
		{
			name:     "canceled with exit code 130",
			stdout:   "",
			stderr:   "",
			exitCode: 130,
			execErr:  &cancelError{cause: context.Canceled},
			wantText: "EXIT CODE: 130\ncanceled\n",
			wantErr:  true,
		},
		{
			// A stop a person asked for says so. The two sentences differ on
			// evidence, not on wording: only the caller knows whether someone
			// ended the context, and this one is licensed to say it.
			name:     "canceled by the user",
			stdout:   "",
			stderr:   "",
			exitCode: 130,
			execErr:  &cancelError{cause: context.Canceled, byUser: true},
			wantText: "EXIT CODE: 130\ncanceled by the user\n",
			wantErr:  true,
		},
		{
			name:     "canceled with partial output",
			stdout:   "partial",
			stderr:   "",
			exitCode: 130,
			execErr:  &cancelError{cause: context.Canceled},
			wantText: "EXIT CODE: 130\ncanceled\nSTDOUT:\npartial\n",
			wantErr:  true,
		},
		{
			name:     "timed out no exit code no output",
			stdout:   "",
			stderr:   "",
			exitCode: -1,
			execErr:  &timeoutError{limit: 30 * time.Second},
			wantText: "timed out (30s)\n",
			wantErr:  true,
		},
		{
			name:     "timed out with partial output",
			stdout:   "partial",
			stderr:   "",
			exitCode: -1,
			execErr:  &timeoutError{limit: 30 * time.Second},
			wantText: "timed out (30s)\nSTDOUT:\npartial\n",
			wantErr:  true,
		},
		{
			// The reason must not depend on the exit code: Windows reports a
			// killed command as 1, which on its own is indistinguishable from
			// an ordinary failure. This is the shape a real --tool-timeout
			// expiry takes there.
			name:     "timed out with the platform's own exit code",
			stdout:   "",
			stderr:   "",
			exitCode: 1,
			execErr:  &timeoutError{limit: 30 * time.Second},
			wantText: "EXIT CODE: 1\ntimed out (30s)\n",
			wantErr:  true,
		},
		{
			name:     "unknown error no output",
			stdout:   "",
			stderr:   "",
			exitCode: -1,
			execErr:  fmt.Errorf("something went wrong"),
			wantText: "something went wrong",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout := newTestCapture(t, tt.stdout)
			stderr := newTestCapture(t, tt.stderr)

			content, err := handleCommandOutput(stdout, stderr, tt.exitCode, tt.execErr)

			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if tt.wantErrText != "" && !strings.Contains(err.Error(), tt.wantErrText) {
					t.Errorf("error %q does not contain %q", err.Error(), tt.wantErrText)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			text := extractText(content)
			if text != tt.wantText {
				t.Errorf("text:\n  expected: %q\n  got:      %q", tt.wantText, text)
			}
		})
	}
}

// TestCommandHeader pins what the header says: the child's own exit status, and
// — because a number cannot say why this tool ended the command — the reason
// the sentinels classify, rendered from the sentinels themselves so that no
// caller has to invent the wording. The timeout case also carries the limit,
// which is the one thing the tool description no longer states.
func TestCommandHeader(t *testing.T) {
	tests := []struct {
		name     string
		exitCode int
		execErr  error
		want     string
	}{
		{
			name:     "clean exit says nothing",
			exitCode: 0,
			execErr:  nil,
			want:     "",
		},
		{
			name:     "ordinary failure is the exit status alone",
			exitCode: 1,
			execErr:  fmt.Errorf("exit status 1"),
			want:     "EXIT CODE: 1\n",
		},
		{
			name:     "timeout names the timeout and its limit",
			exitCode: 130,
			execErr:  &timeoutError{limit: 30 * time.Second},
			want:     "EXIT CODE: 130\ntimed out (30s)\n",
		},
		{
			name:     "cancellation names the cancellation",
			exitCode: 130,
			execErr:  &cancelError{cause: context.Canceled},
			want:     "EXIT CODE: 130\ncanceled\n",
		},
		{
			// The attestation changes the sentence, not the shape: a person's
			// stop is named as a person's, and a teardown is not named as one.
			name:     "a cancellation a person asked for names them",
			exitCode: 130,
			execErr:  &cancelError{cause: context.Canceled, byUser: true},
			want:     "EXIT CODE: 130\ncanceled by the user\n",
		},
		{
			// A signal-killed process has no exit status of its own, but the
			// reason still has to be stated.
			name:     "timeout with no exit status still names the timeout",
			exitCode: -1,
			execErr:  &timeoutError{limit: 5 * time.Minute},
			want:     "timed out (5m)\n",
		},
		{
			// A stop at a deadline that is not this tool's — a caller bound the
			// call tighter than --tool-timeout — has no number to state, and
			// must not claim one: "0s" would read as "killed immediately".
			name:     "timeout with no limit of this tool's names no number",
			exitCode: -1,
			execErr:  &timeoutError{},
			want:     "timed out\n",
		},
		{
			name:     "an unclassified failure is left to the error text",
			exitCode: -1,
			execErr:  fmt.Errorf("failed to start command: %w", os.ErrNotExist),
			want:     "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := commandHeader(tt.exitCode, tt.execErr); got != tt.want {
				t.Errorf("commandHeader(%d, %v):\n  expected: %q\n  got:      %q", tt.exitCode, tt.execErr, tt.want, got)
			}
		})
	}
}

func TestFormatCommandOutput(t *testing.T) {
	tests := []struct {
		name   string
		stdout string
		stderr string
		header string
		want   string
	}{
		{
			name:   "no header, stdout only",
			stdout: "hello\n",
			stderr: "",
			header: "",
			want:   "hello\n",
		},
		{
			name:   "no header, nothing",
			stdout: "",
			stderr: "",
			header: "",
			want:   "",
		},
		{
			name:   "exit status header with stderr",
			stdout: "",
			stderr: "error\n",
			header: "EXIT CODE: 1\n",
			want:   "EXIT CODE: 1\nSTDERR:\nerror\n",
		},
		{
			name:   "exit status header with both streams",
			stdout: "out\n",
			stderr: "err\n",
			header: "EXIT CODE: 1\n",
			want:   "EXIT CODE: 1\nSTDOUT:\nout\n\nSTDERR:\nerr\n",
		},
		{
			name:   "no header, both streams",
			stdout: "out\n",
			stderr: "warn\n",
			header: "",
			want:   "STDOUT:\nout\n\nSTDERR:\nwarn\n",
		},
		{
			// No header and no output: the caller falls back to the error text.
			name:   "no header, no output",
			stdout: "",
			stderr: "",
			header: "",
			want:   "",
		},
		{
			// A stop with no header is a stop with nothing to declare — the
			// exit code no longer selects the layout, so the single stream is
			// rendered as it is on success. The failure travels as IsError and
			// as the returned error, which is where a caller looks for it.
			name:   "no header, stdout only, labeled by nothing",
			stdout: "partial\n",
			stderr: "",
			header: "",
			want:   "partial\n",
		},
		{
			// The reason belongs with the exit status, above the streams: the
			// header is the one place that answers "why did it stop".
			name:   "reason header precedes the streams",
			stdout: "partial\n",
			stderr: "",
			header: "EXIT CODE: 130\ntimed out\n",
			want:   "EXIT CODE: 130\ntimed out\nSTDOUT:\npartial\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout := newTestCapture(t, tt.stdout)
			stderr := newTestCapture(t, tt.stderr)
			got := formatCommandOutput(stdout, stderr, tt.header)
			if got != tt.want {
				t.Errorf("formatCommandOutput:\n  expected: %q\n  got:      %q", tt.want, got)
			}
		})
	}
}

// Output too large to return inline is read back by the model through
// read, so the saved file has to open with the same reason the message
// gives — otherwise the explanation exists only for commands small enough not
// to need the file, which is the wrong way round.
func TestLargeCommandOutputFileCarriesTheStopReason(t *testing.T) {
	stdout := newTestCapture(t, strings.Repeat("L\n", 40000)) // 80KB > 64KB budget
	defer stdout.Close()
	stderr := newTestCapture(t, "")
	defer stderr.Close()

	execErr := &timeoutError{limit: 30 * time.Second}
	content, err := handleCommandOutput(stdout, stderr, 130, execErr)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want the stop to stay classified for callers", err)
	}

	msg := extractText(content)
	if !strings.Contains(msg, "timed out (30s)") {
		t.Errorf("the message does not say why the command stopped and for how long it was allowed to run: %q", msg)
	}

	data, readErr := os.ReadFile(savedPathFromMessage(t, msg))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.HasPrefix(string(data), "EXIT CODE: 130\ntimed out (30s)\n") {
		t.Errorf("the saved file does not open with the header the message stated: %.80q", data)
	}
}

// extractText is a test helper to get the text from a ContentPart slice.
func extractText(content []chat.ContentPart) string {
	for _, p := range content {
		if tp, ok := p.(*chat.TextPart); ok {
			return tp.Text
		}
	}
	return ""
}
