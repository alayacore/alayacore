// Package mcpauth runs the adapter-side half of MCP OAuth authorization.
//
// When the session reports that an MCP server requires authorization, the
// adapter must answer with a real authorization code (or decline it). This
// package performs that automatically and without user typing: it starts a
// loopback callback server, substitutes the {{redirect_uri}}/{{state}}
// placeholders into the authorization URL, opens the browser, and — when
// the provider redirects back — submits the code as an :mcp-authorize CI
// frame.
//
// The plainio, terseio and terminal adapters share this flow, so the callback
// server, URL substitution, browser hand-off, callback wait, timeout and CI
// submission live in one place. What differs between adapters is only UI and
// policy, and both are callbacks:
//
//   - printf/reportf — where progress and failures are shown: one diagnostic
//     stream for the plain adapters, notice/error windows for the TUI.
//   - Unresolved — what happens when the browser cannot be opened or the
//     callback times out: decline the server (terseio, piped plainio) or keep
//     it pending for a typed :mcp-authorize (plainio on a terminal, the TUI).
//
// The terminal starts a server's flow only after the user accepts its
// confirmation dialog; the plain adapters start on the auth-required frame.
// Both call Flow.Start the same way.
//
// Concurrency: one goroutine per server. The adapter supplies the CI
// writer (a single serialized writer shared with its stdin feeder) and a
// progress printer; both must be safe for concurrent use.
package mcpauth

import (
	"fmt"
	"sync"
	"time"

	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/platform"
)

// DefaultTimeout bounds the wait for an OAuth callback. On expiry the flow
// hands the server to the adapter's Unresolved policy.
const DefaultTimeout = 5 * time.Minute

// Printf writes one progress line to the adapter's diagnostic stream
// (stdout for plainio, stderr for terseio). The line is fully formatted —
// the flow includes the "[mcp: …]" decoration — so each adapter only
// chooses the destination.
type Printf func(format string, args ...any)

// Action tells Flow what to do after an automatic authorization could not
// complete (the browser could not be opened, or the callback timed out).
type Action int

const (
	// Decline abandons this server so MCP initialization can settle; the
	// other servers and any in-flight authorization are unaffected. This is
	// the only honest outcome for an adapter that cannot receive a typed
	// code.
	Decline Action = iota
	// WaitManual keeps the flow alive after printing manual instructions,
	// for an adapter whose user can still type :mcp-authorize (plainio on a
	// terminal). The session completes the server when that command arrives.
	WaitManual
)

// Unresolved decides a server's fate when its automatic authorization did
// not complete. reason is already worded for display. A nil Unresolved
// declines and prints the reason.
type Unresolved func(server, redirectURI, reason string) Action

// Flow runs the automatic OAuth callback flow, one goroutine per server.
type Flow struct {
	// send submits one command (no leading ':') as a CI frame. It is the
	// adapter's own command writer, so CO results correlate with the
	// adapter's name tracking. nil disables submission (tests only).
	send   func(cmd string) error
	printf Printf
	// errorf, when set, receives the failure lines (a URL template that could
	// not be filled, a callback error, a CI frame that could not be sent);
	// printf keeps the progress lines. Nil sends both to printf, which is what
	// the adapters with a single diagnostic stream want.
	errorf Printf

	// unresolved is the adapter's policy for a failed automatic attempt.
	unresolved Unresolved

	// Seams, defaulted by New and overridden in tests.
	startServer func(listenAddr, state, serverName string) (<-chan platform.CallbackResult, string, func())
	openURL     func(string) error
	timeout     time.Duration

	mu   sync.Mutex
	runs map[string]*run
}

// run is the per-server cancel state of one flow. stop is idempotent: it is
// triggered by the server's "connected" event (authorization completed via
// another path) and by Abort (MCP init done/canceled).
type run struct {
	cancel     chan struct{}
	cancelOnce sync.Once
}

func (r *run) stop() { r.cancelOnce.Do(func() { close(r.cancel) }) }

// New creates a Flow that submits commands through send and reports
// progress through print.
func New(send func(cmd string) error, printf Printf) *Flow {
	return &Flow{
		send:        send,
		printf:      printf,
		startServer: platform.StartCallbackServer,
		openURL:     platform.OpenURL,
		timeout:     DefaultTimeout,
		runs:        make(map[string]*run),
	}
}

// SetUnresolved installs the policy for a server whose automatic
// authorization did not complete. Must be called before the first Start.
func (f *Flow) SetUnresolved(u Unresolved) { f.unresolved = u }

// SetErrorf installs a separate sink for failure lines; progress keeps going
// to printf. Must be called before the first Start. Nil (the default) sends
// both to printf.
func (f *Flow) SetErrorf(errorf Printf) { f.errorf = errorf }

// reportf writes a failure line to the error sink when one is installed, or to
// printf otherwise.
func (f *Flow) reportf(format string, args ...any) {
	if f.errorf != nil {
		f.errorf(format, args...)
		return
	}
	f.printf(format, args...)
}

// Start begins the automatic flow for one server. It is non-blocking (all
// work happens in its own goroutine) and ignores a duplicate for a server
// that already has a flow in flight.
func (f *Flow) Start(server, authURL string) {
	f.mu.Lock()
	if _, ok := f.runs[server]; ok {
		f.mu.Unlock()
		return
	}
	r := &run{cancel: make(chan struct{})}
	f.runs[server] = r
	f.mu.Unlock()
	go f.run(server, authURL, r)
}

// Connected stops the flow for one server: its authorization was completed
// by another path (manual :mcp-authorize/:mcp-decline), so the callback
// server is no longer needed.
func (f *Flow) Connected(server string) {
	f.mu.Lock()
	r := f.runs[server]
	f.mu.Unlock()
	if r != nil {
		r.stop()
	}
}

// Abort stops every running flow. Called when MCP init completes — both
// natural completion and :mcp-skip.
func (f *Flow) Abort() {
	f.mu.Lock()
	runs := make([]*run, 0, len(f.runs))
	for _, r := range f.runs {
		runs = append(runs, r)
	}
	f.mu.Unlock()
	for _, r := range runs {
		r.stop()
	}
}

// run executes one server's flow: callback server, browser, CI frame.
func (f *Flow) run(server, authURL string, r *run) {
	defer func() {
		f.mu.Lock()
		delete(f.runs, server)
		f.mu.Unlock()
	}()

	state := platform.RandomState()
	resultCh, redirectURI, cleanup := f.startServer("127.0.0.1:0", state, server)
	defer cleanup()

	filled, err := platform.FillAuthURL(authURL, redirectURI, state)
	if err != nil {
		// A template this build cannot fill is a bug in the session, not a
		// provider problem: say so and let the rest of init proceed without
		// this server, rather than opening a URL that cannot come back.
		f.reportf("\n[mcp: %v]\n", err)
		f.Decline(server)
		return
	}

	f.printf("\n[mcp: opening browser for %q…]\n", server)
	f.printf("[mcp: if the browser doesn't open, visit:]\n%s\n", filled)

	if err := f.openURL(filled); err != nil {
		if !f.unresolvedOrDecline(server, redirectURI, fmt.Sprintf("failed to open browser: %v", err)) {
			return
		}
	}

	select {
	case res := <-resultCh:
		if res.Err != nil {
			// Only skip this server — declining keeps the rest of MCP
			// init (and any other server's authorization) intact.
			f.reportf("\n[mcp: authorization callback error: %v]\n", res.Err)
			f.Decline(server)
			return
		}
		f.Authorize(server, res.Code, redirectURI, res.Iss)
	case <-r.cancel:
		// Server connected via another path, or MCP init finished/canceled.
	case <-time.After(f.timeout):
		f.unresolvedOrDecline(server, redirectURI, fmt.Sprintf("authorization for %q timed out", server))
	}
}

// unresolvedOrDecline applies the adapter's policy for a failed automatic
// authorization. It returns true when the flow should keep waiting (the
// manual path) and false when the server was declined and the flow must
// stop.
func (f *Flow) unresolvedOrDecline(server, redirectURI, reason string) bool {
	if f.unresolved != nil {
		if f.unresolved(server, redirectURI, reason) == WaitManual {
			return true
		}
	} else {
		f.printf("\n[mcp: %s — declining %q]\n", reason, server)
	}
	f.Decline(server)
	return false
}

// Authorize submits an authorization code as a :mcp-authorize CI frame. The
// server name is percent-encoded into one token: a configured name may hold a
// space, and the command argument is whitespace-separated (commands.EncodeServerToken).
func (f *Flow) Authorize(server, code, redirectURI, iss string) {
	cmd := fmt.Sprintf("%s %s %s %s", commands.CommandNameMCPAuthorize, commands.EncodeServerToken(server), code, redirectURI)
	if iss != "" {
		cmd += " " + iss
	}
	f.command(cmd)
}

// Decline skips one server as a :mcp-decline CI frame (server encoded into one
// token, as in Authorize).
func (f *Flow) Decline(server string) {
	f.command(fmt.Sprintf("%s %s", commands.CommandNameMCPDecline, commands.EncodeServerToken(server)))
}

func (f *Flow) command(cmd string) {
	if f.send == nil {
		return
	}
	if err := f.send(cmd); err != nil {
		f.reportf("\n[mcp: failed to send %q: %v]\n", cmd, err)
	}
}
