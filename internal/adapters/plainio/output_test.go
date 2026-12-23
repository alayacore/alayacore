package plainio

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/app"
	"github.com/alayacore/alayacore/internal/mcpauth"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// frameBytes encodes a frame for test input. Test payloads are
// tiny and never exceed wire.MaxFrameSize, so the encode error is ignored.
func frameBytes(tag, value string) []byte {
	msg, _ := wire.Encode(tag, value)
	return msg
}

func TestNewlineBetweenDifferentStreamGroups(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	// Simulate: assistant text delta, history id "1" on both
	msg1 := frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "hello "))
	msg2 := frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "world"))
	// New step: different history ID
	msg3 := frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", "new step"))

	o.Write(msg1)
	o.Write(msg2)
	o.Write(msg3)

	got := buf.String()
	want := "hello world\nnew step"
	if got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestDeltaCompleteFrameSkipped(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer:    &buf,
		seenDelta: make(map[string]bool),
	}

	// Delta mode: At carries the content, AT is an empty terminator. The
	// terminator must be skipped — processing it would print a spurious
	// separator (delta tag "At" vs complete tag "AT") and an empty line.
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "hello")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "")))

	if got := buf.String(); got != "hello" {
		t.Errorf("output = %q, want %q (empty AT terminator must not add a separator)", got, "hello")
	}
}

// TestStartFrameIsSilent: v26 opens a content block with an empty AX (id, time,
// kind). It prints nothing — and it opens the stream group, so the fragments
// that follow print without a spurious separator.
func TestStartFrameIsSilent(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer:    &buf,
		seenDelta: make(map[string]bool),
	}

	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "")))
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "hello")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "")))

	if got := buf.String(); got != "hello" {
		t.Errorf("output = %q, want %q (the empty start frame must not print or split the group)", got, "hello")
	}
}

func TestSeenDeltaBounded(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer:    &buf,
		seenDelta: make(map[string]bool),
	}

	// Stream more distinct delta IDs than the cap: the map must stay
	// bounded and the oldest (smallest) IDs must be evicted.
	total := maxSeenDeltaEntries + 50
	for i := 0; i < total; i++ {
		o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta(strconv.Itoa(i), "x")))
	}

	if len(o.seenDelta) > maxSeenDeltaEntries {
		t.Fatalf("seenDelta grew to %d entries, cap is %d", len(o.seenDelta), maxSeenDeltaEntries)
	}
	if _, ok := o.seenDelta["0"]; ok {
		t.Error("oldest delta ID was not evicted")
	}
	if _, ok := o.seenDelta[strconv.Itoa(total-1)]; !ok {
		t.Error("newest delta ID should be retained")
	}

	// The complete-frame skip must still work for a retained ID.
	buf.Reset()
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText(strconv.Itoa(total-1), "")))
	if got := buf.String(); got != "" {
		t.Errorf("output = %q, want empty (retained ID terminator must be skipped)", got)
	}
}

func TestCommandOut_ErrorRenders(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	payload, _ := json.Marshal(protocol.CmdResultMsg{
		CommandID: "x1",
		IsError:   true,
		Result:    json.RawMessage(`{"code":"request-model-unknown","text":"model-set: model not found: 99"}`),
	})
	o.Write(frameBytes(wire.TagCommandOut, string(payload)))

	got := buf.String()
	if !strings.Contains(got, "model-set: model not found: 99") {
		t.Errorf("output = %q, want error message", got)
	}
}

func TestCommandOut_NoNameMappingSilent(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	payload, _ := json.Marshal(protocol.CmdResultMsg{
		CommandID: "x2",
		Result:    json.RawMessage(`{"path":"/tmp/x.alaya"}`),
	})
	o.Write(frameBytes(wire.TagCommandOut, string(payload)))

	got := buf.String()
	if got != "" {
		t.Errorf("output = %q, want empty (no generic confirmation)", got)
	}
}

func TestCommandOut_SuccessRendersByName(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}
	// The id comes from the CI this adapter sent: a command's name is in the
	// request, never in its result.
	var ci bytes.Buffer
	id, err := plainCommands.Write(&ci, ":save /tmp/x.alaya")
	if err != nil {
		t.Fatalf("send the CI the CO answers: %v", err)
	}

	payload, _ := json.Marshal(protocol.CmdResultMsg{
		CommandID: id,
		Result:    json.RawMessage(`{"path":"/tmp/x.alaya"}`),
	})
	o.Write(frameBytes(wire.TagCommandOut, string(payload)))

	got := buf.String()
	if !strings.Contains(got, "Session saved to /tmp/x.alaya") {
		t.Errorf("output = %q, want rendered save result", got)
	}
	if strings.Contains(got, "Command completed") {
		t.Errorf("generic confirmation should not appear for a known command, got %q", got)
	}
	if _, ok := plainCommands.Name(id); ok {
		t.Error("command name mapping should be consumed after the CO arrives")
	}
}

func TestCommandOut_MalformedIgnored(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	o.Write(frameBytes(wire.TagCommandOut, "{not json"))

	if buf.Len() != 0 {
		t.Errorf("malformed CO should be ignored, got %q", buf.String())
	}
}

func TestNewlineBetweenTextAndReasoning(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	msg1 := frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "some text"))
	msg2 := frameBytes(wire.TagAssistantX, wiretest.AssistantReasoning("2", "some reasoning"))

	o.Write(msg1)
	o.Write(msg2)

	got := buf.String()
	want := "some text\nsome reasoning"
	if got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestNewlineBetweenReasoningAndText(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	msg1 := frameBytes(wire.TagAssistantX, wiretest.AssistantReasoning("1", "thinking..."))
	msg2 := frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", "answer"))

	o.Write(msg1)
	o.Write(msg2)

	got := buf.String()
	want := "thinking...\nanswer"
	if got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestNoPrefixNoNewline(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	// Messages without stream prefixes are malformed for stdout AT frames
	// (history ID is always required). They should be silently ignored.
	msg1 := frameBytes(wire.TagAssistantX, "hello ")
	msg2 := frameBytes(wire.TagAssistantX, "world")

	o.Write(msg1)
	o.Write(msg2)

	got := buf.String()
	want := ""
	if got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestToolCallResetsStreamPrefix(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	// Stream some text
	msg1 := frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "hello"))
	// Then a tool call (resets prefix)
	msg2 := frameBytes(wire.TagAssistantF, `{"id":"1","type":"call","name":"read","input":"{}"}`)
	// Then more text with different prefix — should NOT get extra newline since tool call reset it
	msg3 := frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", "result"))

	o.Write(msg1)
	o.Write(msg2)
	o.Write(msg3)

	got := buf.String()
	// After tool call, lastHistoryID is "" so the new ID doesn't trigger separator
	if !contains(got, "hello") || !contains(got, "result") {
		t.Errorf("output = %q", got)
	}
}

func TestUserPromptResetsStreamPrefix(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	msg1 := frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "response"))
	// Echoed user prompts carry a history ID (the agent assigns one before
	// echoing back), which is the JSON top-level "id".
	msg2 := frameBytes(wire.TagUserX, wiretest.UserText("9", "next prompt"))
	msg3 := frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", "new response"))

	o.Write(msg1)
	o.Write(msg2)
	o.Write(msg3)

	// The User block is its own line with a blank line after it; the
	// prompt resets the stream prefix so the next assistant message gets
	// no extra separator.
	want := "response\nUser: next prompt\n\nnew response"
	if got := buf.String(); got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestUserPromptBlockFormat(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{
		writer: &buf,
	}

	// Tool result ends with a newline → the User block gets a blank line
	// before it.
	o.Write(frameBytes(wire.TagUserF, wiretest.ToolOutputLegacy("3", `{"id":"c1","output":[],"is-error":false}`)))
	o.Write(frameBytes(wire.TagUserX, wiretest.UserText("1", "hello world")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", "answer")))

	want := wiretest.ToolOutputLegacy("3", `{"id":"c1","output":[],"is-error":false}`) + "\n\nUser: hello world\n\nanswer"
	if got := buf.String(); got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

// contains checks if s contains substr.
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsHelper(s, substr))
}

func containsHelper(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// mcpSMFrame encodes an "mcp" system message as a TagSystemMsg frame.
func mcpSMFrame(status, server, url, errMsg string) []byte {
	env := protocol.SystemMsgEnvelope{
		Type: "mcp",
		Data: json.RawMessage(fmt.Sprintf(`{"status":%q,"server":%q,"url":%q,"text":%q}`,
			status, server, url, errMsg)),
	}
	v, err := json.Marshal(env)
	if err != nil {
		panic(err)
	}
	return frameBytes(wire.TagSystemMsg, string(v))
}

// TestSystemMsg_ToolConfirmRendersCallID pins the contract between the frame the
// session writes and the one this adapter reads.
//
// The frame is built by protocol.WriteSystemMsg, not by hand. This case once
// decoded "id" while the session wrote "call-id": every confirmation prompt was
// dropped in silence, and the tool blocked with nothing on screen to answer. A
// hand-written fixture would have agreed with whichever spelling its author had
// in mind — the producer's own writer cannot.
func TestSystemMsg_ToolConfirmRendersCallID(t *testing.T) {
	var frame bytes.Buffer
	if err := protocol.WriteSystemMsg(&frame, protocol.ToolConfirmMsg{CallID: "call-1"}); err != nil {
		t.Fatalf("build frame: %v", err)
	}

	var buf bytes.Buffer
	o := &stdoutOutput{writer: &buf}
	if _, err := o.Write(frame.Bytes()); err != nil {
		t.Fatalf("write: %v", err)
	}

	got := buf.String()
	if !strings.Contains(got, "tool-confirm") || !strings.Contains(got, "call-1") {
		t.Errorf("output = %q, want a tool-confirm prompt naming the call id %q", got, "call-1")
	}
}

func TestSystemMsg_MCPStatusRendering(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{writer: &buf}

	cases := []struct {
		name   string
		status string
		want   string
	}{
		{"connecting", "connecting", `[mcp: connecting "db"]`},
		{"connected", "connected", `[mcp: connected "db"]`},
		{"failed", "failed", `[mcp: failed "db": connection timeout]`},
		{"auth-running", "auth-running", `[mcp: waiting for authorization for "db"…]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			o.Write(mcpSMFrame(tc.status, "db", "", "connection timeout"))
			if got := buf.String(); !strings.Contains(got, tc.want) {
				t.Errorf("output = %q, want substring %q", got, tc.want)
			}
		})
	}

	// "done" renders nothing — completion is announced via the session's
	// notify ("MCP servers initialized: ...").
	buf.Reset()
	o.Write(mcpSMFrame("done", "", "", ""))
	if got := buf.String(); got != "" {
		t.Errorf("done output = %q, want empty", got)
	}
}

func TestSystemMsg_MCPAuthRequiredInvokesHook(t *testing.T) {
	var buf bytes.Buffer
	var gotServer, gotURL string
	o := &stdoutOutput{
		writer: &buf,
		mcpAuthRequired: func(server, url string) {
			gotServer, gotURL = server, url
		},
	}

	o.Write(mcpSMFrame("auth-required", "github", "https://example.com/authorize", ""))

	if got := buf.String(); !strings.Contains(got, `[mcp: server "github" requires authorization]`) {
		t.Errorf("output = %q, want auth-required status line", got)
	}
	if gotServer != "github" || gotURL != "https://example.com/authorize" {
		t.Errorf("hook = (%q, %q), want (github, https://example.com/authorize)", gotServer, gotURL)
	}
}

func TestSystemMsg_MCPDoneInvokesHook(t *testing.T) {
	var buf bytes.Buffer
	called := false
	o := &stdoutOutput{
		writer:    &buf,
		onMCPDone: func() { called = true },
	}
	o.Write(mcpSMFrame("done", "", "", ""))
	if !called {
		t.Error("onMCPDone hook not invoked on done")
	}
}

func TestSystemMsg_MCPConnectedInvokesHook(t *testing.T) {
	var buf bytes.Buffer
	var gotServer string
	o := &stdoutOutput{
		writer: &buf,
		onMCPConnected: func(server string) {
			gotServer = server
		},
	}
	o.Write(mcpSMFrame("connected", "github", "", ""))
	if gotServer != "github" {
		t.Errorf("onMCPConnected = %q, want github", gotServer)
	}
}

// TestSystemMsg_MCPHookCanPrint verifies the deferred-hook contract:
// hooks run AFTER Write releases the output lock, so a hook may safely
// call printLine (which re-acquires o.mu) without deadlocking. Under the
// old lock-inline implementation this test hangs.
func TestSystemMsg_MCPHookCanPrint(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{writer: &buf}
	o.mcpAuthRequired = func(server, url string) {
		o.printLine("[hook printed for %s]\n", server)
	}
	o.Write(mcpSMFrame("auth-required", "github", "https://example.com", ""))
	if !strings.Contains(buf.String(), "[hook printed for github]") {
		t.Errorf("output = %q, want hook print inside deferred hook", buf.String())
	}
}

// Session lifecycle frames are not user content: the adapter renders nothing
// for them. It does not gate prompts on them any more — the session holds a
// prompt that arrives before it is ready — so "ready" carries no meaning here;
// "closed" is the one it acts on, and it acts by marking the latch its Start
// waits on (see Closed()).
func TestSystemMsg_SessionFramesDriveTheLatch(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{writer: &buf, seenDelta: make(map[string]bool), closed: app.NewLatch()}

	o.Write(frameBytes(wire.TagSystemMsg, `{"type":"session","data":{"state":"ready"}}`))
	select {
	case <-o.Closed():
		t.Fatal("the ready frame must not report the session as over")
	default:
	}

	o.Write(frameBytes(wire.TagSystemMsg, `{"type":"session","data":{"state":"closed"}}`))
	select {
	case <-o.Closed():
	default:
		t.Fatal("the terminal frame should mark Closed()")
	}

	// Idempotent: a second terminal frame must not panic (close of a closed
	// channel would).
	o.Write(frameBytes(wire.TagSystemMsg, `{"type":"session","data":{"state":"closed"}}`))

	if got := buf.String(); got != "" {
		t.Errorf("session frames produced output %q, want none", got)
	}
}

// TestOutput_PrintManualFallback pins the manual-fallback format: the
// confirm command must be bare (selectable/copyable) on its own line, with
// the real redirect URI spelled out and no placeholder.
func TestOutput_PrintManualFallback(t *testing.T) {
	var buf bytes.Buffer
	o := &stdoutOutput{writer: &buf}
	o.printManualFallback("github", "http://127.0.0.1:4242/callback", `authorization for "github" timed out`)

	text := buf.String()
	if !strings.Contains(text, `timed out`) {
		t.Errorf("output = %q, want the reason line", text)
	}
	wantCmd := ":mcp-authorize github <code> http://127.0.0.1:4242/callback"
	if !strings.Contains(text, "\n"+wantCmd+"\n") {
		t.Errorf("output = %q, want the confirm command bare on its own line %q", text, wantCmd)
	}
	if !strings.Contains(text, "[mcp: to skip this server: :mcp-decline github]") {
		t.Errorf("output = %q, want the decline option", text)
	}
	if strings.Contains(text, "<redirect_uri>") {
		t.Errorf("output = %q, must not leave the redirect URI as a placeholder", text)
	}
}

// TestUnresolvedPolicy pins the two branches: a terminal keeps the manual
// path (WaitManual, instructions printed); a pipe declines so MCP init
// settles (there is nowhere to type a code).
func TestUnresolvedPolicy(t *testing.T) {
	var buf bytes.Buffer
	out := &stdoutOutput{writer: &buf}

	if got := unresolvedPolicy(out, true)("github", "http://127.0.0.1:4242/callback", "timed out"); got != mcpauth.WaitManual {
		t.Errorf("interactive policy = %v, want WaitManual", got)
	}
	if !strings.Contains(buf.String(), ":mcp-authorize github <code> http://127.0.0.1:4242/callback") {
		t.Errorf("interactive output = %q, want manual instructions", buf.String())
	}

	buf.Reset()
	if got := unresolvedPolicy(out, false)("github", "http://127.0.0.1:4242/callback", "timed out"); got != mcpauth.Decline {
		t.Errorf("non-interactive policy = %v, want Decline", got)
	}
	if !strings.Contains(buf.String(), "declining") || strings.Contains(buf.String(), ":mcp-authorize") {
		t.Errorf("non-interactive output = %q, want a decline notice and no manual command", buf.String())
	}
}
