package mcpauth

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/platform"
)

// sendCapture collects the CI commands the flow submits. A channel is used
// instead of a slice because the flow writes from a goroutine while the
// test reads from the main goroutine.
type sendCapture struct {
	ch chan string
}

func newSendCapture() *sendCapture {
	return &sendCapture{ch: make(chan string, 4)}
}

func (c *sendCapture) send(cmd string) error {
	c.ch <- cmd
	return nil
}

// syncBuffer is a mutex-guarded buffer for the flow's printer. Two servers'
// flows run concurrently and both print, so the test's printer must
// serialize — exactly as the real adapters' print callbacks do.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) printf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintf(&s.b, format, args...)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// fakeCallbackServer is a stub for Flow.startServer that delivers a canned
// result and records its cleanup on cleanupCh. gate, when set, withholds that
// result until the test closes it: a flow held there cannot finish, which is how a
// test states "this flow is still in flight" instead of hoping the scheduler agrees.
type fakeCallbackServer struct {
	cleanupCh chan struct{}
	gate      chan struct{}
}

func (f *fakeCallbackServer) start(result platform.CallbackResult) func(string, string, string) (<-chan platform.CallbackResult, string, func()) {
	return func(_, _, _ string) (<-chan platform.CallbackResult, string, func()) {
		ch := make(chan platform.CallbackResult, 1)
		if f.gate == nil {
			ch <- result
		} else {
			go func() {
				<-f.gate
				ch <- result
			}()
		}
		return ch, "http://127.0.0.1:4242/callback", func() {
			select {
			case f.cleanupCh <- struct{}{}:
			default:
			}
		}
	}
}

type testFlowEnv struct {
	flow *Flow
	out  *syncBuffer
	ci   *sendCapture
	fake *fakeCallbackServer
}

// newTestFlow builds a flow with a capturing printer, a command capture,
// and a fake callback server. The default unresolved policy is left nil
// (decline); tests that need the manual path install their own.
// registered is the run Start registered for a server, read under the flow's
// lock — the one synchronous place a test can ask "is this the same flow, or a
// second one?" without waiting for something that may never happen.
func (e *testFlowEnv) registered(server string) *run {
	e.flow.mu.Lock()
	defer e.flow.mu.Unlock()
	return e.flow.runs[server]
}

func newTestFlow() *testFlowEnv {
	out := &syncBuffer{}
	ci := newSendCapture()
	flow := New(ci.send, out.printf)
	flow.openURL = func(string) error { return nil }
	return &testFlowEnv{flow: flow, out: out, ci: ci, fake: &fakeCallbackServer{cleanupCh: make(chan struct{}, 1)}}
}

func TestFlow_SendsConfirmOnCallback(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = env.fake.start(platform.CallbackResult{Code: "auth-code-123"})

	env.flow.Start("github", "https://example.com/authorize?redirect_uri={{redirect_uri}}&state={{state}}")

	got := <-env.ci.ch
	want := "mcp-authorize github auth-code-123 http://127.0.0.1:4242/callback"
	if got != want {
		t.Errorf("command = %q, want %q", got, want)
	}
	<-env.fake.cleanupCh

	text := env.out.String()
	if !strings.Contains(text, "https://example.com/authorize?redirect_uri=http%3A%2F%2F127.0.0.1%3A4242%2Fcallback") {
		t.Errorf("output = %q, want substituted URL", text)
	}
}

// A configured MCP server name may hold a space, while the command argument is
// one whitespace-separated token. The flow percent-encodes the name (the
// session decodes it), so the pending authorization — keyed by the full name —
// is found: the callback path used to submit "my server" as two tokens and the
// session looked up "my", which never matched.
func TestFlow_ServerNameWithSpaceIsEncodedIntoOneToken(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = env.fake.start(platform.CallbackResult{Code: "auth-code-123"})

	env.flow.Start("my server", "https://example.com/authorize?redirect_uri={{redirect_uri}}&state={{state}}")

	got := <-env.ci.ch
	want := "mcp-authorize my+server auth-code-123 http://127.0.0.1:4242/callback"
	if got != want {
		t.Errorf("command = %q, want %q", got, want)
	}
	<-env.fake.cleanupCh

	env.flow.Decline("my server")
	if got := <-env.ci.ch; got != "mcp-decline my+server" {
		t.Errorf("decline command = %q, want %q", got, "mcp-decline my+server")
	}
}

func TestFlow_CallbackErrorDeclinesServer(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = env.fake.start(platform.CallbackResult{Err: errors.New("state mismatch")})

	env.flow.Start("github", "https://example.com/authorize")

	got := <-env.ci.ch
	if got != "mcp-decline github" {
		t.Errorf("command = %q, want mcp-decline github", got)
	}
	<-env.fake.cleanupCh

	if !strings.Contains(env.out.String(), "state mismatch") {
		t.Errorf("output = %q, want callback error text", env.out.String())
	}
}

// A nil unresolved policy must decline: an adapter that cannot receive a
// typed code has no other honest outcome, and leaving the server pending
// would hang MCP initialization forever.
func TestFlow_UnresolvedDefaultsToDeclineOnTimeout(t *testing.T) {
	env := newTestFlow()
	// Callback server that never delivers a result.
	env.flow.startServer = func(_, _, _ string) (<-chan platform.CallbackResult, string, func()) {
		return make(chan platform.CallbackResult), "http://127.0.0.1:4242/callback", func() {
			select {
			case env.fake.cleanupCh <- struct{}{}:
			default:
			}
		}
	}
	env.flow.timeout = 30 * time.Millisecond

	env.flow.Start("github", "https://example.com/authorize")

	select {
	case got := <-env.ci.ch:
		if got != "mcp-decline github" {
			t.Errorf("command = %q, want mcp-decline github", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("flow did not decline after timeout")
	}
	select {
	case <-env.fake.cleanupCh:
	case <-time.After(2 * time.Second):
		t.Fatal("flow did not clean up after timeout")
	}
	if !strings.Contains(env.out.String(), "timed out") {
		t.Errorf("output = %q, want the timeout reason", env.out.String())
	}
}

// The manual policy (plainio on a terminal) hands the server to the
// adapter and keeps the flow alive without declining — the session
// completes the server when the typed :mcp-authorize arrives.
func TestFlow_UnresolvedWaitManualKeepsWaiting(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = func(_, _, _ string) (<-chan platform.CallbackResult, string, func()) {
		return make(chan platform.CallbackResult), "http://127.0.0.1:4242/callback", func() {
			select {
			case env.fake.cleanupCh <- struct{}{}:
			default:
			}
		}
	}
	env.flow.timeout = 30 * time.Millisecond
	var gotServer, gotRedirect, gotReason string
	env.flow.SetUnresolved(func(server, redirectURI, reason string) Action {
		gotServer, gotRedirect, gotReason = server, redirectURI, reason
		return WaitManual
	})

	env.flow.Start("github", "https://example.com/authorize")

	select {
	case <-env.fake.cleanupCh:
	case <-time.After(2 * time.Second):
		t.Fatal("flow did not stop waiting after timeout")
	}
	if gotServer != "github" || gotRedirect != "http://127.0.0.1:4242/callback" {
		t.Errorf("unresolved args = %q, %q; want server+redirect URI", gotServer, gotRedirect)
	}
	if !strings.Contains(gotReason, "timed out") {
		t.Errorf("reason = %q, want timeout text", gotReason)
	}
	if len(env.ci.ch) != 0 {
		t.Error("manual path must not decline the server")
	}
}

// The browser could not be opened: the automatic path cannot receive a
// callback, so with a nil policy the server is declined immediately rather
// than left hanging.
func TestFlow_BrowserOpenFailureDeclines(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = func(_, _, _ string) (<-chan platform.CallbackResult, string, func()) {
		return make(chan platform.CallbackResult), "http://127.0.0.1:4242/callback", func() {
			select {
			case env.fake.cleanupCh <- struct{}{}:
			default:
			}
		}
	}
	env.flow.openURL = func(string) error { return errors.New("no DISPLAY") }
	env.flow.timeout = 30 * time.Second

	env.flow.Start("github", "https://example.com/authorize")

	select {
	case got := <-env.ci.ch:
		if got != "mcp-decline github" {
			t.Errorf("command = %q, want mcp-decline github", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("flow did not decline after browser open failure")
	}
	<-env.fake.cleanupCh

	if !strings.Contains(env.out.String(), "failed to open browser: no DISPLAY") {
		t.Errorf("output = %q, want the open failure as the reason", env.out.String())
	}
}

func TestFlow_AbortStopsWaiting(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = func(_, _, _ string) (<-chan platform.CallbackResult, string, func()) {
		return make(chan platform.CallbackResult), "http://127.0.0.1:4242/callback", func() {
			select {
			case env.fake.cleanupCh <- struct{}{}:
			default:
			}
		}
	}

	env.flow.Start("github", "https://example.com/authorize")
	env.flow.Abort()

	select {
	case <-env.fake.cleanupCh:
	case <-time.After(2 * time.Second):
		t.Fatal("flow did not stop after abort")
	}
	if len(env.ci.ch) != 0 {
		t.Error("abort must not send any CI frame")
	}
}

func TestFlow_AbortIsIdempotent(t *testing.T) {
	env := newTestFlow()
	env.flow.Abort()
	env.flow.Abort() // must not panic
}

func TestFlow_ConnectedCancelsFlow(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = func(_, _, _ string) (<-chan platform.CallbackResult, string, func()) {
		return make(chan platform.CallbackResult), "http://127.0.0.1:4242/callback", func() {
			select {
			case env.fake.cleanupCh <- struct{}{}:
			default:
			}
		}
	}

	env.flow.Start("github", "https://example.com/authorize")
	env.flow.Connected("github") // authorization completed via manual :mcp-authorize

	select {
	case <-env.fake.cleanupCh:
	case <-time.After(2 * time.Second):
		t.Fatal("flow did not stop after server connected")
	}
	if len(env.ci.ch) != 0 {
		t.Error("connected must not send any CI frame")
	}

	// A later abort must not double-close the run's cancel channel.
	env.flow.Abort()
}

func TestFlow_ConnectedUnknownServerIsNoop(t *testing.T) {
	env := newTestFlow()
	env.flow.Connected("nonexistent") // must not panic
	env.flow.Abort()
}

func TestFlow_TwoServersRunConcurrently(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = env.fake.start(platform.CallbackResult{Code: "code-v"})

	env.flow.Start("vercel", "https://v.example/authorize")
	env.flow.Start("github", "https://g.example/authorize")

	var got strings.Builder
	for i := 0; i < 2; i++ {
		select {
		case cmd := <-env.ci.ch:
			got.WriteString(cmd)
			got.WriteString("\n")
		case <-time.After(2 * time.Second):
			t.Fatal("expected 2 commands (one per server)")
		}
	}
	if !strings.Contains(got.String(), "mcp-authorize vercel code-v http://127.0.0.1:4242/callback") {
		t.Errorf("commands = %q, want vercel confirm", got.String())
	}
	if !strings.Contains(got.String(), "mcp-authorize github code-v http://127.0.0.1:4242/callback") {
		t.Errorf("commands = %q, want github confirm", got.String())
	}
}

// TestFlow_IgnoresDuplicateStartForSameServer pins the guard in Start, and its
// shape is the assertion: the first flow is held inside its callback server,
// because "already in flight" is the state the guard is about.
//
// Calling Start twice in a row does not establish that state. The fake answers
// immediately, and run deletes the server's entry when the flow ends, so a first
// flow that finishes between the two calls leaves nothing to suppress — and then a
// second flow is the program being right. A check written that way measures the
// scheduler instead: it passed here for years and failed on a loaded runner,
// reporting a duplicate the program had every reason to allow.
func TestFlow_IgnoresDuplicateStartForSameServer(t *testing.T) {
	env := newTestFlow()
	env.fake.gate = make(chan struct{})
	env.flow.startServer = env.fake.start(platform.CallbackResult{Code: "code"})

	env.flow.Start("github", "https://g.example/authorize")
	inFlight := env.registered("github") // Start registers before it returns
	if inFlight == nil {
		t.Fatal("the first Start registered no flow")
	}

	env.flow.Start("github", "https://g.example/authorize2") // duplicate — ignored
	if after := env.registered("github"); after != inFlight {
		t.Error("a duplicate start replaced the in-flight flow: Start must ignore a server that already has one")
	}

	close(env.fake.gate) // the one flow may finish now
	got := <-env.ci.ch
	if got != "mcp-authorize github code http://127.0.0.1:4242/callback" {
		t.Errorf("command = %q, want github confirm", got)
	}
	<-env.fake.cleanupCh
}

// TestFlow_SendsConfirmWithIss verifies that the RFC 9207 iss parameter
// from the callback is forwarded as the 4th :mcp-authorize argument.
func TestFlow_SendsConfirmWithIss(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = env.fake.start(platform.CallbackResult{
		Code: "auth-code-123",
		Iss:  "https://auth.example.com",
	})

	env.flow.Start("github", "https://example.com/authorize")

	got := <-env.ci.ch
	want := "mcp-authorize github auth-code-123 http://127.0.0.1:4242/callback https://auth.example.com"
	if got != want {
		t.Errorf("command = %q, want %q", got, want)
	}
	<-env.fake.cleanupCh
}

// TestFlow_SendsConfirmWithoutIss verifies that no trailing iss argument is
// appended when the callback carried none.
func TestFlow_SendsConfirmWithoutIss(t *testing.T) {
	env := newTestFlow()
	env.flow.startServer = env.fake.start(platform.CallbackResult{Code: "auth-code-123"})

	env.flow.Start("github", "https://example.com/authorize")

	got := <-env.ci.ch
	want := "mcp-authorize github auth-code-123 http://127.0.0.1:4242/callback"
	if got != want {
		t.Errorf("command = %q, want %q", got, want)
	}
	<-env.fake.cleanupCh
}

// With the manual policy a browser-open failure must NOT abandon the
// server: the flow keeps waiting and still submits a code if the callback
// arrives (the interactive user may have opened the URL by hand).
func TestFlow_WaitManualOnBrowserOpenFailureStillWaitsForCallback(t *testing.T) {
	env := newTestFlow()
	resultCh := make(chan platform.CallbackResult, 1)
	env.flow.startServer = func(_, _, _ string) (<-chan platform.CallbackResult, string, func()) {
		return resultCh, "http://127.0.0.1:4242/callback", func() {}
	}
	env.flow.openURL = func(string) error { return errors.New("no DISPLAY") }
	env.flow.SetUnresolved(func(server, redirectURI, reason string) Action { return WaitManual })
	env.flow.timeout = 30 * time.Second

	env.flow.Start("github", "https://example.com/authorize")

	resultCh <- platform.CallbackResult{Code: "code-1"}

	select {
	case got := <-env.ci.ch:
		if got != "mcp-authorize github code-1 http://127.0.0.1:4242/callback" {
			t.Errorf("command = %q, want confirm after waiting past the open failure", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("flow did not submit the code after a browser-open failure with the manual policy")
	}
}

// A failure line goes to the error sink when one is installed (the TUI's
// error window) while progress stays on printf; with no error sink (the plain
// adapters) both keep going to printf, as before.
func TestFlow_ErrorLinesUseTheErrorSinkWhenSet(t *testing.T) {
	ci := newSendCapture()
	var progress, failures syncBuffer
	flow := New(ci.send, progress.printf)
	flow.SetErrorf(failures.printf)
	flow.openURL = func(string) error { return nil }

	cleanupCh := make(chan struct{}, 1)
	fake := &fakeCallbackServer{cleanupCh: cleanupCh}
	flow.startServer = fake.start(platform.CallbackResult{Err: errors.New("state mismatch")})

	flow.Start("github", "https://example.com/authorize?redirect_uri={{redirect_uri}}&state={{state}}")

	if got := <-ci.ch; got != "mcp-decline github" {
		t.Errorf("command = %q, want mcp-decline github", got)
	}
	<-cleanupCh

	if strings.Contains(progress.String(), "state mismatch") {
		t.Errorf("progress stream carries the failure: %q", progress.String())
	}
	if !strings.Contains(failures.String(), "state mismatch") {
		t.Errorf("failure stream = %q, want the callback error", failures.String())
	}
	if !strings.Contains(progress.String(), "opening browser") {
		t.Errorf("progress stream = %q, want the progress lines", progress.String())
	}
	if strings.Contains(failures.String(), "opening browser") {
		t.Errorf("failure stream carries progress: %q", failures.String())
	}
}
