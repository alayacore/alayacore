package session

// MCP service: manages the MCP initialization lifecycle.
//
// Owns the MCP init state machine (mcp.Initializer) and the ready flag.
// Session delegates MCP operations (start, cancel, confirm, event handling) to
// this service.

import (
	"context"
	"fmt"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/mcp"
	"github.com/alayacore/alayacore/internal/protocol"
)

// mcpService manages MCP server initialization lifecycle.
//
// run() owns it. Every method here is reached from run()'s goroutine — the init
// events it handles come off Events() in the loop, and the commands that cancel
// or answer an authorization are dispatched there — and the task goroutine never
// touches it, which is why ready needs no synchronization.
//
// It holds no output writer. The frames it produces are the session's — the same
// plane, the same broken-output rule — so it hands the payload back to run() (via
// mcpEventResult) and the session writes it with writeSystemMsg. A private writer
// here would be one frame per init that a dead adapter could not report: the
// write would fail into a discarded error while the rest of the session went on
// writing to nowhere.
type mcpService struct {
	initializer *mcp.Initializer
	ready       bool
}

// newMCPService creates an mcpService. If initializer is nil, MCP is not
// configured and IsReady() always returns true.
func newMCPService(initializer *mcp.Initializer) *mcpService {
	s := &mcpService{initializer: initializer}
	if initializer == nil {
		s.ready = true
	}
	return s
}

// Start begins MCP initialization. No-op if MCP is not configured.
func (m *mcpService) Start(ctx context.Context) {
	if m.initializer != nil {
		m.initializer.Start(ctx)
	}
}

// Events returns the channel of MCP initialization events.
// Returns nil if MCP is not configured.
func (m *mcpService) Events() <-chan mcp.InitEvent {
	if m.initializer == nil {
		return nil
	}
	return m.initializer.Events()
}

// Notices returns the stream of reports made after initialization: a server
// whose view changed, or whose connection was lost. Returns nil if MCP is not
// configured, which a select treats as "never".
func (m *mcpService) Notices() <-chan mcp.Notice {
	if m.initializer == nil {
		return nil
	}
	return m.initializer.Manager().Notices()
}

// IsReady returns true if MCP initialization has completed (or was not configured).
func (m *mcpService) IsReady() bool {
	return m.ready
}

// HasInit returns true if MCP servers are configured.
func (m *mcpService) HasInit() bool {
	return m.initializer != nil
}

// Cancel aborts the entire MCP initialization.
func (m *mcpService) Cancel() {
	if m.initializer != nil {
		m.initializer.Cancel()
	}
}

// SendAuthCodeResult forwards the adapter's response (confirm + optional auth code)
// to the MCP init goroutine waiting in runOAuthForServer.
// code == "" means user declined; code != "" means confirmed + here's the code.
// iss is the RFC 9207 issuer parameter from the authorization response,
// if the callback carried one (empty on the manual path).
func (m *mcpService) SendAuthCodeResult(server, code, redirectURI, iss string) bool {
	if m.initializer == nil {
		return false
	}
	return m.initializer.SendAuthCodeResult(server, code, redirectURI, iss)
}

// ============================================================================
// Event Handling
// ============================================================================

// mcpEventResult describes what the Session should do after processing an event.
type mcpEventResult struct {
	SystemMsg *protocol.MCPMsg

	ApplyResult bool
	Tools       []chat.Tool
	SysFragment string
	Manager     *mcp.Manager
	ServerCosts []mcp.ServerCost

	Aborted bool
}

// HandleEvent processes a single MCP initialization event.
// It updates the ready flag and returns the actions the Session should take
// (send system messages, apply tools, etc.).
func (m *mcpService) HandleEvent(evt *mcp.InitEvent) *mcpEventResult {
	if m.ready {
		// Already done — ignore stale events.
		return nil
	}

	switch evt.Type {
	case mcp.InitConnecting, mcp.InitConnected:
		return &mcpEventResult{
			SystemMsg: &protocol.MCPMsg{
				Status: string(evt.Type),
				Server: evt.Server,
			},
		}

	case mcp.InitFailed:
		return &mcpEventResult{
			SystemMsg: &protocol.MCPMsg{
				Status: string(evt.Type),
				Server: evt.Server,
				Text:   evt.Error,
			},
		}

	case mcp.InitAuthConfirm:
		return &mcpEventResult{
			SystemMsg: &protocol.MCPMsg{
				Status: protocol.MCPStatusAuthRequired,
				Server: evt.Server,
				URL:    evt.URL,
			},
		}

	case mcp.InitAuthRunning:
		return &mcpEventResult{
			SystemMsg: &protocol.MCPMsg{
				Status: string(evt.Type),
				Server: evt.Server,
			},
		}

	case mcp.InitDone:
		m.ready = true
		return &mcpEventResult{
			SystemMsg:   &protocol.MCPMsg{Status: protocol.MCPStatusDone},
			ApplyResult: true,
			Tools:       evt.Tools,
			SysFragment: evt.SysFragment,
			Manager:     evt.Manager,
			ServerCosts: evt.ServerCosts,
		}

	case mcp.InitCanceled:
		m.ready = true
		return &mcpEventResult{
			SystemMsg: &protocol.MCPMsg{Status: protocol.MCPStatusDone},
			Aborted:   true,
		}
	}

	return nil
}

// handleMCPNotice reports something about a server that the session learned
// after initialization, at the severity the notice carries.
//
// A stale view is an error, not a status update: MCP content was frozen into
// the system prompt and the tool list at startup, this session cannot re-read
// it, and so the server it names is out of service until a restart. In the
// terse adapter an error raised during a task also withholds the answer, which
// is the honest outcome — the run was produced with a tool set the server no
// longer offers.
//
// Losing the change-notification stream is not that. The server still works and
// the frozen view is still as true as it was; what was lost is the alarm. That
// is a notification: worth telling the user, not worth failing an answer over.
func (s *Session) handleMCPNotice(n mcp.Notice) {
	if n.Stale {
		s.writeErrorf("MCP: %s: %s", n.Server, n.Text)
		return
	}
	s.writeNoticef("MCP: %s: %s", n.Server, n.Text)
}

// mcpToolCostShare is the share of the model's context window that MCP tool
// definitions have to take before the user is told. A few percent is ordinary; past
// this they are competing with the conversation for room.
//
// The sum is what is judged, not one server: four servers at 9% each leave no more
// room than one at 36%, and a rule that only looks at the largest would stay silent
// exactly when several middling ones add up. The largest is named because it is the
// lever — servers are dropped one at a time.
const mcpToolCostShare = 10

// mcpBytesPerToken is an estimate of how many bytes of tool definitions become one
// token. It is an estimate, and a coarse one, because the only exact answer needs
// the provider's tokenizer — which a client does not have, and which differs per
// model anyway.
//
// One observation is all this is built on: 648,342 bytes of definitions from four
// servers were billed as 186,627 prompt tokens by one model (deepseek-flash),
// which is 3.47 bytes per token — denser than prose, because a schema is
// punctuation, identifiers and short strings. A different model would tokenize the
// same bytes differently, so the constant sits just under that figure and every
// number derived from it is reported as "roughly". Being wrong here moves when the
// warning appears; it cannot change what the window actually costs.
const mcpBytesPerToken = 3.4

// reportMCPToolCost names the server that is spending the context window.
//
// The tool definitions are resent on every request, so their size is not a
// one-time price: it is room the conversation does not get. A server with hundreds
// of tools — the case that prompted this — is not merely expensive, it can leave
// no window for the task at all, and the only place that mix is visible is here,
// where the model's limit is known.
//
// The share is computed from a byte estimate, not from a token count: only the
// provider knows how it tokenizes, and it is asked after the fact. The warning is
// therefore about the order of magnitude — a server that is fine reads as fine, and
// one that is spending the window reads as spending it — and it says as much.
func (s *Session) reportMCPToolCost(costs []mcp.ServerCost) {
	if len(costs) == 0 {
		return
	}
	limit := s.contextLimit()
	if limit <= 0 {
		return // no window to measure against; the byte count alone says nothing
	}

	worst := costs[0]
	total := 0
	for _, c := range costs {
		total += c.Bytes
		if c.Bytes > worst.Bytes {
			worst = c
		}
	}
	if total == 0 {
		return
	}

	totalTokens := estimateTokens(total)
	if totalTokens*100/limit < mcpToolCostShare {
		return
	}

	s.writeNoticef("MCP tools take roughly %d%% of this model's context (%s), and are "+
		"resent on every request. The largest contributor is %q with %d tools, roughly "+
		"%d%%. Token counts are estimated from the size of the definitions; each model "+
		"tokenizes them differently. Drop servers you do not need in mcp.conf.",
		totalTokens*100/limit, humanTokens(limit),
		worst.Name, worst.Tools, estimateTokens(worst.Bytes)*100/limit)
}

// estimateTokens converts a byte count of tool definitions to a token estimate.
func estimateTokens(bytes int) int64 {
	return int64(float64(bytes) / mcpBytesPerToken)
}

// humanTokens renders a token count the way a context figure is read.
func humanTokens(n int64) string {
	if n >= 1000 {
		return fmt.Sprintf("%dK tokens", n/1000)
	}
	return fmt.Sprintf("%d tokens", n)
}

// MarkAborted is called when the MCP events channel closes unexpectedly
// (without a clean "done" or "canceled" event). Sets ready to true so the user
// can proceed even if MCP init was incomplete.
func (m *mcpService) MarkAborted() {
	m.ready = true
}
