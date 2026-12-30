package app

// Shared session loading for adapters.
// Terminal, plainio, and terseio adapters follow the same bootstrap sequence:
// load session, validate init errors, emit config errors as system messages,
// check models, then start the session goroutine.

import (
	"fmt"
	"io"

	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/session"
)

// StartSession loads (or creates) a session, validates it, and starts the
// session goroutine. On success the returned session is ready to use.
//
// It handles:
//   - LoadOrNew
//   - InitError check (--model flag validation)
//   - Model load error messages (unknown protocol-type, missing fields)
//   - HasModels check (no usable models → fatal)
//   - sess.Start()
//
// input is an optional pre-created input reader. If nil, an io.Pipe is
// created internally and the PipeWriter is returned so the adapter can
// feed frames to the session. When input is non-nil, the returned
// WriteCloser is nil — the caller manages the pipe writer itself.
//
// Closing it is not optional cleanup. The session reads its input in a
// goroutine that returns only when the stream ends, and the session cannot end
// the stream itself — it is handed an io.Reader. Every adapter here closes its
// writer once the session's terminal frame arrives; a caller that drops the
// WriteCloser leaves that goroutine parked on a read for the life of the
// process. See session's inputPump for the other side of it.
//
// Returns nil, nil, and an error if the session cannot be used.
func StartSession(cfg *Config, output io.Writer, input io.Reader) (*session.Session, io.WriteCloser, error) {
	var pipeWriter io.WriteCloser
	if input == nil {
		var r *io.PipeReader
		r, pipeWriter = io.Pipe()
		input = r
	}

	sess, _, err := session.LoadOrNew(session.Config{
		Input:               input,
		Output:              output,
		SessionFile:         cfg.Cfg.Session,
		ModelConfigPath:     cfg.Cfg.ModelConfig,
		RuntimeConfigPath:   cfg.Cfg.RuntimeConfig,
		ThemesFolder:        cfg.Cfg.ThemesFolder,
		BaseTools:           cfg.Tools,
		SystemPrompt:        cfg.SystemPrompt,
		ExtraSystemPrompt:   cfg.ExtraSystemPrompt,
		MaxSteps:            cfg.MaxSteps,
		DebugLogDir:         cfg.Cfg.DebugLogDir,
		AutoSummarize:       cfg.Cfg.AutoSummarize,
		ProxyURL:            cfg.Cfg.Proxy,
		ReasoningLevel:      cfg.Cfg.ReasoningLevel,
		ReasoningLevelSet:   cfg.Cfg.ReasoningLevelSet,
		OverrideActiveModel: cfg.Cfg.ModelName,
		ToolConfirmTools:    cfg.ToolConfirmTools,
		MCPInit:             cfg.MCPInit,
		NoTheme:             cfg.Cfg.RawIO || cfg.Cfg.TerseIO || cfg.Cfg.PlainIO,
		NoDelta:             cfg.Cfg.NoDelta,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load session: %w", err)
	}

	// --model CLI flag: fail immediately if the named model doesn't exist.
	if err := sess.InitError(); err != nil {
		return nil, nil, err
	}

	// Display config validation messages (unknown protocol-type, missing fields, duplicate names, etc.)
	// Must come before HasModels() check so specific errors are shown even when
	// all models are rejected.
	if msgs := sess.GetLoadErrors(); len(msgs) > 0 {
		for _, m := range msgs {
			_ = protocol.WriteSystemMsg(output, protocol.ErrorMsg{Text: m})
		}
	}

	for _, w := range sess.GetRuntimeLoadErrors() {
		_ = protocol.WriteSystemMsg(output, protocol.ErrorMsg{Text: w})
	}

	// Display startup errors (theme, runtime config, MCP config) as system messages.
	for _, e := range cfg.StartupErrors {
		_ = protocol.WriteSystemMsg(output, protocol.ErrorMsg{Text: e})
	}

	// Say what discovery decided. Errors name the broken inputs; this line
	// reports the outcome, because "0 skills loaded" is not an error and was
	// therefore invisible — the state users describe as "the flag does nothing".
	for _, n := range cfg.Notices {
		_ = protocol.WriteSystemMsg(output, protocol.NoticeMsg{Text: n})
	}

	if !sess.HasModels() {
		return nil, nil, fmt.Errorf("%s", session.NoModelsErrorMessage(sess.ModelConfigPath(), sess.HasRejected()))
	}

	sess.Start()

	return sess, pipeWriter, nil
}
