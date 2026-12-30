package session

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

// invertedArrivalProvider streams the answer BEFORE the thinking and never closes
// a block — the shape of a stream cut mid-task by a server that put `content`
// ahead of `reasoning`. It declares the record layout (Position) as it goes, which
// is the only reason the persisted order can still be right.
type invertedArrivalProvider struct{}

func (invertedArrivalProvider) StreamMessages(_ context.Context, _ []chat.ContentPart, _ []chat.ToolDefinition, _, _ string) (chat.Stream, error) {
	i := 0
	return chat.StreamFunc(func() (chat.StreamEvent, error) {
		switch i {
		case 0:
			i++
			return chat.TextDeltaEvent{Delta: "ANSWER", Key: "text", Position: 2}, nil
		case 1:
			i++
			return chat.ReasoningDeltaEvent{Delta: "THINK", Key: "reasoning", Position: 1}, nil
		}
		return nil, errors.New("stream ended before its terminating signal")
	}), nil
}

func (invertedArrivalProvider) SetReasoningConfigs(_ map[int]json.RawMessage) {}

// The requirement is about the session file, not the screen: whatever order the
// bytes arrived in, the record written to disk has to be the task as the protocol
// defines it, because that file is replayed to the model and re-laid on reopen.
//
// This walks the whole way: a cut step, through chat.Loop, through the task's
// publish path, into the file, and back out through the loader.
//
// The step budget is one, so the cut step is the whole task and the record below
// is what that one step left. (A cut step is otherwise resumed rather than
// ended — see chat/loop_retry_test.go for that behavior; this test is about the
// order of what a step recorded, so a second step would only repeat the answer.)
func TestSessionFileKeepsProtocolOrderForCutStep(t *testing.T) {
	loop := chat.NewLoop(chat.LoopConfig{Provider: invertedArrivalProvider{}, MaxSteps: 1})
	session := &Session{
		sessionConfig: sessionConfig{
			modelService: testModelService(loop, nil, 0),
			Config:       Config{NoDelta: true},
		},
		sharedState: sharedState{histCounter: 10},
		runState:    runState{taskEventCh: make(chan taskEvent, 20)},
	}
	session.taskResultCh = make(chan taskResult, 1)
	session.Contents = []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	}

	serveSteering(t, session)

	session.runTaskNormal(context.Background(), []chat.ContentPart{
		&chat.TextPart{Text: "do it", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	})

	// handleTaskDone does this on the real path: adopt the worker's history, then
	// write it. Doing it here keeps the assertion about the file, not the memory.
	session.Contents = (<-session.taskResultCh).contents
	sessionPath := filepath.Join(t.TempDir(), "order.alaya")
	if err := session.saveContentToFile(sessionPath, session.Contents); err != nil {
		t.Fatalf("save: %v", err)
	}

	reloaded, err := loadSession(sessionPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	// Compare the assistant's task only: the prompts are the user's own parts.
	var got []string
	for _, p := range reloaded.Contents {
		if p.GetRole() != chat.RoleAssistant {
			continue
		}
		switch v := p.(type) {
		case *chat.ReasoningPart:
			got = append(got, "reasoning:"+v.Text)
		case *chat.TextPart:
			got = append(got, "text:"+v.Text)
		}
	}
	joined := strings.Join(got, ",")
	want := "reasoning:THINK,text:ANSWER"
	if joined != want {
		t.Errorf("session file order = [%s], want [%s] — an answer recorded before the thinking that "+
			"produced it is replayed as a task the model never sent", joined, want)
	}
}
