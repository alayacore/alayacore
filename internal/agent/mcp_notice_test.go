package agent

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/mcp"
)

// A post-initialization MCP report is an error frame, not a notification: the
// server it names is out of service for the rest of the session, and the user
// has to be able to tell it apart from a status line. The terse adapter decides
// what an error costs, and it needs the type to be right.
func TestHandleMCPNoticeWritesAnErrorFrame(t *testing.T) {
	out := &MockOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			SessionConfig: SessionConfig{Output: out},
		},
	}

	s.handleMCPNotice(mcp.Notice{Server: "db", Text: "server tool list changed, restart required"})

	if len(out.Messages) == 0 {
		t.Fatal("no frame was written")
	}
	frame := strings.Join(out.Messages, "")

	if !strings.Contains(frame, `"error"`) {
		t.Errorf("frame = %q, want an error frame", frame)
	}
	if strings.Contains(frame, `"notify"`) {
		t.Errorf("frame = %q, want an error rather than a notification", frame)
	}
	for _, want := range []string{"db", "tool list changed"} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame = %q, want it to mention %q", frame, want)
		}
	}
}

// The same report twice is two frames: the client is what deduplicates (a
// server that keeps changing reports once), and the session must not add a
// second rule that could swallow a different server's report.
func TestHandleMCPNoticeWritesEveryReportItIsGiven(t *testing.T) {
	out := &MockOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			SessionConfig: SessionConfig{Output: out},
		},
	}

	s.handleMCPNotice(mcp.Notice{Server: "a", Text: "connection lost"})
	s.handleMCPNotice(mcp.Notice{Server: "b", Text: "server tool list changed, restart required"})

	frame := strings.Join(out.Messages, "")
	if !strings.Contains(frame, "a: connection lost") || !strings.Contains(frame, "b: server tool list") {
		t.Errorf("frames = %q, want both reports", frame)
	}
}
