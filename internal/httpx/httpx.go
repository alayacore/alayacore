// Package httpx owns the one rule this program has about reaching the network:
// it speaks HTTP/1.1 and nothing else.
//
// Why, in one sentence: every request this program makes is sequential — one
// model step at a time, one JSON-RPC call at a time — so HTTP/2's multiplexing
// buys nothing, and what it costs is a failure this program cannot detect.
//
// HTTP/2 carries every request to a host on one connection. A connection that
// stops delivering frames without a FIN or an RST — a VPN flap, a NAT table
// aging out, an intermediary that drops the flow — therefore takes every later
// request with it: the writes still succeed, the reads never return, no error is
// raised, so nothing is retried, nothing is reported, and the connection is
// never replaced. The client stays blind until the process restarts, and the
// user is left with a spinner and no answer.
//
// HTTP/1.1 has the same "a silent peer cannot be detected" property, but it
// cannot spread. A connection with a request in flight is never returned to the
// idle pool, so a hang is confined to that one request — which the caller can
// end, because canceling a request is local and needs no peer. A connection
// that dies while idle is reaped by IdleConnTimeout.
//
// Everything else stays http.DefaultTransport's: the dial and TLS handshake
// deadlines, keep-alive, and the idle limits. Only the protocol set is narrowed,
// in both of the places that decide it: Protocols, and the ALPN list the
// handshake offers — the half a server actually reads.
//
// One rule, one place: every HTTP client in this tree is built from
// NewTransport. A second client that reached the network on its own would
// negotiate HTTP/2 again, and this failure would return by that road.
package httpx

import (
	"crypto/tls"
	"fmt"
	"net/http"
)

// NewTransport returns a transport that offers and accepts HTTP/1.1 only.
//
// A clone of http.DefaultTransport, not a zero value: a zero-value Transport has
// no dial deadline, no TLS handshake deadline and no idle limit, so an endpoint
// that accepts the connection and then goes quiet would hang there forever. The
// deadlines are Go's, not this package's — restating them here would be numbers
// to keep in step with the standard library by hand.
func NewTransport() *http.Transport {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		// Nothing in this program replaces http.DefaultTransport, and this
		// assertion is what keeps that true rather than assumed. It is a panic
		// rather than a fallback because a fresh Transport would silently lose
		// the deadlines above — the exact trade this function exists to refuse.
		panic(fmt.Sprintf("httpx: http.DefaultTransport is %T, want *http.Transport", http.DefaultTransport))
	}

	t := base.Clone()
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	t.Protocols = protocols

	// Not redundant with Protocols: Clone copies DefaultTransport's TLS config,
	// whose NextProtos already lists "h2", and nothing trims that list once
	// Protocols says HTTP/2 is off. The offer is what a server reads.
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = new(tls.Config)
	}
	t.TLSClientConfig.NextProtos = []string{"http/1.1"}

	return t
}
