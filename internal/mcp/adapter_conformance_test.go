package mcp

// One conformance table for every protocol revision.
//
// Each revision is a separate file, copied from a neighbor and then corrected
// against its own document. That is deliberate — the protocol changes by
// revision, and several rules change with the transport as well — but a copied
// file is also a claim nobody re-checks, and the failure mode is silent: a
// wrong legacy adapter only misbehaves when someone connects to that kind of
// server.
//
// So every revision states its answers here, in one row, and the tests below
// hold it to them. Adding a revision means adding a row: the compiler cannot
// tell you what the new revision's answers are, but this table makes you say
// them out loud.

import (
	"context"
	"encoding/json"
	"testing"
)

// adapterFacts is what one revision claims, in terms the tests can check.
type adapterFacts struct {
	version string

	// answersServerRequests is false where the revision removed
	// server-to-client requests and forbids the client writing a response.
	answersServerRequests bool

	// resourceIndicator is true where RFC 8707 asks for the resource on
	// authorization and token requests.
	resourceIndicator bool

	// hasHTTP is false for the revision that predates Streamable HTTP.
	hasHTTP bool

	// rejectsBadHeaderTools is true where a tool definition with an invalid
	// x-mcp-header annotation must be dropped — and only over HTTP, where the
	// headers exist.
	rejectsBadHeaderTools bool

	// cancelOnHTTP is true where cancellation over HTTP is a notification
	// rather than the closing of the response stream.
	cancelOnHTTP bool
}

func adapterTable() []adapterFacts {
	return []adapterFacts{
		{
			version:               protocolVersion20241105,
			answersServerRequests: true,
			resourceIndicator:     false,
			hasHTTP:               false,
			rejectsBadHeaderTools: false,
			cancelOnHTTP:          true,
		},
		{
			version:               protocolVersion20250326,
			answersServerRequests: true,
			resourceIndicator:     false,
			hasHTTP:               true,
			rejectsBadHeaderTools: false,
			cancelOnHTTP:          true,
		},
		{
			version:               protocolVersion20250618,
			answersServerRequests: true,
			resourceIndicator:     false,
			hasHTTP:               true,
			rejectsBadHeaderTools: false,
			cancelOnHTTP:          true,
		},
		{
			version:               protocolVersion20251125,
			answersServerRequests: true,
			resourceIndicator:     false,
			hasHTTP:               true,
			rejectsBadHeaderTools: false,
			cancelOnHTTP:          true,
		},
		{
			version:               protocolVersion20260728,
			answersServerRequests: false,
			resourceIndicator:     true,
			hasHTTP:               true,
			rejectsBadHeaderTools: true,
			cancelOnHTTP:          false,
		},
	}
}

// clientOn builds a client whose transport is the given one, for the adapter
// questions that depend on both axes.
func clientOn(t *testing.T, version string, tp Transport) *Client {
	t.Helper()

	adapter, err := newAdapter(version)
	if err != nil {
		t.Fatalf("newAdapter(%q): %v", version, err)
	}
	c := NewClient(ServerConfig{Name: "srv", ProtoVersion: version})
	c.adapter = adapter
	c.storeTransport(tp)
	return c
}

// toolsForRules is a pair of definitions, one of which breaks the x-mcp-header
// rules: `number` may not be mirrored into a header.
func toolsForRules() []Tool {
	return []Tool{
		{
			Name: "bad",
			InputSchema: json.RawMessage(
				`{"type":"object","properties":{"n":{"type":"number","x-mcp-header":"N"}}}`),
		},
		{
			Name: "good",
			InputSchema: json.RawMessage(
				`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}`),
		},
	}
}

// TestAdapterKnowsItsVersion: a file copied from a neighbor and not corrected
// is the most likely mistake in this package, and the version string is the one
// line a copy forgets.
func TestAdapterKnowsItsVersion(t *testing.T) {
	for _, facts := range adapterTable() {
		t.Run(facts.version, func(t *testing.T) {
			adapter, err := newAdapter(facts.version)
			if err != nil {
				t.Fatalf("newAdapter: %v", err)
			}
			if got := adapter.ProtocolVersion(); got != facts.version {
				t.Errorf("ProtocolVersion() = %q, want %q", got, facts.version)
			}
		})
	}
}

// TestAdapterAnswers follows the table: each revision answers the questions the
// shared client used to answer by comparing version strings.
func TestAdapterAnswers(t *testing.T) {
	const serverURL = "https://example.com/mcp"

	for _, facts := range adapterTable() {
		t.Run(facts.version, func(t *testing.T) {
			adapter, err := newAdapter(facts.version)
			if err != nil {
				t.Fatalf("newAdapter: %v", err)
			}

			if got := adapter.AnswersServerRequests(); got != facts.answersServerRequests {
				t.Errorf("AnswersServerRequests() = %v, want %v", got, facts.answersServerRequests)
			}

			got := adapter.ResourceIndicator(serverURL)
			if facts.resourceIndicator && got != serverURL {
				t.Errorf("ResourceIndicator() = %q, want the server URL", got)
			}
			if !facts.resourceIndicator && got != "" {
				t.Errorf("ResourceIndicator() = %q, want empty", got)
			}

			// Cancellation: stdio never has a stream to close, so the
			// notification is always the mechanism there.
			if !adapter.CancelByNotification(&StdioTransport{}) {
				t.Error("CancelByNotification(stdio) = false, want true for every revision")
			}
			if got := adapter.CancelByNotification(&HTTPTransport{}); got != facts.cancelOnHTTP {
				t.Errorf("CancelByNotification(http) = %v, want %v", got, facts.cancelOnHTTP)
			}
		})
	}
}

// TestAdapterValidateConfig: the revision that predates Streamable HTTP refuses
// a URL before a transport is built; the others accept both.
func TestAdapterValidateConfig(t *testing.T) {
	for _, facts := range adapterTable() {
		t.Run(facts.version, func(t *testing.T) {
			adapter, err := newAdapter(facts.version)
			if err != nil {
				t.Fatalf("newAdapter: %v", err)
			}

			stdioCfg := ServerConfig{Name: "srv", Command: "npx", ProtoVersion: facts.version}
			if err := adapter.ValidateConfig(&stdioCfg); err != nil {
				t.Errorf("stdio config refused: %v", err)
			}

			httpCfg := ServerConfig{Name: "srv", URL: "https://example.com/mcp", ProtoVersion: facts.version}
			err = adapter.ValidateConfig(&httpCfg)
			if facts.hasHTTP && err != nil {
				t.Errorf("HTTP config refused: %v", err)
			}
			if !facts.hasHTTP && err == nil {
				t.Error("HTTP config accepted by a revision that has no HTTP transport")
			}
		})
	}
}

// TestAdapterPrepareTools: the header rules belong to Streamable HTTP, so over
// stdio every revision leaves the definitions alone — and over HTTP only the
// revision that defines the annotations drops the ones that break them.
func TestAdapterPrepareTools(t *testing.T) {
	for _, facts := range adapterTable() {
		t.Run(facts.version, func(t *testing.T) {
			stdioClient := clientOn(t, facts.version, &StdioTransport{})
			if got := stdioClient.adapter.PrepareTools(stdioClient, toolsForRules()); len(got) != 2 {
				t.Errorf("over stdio: %d tools, want both kept", len(got))
			}

			httpClient := clientOn(t, facts.version, &HTTPTransport{})
			got := httpClient.adapter.PrepareTools(httpClient, toolsForRules())
			if facts.rejectsBadHeaderTools {
				if len(got) != 1 || got[0].Name != "good" {
					t.Errorf("over HTTP: got %v, want only the valid definition", toolNames(got))
				}
				return
			}
			if len(got) != 2 {
				t.Errorf("over HTTP: got %v, want both kept", toolNames(got))
			}
		})
	}
}

// TestAdapterStartPushAsksForNothingWithoutCapability: no revision opens a
// stream for a server that never said it would report changes.
func TestAdapterStartPushAsksForNothingWithoutCapability(t *testing.T) {
	for _, facts := range adapterTable() {
		t.Run(facts.version, func(t *testing.T) {
			tp := newMockTransport(nil)
			c := clientOn(t, facts.version, tp)

			if err := c.adapter.StartPush(context.Background(), c); err != nil {
				t.Fatalf("StartPush: %v", err)
			}
			if len(tp.requests) != 0 {
				t.Errorf("sent %d requests, want none", len(tp.requests))
			}
		})
	}
}

// TestNewAdapterRefusesWhatItDoesNotKnow: the one place that names revisions
// says no to everything else, including an empty one.
func TestNewAdapterRefusesWhatItDoesNotKnow(t *testing.T) {
	for _, version := range []string{"", "1999-01-01", "2026-07-29"} {
		if adapter, err := newAdapter(version); err == nil {
			t.Errorf("newAdapter(%q) = %T, want an error", version, adapter)
		}
	}
}

func toolNames(tools []Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return names
}
