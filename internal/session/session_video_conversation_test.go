package session

// A video a tool produced must carry the session's default into the saved
// conversation — end to end, through a real task, not by calling the frame
// helper directly.
//
// TestToolResultVideoTakesSessionDefaultAtReadTime pins the same rule at the
// point the tool result is framed. This one pins it where it matters: the part
// that ends up in Contents, after the walk has assembled it, cleaned it and
// published it. Those are three different moments and only the last one is what
// a reloaded session reads back.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

func TestToolResultVideoReachesTheConversationWithItsSettings(t *testing.T) {
	provider := &mockProviderStepFail{responses: []stepResponse{
		{text: "Let me look.", toolCalls: []chat.ToolInputPart{{ID: "c1", Name: "t", Input: []byte(`{}`)}}},
		{text: "here it is"},
	}}
	// A bare VideoPart, the shape a tool that read an .mp4 produces: media
	// content carries the URI and nothing else.
	tool := chat.Tool{
		Definition: chat.ToolDefinition{Name: "t", Description: "test", Schema: []byte(`{"type":"object"}`)},
		Execute: func(_ context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return []chat.ContentPart{&chat.VideoPart{URI: "data:video/mp4;base64,AAAA"}}, nil
		},
	}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, Tools: []chat.Tool{tool}, MaxSteps: 5})
	ms := testModelService(loop, provider, 1000)
	ms.SetVideoConfig(5, 1)

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: ms,
			Config:       Config{NoDelta: true},
		},
		sharedState: sharedState{histCounter: 200, sessionCtx: context.Background()},
		runState:    runState{taskEventCh: make(chan taskEvent, 64)},
	}
	serveAsk(t, s)

	go s.runTaskNormal(context.Background(), []chat.ContentPart{
		&chat.TextPart{Text: "watch this", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
	})
	drainTaskEvents(t, s, func(taskEvent) {})

	// The video is inside the tool result, in the conversation run() ended up
	// holding.
	var video *chat.VideoPart
	for _, p := range s.Contents {
		out, ok := p.(*chat.ToolOutputPart)
		if !ok {
			continue
		}
		for _, sub := range out.Output {
			if v, ok := sub.(*chat.VideoPart); ok {
				video = v
			}
		}
	}
	if video == nil {
		t.Fatalf("the tool's video never reached Contents: %s", summary(s.Contents))
	}
	if video.FPS != 5 || video.Res != 1 {
		t.Fatalf("the video in Contents carries %g/%d, want the session default 5/1 — a reloaded session would ask the provider to decide", video.FPS, video.Res)
	}
	// And it is serialized that way: the saved file is the whole point.
	_, body, err := contentPartJSON(video, "7")
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	if !strings.Contains(body, `"fps":5`) {
		t.Errorf("the serialized video does not carry its settings: %q", body)
	}
}

// A video the user submitted takes the session's default too, and reaches
// Contents with it. The same rule as the tool result above, entered by the other
// door: finalizeUserPart is where a submitted part is finished, and this is the
// only check that what it finished is what the conversation ends up holding.
func TestSubmittedVideoReachesTheConversationWithItsSettings(t *testing.T) {
	provider := &mockProviderStepFail{responses: []stepResponse{{text: "noted"}}}
	loop := chat.NewLoop(chat.LoopConfig{Provider: provider, MaxSteps: 5})
	ms := testModelService(loop, provider, 1000)
	ms.SetVideoConfig(7, 0)

	s := &Session{
		sessionConfig: sessionConfig{
			modelService: ms,
			Config:       Config{NoDelta: true},
		},
		sharedState: sharedState{histCounter: 200, sessionCtx: context.Background()},
		runState:    runState{taskEventCh: make(chan taskEvent, 64)},
	}
	serveAsk(t, s)

	// A bare video, the shape an attachment arrives as: media content carries
	// the URI and no settings.
	go s.runTaskNormal(context.Background(), []chat.ContentPart{
		&chat.VideoPart{URI: "data:video/mp4;base64,AAAA"},
	})
	drainTaskEvents(t, s, func(taskEvent) {})

	var video *chat.VideoPart
	for _, p := range s.Contents {
		if v, ok := p.(*chat.VideoPart); ok {
			video = v
		}
	}
	if video == nil {
		t.Fatalf("the submitted video never reached Contents: %s", summary(s.Contents))
	}
	if video.FPS != 7 || video.Res != 0 {
		t.Fatalf("the video in Contents carries %g/%d, want the session default 7/0", video.FPS, video.Res)
	}
}
