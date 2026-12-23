package terseio

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// frameBytes encodes a frame for test input. Test payloads are
// tiny and never exceed wire.MaxFrameSize, so the encode error is ignored.
func frameBytes(tag, value string) []byte {
	msg, _ := wire.Encode(tag, value)
	return msg
}

// taskMsg builds an SM task frame with the given in-progress state.
func taskMsg(inProgress bool) []byte {
	payload, _ := json.Marshal(protocol.SystemMsgEnvelope{
		Type: string(protocol.MsgTypeTask),
		Data: json.RawMessage(fmt.Sprintf(`{"in-progress":%v}`, inProgress)),
	})
	return frameBytes(wire.TagSystemMsg, string(payload))
}

// cmdResultMsg builds a CO frame. output is the structured result (or the
// CmdError object when isError is true).
func cmdResultMsg(id string, output any, isError bool) []byte {
	raw, _ := json.Marshal(output)
	payload, _ := json.Marshal(protocol.CmdResultMsg{
		CommandID: id,
		Result:    raw,
		IsError:   isError,
	})
	return frameBytes(wire.TagCommandOut, string(payload))
}

// errorMsg builds an SM error frame.
func errorMsg(text string) []byte {
	payload, _ := json.Marshal(protocol.SystemMsgEnvelope{
		Type: string(protocol.MsgTypeError),
		Data: json.RawMessage(fmt.Sprintf(`{"text":%q}`, text)),
	})
	return frameBytes(wire.TagSystemMsg, string(payload))
}

// sendCommand sends cmd through this adapter's CI writer and returns the id the
// frame went out under — the only id a CO can carry, since the result names no
// command of its own.
func sendCommand(t *testing.T, cmd string) string {
	t.Helper()
	var ci bytes.Buffer
	id, err := terseCommands.Write(&ci, cmd)
	if err != nil {
		t.Fatalf("send %q: %v", cmd, err)
	}
	return id
}

func newTestOutput() (*answerOutput, *bytes.Buffer, *bytes.Buffer) {
	var out, errBuf bytes.Buffer
	return newAnswerOutput(&out, &errBuf), &out, &errBuf
}

func TestTerseOutput_OnlyFinalText(t *testing.T) {
	o, out, _ := newTestOutput()

	// First assistant message (intermediate — must be dropped).
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "I'll check that.\n")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", ""))) // delta-mode complete
	// Tool call + result (must be suppressed).
	o.Write(frameBytes(wire.TagAssistantF, `{"id":"c1","type":"call","name":"read","input":"{}"}`))
	o.Write(frameBytes(wire.TagUserF, `{"id":"c1","output":[],"is-error":false}`))
	// Final assistant message.
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("2", "final ")))
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("2", "answer")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", "")))

	// Nothing printed before the task completes.
	if out.String() != "" {
		t.Fatalf("output before task completion = %q, want empty", out.String())
	}

	o.Write(taskMsg(true))
	o.Write(taskMsg(false))

	if got := out.String(); got != "final answer\n" {
		t.Errorf("output = %q, want %q", got, "final answer\n")
	}
}

func TestTerseOutput_NoDeltaCompleteFrames(t *testing.T) {
	o, out, _ := newTestOutput()

	// --no-delta mode: AT carries the full text; reasoning is separate.
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantReasoning("1", "thinking...")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", "intermediate text")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("3", "final answer")))
	o.Write(taskMsg(true))
	o.Write(taskMsg(false))

	if got := out.String(); got != "final answer\n" {
		t.Errorf("output = %q, want %q", got, "final answer\n")
	}
}

// TestTerseOutput_StartFrameIsSilent: v26 opens a content block with an empty
// AX; it neither prints nor displaces the text its block carries — whether the
// fragments follow (delta mode) or the closing frame carries the text
// (--no-delta).
func TestTerseOutput_StartFrameIsSilent(t *testing.T) {
	o, out, _ := newTestOutput()
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "")))
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "final answer")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "")))
	o.Write(taskMsg(true))
	o.Write(taskMsg(false))
	if got := out.String(); got != "final answer\n" {
		t.Errorf("delta mode: output = %q, want %q", got, "final answer\n")
	}

	o2, out2, _ := newTestOutput()
	o2.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", "")))
	o2.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("2", "no delta answer")))
	o2.Write(taskMsg(true))
	o2.Write(taskMsg(false))
	if got := out2.String(); got != "no delta answer\n" {
		t.Errorf("--no-delta: output = %q, want %q", got, "no delta answer\n")
	}
}

func TestTerseOutput_ReasoningAndNoiseSuppressed(t *testing.T) {
	o, out, errBuf := newTestOutput()

	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantReasoningDelta("1", "secret thinking")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantReasoning("1", "")))
	o.Write(frameBytes(wire.TagUserX, wiretest.UserText("", "user prompt")))
	o.Write(frameBytes(wire.TagUserX, wiretest.UserMedia("", "image", "data:image/png;base64,xxx")))
	// Notification goes to stderr, not stdout.
	payload, _ := json.Marshal(protocol.SystemMsgEnvelope{
		Type: string(protocol.MsgTypeNotice),
		Data: json.RawMessage(`{"text":"MCP servers initialized: 2 servers"}`),
	})
	o.Write(frameBytes(wire.TagSystemMsg, string(payload)))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty", out.String())
	}
	if !strings.Contains(errBuf.String(), "MCP servers initialized") {
		t.Errorf("stderr = %q, want notification", errBuf.String())
	}
}

// The discard is the contract, not an oversight: a script must never mistake a
// half-streamed answer for a finished one, so an error buys it nothing on stdout
// and exit code 1 instead. The content is not lost — llm.Agent's failed-step path
// keeps the step's reasoning and text in the session file, which is what
// terseio.md tells the caller to inspect after a failure. Do not "fix" this by
// flushing the buffer here.
func TestTerseOutput_ErrorGoesToStderrAndDiscardsAnswer(t *testing.T) {
	o, out, errBuf := newTestOutput()

	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "partial answer")))
	o.Write(taskMsg(true))
	o.Write(errorMsg("boom"))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty (partial answer must not print)", out.String())
	}
	if !strings.Contains(errBuf.String(), "[error: boom]") {
		t.Errorf("stderr = %q, want error", errBuf.String())
	}
	if !o.HasError() {
		t.Error("HasError = false, want true")
	}
	select {
	case <-o.ErrorChannel():
	default:
		t.Error("ErrorChannel not closed")
	}

	// Task completion after the error must not flush anything.
	o.Write(taskMsg(false))
	if out.String() != "" {
		t.Errorf("stdout = %q, want empty after error + task done", out.String())
	}
}

func TestTerseOutput_CommandError_GoesToStderrAndSetsExitCode(t *testing.T) {
	o, out, errBuf := newTestOutput()

	o.Write(cmdResultMsg("co-err", protocol.CmdError{Code: "request-unknown-command", Text: "unknown command: foo"}, true))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty", out.String())
	}
	if !strings.Contains(errBuf.String(), "[error: unknown command: foo]") {
		t.Errorf("stderr = %q, want command error", errBuf.String())
	}
	if !o.HasError() {
		t.Error("HasError = false, want true (command error drives exit code 1)")
	}
	select {
	case <-o.ErrorChannel():
	default:
		t.Error("ErrorChannel not closed")
	}
}

func TestTerseOutput_CommandSuccess_SaveRendered(t *testing.T) {
	o, out, errBuf := newTestOutput()

	// The id comes from the CI this adapter sent: a command's name is in the
	// request, never in its result.
	id := sendCommand(t, ":save /tmp/x.alaya")
	o.Write(cmdResultMsg(id, map[string]any{"path": "/tmp/x.alaya"}, false))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty", out.String())
	}
	if !strings.Contains(errBuf.String(), "[Session saved to /tmp/x.alaya]") {
		t.Errorf("stderr = %q, want save result", errBuf.String())
	}
	if o.HasError() {
		t.Error("HasError = true, want false")
	}
}

func TestTerseOutput_CommandSuccess_SelfEvidentSilent(t *testing.T) {
	o, out, errBuf := newTestOutput()

	// :continue — the final answer on stdout is the feedback, not the CO.
	id := sendCommand(t, ":continue")
	o.Write(cmdResultMsg(id, map[string]any{"status": "started"}, false))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty", out.String())
	}
	if errBuf.String() != "" {
		t.Errorf("stderr = %q, want empty", errBuf.String())
	}
}

func TestTerseOutput_CommandSuccess_UnknownNameSilent(t *testing.T) {
	o, out, errBuf := newTestOutput()

	// No CI correlation (or unknown command name) — stay silent.
	o.Write(cmdResultMsg("co-unknown", map[string]any{"ok": true}, false))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty", out.String())
	}
	if errBuf.String() != "" {
		t.Errorf("stderr = %q, want empty", errBuf.String())
	}
}

func TestTerseOutput_FlushIdempotent(t *testing.T) {
	o, out, _ := newTestOutput()

	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "the answer")))
	o.Write(taskMsg(true))
	o.Write(taskMsg(false)) // flush #1 (task completion)

	// Safety-net flush from the adapter must be a no-op.
	o.FlushFinal()

	if got := out.String(); got != "the answer\n" {
		t.Errorf("output = %q, want %q", got, "the answer\n")
	}
}

func TestTerseOutput_FlushWithoutTaskMsg(t *testing.T) {
	o, out, _ := newTestOutput()

	// Task-completion SM never arrived (edge case); the adapter's
	// safety-net flush prints the buffered answer.
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "answer")))
	o.FlushFinal()

	if got := out.String(); got != "answer\n" {
		t.Errorf("output = %q, want %q", got, "answer\n")
	}
}

func TestTerseOutput_ToolConfirmIgnored(t *testing.T) {
	// Defensive: --tool-confirm is rejected at startup, so tool-confirm
	// frames should never arrive. If one does anyway, it must be silently
	// ignored (no hang, no output).
	o, out, errBuf := newTestOutput()

	payload, _ := json.Marshal(protocol.SystemMsgEnvelope{
		Type: string(protocol.MsgTypeToolConfirmRequest),
		Data: json.RawMessage(`{"id":"call_1"}`),
	})
	o.Write(frameBytes(wire.TagSystemMsg, string(payload)))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty", out.String())
	}
	if errBuf.String() != "" {
		t.Errorf("stderr = %q, want empty", errBuf.String())
	}
}

func TestTerseOutput_FinalMessageReasoningOnly_PrintsNothing(t *testing.T) {
	o, out, _ := newTestOutput()

	// Intermediate message with text (must not leak into stdout).
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "I'll check that.")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "")))
	// Tool call + result: UF closes the message group.
	o.Write(frameBytes(wire.TagAssistantF, `{"id":"c1","type":"call","name":"read","input":"{}"}`))
	o.Write(frameBytes(wire.TagUserF, `{"id":"c1","output":[],"is-error":false}`))
	// Final message: reasoning only, no text.
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantReasoningDelta("2", "deep thinking")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantReasoning("2", "")))

	o.Write(taskMsg(true))
	o.Write(taskMsg(false))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty (final message has no text)", out.String())
	}
}

func TestTerseOutput_FinalMessageToolCallOnly_PrintsNothing(t *testing.T) {
	o, out, _ := newTestOutput()

	// Intermediate message with text.
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "old intermediate text")))
	o.Write(frameBytes(wire.TagAssistantX, wiretest.AssistantText("1", "")))
	// Tool call + result closes the group.
	o.Write(frameBytes(wire.TagAssistantF, `{"id":"c1","type":"call","name":"read","input":"{}"}`))
	o.Write(frameBytes(wire.TagUserF, `{"id":"c1","output":[],"is-error":false}`))
	// Final message: tool call only, no text.
	o.Write(frameBytes(wire.TagAssistantF, `{"id":"c2","type":"call","name":"shell","input":"{}"}`))

	o.Write(taskMsg(true))
	o.Write(taskMsg(false))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty (final message has no text)", out.String())
	}
}

func TestTerseOutput_TextThenToolCallInFinalMessage_PrintsText(t *testing.T) {
	o, out, _ := newTestOutput()

	// Final message: text + tool call, no UF afterwards (defensive: the
	// text came before the tool call in the same message, so it IS text).
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "answer text")))
	o.Write(frameBytes(wire.TagAssistantF, `{"id":"c1","type":"call","name":"save","input":"{}"}`))

	o.Write(taskMsg(true))
	o.Write(taskMsg(false))

	if got := out.String(); got != "answer text\n" {
		t.Errorf("output = %q, want %q", got, "answer text\n")
	}
}

// wireFrame is a parsed test frame.
type wireFrame struct {
	tag   string
	value string
}

// parseFrames parses a frame stream into its frames: one frame per line, which is
// why the two guards below are both no-ops unless a writer left something behind.
func parseFrames(t *testing.T, data []byte) []wireFrame {
	t.Helper()
	var frames []wireFrame
	for len(data) > 0 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			t.Fatalf("trailing %d bytes with no terminator: %q", len(data), data)
		}
		tag, value, err := wire.Decode(data[:i])
		if err != nil {
			t.Fatalf("malformed frame %q: %v", data[:i], err)
		}
		frames = append(frames, wireFrame{tag: tag, value: value})
		data = data[i+1:]
	}
	return frames
}

// sessionMsg builds an SM "session" frame.
func sessionMsg(state string) []byte {
	payload, _ := json.Marshal(protocol.SystemMsgEnvelope{
		Type: string(protocol.MsgTypeSession),
		Data: json.RawMessage(fmt.Sprintf(`{"state":%q}`, state)),
	})
	return frameBytes(wire.TagSystemMsg, string(payload))
}

// mcpMsg builds an SM "mcp" frame.
func mcpMsg(status, server, url, errText string) []byte {
	payload, _ := json.Marshal(protocol.SystemMsgEnvelope{
		Type: string(protocol.MsgTypeMCP),
		Data: json.RawMessage(fmt.Sprintf(`{"status":%q,"server":%q,"url":%q,"text":%q}`,
			status, server, url, errText)),
	})
	return frameBytes(wire.TagSystemMsg, string(payload))
}

// Session lifecycle frames are not user content: the adapter renders nothing
// for them. It does not gate on them any more — the session holds a prompt that
// arrives before it is ready — so "ready" carries no meaning here; "closed" is
// the one it acts on, by marking the latch its Start waits on (see Closed()).
func TestTerseOutput_SessionFramesDriveTheLatch(t *testing.T) {
	o, stdout, stderr := newTestOutput()

	o.Write(sessionMsg("ready"))
	select {
	case <-o.Closed():
		t.Fatal("the ready frame must not report the session as over")
	default:
	}

	o.Write(sessionMsg("closed"))
	select {
	case <-o.Closed():
	default:
		t.Fatal("the terminal frame should mark Closed()")
	}
	o.Write(sessionMsg("closed")) // idempotent

	if got := stdout.String(); got != "" {
		t.Errorf("stdout = %q, want nothing for session frames", got)
	}
	if got := stderr.String(); got != "" {
		t.Errorf("stderr = %q, want nothing for session frames", got)
	}
}

// MCP progress goes to stderr; stdout stays a pure answer channel.
func TestTerseOutput_MCPProgressGoesToStderr(t *testing.T) {
	o, out, errBuf := newTestOutput()

	o.Write(mcpMsg("connecting", "github", "", ""))
	o.Write(mcpMsg("connected", "github", "", ""))
	o.Write(mcpMsg("failed", "vercel", "", "boom"))

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty", out.String())
	}
	for _, want := range []string{`connecting "github"`, `connected "github"`, `failed "vercel": boom`} {
		if !strings.Contains(errBuf.String(), want) {
			t.Errorf("stderr = %q, want %q", errBuf.String(), want)
		}
	}
}

// "auth-required" hands off to the injected OAuth flow; "connected" and
// "done" stop flows that are no longer needed.
func TestTerseOutput_MCPHooks(t *testing.T) {
	o, _, errBuf := newTestOutput()
	var authServer, authURL, connectedServer string
	var done int
	o.mcpAuthRequired = func(server, url string) { authServer, authURL = server, url }
	o.onMCPConnected = func(server string) { connectedServer = server }
	o.onMCPDone = func() { done++ }

	o.Write(mcpMsg("auth-required", "github", "https://example.com/authorize", ""))
	if authServer != "github" || authURL != "https://example.com/authorize" {
		t.Errorf("mcpAuthRequired(%q, %q), want github + URL", authServer, authURL)
	}
	if !strings.Contains(errBuf.String(), `requires authorization`) {
		t.Errorf("stderr = %q, want the authorization notice", errBuf.String())
	}

	o.Write(mcpMsg("connected", "github", "", ""))
	if connectedServer != "github" {
		t.Errorf("onMCPConnected(%q), want github", connectedServer)
	}

	o.Write(mcpMsg("done", "", "", ""))
	if done != 1 {
		t.Errorf("onMCPDone called %d times, want 1", done)
	}
}

// stderr and the exit code answer different questions. An error that arrives
// before the session accepts a task is a diagnostic about the machine — a
// rejected model block beside a usable one, a theme that does not parse, an MCP
// server that could not connect — and the answer this process produces is still
// the answer. Failing the invocation over it left a script with no stdout and a
// nonzero status for a question that was answered.
func TestTerseOutput_StartupDiagnosticDoesNotFailTheRun(t *testing.T) {
	o, out, errBuf := newTestOutput()

	// What StartSession writes before anything runs, then a clean task.
	o.Write(errorMsg(`model.conf block 2: duplicate name "m" — skipped`))
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "the answer")))
	o.Write(taskMsg(true))
	o.Write(taskMsg(false))

	if got := out.String(); got != "the answer\n" {
		t.Errorf("stdout = %q, want %q — a startup diagnostic must not cost the answer", got, "the answer\n")
	}
	if !strings.Contains(errBuf.String(), "duplicate name") {
		t.Errorf("stderr = %q, want the diagnostic to be reported", errBuf.String())
	}
	if o.HasError() {
		t.Error("HasError = true, want false: exit code describes this run, and this run answered")
	}
	select {
	case <-o.ErrorChannel():
		t.Error("ErrorChannel closed: the adapter would abandon a run that was going to succeed")
	default:
	}
}

// ...and the moment a task exists, an error is that task's failure, with the
// consequences the contract promises: no partial answer on stdout, exit code 1.
func TestTerseOutput_ErrorAfterTaskStartStillFailsTheRun(t *testing.T) {
	o, out, errBuf := newTestOutput()

	o.Write(errorMsg("startup diagnostic")) // before the task: reported only
	o.Write(frameBytes(wire.TagAssistantXDelta, wiretest.AssistantTextDelta("1", "partial answer")))
	o.Write(taskMsg(true))
	o.Write(errorMsg("API error (status 500)")) // during the task: fatal

	if out.String() != "" {
		t.Errorf("stdout = %q, want empty (partial answer must not print)", out.String())
	}
	for _, want := range []string{"startup diagnostic", "API error (status 500)"} {
		if !strings.Contains(errBuf.String(), want) {
			t.Errorf("stderr = %q, want %q", errBuf.String(), want)
		}
	}
	if !o.HasError() {
		t.Error("HasError = false, want true")
	}
	select {
	case <-o.ErrorChannel():
	default:
		t.Error("ErrorChannel not closed")
	}
}
