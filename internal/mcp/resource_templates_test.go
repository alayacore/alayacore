package mcp

// resources/templates/list: the parameterized resources.
//
// A template is not a resource — it is a URI pattern the model fills in and then
// reads. Listing them is how the session learns that a server has more than what
// resources/list happened to enumerate, so they belong in the frozen prompt
// beside the plain resources, and they are read once, at the same moment.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func templateClient(responses ...json.RawMessage) *Client {
	c := NewClient(ServerConfig{Name: "db"})
	c.adapter = NewAdapterV20260728()
	c.state.Store(int32(StateReady))
	c.storeTransport(newMockTransport(responses))
	return c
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

// TestResourceTemplatesReachThePrompt: they are part of the view frozen at
// startup, so they are written into the prompt fragment once, with the read tool
// available even when the server listed no plain resources.
func TestResourceTemplatesReachThePrompt(t *testing.T) {
	in := NewInitializer([]ServerConfig{{Name: "db"}})

	var evt InitEvent
	in.buildFinalResults(map[string]serverResult{
		"db": {
			name: "db",
			templates: []ResourceTemplate{{
				URITemplate: "file:///{path}",
				Name:        "project files",
				Description: "any file in the project",
			}},
		},
	}, &evt)

	for _, want := range []string{"file:///{path}", "project files", "fill in the template"} {
		if !strings.Contains(evt.SysFragment, want) {
			t.Errorf("fragment = %q, want it to mention %q", evt.SysFragment, want)
		}
	}

	names := make([]string, 0, len(evt.Tools))
	for _, tool := range evt.Tools {
		names = append(names, tool.Definition.Name)
	}
	found := false
	for _, name := range names {
		if name == "db_read_resource" {
			found = true
		}
	}
	if !found {
		t.Errorf("tools = %v, want read_resource for a server with templates only", names)
	}
}

// TestTemplatesFailureDoesNotFailTheServer: templates describe what else is
// reachable. A server that cannot list them still serves the resources it did
// list, and dropping it would cost the session everything for a catalog.
func TestTemplatesFailureDoesNotFailTheServer(t *testing.T) {
	resources, err := json.Marshal(jsonrpcResponse{
		JSONRPC: "2.0", ID: requestID("1"),
		Result: json.RawMessage(`{"resources":[{"uri":"file:///a","name":"a"}]}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	noSuchMethod, err := json.Marshal(jsonrpcResponse{
		JSONRPC: "2.0", ID: requestID("2"),
		Error: &jsonrpcError{Code: -32601, Message: "Method not found"},
	})
	if err != nil {
		t.Fatal(err)
	}

	c := templateClient(resources, noSuchMethod)
	c.capabilities = ServerCapabilities{Resources: &ServerResourceCapabilities{}}

	in := NewInitializer([]ServerConfig{{Name: "db"}})
	var r serverResult
	r.name = "db"
	in.discoverCapabilities(context.Background(), c, &r)

	if len(r.resources) != 1 {
		t.Errorf("resources = %d, want the one the server did list", len(r.resources))
	}
	if len(r.templates) != 0 {
		t.Errorf("templates = %d, want none", len(r.templates))
	}

	// The failure was recorded, not turned into a server-level event.
	select {
	case evt := <-in.events:
		t.Fatalf("a templates failure emitted %+v, want a debug-log line only", evt)
	default:
	}
}
