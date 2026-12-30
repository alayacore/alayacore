package session

// The status bar's spinner is driven solely by the SM task frame's in-progress
// flag (internal/adapters/terminal/spinner.go, internal/adapters/terminal/tui_status.go).
// These tests drive the real run() loop for each task entry point and assert the
// session already reports in-progress while the task's first request is genuinely
// in flight (parked inside the provider) — the window beginTask's announcement
// exists to cover; see that function for why step boundaries alone do not:
//
//   - :summarize                      → runTaskSummarize
//   - normal prompt + auto-summarize  → runTaskNormal
//   - :continue  + auto-summarize     → runTaskContinue

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/wiretest"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/wire"
)

// parkFirstProvider parks inside the first request until release is closed,
// then answers; later requests answer immediately. The first request is the
// slow one a user actually waits on: the :summarize round trip, or the
// task-start auto-summarize in front of a prompt.
type parkFirstProvider struct {
	started chan struct{}
	release chan struct{}

	mu    sync.Mutex
	calls int
}

func newParkFirstProvider() *parkFirstProvider {
	return &parkFirstProvider{started: make(chan struct{}), release: make(chan struct{})}
}

func (p *parkFirstProvider) StreamMessages(ctx context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.mu.Unlock()
	if first {
		close(p.started)
	}
	i := 0
	return chat.StreamFunc(func() (chat.StreamEvent, error) {
		if first {
			select {
			case <-p.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		switch i {
		case 0:
			i++
			return chat.TextDeltaEvent{Delta: "Summary.", Key: "block:0"}, nil
		case 1:
			i++
			return chat.TextCompleteEvent{Key: "block:0"}, nil
		case 2:
			i++
			return chat.StepCompleteEvent{Usage: chat.Usage{InputTokens: 10, OutputTokens: 3}}, nil
		}
		return nil, io.EOF
	}), nil
}

func (p *parkFirstProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// TestSummarizeReportsInProgressWhileInFlight covers the runTaskSummarize
// entry point: a :summarize emits no opening step event, so only the
// task-acceptance broadcast can flip the status bar to in-progress.
func TestSummarizeReportsInProgressWhileInFlight(t *testing.T) {
	provider := newParkFirstProvider()
	output, w := startStatusTestSession(t, provider, Config{NoDelta: true, MaxSteps: 10}, nil, 1000, 0)

	writeCI(t, w, "s1", commands.CommandNameSummarize)

	waitParked(t, provider)
	assertInProgress(t, output, true)
	close(provider.release)
	waitTaskCompleted(t, output)
}

// TestTaskStartAutoSummarizeReportsInProgressWhileInFlight covers the
// runTaskNormal (prompt) and runTaskContinue (:continue) entry points in the
// one state where they too have no opening step event: the task-start
// auto-summarize runs before the task's first step.
func TestTaskStartAutoSummarizeReportsInProgressWhileInFlight(t *testing.T) {
	cases := []struct {
		name          string
		send          func(t *testing.T, w io.Writer)
		wantCommandID string
	}{
		{
			name: "normal_prompt",
			send: func(t *testing.T, w io.Writer) {
				t.Helper()
				if err := wire.WriteFrame(w, wire.TagUserX, wiretest.UserText("1", "do it")); err != nil {
					t.Fatalf("write UT: %v", err)
				}
				if err := wire.WriteFrame(w, wire.TagUserEnd, ""); err != nil {
					t.Fatalf("write UE: %v", err)
				}
			},
			// A prompt was not started by a command, so no frame may carry a
			// (possibly stale) command-id.
			wantCommandID: "",
		},
		{
			name: "continue",
			send: func(t *testing.T, w io.Writer) {
				t.Helper()
				writeCI(t, w, "c1", commands.CommandNameContinue)
			},
			wantCommandID: "c1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Over the 65% auto-summarize threshold, so the task's first
			// request is the auto-summarize, not a step of the real task.
			contents := []chat.ContentPart{
				&chat.TextPart{Text: "old user", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
				&chat.TextPart{Text: "old assistant", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
			}
			provider := newParkFirstProvider()
			output, w := startStatusTestSession(t, provider,
				Config{NoDelta: true, MaxSteps: 10, AutoSummarize: 65},
				contents, 1000, 700)

			tc.send(t, w)

			waitParked(t, provider)
			assertInProgress(t, output, true)

			// command-id is the task's own: the announce frame reads it from
			// activeTask (empty for a prompt), never the previous task's.
			frames := taskFrames(t, output.String())
			gotCommandID := ""
			if n := len(frames); n > 0 {
				gotCommandID = frames[n-1].commandID
			}
			if gotCommandID != tc.wantCommandID {
				t.Fatalf("task frames carry command-id %q, want %q; output:\n%s",
					gotCommandID, tc.wantCommandID, output.String())
			}

			close(provider.release)
			waitTaskCompleted(t, output)
		})
	}
}

// startStatusTestSession builds a session with its run() loop live and waits
// for the ready transition, returning the captured output and the write end of
// the input pipe. The session's run() goroutine is torn down by t.Cleanup
// closing that pipe.
func startStatusTestSession(t *testing.T, provider chat.Provider, cfg Config, contents []chat.ContentPart, contextLimit, contextTokens int64) (*syncOutput, io.Writer) {
	t.Helper()

	output := &syncOutput{}
	ctx, cancel := context.WithCancel(context.Background())
	r, w := io.Pipe()
	t.Cleanup(func() {
		_ = w.Close()
		cancel()
	})

	cfg.Input = r
	cfg.Output = output

	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: cfg.MaxSteps})
	s := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, provider, contextLimit),
			Config:       cfg,
		},
		runState: runState{
			Contents:     contents,
			taskEventCh:  make(chan taskEvent, 64),
			taskResultCh: make(chan []chat.ContentPart, 1),
			cancelReqCh:  make(chan chan bool, 1),
		},
		sharedState: sharedState{
			sessionCtx:    ctx,
			sessionCancel: cancel,
			confirmChs:    make(map[string]chan bool),
			ContextTokens: contextTokens,
		},
		runDoneCh: make(chan struct{}),
	}
	s.mcpService = newMCPService(nil)
	s.Start()

	// Commands and prompts are refused until the session is ready.
	waitForReady(t, s)
	return output, w
}

func writeCI(t *testing.T, w io.Writer, id, name string) {
	t.Helper()
	data, err := json.Marshal(protocol.CmdMsg{CommandID: id, Name: name})
	if err != nil {
		t.Fatalf("marshal CI: %v", err)
	}
	if err := wire.WriteFrame(w, wire.TagCommandIn, string(data)); err != nil {
		t.Fatalf("write CI: %v", err)
	}
}

// waitParked blocks until the provider is serving its first (parked) request.
func waitParked(t *testing.T, provider *parkFirstProvider) {
	t.Helper()
	select {
	case <-provider.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the task's first request never reached the provider")
	}
}

// assertInProgress checks the last task-status frame written so far.
//
// It polls, because the frames are no longer written by the goroutine that
// decided them: run() queues them and writeLoop puts them on the wire, so the
// frame this is looking for can be a moment behind the provider being parked.
// The provider is parked throughout, so nothing can move the answer while we
// wait — polling here is not papering over a race, it is waiting for the write
// the session has already committed to.
func assertInProgress(t *testing.T, output *syncOutput, want bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		frames := taskFrames(t, output.String())
		if len(frames) > 0 && frames[len(frames)-1].inProgress == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected in-progress:%v while in flight; task frames = %v; output:\n%s",
				want, frames, output.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// waitTaskCompleted waits until the last task-status frame reports idle. The
// session's goroutine is torn down by the session builder's t.Cleanup (closing
// the input pipe ends run()).
func waitTaskCompleted(t *testing.T, output *syncOutput) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		frames := taskFrames(t, output.String())
		if len(frames) > 0 && !frames[len(frames)-1].inProgress {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("task never reported completion; task frames = %v; output:\n%s", frames, output.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// taskFrame is the subset of an SM "task" frame these tests read.
type taskFrame struct {
	inProgress bool
	commandID  string
}

// taskFrames parses every SM "task" frame out of the captured output
// (concatenated frames) in write order. A partial trailing frame —
// possible while the session is mid-write — ends the scan.
func taskFrames(t *testing.T, output string) []taskFrame {
	t.Helper()
	var frames []taskFrame
	r := bytes.NewReader([]byte(output))
	for {
		tag, value, err := wiretest.NextFrame(r)
		if err != nil {
			break
		}
		if tag != wire.TagSystemMsg {
			continue
		}
		env, err := protocol.ParseSystemMsg(value)
		if err != nil || env.Type != string(protocol.MsgTypeTask) {
			continue
		}
		var m struct {
			InProgress bool   `json:"in-progress"`
			CommandID  string `json:"command-id"`
		}
		if json.Unmarshal(env.Data, &m) != nil {
			continue
		}
		frames = append(frames, taskFrame{inProgress: m.InProgress, commandID: m.CommandID})
	}
	return frames
}
