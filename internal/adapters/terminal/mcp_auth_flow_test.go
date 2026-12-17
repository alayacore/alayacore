package terminal

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/theme"
	"github.com/alayacore/alayacore/internal/wire"
)

// fakeMCPAuthFlow observes the calls the terminal makes on the shared OAuth
// flow without starting a callback server or a browser.
type fakeMCPAuthFlow struct {
	started   []struct{ server, authURL string }
	connected []string
	aborts    int
}

func (f *fakeMCPAuthFlow) Start(server, authURL string) {
	f.started = append(f.started, struct{ server, authURL string }{server, authURL})
}

func (f *fakeMCPAuthFlow) Connected(server string) { f.connected = append(f.connected, server) }

func (f *fakeMCPAuthFlow) Abort() { f.aborts++ }

// Accepting the MCP authorization dialog hands the server to the shared flow
// (internal/mcpauth) instead of running a terminal-only copy of the callback
// server / browser / command sequence.
func TestConfirmedMCPAuthStartsTheSharedFlow(t *testing.T) {
	m := testTUI()
	fake := &fakeMCPAuthFlow{}
	m.mcpAuthFlow = fake

	cmd := m.startMCPAuthFlow("my server", "https://example.test/authorize")
	if cmd == nil {
		t.Fatal("startMCPAuthFlow returned no Cmd")
	}
	cmd()

	if len(fake.started) != 1 {
		t.Fatalf("flow.Start called %d times, want 1", len(fake.started))
	}
	if got := fake.started[0]; got.server != "my server" || got.authURL != "https://example.test/authorize" {
		t.Errorf("flow.Start = %+v, want the confirmed server and its authorization URL", got)
	}
}

// The shared flow submits its own CI frames; the terminal's send callback
// must use the terminal's command writer (so a CO correlates with it) and
// percent-encode a server name holding a space.
func TestTerminalMCPAuthFlowSendsThroughTheTerminalCommandWriter(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	var sent bytes.Buffer
	flow := newMCPAuthFlow(out, writeCloserBuffer{&sent})

	flow.Authorize("my server", "code-1", "http://127.0.0.1:4242/callback", "")

	line := strings.TrimSpace(sent.String())
	tag, value, err := wire.Decode([]byte(line))
	if err != nil {
		t.Fatalf("flow wrote a malformed frame %q: %v", line, err)
	}
	if tag != wire.TagCommandIn {
		t.Fatalf("tag = %q, want %q", tag, wire.TagCommandIn)
	}
	var msg protocol.CmdMsg
	if err := json.Unmarshal([]byte(value), &msg); err != nil {
		t.Fatalf("CI payload is not CmdMsg JSON: %v", err)
	}
	if msg.Name != commands.CommandNameMCPAuthorize {
		t.Errorf("command name = %q, want %q", msg.Name, commands.CommandNameMCPAuthorize)
	}
	if !strings.Contains(msg.Args, commands.EncodeServerToken("my server")) {
		t.Errorf("args = %q, want the encoded server name %q", msg.Args, commands.EncodeServerToken("my server"))
	}
	if name, ok := tuiCommands.Name(msg.CommandID); !ok || name != commands.CommandNameMCPAuthorize {
		t.Errorf("tuiCommands.Name(%q) = %q, %v; the CO would not correlate", msg.CommandID, name, ok)
	}
}

// The MCP frames that end an authorization must stop the shared flow: a
// server connecting by another path ends that server's callback wait, and MCP
// initialization settling ends every flow. Previously the terminal never
// stopped its own flows at all — a manual :mcp-authorize left the callback
// server waiting until its 5-minute timeout fired an error for a server that
// had already authorized.
func TestOutputWriterMCPFramesStopTheSharedFlow(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	var connected []string
	var done int
	out.setMCPAuthHooks(
		func(server string) { connected = append(connected, server) },
		func() { done++ },
	)

	out.handleSystemFrame(`{"type":"mcp","data":{"status":"connected","server":"github"}}`)
	out.handleSystemFrame(`{"type":"mcp","data":{"status":"done"}}`)

	if len(connected) != 1 || connected[0] != "github" {
		t.Errorf("connected hooks = %v, want [github]", connected)
	}
	if done != 1 {
		t.Errorf("done hook called %d times, want 1", done)
	}
}

// NewTerminal builds the shared flow and installs the output writer hooks that
// stop it; a Terminal built in production must have both.
func TestNewTerminalWiresTheSharedMCPAuthFlow(t *testing.T) {
	out := NewTerminalOutput(DefaultStyles())
	m := NewTerminal(Options{
		Out:       out,
		Input:     nopWriteCloser{},
		Width:     80,
		Height:    24,
		Theme:     theme.DefaultTheme(),
		ThemeName: defaultThemeName,
	})

	if m.mcpAuthFlow == nil {
		t.Fatal("NewTerminal left mcpAuthFlow nil")
	}
	if out.mcpConnected == nil || out.mcpDone == nil {
		t.Fatal("NewTerminal did not install the MCP auth hooks on the output writer")
	}
	// No flow is running, so calling them is a no-op and must not panic.
	out.mcpConnected("github")
	out.mcpDone()
}

// writeCloserBuffer captures bytes written through an io.WriteCloser.
type writeCloserBuffer struct{ *bytes.Buffer }

func (writeCloserBuffer) Close() error { return nil }

var _ io.WriteCloser = writeCloserBuffer{}
