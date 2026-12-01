package agent

import (
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/mcp"
)

func newNoticeLog() (*Session, *MockOutput) {
	out := &MockOutput{}
	s := &Session{
		sessionConfig: sessionConfig{
			SessionConfig: SessionConfig{Output: out},
		},
	}
	return s, out
}

func frameOf(out *MockOutput) string {
	return strings.Join(out.Messages, "")
}

// A stale view is an error frame, not a notification: the server it names is out
// of service for the rest of the session, and the terse adapter decides what an
// error costs — it needs the type to be right.
func TestHandleMCPNoticeReportsAStaleViewAsAnError(t *testing.T) {
	s, out := newNoticeLog()

	s.handleMCPNotice(mcp.Notice{
		Server: "db",
		Text:   "server tool list changed, restart required",
		Stale:  true,
	})

	frame := frameOf(out)
	if !strings.Contains(frame, `"error"`) {
		t.Errorf("frame = %q, want an error frame", frame)
	}
	for _, want := range []string{"db", "tool list changed"} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame = %q, want it to mention %q", frame, want)
		}
	}
}

// Losing the notification stream is not that: the server still works and the
// frozen view is as true as it was. Calling it an error would have the terse
// adapter withhold an answer over a lost alarm.
func TestHandleMCPNoticeReportsALostAlarmAsANotification(t *testing.T) {
	s, out := newNoticeLog()

	s.handleMCPNotice(mcp.Notice{
		Server: "db",
		Text:   "change notifications stopped",
	})

	frame := frameOf(out)
	if !strings.Contains(frame, `"notify"`) {
		t.Errorf("frame = %q, want a notification frame", frame)
	}
	if strings.Contains(frame, `"error"`) {
		t.Errorf("frame = %q, want no error for a server that still works", frame)
	}
}

// The same report twice is two frames: the client is what deduplicates (a
// server that keeps changing reports once), and the session must not add a
// second rule that could swallow a different server's report.
func TestHandleMCPNoticeWritesEveryReportItIsGiven(t *testing.T) {
	s, out := newNoticeLog()

	s.handleMCPNotice(mcp.Notice{Server: "a", Text: "connection lost", Stale: true})
	s.handleMCPNotice(mcp.Notice{Server: "b", Text: "change notifications stopped"})

	frame := frameOf(out)
	if !strings.Contains(frame, "a: connection lost") {
		t.Errorf("frames = %q, want the first report", frame)
	}
	if !strings.Contains(frame, "b: change notifications stopped") {
		t.Errorf("frames = %q, want the second report", frame)
	}
}
