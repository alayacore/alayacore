package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestRequest builds a POST request with a context for EnrichRequest tests.
func newTestRequest(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// TestEnrichRequest_McpNameEncoding verifies the Mcp-Name header encoding
// rules: plain ASCII values are sent as-is; values that cannot be safely
// represented as plain ASCII header values use the Base64 sentinel format;
// values that already match the sentinel pattern are re-encoded to avoid
// ambiguity.
func TestEnrichRequest_McpNameEncoding(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		params   string
		wantName string
	}{
		{
			name:     "plain ascii tool name",
			method:   "tools/call",
			params:   `{"name":"get_weather"}`,
			wantName: "get_weather",
		},
		{
			name:     "non-ascii tool name",
			method:   "tools/call",
			params:   `{"name":"获取天气"}`,
			wantName: "=?base64?" + base64.StdEncoding.EncodeToString([]byte("获取天气")) + "?=",
		},
		{
			name:     "resource uri with non-ascii",
			method:   "resources/read",
			params:   `{"uri":"file:///tmp/测试.txt"}`,
			wantName: "=?base64?" + base64.StdEncoding.EncodeToString([]byte("file:///tmp/测试.txt")) + "?=",
		},
		{
			name:     "prompt name with control char",
			method:   "prompts/get",
			params:   `{"name":"line1\nline2"}`,
			wantName: "=?base64?" + base64.StdEncoding.EncodeToString([]byte("line1\nline2")) + "?=",
		},
		{
			name:     "value matching sentinel pattern is re-encoded",
			method:   "tools/call",
			params:   `{"name":"=?base64?literal?="}`,
			wantName: "=?base64?" + base64.StdEncoding.EncodeToString([]byte("=?base64?literal?=")) + "?=",
		},
	}

	adapter := NewAdapterV20260728()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newTestRequest(t)
			adapter.EnrichRequest(req, tt.method, json.RawMessage(tt.params))
			if got := req.Header.Get("Mcp-Name"); got != tt.wantName {
				t.Errorf("Mcp-Name = %q, want %q", got, tt.wantName)
			}
		})
	}
}

// TestEnrichRequest_McpNameAbsent verifies that methods other than
// tools/call, resources/read, and prompts/get do not set Mcp-Name.
func TestEnrichRequest_McpNameAbsent(t *testing.T) {
	adapter := NewAdapterV20260728()

	req := newTestRequest(t)
	adapter.EnrichRequest(req, "tools/list", json.RawMessage(`{}`))
	if got := req.Header.Get("Mcp-Name"); got != "" {
		t.Errorf("Mcp-Name = %q, want empty for tools/list", got)
	}
}

// TestEnrichRequest_ProtocolVersionHeader verifies MCP-Protocol-Version
// is set on every request and matches the adapter's version.
func TestEnrichRequest_ProtocolVersionHeader(t *testing.T) {
	adapter := NewAdapterV20260728()

	req := newTestRequest(t)
	adapter.EnrichRequest(req, "tools/call", json.RawMessage(`{"name":"get_weather"}`))
	if got := req.Header.Get("MCP-Protocol-Version"); got != protocolVersion20260728 {
		t.Errorf("MCP-Protocol-Version = %q, want %q", got, protocolVersion20260728)
	}
	if got := req.Header.Get("Mcp-Method"); got != "tools/call" {
		t.Errorf("Mcp-Method = %q, want %q", got, "tools/call")
	}
}

// TestEnrichRequest_ParamHeaderReachesTheServer sends the enriched request
// through a real client, so the assertion covers the header actually being
// written rather than the map being populated. It uses the empty value on
// purpose: net/http has to emit the field even when its value is empty,
// because the server rejects the request when the body carries a value the
// matching header does not mirror.
func TestEnrichRequest_ParamHeaderReachesTheServer(t *testing.T) {
	type received struct {
		present bool
		value   string
	}
	got := make(chan received, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values, present := r.Header["Mcp-Param-Region"]
		rx := received{present: present}
		if present && len(values) > 0 {
			rx.value = values[0]
		}
		got <- rx
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	adapter := NewAdapterV20260728()
	adapter.SetToolHeaderMappings([]Tool{{
		Name: "execute_sql",
		HeaderMappings: []HeaderMapping{
			{ParamPath: []string{"region"}, HeaderName: "Region", ParamType: schemaTypeString},
		},
	}})

	params := json.RawMessage(`{"name":"execute_sql","arguments":{"region":""}}`)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+string(params)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	adapter.EnrichRequest(req, methodCallTool, params)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	rx := <-got
	if !rx.present {
		t.Fatal("server received no Mcp-Param-Region header")
	}
	if rx.value != "" {
		t.Errorf("Mcp-Param-Region = %q, want empty", rx.value)
	}
}
