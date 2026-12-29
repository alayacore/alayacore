package session

import (
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/mcp"
)

// MCP content is frozen into the request prefix — the tool list and the system
// prompt — when initialization finishes, and nothing rewrites it afterwards.
// The gate is mcpService.ready: once the terminal event has been applied, every
// later event is ignored. That single write is what keeps the provider's cache
// for the whole conversation valid, and it is the reason a server that changes
// during the session is answered with an error and a restart rather than a
// re-read.
func TestMCPResultsAreAppliedOnce(t *testing.T) {
	svc := newMCPService(mcp.NewInitializer(nil))

	first := svc.HandleEvent(&mcp.InitEvent{
		Type:        mcp.InitDone,
		Tools:       []chat.Tool{{Definition: chat.ToolDefinition{Name: "db__query"}}},
		SysFragment: "\n\nAvailable resources from MCP server \"db\": ...",
	})
	if first == nil || !first.ApplyResult {
		t.Fatalf("the first InitDone was not applied: %+v", first)
	}
	if len(first.Tools) != 1 || first.SysFragment == "" {
		t.Fatalf("applied result = %+v, want the tools and the fragment", first)
	}

	// Anything that arrives after it — a duplicate terminal event, a late
	// per-server event, a second initialization — must not be applied a second
	// time.
	second := svc.HandleEvent(&mcp.InitEvent{
		Type:        mcp.InitDone,
		Tools:       []chat.Tool{{Definition: chat.ToolDefinition{Name: "db_other"}}},
		SysFragment: "\n\nsomething else",
	})
	if second != nil {
		t.Fatalf("a second InitDone was applied: %+v — the frozen prefix was rewritten", second)
	}

	if late := svc.HandleEvent(&mcp.InitEvent{Type: mcp.InitConnecting, Server: "db"}); late != nil {
		t.Errorf("a per-server event after completion was applied: %+v", late)
	}
}

// Before the terminal event, results are not applied at all: the fragment and
// the tools are only ever handed over by InitDone, so a server that connects and
// then fails contributes nothing to the prefix.
func TestMCPResultsAreNotAppliedBeforeCompletion(t *testing.T) {
	svc := newMCPService(mcp.NewInitializer(nil))

	for _, evt := range []*mcp.InitEvent{
		{Type: mcp.InitConnecting, Server: "db"},
		{Type: mcp.InitConnected, Server: "db"},
		{Type: mcp.InitFailed, Server: "db", Error: "boom"},
	} {
		action := svc.HandleEvent(evt)
		if action == nil {
			t.Fatalf("%s: no action returned", evt.Type)
		}
		if action.ApplyResult {
			t.Errorf("%s: ApplyResult = true, want nothing written to the prefix", evt.Type)
		}
	}
}
