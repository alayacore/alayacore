//go:build !windows

package tools

import (
	"context"
	"errors"
	"os/exec"
	"testing"
	"time"
)

// A command is given /dev/null for stdin and a session of its own (setsid), so
// a program that asks for input gets EOF or the error of having no terminal to
// ask — in milliseconds, not never. The description used to say such programs
// "will hang", and this is the behavior that refutes it: the commands below
// read a line, read until EOF, and ask for a password; none of them waits for
// a user who is not there.
//
// The context's deadline is the alarm rather than a stopwatch: a child that
// hung would meet it and surface as the tool's own ErrTimeout, which is the
// one outcome these commands must not produce.
func TestShellInputProgramsReturnAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type inputCase struct{ name, command string }
	cases := []inputCase{
		{"read on /dev/null", "read line"},
		{"cat on /dev/null", "cat"},
	}
	if _, err := exec.LookPath("sudo"); err == nil {
		// SUDO_ASKPASS is pointed at nothing so a developer's askpass helper
		// cannot open a dialog in the test's own face: sudo still has no
		// terminal and says so at once.
		cases = append(cases, inputCase{"sudo -v", "SUDO_ASKPASS=/nonexistent sudo -v"})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content, err := executeShell(ctx, ShellInput{Command: tc.command})
			if errors.Is(err, ErrTimeout) {
				t.Fatalf("%q met the deadline — it hung waiting for input: %s", tc.command, extractText(content))
			}
			if errors.Is(err, ErrCanceled) {
				t.Fatalf("%q was canceled; nothing here cancels it: %v", tc.command, err)
			}
		})
	}
}
