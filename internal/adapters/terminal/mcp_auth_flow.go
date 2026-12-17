package terminal

// The terminal's half of MCP OAuth authorization. The flow itself — callback
// server, URL substitution, browser hand-off, callback wait, timeout, the CI
// frame — is internal/mcpauth's, shared with plainio and terseio. This file
// only adapts it to the TUI: a flow starts when the confirmation dialog is
// accepted, reports progress into the display's notice/error windows, and
// stops when another path finishes the authorization or MCP initialization
// settles.

import (
	"fmt"
	"io"
	"strings"

	"github.com/alayacore/alayacore/internal/adapters/terminal/elm"
	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/mcpauth"
)

// mcpAuthFlow is the terminal's handle on the shared OAuth flow: an interface
// so a test can observe starts and stops without a callback server or browser.
type mcpAuthFlow interface {
	Start(server, authURL string)
	Connected(server string)
	Abort()
}

// mcpAuthHookSetter is implemented by the output writer that receives the MCP
// frames which end an authorization (a server connected by another path; MCP
// init settled). Optional so a test output without the hooks still works.
type mcpAuthHookSetter interface {
	setMCPAuthHooks(connected func(server string), done func())
}

// newMCPAuthFlow builds the shared flow wired to the terminal: commands go out
// through tuiCommands on the session pipe (the writer a CO correlates with),
// progress is a notice and a failure an error, and a browser or callback
// failure keeps the server pending for a typed :mcp-authorize — the terminal
// has an input line, so the manual path is open.
func newMCPAuthFlow(out OutputWriter, input io.WriteCloser) *mcpauth.Flow {
	flow := mcpauth.New(
		func(cmd string) error {
			if input == nil {
				return fmt.Errorf("input stream not ready")
			}
			_, err := tuiCommands.Write(input, cmd)
			return err
		},
		func(format string, args ...any) {
			out.WriteNotice(strings.TrimSpace(fmt.Sprintf(format, args...)))
		},
	)
	flow.SetErrorf(func(format string, args ...any) {
		out.WriteError(strings.TrimSpace(fmt.Sprintf(format, args...)))
	})
	flow.SetUnresolved(func(server, redirectURI, reason string) mcpauth.Action {
		out.WriteError(fmt.Sprintf("MCP authorization for %q: %s", server, reason))
		out.WriteNotice(fmt.Sprintf("To finish by hand, type :mcp-authorize %s <code> %s",
			commands.EncodeServerToken(server), redirectURI))
		return mcpauth.WaitManual
	})
	return flow
}

// startMCPAuthFlow hands a confirmed server to the shared flow. Start runs in
// a Cmd — off the event loop — and returns no message: the flow reports
// through the output writer and submits its command itself. A Terminal built
// outside NewTerminal has no flow, and declines so the pending authorization
// settles instead of waiting forever.
func (m Terminal) startMCPAuthFlow(serverName, authURL string) elm.Cmd {
	flow := m.mcpAuthFlow
	if flow == nil {
		return m.emitCommand(":" + commands.CommandNameMCPDecline + " " + commands.EncodeServerToken(serverName))
	}
	return func() elm.Msg {
		flow.Start(serverName, authURL)
		return nil
	}
}
