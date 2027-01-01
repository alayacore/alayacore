package session

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/wire"
)

// TestFractionalVideoRateSurvivesTheWire: the rate is a number, so 0.5 goes out
// as written and comes back the same, and a whole rate is still written as 5 —
// no decimal point — so a reader that takes fps as an integer sees no change.
func TestFractionalVideoRateSurvivesTheWire(t *testing.T) {
	part, err := contentPartFromJSON(wire.TagUserX, []byte(`{"type":"video","uri":"data:video/mp4;base64,AAAA","fps":0.5,"res":1}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if v, ok := part.(*chat.VideoPart); !ok || v.FPS != 0.5 || v.Res != 1 {
		t.Fatalf("parsed part = %#v, want a VideoPart at 0.5/1", part)
	}
	_, body, err := contentPartJSON(part, "")
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	if !strings.Contains(body, `"fps":0.5`) || !strings.Contains(body, `"res":1`) {
		t.Errorf("serialized body = %s, want fps 0.5 and res 1", body)
	}

	_, whole, err := contentPartJSON(&chat.VideoPart{URI: "data:video/mp4;base64,AAAA", FPS: 5, Res: 1}, "")
	if err != nil {
		t.Fatalf("serialize whole rate: %v", err)
	}
	if !strings.Contains(whole, `"fps":5,"res":1`) {
		t.Errorf("whole-rate body = %s, want fps 5 with no decimal point", whole)
	}
}

// TestVideoWithResAloneKeepsItsSettings: a video that names only a resolution
// is carrying its own settings, not asking for the session default. The zero
// pair — fps and res both unset — is what takes the default; res alone is a
// video with a resolution and no fps, which leaves the sampling rate to the
// provider, so it must survive ingest, echo and the session file as it was sent.
func TestVideoWithResAloneKeepsItsSettings(t *testing.T) {
	s := newSaveSession()
	s.modelService = &modelService{}
	s.modelService.SetVideoConfig(5, 1)

	part := &chat.VideoPart{URI: "data:video/mp4;base64,AAAA", Res: 1}
	s.applyVideoDefault(part)
	if part.FPS != 0 || part.Res != 1 {
		t.Fatalf("video with res alone = %g/%d, want 0/1 — the session default must not overwrite settings the part carries", part.FPS, part.Res)
	}

	_, body, err := contentPartJSON(part, "")
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	if !strings.Contains(body, `"res":1`) || strings.Contains(body, `"fps"`) {
		t.Errorf("serialized body = %s, want res 1 and no fps", body)
	}

	back, err := contentPartFromJSON(wire.TagUserX, []byte(body))
	if err != nil {
		t.Fatalf("parse back: %v", err)
	}
	v, ok := back.(*chat.VideoPart)
	if !ok || v.FPS != 0 || v.Res != 1 {
		t.Errorf("parsed back = %#v, want a VideoPart at 0/1", back)
	}
}

// TestVideoResAloneIsEchoedAsSent: the echo is what the record holds, so a
// res-only video comes back the way the adapter sent it — res 1, no fps — over
// the same splice/echo path a real prompt takes, with a session default in
// force that must not touch it.
func TestVideoResAloneIsEchoedAsSent(t *testing.T) {
	var out bytes.Buffer
	ms := &modelService{}
	ms.SetVideoConfig(5, 1)
	s := &Session{
		Config:       Config{Output: &out},
		modelService: ms,
	}

	parts := s.finalizeUserParts([]chat.ContentPart{&chat.VideoPart{URI: "data:video/mp4;base64,AAAA", Res: 1}})
	v, ok := parts[0].(*chat.VideoPart)
	if !ok || v.FPS != 0 || v.Res != 1 {
		t.Fatalf("spliced part = %#v, want a VideoPart at 0/1", parts[0])
	}

	echo := out.String()
	if !strings.HasPrefix(echo, "UX{") || !strings.Contains(echo, `"type":"video"`) ||
		!strings.Contains(echo, `"res":1`) || strings.Contains(echo, `"fps"`) {
		t.Errorf("echo = %q, want a UX video frame with res 1 and no fps", echo)
	}
}

// TestContentItemFieldsAreValidated: a content item carries only its kind's
// fields — text for text and reasoning, uri for the media kinds, fps/res for
// video alone — and a video's settings travel verbatim into the provider block
// (fps 0 = unset, the provider picks its rate; res 1 = max, anything else =
// default), so a field of another kind, a negative fps or a res other than 0/1
// is refused where a content item becomes a part — frames, tool output, session
// files — rather than silently dropped or turned into something else.
func TestContentItemFieldsAreValidated(t *testing.T) {
	cases := []struct {
		name    string
		tag     string
		body    string
		wantErr bool
	}{
		{"unset video", wire.TagUserX, `{"type":"video","uri":"x"}`, false},
		{"fps and res", wire.TagUserX, `{"type":"video","uri":"x","fps":5,"res":1}`, false},
		{"res alone", wire.TagUserX, `{"type":"video","uri":"x","res":1}`, false},
		{"fractional fps", wire.TagUserX, `{"type":"video","uri":"x","fps":0.5}`, false},
		{"text", wire.TagUserX, `{"type":"text","text":"x"}`, false},
		{"text without text", wire.TagUserX, `{"type":"text"}`, false},
		{"image", wire.TagUserX, `{"type":"image","uri":"x"}`, false},
		{"negative fps", wire.TagUserX, `{"type":"video","uri":"x","fps":-1}`, true},
		{"res above 1", wire.TagUserX, `{"type":"video","uri":"x","res":2}`, true},
		{"negative res", wire.TagUserX, `{"type":"video","uri":"x","res":-1}`, true},
		{"fps on an image", wire.TagUserX, `{"type":"image","uri":"x","fps":5}`, true},
		{"res on a text", wire.TagUserX, `{"type":"text","text":"x","res":1}`, true},
		{"uri on a text", wire.TagUserX, `{"type":"text","text":"x","uri":"https://example.com/a.png"}`, true},
		{"uri on a reasoning", wire.TagAssistantX, `{"type":"reasoning","text":"x","uri":"x"}`, true},
		{"text on an image", wire.TagUserX, `{"type":"image","uri":"x","text":"x"}`, true},
		{"text on a video", wire.TagUserX, `{"type":"video","uri":"x","text":"x"}`, true},
		{"text on a document", wire.TagUserX, `{"type":"document","uri":"x","text":"x"}`, true},
		{"fps in a tool result text item", wire.TagUserF,
			`{"call-id":"t1","output":[{"type":"text","text":"x","fps":2}]}`, true},
		{"in a tool result", wire.TagUserF,
			`{"call-id":"t1","output":[{"type":"video","uri":"x","res":2}]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := contentPartFromJSON(tc.tag, []byte(tc.body))
			if (err != nil) != tc.wantErr {
				t.Errorf("contentPartFromJSON(%s, %s) err = %v, wantErr = %v", tc.tag, tc.body, err, tc.wantErr)
			}
		})
	}
}

// TestTheVideoDefaultIsAskedFor: the default is run()'s and the video is filled
// in on the task goroutine, so the two meet on askCh rather than on the field.
//
// Nothing on the channel here, so the only way applyVideoDefault can finish is by
// being answered — which is the difference this pins. Read the field instead and
// the part is filled in at once, and the first select takes the done branch.
func TestTheVideoDefaultIsAskedFor(t *testing.T) {
	s := newSaveSession()
	s.modelService = &modelService{}
	s.modelService.SetVideoConfig(5, 1)
	s.askCh = make(chan ask)
	s.sessionCtx, s.sessionCancel = context.WithCancel(context.Background())
	defer s.sessionCancel()

	part := &chat.VideoPart{URI: "data:video/mp4;base64,AAAA"}
	done := make(chan struct{})
	go func() {
		s.applyVideoDefault(part)
		close(done)
	}()

	select {
	case <-done:
		t.Fatalf("the video was filled in without asking: fps/res %g/%d", part.FPS, part.Res)
	case <-time.After(100 * time.Millisecond):
	}

	s.answerAsk(<-s.askCh)
	<-done
	if part.FPS != 5 || part.Res != 1 {
		t.Errorf("answered with fps/res %g/%d, want 5/1", part.FPS, part.Res)
	}
}
