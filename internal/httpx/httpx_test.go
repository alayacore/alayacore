package httpx_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/alayacore/alayacore/internal/httpx"
)

func TestNewTransportOffersHTTP1Only(t *testing.T) {
	tr := httpx.NewTransport()
	if tr.Protocols == nil {
		t.Fatal("Protocols is nil, so this package is not the one deciding the protocol set")
	}
	if !tr.Protocols.HTTP1() {
		t.Error("HTTP/1.1 is not enabled")
	}
	if tr.Protocols.HTTP2() {
		t.Error("HTTP/2 is enabled")
	}
	if tr.Protocols.UnencryptedHTTP2() {
		t.Error("unencrypted HTTP/2 is enabled")
	}

	// The offer, not Protocols, is what a server reads.
	if tr.TLSClientConfig == nil {
		t.Fatal("TLSClientConfig is nil, so the ALPN offer is not this package's")
	}
	if slices.Contains(tr.TLSClientConfig.NextProtos, "h2") {
		t.Errorf("NextProtos = %v, want no h2 in the ALPN offer", tr.TLSClientConfig.NextProtos)
	}
}

// The deadlines are Go's, not this package's. A Transport built from scratch
// would pass the test above and still hang on an endpoint that accepts the
// connection and then goes quiet, so the clone is pinned here.
func TestNewTransportKeepsDefaultDeadlines(t *testing.T) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport is %T", http.DefaultTransport)
	}
	tr := httpx.NewTransport()
	if tr.TLSHandshakeTimeout != base.TLSHandshakeTimeout {
		t.Errorf("TLSHandshakeTimeout = %v, want %v", tr.TLSHandshakeTimeout, base.TLSHandshakeTimeout)
	}
	if tr.IdleConnTimeout != base.IdleConnTimeout {
		t.Errorf("IdleConnTimeout = %v, want %v", tr.IdleConnTimeout, base.IdleConnTimeout)
	}
	if tr.DialContext == nil {
		t.Error("DialContext is nil, so a connect has no deadline")
	}
}

// The property the rule exists for is what the client *offers*: a client that
// never puts "h2" in its ALPN list cannot be handed an HTTP/2 connection by any
// server, so the whole "one connection carries every request" failure is out of
// reach — not detected, unreachable.
//
// It is checked at the handshake rather than by a round trip because a server
// that offers both protocols is what a real endpoint is, and the offer is the
// cause of the negotiation rather than its symptom.
func TestNewTransportDoesNotOfferHTTP2(t *testing.T) {
	offered := handshakeOffer(t, func(rootCAs *x509.CertPool) *http.Client {
		tr := httpx.NewTransport()
		// Into the transport's own config, not a replacement: replacing it would
		// throw away the ALPN offer this test exists to inspect.
		tr.TLSClientConfig.RootCAs = rootCAs
		return &http.Client{Transport: tr}
	})
	if slices.Contains(offered, "h2") {
		t.Errorf("the client offered h2 (%v), so a server may select HTTP/2", offered)
	}

	// The control: an HTTP/2-capable client offers h2 to the same server, which
	// is what makes the assertion above able to fail for the right reason.
	h2Offered := handshakeOffer(t, func(rootCAs *x509.CertPool) *http.Client {
		return &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: rootCAs},
			ForceAttemptHTTP2: true,
		}}
	})
	if !slices.Contains(h2Offered, "h2") {
		t.Fatalf("control: an HTTP/2-capable client offered %v", h2Offered)
	}
}

// handshakeOffer serves one request to a client built by newClient and returns
// the ALPN protocols that client offered in its ClientHello.
func handshakeOffer(t *testing.T, newClient func(rootCAs *x509.CertPool) *http.Client) []string {
	t.Helper()

	var (
		mu      sync.Mutex
		offered []string
	)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.TLS = &tls.Config{
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			offered = hello.SupportedProtos
			mu.Unlock()
			return nil, nil
		},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	serverTransport, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("the test server's client uses %T", srv.Client().Transport)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := newClient(serverTransport.TLSClientConfig.RootCAs).Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(offered)
}
