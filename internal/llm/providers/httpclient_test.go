package providers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/debug"
)

func TestNewHTTPClient(t *testing.T) {
	client, err := NewHTTPClient("", t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if client == nil {
		t.Fatal("NewHTTPClient returned nil")
		return
	}

	transport, ok := client.Transport.(*DebugTransport)
	if !ok {
		t.Fatalf("expected *DebugTransport, got %T", client.Transport)
	}

	if transport.Writer == nil {
		t.Error("expected non-nil Writer")
	} else {
		t.Cleanup(func() { transport.Writer.(io.Closer).Close() })
	}

	if transport.Transport == nil {
		t.Error("expected non-nil underlying Transport")
	}
}

func TestNewHTTPClientWithProxyAndDebug(t *testing.T) {
	client, err := NewHTTPClient("http://127.0.0.1:7890", t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
		return
	}
	if client == nil {
		t.Fatal("NewHTTPClientWithProxyAndDebug returned nil")
		return
	}

	transport, ok := client.Transport.(*DebugTransport)
	if !ok {
		t.Fatalf("expected *DebugTransport, got %T", client.Transport)
	}

	if transport.Writer == nil {
		t.Error("expected non-nil Writer on debug transport")
	} else {
		t.Cleanup(func() { transport.Writer.(io.Closer).Close() })
	}

	innerTransport, ok := transport.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected inner *http.Transport, got %T", transport.Transport)
	}
	if innerTransport.Proxy == nil {
		t.Error("expected Proxy func to be set on inner transport")
	}
}

func TestNewHTTPClientWithProxyAndDebug_InvalidProxy(t *testing.T) {
	_, err := NewHTTPClient("://invalid", "")
	if err == nil {
		t.Fatal("expected error for invalid proxy URL, got nil")
	}
}

func TestDebugTransport_RoundTrip_WithoutBody(t *testing.T) {
	var logBuf strings.Builder
	transport := &DebugTransport{
		Transport: &mockRoundTripper{},
		Writer:    &logBuf,
	}

	req, err := http.NewRequestWithContext(context.Background(), "GET", "http://example.com/test", http.NoBody)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}

	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip failed: %v", err)
		return
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
		return
	}
	resp.Body.Close()

	log := logBuf.String()
	if !strings.Contains(log, ">>> Request") {
		t.Error("expected request log header")
	}
	if !strings.Contains(log, "GET") {
		t.Error("expected GET method in log")
	}
	if !strings.Contains(log, "/test") {
		t.Error("expected /test path in log")
	}
}

func TestDebugTransport_RoundTrip_WithBody(t *testing.T) {
	var logBuf strings.Builder
	transport := &DebugTransport{
		Transport: &mockRoundTripper{},
		Writer:    &logBuf,
	}

	body := strings.NewReader(`{"key":"value"}`)
	req, err := http.NewRequestWithContext(context.Background(), "POST", "http://example.com/api", body)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}

	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip failed: %v", err)
		return
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
		return
	}
	resp.Body.Close()

	log := logBuf.String()
	if !strings.Contains(log, ">>> Request") {
		t.Error("expected request log header")
	}
	if !strings.Contains(log, `"key"`) {
		t.Error("expected body content in log")
	}
	if !strings.Contains(log, "<<< Response") {
		t.Error("expected response log header")
	}
}

func TestDebugTransport_RoundTrip_AuthorizationHeader(t *testing.T) {
	var logBuf strings.Builder
	transport := &DebugTransport{
		Transport: &mockRoundTripper{},
		Writer:    &logBuf,
	}

	req, err := http.NewRequestWithContext(context.Background(), "POST", "http://example.com/api", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer sk-secret-key-12345")

	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip failed: %v", err)
		return
	}
	if resp == nil {
		t.Fatal("expected non-nil response")
		return
	}
	resp.Body.Close()

	log := logBuf.String()
	if strings.Contains(log, "sk-secret-key-12345") {
		t.Error("Authorization header value should be redacted in log")
	}
	if !strings.Contains(log, "***") {
		t.Error("expected redacted Authorization header (***)")
	}
}

func TestDebugTransport_RoundTrip_RequestError(t *testing.T) {
	var logBuf strings.Builder
	transport := &DebugTransport{
		Transport: &mockRoundTripper{err: errMockFailed},
		Writer:    &logBuf,
	}

	req, err := http.NewRequestWithContext(context.Background(), "GET", "http://example.com/api", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}

	resp, err := transport.RoundTrip(req)
	if err == nil {
		t.Fatal("expected error from failing round tripper")
	}
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}

	log := logBuf.String()
	if !strings.Contains(log, "Request failed") {
		t.Error("expected failure log entry, got:", log)
	}
}

// mockRoundTripper implements http.RoundTripper for testing.
type mockRoundTripper struct {
	err error
}

var errMockFailed = errors.New("mock failure")

func (m *mockRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("")),
	}, nil
}

func TestNewDebugWriter_NotNil(t *testing.T) {
	w, err := debug.NewDebugWriter(t.TempDir(), "alayacore-debug-api-test")
	if err != nil {
		t.Fatalf("NewDebugWriter: %v", err)
	}
	if w == nil {
		t.Fatal("NewDebugWriter returned nil")
	}
	w.Close()
}

// The HTTP/1.1 rule (internal/httpx) has to reach every client this package
// builds, not only the constructor it comes from. Each shape NewHTTPClient can
// return is checked here, because a bespoke client added back on any of these
// paths is exactly how the rule would be lost again.
func TestNewHTTPClientPinsHTTP1(t *testing.T) {
	debugDir := t.TempDir()
	cases := map[string]struct{ proxy, debug string }{
		"plain":        {},
		"debug":        {debug: debugDir},
		"proxy":        {proxy: "http://127.0.0.1:7890"},
		"proxy, debug": {proxy: "http://127.0.0.1:7890", debug: debugDir},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			client, err := NewHTTPClient(tc.proxy, tc.debug)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			rt := client.Transport
			if dt, ok := rt.(*DebugTransport); ok {
				t.Cleanup(func() { _ = dt.Writer.(io.Closer).Close() })
				rt = dt.Transport
			}
			ht, ok := rt.(*http.Transport)
			if !ok {
				t.Fatalf("transport is %T, want *http.Transport", rt)
			}
			if ht.Protocols == nil || ht.Protocols.HTTP2() {
				t.Errorf("Protocols = %v, want HTTP/1.1 only", ht.Protocols)
			}
			if ht.TLSClientConfig == nil {
				t.Fatal("TLSClientConfig is nil, so the ALPN offer is not this package's")
			}
			if slices.Contains(ht.TLSClientConfig.NextProtos, "h2") {
				t.Errorf("NextProtos = %v, want no h2 in the ALPN offer", ht.TLSClientConfig.NextProtos)
			}
		})
	}
}

// A streamed response is passed through as it arrives — that is the whole point
// of the debug log for a streaming answer — and the response's content type is
// what decides it. It used to be the *request's* `stream` field, which only the
// OpenAI-shaped protocols carry: Gemini streams by endpoint
// (`:streamGenerateContent`) and has no such field, so every Gemini answer was
// buffered whole and logged, and delivered, as one lump.
func TestDebugTransportStreamsByResponseContentType(t *testing.T) {
	pr, pw := io.Pipe()
	var log strings.Builder
	tr := &DebugTransport{
		Writer: &log,
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Proto:      "HTTP/1.1",
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       pr,
			}, nil
		}),
	}

	// A request with no `stream` field at all — Gemini's shape.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		"https://example.test/v1beta/models/m:streamGenerateContent", strings.NewReader(`{"contents":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.RoundTrip(req) //nolint:bodyclose // a custom RoundTripper's response; the defer below closes it
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	done := make(chan string, 1)
	go func() {
		buf := make([]byte, 64)
		n, _ := resp.Body.Read(buf)
		done <- string(buf[:n])
	}()
	_, _ = io.WriteString(pw, "data: {\"candidates\":[]}\n\n")

	select {
	case first := <-done:
		if !strings.Contains(first, "candidates") {
			t.Errorf("first read = %q, want the first chunk", first)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the first read blocked: the stream was buffered instead of passed through")
	}
	_ = pw.Close()
}

// roundTripFunc is a RoundTripper from a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
