package session

// Naming the server that is spending the context window.
//
// A server's tool definitions are resent on every request, so their size is not a
// one-time price — it is room the conversation does not get. The case that
// prompted this: one server exposed 289 tools whose definitions came to 648KB,
// which one model billed as 186,627 prompt tokens — most of a 200K window before
// the user has said anything. Nothing in the client said so; the number was only
// findable by reading a 1.6MB debug log.
//
// The client cannot know that number: it depends on the provider's tokenizer, and
// it is reported after the request rather than before it. Everything here is
// therefore an estimate, and the tests hold it to the order of magnitude, not to a
// figure.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/mcp"
)

// costSession is a session that knows one model's window and records what it
// says.
//
// The window belongs to a resolved model rather than to a published one, because
// that is the state this report runs in: MCP settling is what triggers it, and
// that is before Ready — so before beginTask has switched to any model.
func costSession(limit int64) (*Session, *MockOutput) {
	out := &MockOutput{}
	model := buildableModel("Model A", int(limit))
	model.ID = 1
	s := &Session{
		sessionConfig: sessionConfig{
			modelService: &modelService{manager: &modelManager{
				models:   []modelConfig{*model},
				activeID: model.ID,
			}},
			Config: Config{Output: out},
		},
	}
	return s, out
}

// noticeMessage returns the text of the notification frames the session wrote,
// without the frame envelope — these tests are about what the user reads, and the
// envelope escapes the quotes around a server name.
func noticeMessage(t *testing.T, out *MockOutput) string {
	t.Helper()

	var text strings.Builder
	for _, line := range strings.Split(strings.Join(out.Messages, ""), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "SM") {
			continue
		}
		var frame struct {
			Data struct {
				Text string `json:"text"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "SM")), &frame); err != nil {
			t.Fatalf("decode frame %q: %v", line, err)
		}
		text.WriteString(frame.Data.Text)
	}
	return text.String()
}

// TestMCPToolCostNamesAServerThatEatsTheWindow: the report has to say which
// server, how much of the window, and what to do about it.
func TestMCPToolCostNamesAServerThatEatsTheWindow(t *testing.T) {
	s, out := costSession(200_000)

	s.reportMCPToolCost([]mcp.ServerCost{
		{Name: "vercel", Tools: 289, Bytes: 648_000},
		{Name: "exa", Tools: 2, Bytes: 2_400},
	})

	text := noticeMessage(t, out)
	for _, want := range []string{"vercel", "289 tools", "95%", "mcp.conf"} {
		if !strings.Contains(text, want) {
			t.Errorf("notice = %q, want it to mention %q", text, want)
		}
	}
	if strings.Contains(text, `"exa"`) {
		t.Errorf("notice = %q, want only the server that is the problem named first", text)
	}
}

// TestMCPToolCostSumsTheServers: four servers at nine percent each leave no more
// window than one at thirty-six, and a rule that only looked at the largest would
// stay silent in exactly that case. The largest is still named, because it is the
// server a user would drop first.
func TestMCPToolCostSumsTheServers(t *testing.T) {
	s, out := costSession(200_000)

	// 200,000 window → 9% is 18,000 tokens ≈ 61,200 bytes each.
	names := []string{"a", "b", "c", "d"}
	costs := make([]mcp.ServerCost, 0, len(names))
	for _, name := range names {
		costs = append(costs, mcp.ServerCost{Name: name, Tools: 20, Bytes: 61_200})
	}

	s.reportMCPToolCost(costs)

	text := noticeMessage(t, out)
	if text == "" {
		t.Fatal("four servers at nine percent each produced no report")
	}
	for _, want := range []string{"36%", `"a"`, "roughly 9%"} {
		if !strings.Contains(text, want) {
			t.Errorf("notice = %q, want it to mention %q", text, want)
		}
	}
}

// TestMCPToolCostIsQuietWhenItIsSmall: ordinary servers must not produce a line at
// every start, or the line stops being read.
func TestMCPToolCostIsQuietWhenItIsSmall(t *testing.T) {
	s, out := costSession(200_000)

	s.reportMCPToolCost([]mcp.ServerCost{
		{Name: "exa", Tools: 2, Bytes: 2_400},
		{Name: "embedded", Tools: 22, Bytes: 10_800},
	})

	if got := noticeMessage(t, out); got != "" {
		t.Errorf("notice = %q, want none for a small tool set", got)
	}
}

// TestMCPToolCostNeedsAWindow: without a limit there is no share to compute, and a
// byte count on its own does not tell the user whether it matters.
func TestMCPToolCostNeedsAWindow(t *testing.T) {
	s, out := costSession(0)

	s.reportMCPToolCost([]mcp.ServerCost{{Name: "vercel", Tools: 289, Bytes: 648_000}})

	if got := noticeMessage(t, out); got != "" {
		t.Errorf("notice = %q, want none without a known window", got)
	}
}

// TestMCPToolCostWithNothingToReport: MCP without tools is not news.
func TestMCPToolCostWithNothingToReport(t *testing.T) {
	s, out := costSession(200_000)

	s.reportMCPToolCost(nil)
	s.reportMCPToolCost([]mcp.ServerCost{{Name: "empty", Tools: 0, Bytes: 0}})

	if got := noticeMessage(t, out); got != "" {
		t.Errorf("notice = %q, want none", got)
	}
}

// TestEstimateTokensStaysNearTheOneObservation: the conversion is an estimate, so
// this pins its order of magnitude against the single measurement the project has
// — 648,342 bytes billed as 186,627 tokens by one model — rather than claiming the
// number is right. A tokenizer that disagrees by a factor of two would move the
// warning's threshold, not the truth the warning is about.
func TestEstimateTokensStaysNearTheOneObservation(t *testing.T) {
	got := estimateTokens(648_342)
	if got < 170_000 || got > 200_000 {
		t.Errorf("estimateTokens(648342) = %d, want the estimate near the observed 186,627", got)
	}
}

// TestMCPToolCostSaysItIsAnEstimate: the user is told a share of their window, and
// the share comes from bytes. Presenting it as a measurement would be a lie the
// code cannot back up.
func TestMCPToolCostSaysItIsAnEstimate(t *testing.T) {
	s, out := costSession(200_000)

	s.reportMCPToolCost([]mcp.ServerCost{{Name: "vercel", Tools: 289, Bytes: 648_000}})

	text := noticeMessage(t, out)
	if !strings.Contains(text, "estimated") || !strings.Contains(text, "roughly") {
		t.Errorf("notice = %q, want it to say the counts are estimated", text)
	}
	if strings.Contains(text, "186,627") {
		t.Errorf("notice = %q, want no single model's token count presented as fact", text)
	}
}
