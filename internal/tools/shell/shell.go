// Package shell provides cross-platform shell detection and command execution.
//
// # Design
//
// A Shell describes how to invoke a specific shell binary (bash, zsh, sh,
// pwsh, powershell).  Each shell carries:
//   - a binary name / path  (e.g. "/bin/bash", "pwsh")
//   - a prompt fragment     (the syntax info injected into the tool
//     description so the LLM knows what features are available)
//   - an invocation builder (how to run "<shell> <flags> <command>")
//
// On startup the package probes the OS environment for available shells and
// selects the best candidate via [Detect]. A miss is not silently swallowed:
// an ALAYACORE_SHELL value that names an unknown shell, or one whose binary is
// not on PATH, is reported on stderr and detection carries on without it.
package shell

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
)

type Shell struct {
	// Name is a human-readable identifier (e.g. "bash", "PowerShell").
	Name string

	// Binary is the shell executable — either an absolute path or a binary
	// name that must be resolvable via PATH.
	Binary string

	// PromptFragment is the LLM-facing tool description, verbatim: the shell's
	// syntax plus the working-directory sentence every shell states.
	PromptFragment string

	// BuildCmd returns an *exec.Cmd that executes the given command string
	// inside this shell.
	BuildCmd func(binary, command string) *exec.Cmd
}

// detection stores the result of the one-time shell detection.
var detection struct {
	once  sync.Once
	shell *Shell
}

// lookPath reports whether binary can be found on PATH.
func lookPath(binary string) bool {
	_, err := exec.LookPath(binary)
	return err == nil
}

// Detect returns the best available shell for the current environment.
// It is safe to call from multiple goroutines; detection runs only once.
func Detect() *Shell {
	detection.once.Do(func() {
		detection.shell = detect()
	})
	return detection.shell
}

// detect performs the actual shell detection.
//
// An ALAYACORE_SHELL value that cannot be honored — an unknown name, or a known
// one whose binary is not on PATH — is reported on stderr rather than dropped.
// The variable overrides a preference order over whatever the machine happens to
// have, and a silent miss is the one failure its user cannot see: they asked for
// zsh, the model was told bash, and every command that follows is written in the
// wrong syntax with nothing to point at. The warning goes to the same stderr the
// other startup warnings use, before the TUI takes the screen.
func detect() *Shell {
	// 1. Honor explicit override.
	if env := os.Getenv("ALAYACORE_SHELL"); env != "" {
		switch s := shellByName(env); {
		case s == nil:
			fmt.Fprintf(os.Stderr,
				"warning: ALAYACORE_SHELL=%q is not a known shell (known: %s); using shell detection\n",
				env, knownShellNames())
		case !lookPath(s.Binary):
			fmt.Fprintf(os.Stderr,
				"warning: ALAYACORE_SHELL=%q names %q, which is not on PATH; using shell detection\n",
				env, s.Binary)
		default:
			return s
		}
	}

	// 2. Try each known shell in preference order.
	// The OS-specific knownShells list always ends with a guaranteed-present
	// shell (sh on Unix, cmd on Windows), so this loop always succeeds.
	for _, s := range knownShells {
		if lookPath(s.Binary) {
			return s
		}
	}

	// Defensive fallback — should never be reached.
	return knownShells[len(knownShells)-1]
}

// shellByName returns the known shell the user named — by display name,
// case-insensitively, or by binary name.
func shellByName(name string) *Shell {
	for _, s := range knownShells {
		if strings.EqualFold(s.Name, name) || s.Binary == name {
			return s
		}
	}
	return nil
}

// knownShellNames renders what ALAYACORE_SHELL accepts, in preference order, for
// the warning a miss produces. A shell whose display name and binary differ shows
// both, since either is accepted: "pwsh (PowerShell Core)".
func knownShellNames() string {
	names := make([]string, 0, len(knownShells))
	for _, s := range knownShells {
		if strings.EqualFold(s.Name, s.Binary) {
			names = append(names, s.Binary)
			continue
		}
		names = append(names, fmt.Sprintf("%s (%s)", s.Binary, s.Name))
	}
	return strings.Join(names, ", ")
}

// ResolvedBinary returns the absolute path to the shell binary after PATH
// resolution. Falls back to s.Binary if resolution fails.
func (s *Shell) ResolvedBinary() string {
	if path, err := exec.LookPath(s.Binary); err == nil {
		return path
	}
	return s.Binary
}
