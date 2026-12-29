package mcp

// Resource catalogs, as something the model asks for.
//
// A template is not a resource: it is a URI pattern the model fills in and then
// reads. What a server exposes is data, so it is a tool call rather than prompt
// content — fetched when something needs it, and paid for once instead of on
// every request for the life of the session.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/tools"
)

func templateClient(responses ...json.RawMessage) *Client {
	c := NewClient(ServerConfig{Name: "db"})
	c.adapter = NewAdapterV20260728()
	c.state.Store(int32(StateReady))
	c.storeTransport(newMockTransport(responses))
	return c
}

// catalogManager serves the given tools/call results in order.
func catalogManager(t *testing.T, responses ...string) *Manager {
	t.Helper()

	msgs := make([]json.RawMessage, 0, len(responses))
	for _, r := range responses {
		msg, err := json.Marshal(jsonrpcResponse{
			JSONRPC: "2.0", ID: requestID("1"), Result: json.RawMessage(r),
		})
		if err != nil {
			t.Fatal(err)
		}
		msgs = append(msgs, msg)
	}

	c := NewClient(ServerConfig{Name: "db"})
	c.adapter = NewAdapterV20260728()
	c.state.Store(int32(StateReady))
	c.storeTransport(newMockTransport(msgs))

	m := &Manager{}
	m.clients.Store([]*Client{c})
	return m
}

// callTool runs a zero-argument tool and returns the text it produced.
func callTool(t *testing.T, tool chat.Tool) string {
	t.Helper()
	parts, err := tool.Execute(context.Background(), nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var b strings.Builder
	for _, p := range parts {
		if tp, ok := p.(*chat.TextPart); ok {
			b.WriteString(tp.Text)
		}
	}
	return b.String()
}

// TestListResourceTemplatesPaginates: the list follows nextCursor like every
// other list method.
func TestListResourceTemplatesPaginates(t *testing.T) {
	page := func(templates []ResourceTemplate, next string) json.RawMessage {
		result, err := json.Marshal(ListResourceTemplatesResult{ResourceTemplates: templates, NextCursor: next})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		msg, err := json.Marshal(jsonrpcResponse{JSONRPC: "2.0", ID: requestID("1"), Result: result})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return msg
	}

	c := templateClient(
		page([]ResourceTemplate{{URITemplate: "file:///{a}", Name: "a"}}, "next"),
		page([]ResourceTemplate{{URITemplate: "file:///{b}", Name: "b"}}, ""),
	)

	got, err := c.ListResourceTemplates(context.Background())
	if err != nil {
		t.Fatalf("ListResourceTemplates: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d templates, want 2", len(got))
	}
	if got[0].URITemplate != "file:///{a}" || got[1].URITemplate != "file:///{b}" {
		t.Errorf("templates = %+v, want both pages in order", got)
	}
}

// TestListResourcesToolRendersBothKinds: one call answers "what can I read",
// which is both questions.
func TestListResourcesToolRendersBothKinds(t *testing.T) {
	m := catalogManager(t,
		`{"resources":[{"uri":"file:///a","name":"a","description":"first"}]}`,
		`{"resourceTemplates":[{"uriTemplate":"file:///{path}","name":"project files"}]}`,
	)

	out := callTool(t, newListResourcesTool("db", m))

	for _, want := range []string{"file:///a", "first", "file:///{path}", "project files", "Resource templates"} {
		if !strings.Contains(out, want) {
			t.Errorf("catalog = %q, want it to mention %q", out, want)
		}
	}
}

// TestListResourcesToolNamesAnEmptyServer: a server that declares the capability
// and has nothing says so, rather than returning nothing at all.
func TestListResourcesToolNamesAnEmptyServer(t *testing.T) {
	m := catalogManager(t, `{"resources":[]}`, `{"resourceTemplates":[]}`)

	out := callTool(t, newListResourcesTool("db", m))
	if !strings.Contains(out, "no resources") {
		t.Errorf("catalog = %q, want it to say there are none", out)
	}
}

// TestListResourcesToolSurvivesATemplatesFailure: the resources already listed
// are real, so a failed second half is a note rather than a lost answer.
func TestListResourcesToolSurvivesATemplatesFailure(t *testing.T) {
	msgs := []json.RawMessage{}
	resources, _ := json.Marshal(jsonrpcResponse{
		JSONRPC: "2.0", ID: requestID("1"),
		Result: json.RawMessage(`{"resources":[{"uri":"file:///a","name":"a"}]}`),
	})
	noSuchMethod, _ := json.Marshal(jsonrpcResponse{
		JSONRPC: "2.0", ID: requestID("2"),
		Error: &jsonrpcError{Code: -32601, Message: "Method not found"},
	})
	msgs = append(msgs, resources, noSuchMethod)

	c := NewClient(ServerConfig{Name: "db"})
	c.adapter = NewAdapterV20260728()
	c.state.Store(int32(StateReady))
	c.storeTransport(newMockTransport(msgs))
	m := &Manager{}
	m.clients.Store([]*Client{c})

	out := callTool(t, newListResourcesTool("db", m))
	if !strings.Contains(out, "file:///a") {
		t.Errorf("catalog = %q, want the resources the server did list", out)
	}
	if !strings.Contains(out, "templates unavailable") {
		t.Errorf("catalog = %q, want the failed half named", out)
	}
}

// TestCataloguesAreNotInThePrompt is the point of the change: what a server
// exposes is asked for, not frozen into every request.
func TestCataloguesAreNotInThePrompt(t *testing.T) {
	in := NewInitializer([]ServerConfig{{Name: "db"}})

	var evt InitEvent
	in.buildFinalResults(map[string]serverResult{
		"db": {name: "db", hasResources: true, hasPrompts: true},
	}, &evt)

	if evt.SysFragment != "" {
		t.Errorf("fragment = %q, want nothing from a server with no instructions", evt.SysFragment)
	}

	want := map[string]bool{
		"db-read-resource": false, "db-list-resources": false,
		"db-get-prompt": false, "db-list-prompts": false,
	}
	for _, tool := range evt.Tools {
		if _, ok := want[tool.Definition.Name]; ok {
			want[tool.Definition.Name] = true
		}
	}
	for name, found := range want {
		if !found {
			t.Errorf("tools missing %q; both halves of each catalog need a way in", name)
		}
	}
}

// TestServerToolCannotShadowAnInjectedOne: a server that ships its own tool
// called "list_resources" keeps it, in the server's own namespace, while the
// injected catalog lister keeps the plain name. Neither is shadowed, neither is
// renamed to escape a collision, and the injected read_resource points at the
// lister that actually exists.
func TestServerToolCannotShadowAnInjectedOne(t *testing.T) {
	in := NewInitializer([]ServerConfig{{Name: "db"}})

	var evt InitEvent
	in.buildFinalResults(map[string]serverResult{
		"db": {name: "db", hasResources: true, tools: []Tool{{
			Name:        "list_resources",
			Description: "The server's own tool that has nothing to do with resources",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
		}}},
	}, &evt)

	descs := make(map[string]string, len(evt.Tools))
	names := make([]string, 0, len(evt.Tools))
	for _, tool := range evt.Tools {
		descs[tool.Definition.Name] = tool.Definition.Description
		names = append(names, tool.Definition.Name)
		if strings.HasSuffix(tool.Definition.Name, "-2") {
			t.Errorf("tool %q was renamed by dedupe; the two namespaces should not have collided", tool.Definition.Name)
		}
	}

	if _, ok := descs["db--list_resources"]; !ok {
		t.Fatalf("tools = %v, want the server's own tool under db--list_resources", names)
	}
	lister, ok := descs["db-list-resources"]
	if !ok {
		t.Fatalf("tools = %v, want the injected catalog lister under db-list-resources", names)
	}
	if !strings.Contains(lister, "List the resources and resource templates") {
		t.Errorf("db-list-resources = %q, want the injected catalog lister", lister)
	}
	if d := descs["db-read-resource"]; !strings.Contains(d, "db-list-resources") {
		t.Errorf("db-read-resource = %q, want it to name the injected lister db-list-resources", d)
	}
}

// A resource read is remote-server-chosen text and is re-sent on every later
// turn, so it carries the same 64KB budget a tools/call result does: the text
// that crosses it is cut and says so, and nothing after it is added.
func TestReadResourceTextIsBoundedLikeAToolResult(t *testing.T) {
	big := strings.Repeat("x", maxToolResultText+2048)
	result, err := json.Marshal(ReadResourceResult{Contents: []ResourceContents{{URI: "file:///big", Text: big}}})
	if err != nil {
		t.Fatal(err)
	}
	m := catalogManager(t, string(result))

	out := toolText(t, newReadResourceTool("db", m), `{"uri":"file:///big"}`)
	if !strings.Contains(out, "MCP tool output truncated") {
		t.Errorf("a >64KB resource was not marked truncated (len %d)", len(out))
	}
	if len(out) > maxToolResultText+200 {
		t.Errorf("resource text = %d bytes, want it bounded near %d", len(out), maxToolResultText)
	}
}

// A prompt answer can carry many messages, each chosen by the server; the same
// budget applies to the whole result.
func TestGetPromptTextIsBoundedLikeAToolResult(t *testing.T) {
	big := strings.Repeat("y", maxToolResultText+2048)
	result, err := json.Marshal(GetPromptResult{Messages: []PromptMessage{{
		Role:    RoleUser,
		Content: ToolContent{Type: "text", Text: big},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	m := catalogManager(t, string(result))

	out := toolText(t, newGetPromptTool("db", m), `{"name":"p"}`)
	if !strings.Contains(out, "MCP tool output truncated") {
		t.Errorf("a >64KB prompt was not marked truncated (len %d)", len(out))
	}
	if len(out) > maxToolResultText+200 {
		t.Errorf("prompt text = %d bytes, want it bounded near %d", len(out), maxToolResultText)
	}
}

// toolText executes a tool with an argument object and returns its text parts.
func toolText(t *testing.T, tool chat.Tool, input string) string {
	t.Helper()
	parts, err := tool.Execute(context.Background(), json.RawMessage(input))
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var b strings.Builder
	for _, p := range parts {
		if tp, ok := p.(*chat.TextPart); ok {
			b.WriteString(tp.Text)
		}
	}
	return b.String()
}

// An embedded resource blob is not on executeMCPTool's top-level content
// check: a blob over the media ceiling must become a note, as a top-level
// image/audio part does, or it reaches the wire as a data URI that overflows
// the frame budget.
func TestResourceBlobOverTheMediaLimitBecomesANote(t *testing.T) {
	big := strings.Repeat("A", tools.MaxMediaBytes+4)
	part := convertResourceContents(&ResourceContents{
		URI:      "file:///big.png",
		MIMEType: "image/png",
		Blob:     big,
	}, "srv")
	tp, ok := part.(*chat.TextPart)
	if !ok {
		t.Fatalf("part = %T, want a text note instead of media", part)
	}
	if !strings.Contains(tp.Text, "media limit") || !strings.Contains(tp.Text, "NOT delivered") {
		t.Errorf("note = %q, want it to name the limit", tp.Text)
	}
}
