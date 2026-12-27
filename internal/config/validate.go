package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// ErrUsage marks a settings inconsistency caused by how the flags were
// combined or valued. main reports these on stderr and exits with code 2,
// distinguishing "you invoked alayacore incorrectly" from a runtime failure.
var ErrUsage = errors.New("invalid configuration")

// Validate checks cross-flag consistency and value ranges that Parse cannot see
// while parsing a single flag.
//
// The rule is fail-fast: an explicit setting that cannot possibly do what the
// user meant must be reported, never accepted and ignored. Each case below was
// previously silent — a mistyped flag produced an unexplained hang, an agent
// that did nothing while blaming the model, or a feature that never triggered.
//
// The check is pure: it reads the settings and touches nothing. Filesystem
// side effects a valid setting implies belong to Prepare, so validation can run
// repeatedly — in a test, or twice — with no effect on the machine.
//
// Returns the first problem found, wrapped in ErrUsage.
func Validate(s *Settings) error {
	// One adapter mode per run. main picks the mode with a switch over the three
	// flags, so a second one was never refused — it was quietly outranked, and
	// the run behaved like the winner. A user piping raw frames while believing
	// they asked for --plainio gets a session that never prints, and nothing said
	// why.
	if modes := requestedModes(s); len(modes) > 1 {
		return fmt.Errorf("%w: %s are mutually exclusive — a session runs one adapter mode", ErrUsage, strings.Join(modes, " and "))
	}

	// --terseio consumes all of stdin as the prompt or command, so tool
	// confirmations (answered via subsequent stdin lines) can never be
	// resolved. Fail fast instead of silently declining tools mid-task.
	if s.TerseIO && len(s.ToolConfirm) > 0 {
		return fmt.Errorf("%w: --terseio and --tool-confirm are mutually exclusive: terseio consumes stdin, so tool confirmations cannot be answered. Use --plainio for interactive confirmation", ErrUsage)
	}

	// --reasoning-level must be in [0, 2]. Fail fast instead of silently
	// ignoring an explicit but out-of-range value.
	if s.ReasoningLevelSet && (s.ReasoningLevel < ReasoningLevelOff || s.ReasoningLevel > ReasoningLevelMax) {
		return fmt.Errorf("%w: --reasoning-level must be 0, 1, or 2 (0=off, 1=normal, 2=max)", ErrUsage)
	}

	// --max-steps bounds the agent loop. A negative bound makes the loop body
	// unreachable, so the agent did nothing and still reported
	// "agent loop exceeded maximum steps" — the model got blamed for a
	// mistyped flag.
	if s.MaxSteps < 0 {
		return fmt.Errorf("%w: --max-steps must be >= 0 (got %d); 0 means no limit", ErrUsage, s.MaxSteps)
	}

	// --auto-summarize is a percentage of the context window. Above 100 the
	// threshold is unreachable and the feature the user just enabled silently
	// never fires; below 0 it means "disabled", which 0 already spells.
	if s.AutoSummarize < 0 || s.AutoSummarize > 100 {
		return fmt.Errorf("%w: --auto-summarize must be 0 (disabled) or 1-100 (threshold percentage), got %d", ErrUsage, s.AutoSummarize)
	}

	// --tool-timeout is the deadline every tool call runs under, in seconds;
	// 0 = no limit. A negative value would be read as "no limit" by the tools
	// (they install a deadline only for a positive duration), so an explicit
	// negative would silently disarm the limit the user meant to set.
	if s.ToolTimeout < 0 {
		return fmt.Errorf("%w: --tool-timeout must be >= 0 (got %d); 0 means no limit", ErrUsage, s.ToolTimeout)
	}

	return nil
}

// requestedModes names every adapter mode the settings ask for, in the order
// main's switch considers them. It is the one place the set is enumerated, so a
// fourth mode cannot be added to the flags and forgotten here.
func requestedModes(s *Settings) []string {
	var modes []string
	for _, mode := range []struct {
		flag string
		on   bool
	}{
		{"--rawio", s.RawIO},
		{"--terseio", s.TerseIO},
		{"--plainio", s.PlainIO},
	} {
		if mode.on {
			modes = append(modes, mode.flag)
		}
	}
	return modes
}

// Prepare performs the settings' filesystem side effects, after Validate has
// accepted the combination. Today that is one: creating the --debug-log
// directory.
//
// It lives apart from Validate so validation stays a pure function of the
// flags — the same settings can be validated in a test, or twice, without
// touching the filesystem. The directory is still created once, up front,
// before any consumer opens it (the API logger, and one MCP transport each), so
// an unusable path stays one error at startup rather than a wall of per-server
// errors. Returns ErrUsage on failure, so main reports it exactly as it reports
// a Validate failure.
func Prepare(s *Settings) error {
	if s.DebugLogDir == "" {
		return nil
	}
	if err := os.MkdirAll(s.DebugLogDir, 0o755); err != nil {
		return fmt.Errorf("%w: --debug-log directory %q cannot be used: %v", ErrUsage, s.DebugLogDir, err)
	}
	return nil
}
