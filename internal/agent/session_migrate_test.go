package agent

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/llm"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/sessionmigrate"
)

// newSaveSession returns a bare Session usable for save/load, mirroring the
// fixture session_id_renumber_test.go uses.
func newSaveSession() *Session {
	return &Session{
		sessionConfig: sessionConfig{
			SessionConfig: SessionConfig{Input: &nopInput{}, Output: &nopOutput{}},
		},
	}
}

// TestMigrateV13SessionLoadsAsCurrent pins the whole point of the migrations: a file
// the core can no longer read (message_version 13, v13 tags) becomes one it
// loads, with the same parts in the same order — through both steps, in the order
// the two scripts in misc/ run them, and then the number bump a file with no
// body change needs (an edit, so the test makes it as one).
func TestMigrateV13SessionLoadsAsCurrent(t *testing.T) {
	var body []byte
	// The fixture is a v13 body, so it is framed the way v13 framed: a 2-byte
	// tag, a 4-byte big-endian length, and the value, with a blank line between
	// frames. Nothing in the program writes that any more, so the test carries
	// its own copy of it — the same reason the migration package does.
	add := func(tag, value string) {
		frame := make([]byte, 6+len(value))
		copy(frame, tag)
		binary.BigEndian.PutUint32(frame[2:6], uint32(len(value)))
		copy(frame[6:], value)
		body = append(body, []byte("\n\n")...)
		body = append(body, frame...)
	}
	add("UT", "Read the file main.go")
	add("UI", "data:image/png;base64,AAAA")
	add("AF", `{"id":"t1","name":"read_file","input":{"path":"main.go"}}`)
	add("UF", `{"id":"t1","output":[{"type":"text","text":"ok"}],"is_error":false}`)
	add("AT", "Here it is.")
	add("AR", "thinking...")
	add("UV", "data:video/mp4;base64,AAAA")

	front := "---\ncreated_at: 2026-01-01T00:00:00Z\nupdated_at: 2026-01-01T00:00:00Z\n" +
		"message_version: 13\nreasoning_level: 1\n---\n"
	// A v13 file is three generations behind: the v14 step converts its tags and
	// value shapes, and the v15 step re-frames what that produced. v16 moved no
	// body bytes — the vocabulary it renamed is not in a file — so it has no step
	// (see sessionmigrate's package doc): the rest of the upgrade is the
	// frontmatter edit the loader's exact-match rule asks for, made here the way a
	// user would make it.
	v14, err := sessionmigrate.V13ToV14(append([]byte(front), body...))
	if err != nil {
		t.Fatalf("v13 → v14: %v", err)
	}
	v15, err := sessionmigrate.V14ToV15(v14)
	if err != nil {
		t.Fatalf("v14 → v15: %v", err)
	}
	migrated := bytes.Replace(v15,
		[]byte("message_version: 15"),
		[]byte("message_version: "+strconv.Itoa(protocol.MessageVersion)), 1)
	if bytes.Equal(migrated, v15) {
		t.Fatalf("the number bump changed nothing; the frontmatter no longer says message_version: 15")
	}

	path := filepath.Join(t.TempDir(), "migrated.alaya")
	if err := os.WriteFile(path, migrated, 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := loadSession(path)
	if err != nil {
		t.Fatalf("load migrated session: %v", err)
	}

	if len(data.Contents) != 7 {
		t.Fatalf("loaded %d parts, want 7", len(data.Contents))
	}
	if _, ok := data.Contents[0].(*llm.TextPart); !ok || data.Contents[0].GetRole() != llm.RoleUser {
		t.Errorf("part 0 = %T role %q, want user TextPart", data.Contents[0], data.Contents[0].GetRole())
	}
	if img, ok := data.Contents[1].(*llm.ImagePart); !ok || img.URI == "" {
		t.Errorf("part 1 = %T, want ImagePart with a URI", data.Contents[1])
	}
	if ti, ok := data.Contents[2].(*llm.ToolInputPart); !ok || ti.ID != "t1" || ti.Name != "read_file" {
		t.Errorf("part 2 = %#v, want ToolInputPart t1/read_file", data.Contents[2])
	}
	if to, ok := data.Contents[3].(*llm.ToolOutputPart); !ok || to.ID != "t1" || to.IsError {
		t.Errorf("part 3 = %#v, want ToolOutputPart t1 success", data.Contents[3])
	}
	if rp, ok := data.Contents[5].(*llm.ReasoningPart); !ok || rp.Text != "thinking..." {
		t.Errorf("part 5 = %#v, want ReasoningPart \"thinking...\"", data.Contents[5])
	}
	// A migrated video has no fps/res (the v13 file never recorded one), so it
	// serializes with the provider default and cannot follow a later
	// :video_config_set — see the sessionmigrate package doc.
	if v, ok := data.Contents[6].(*llm.VideoPart); !ok || v.URI == "" || v.FPS != 0 || v.Res != 0 {
		t.Errorf("part 6 = %#v, want a VideoPart with unset fps/res", data.Contents[6])
	}
	// Ids are re-issued in record order on load, as for any file.
	for i, p := range data.Contents {
		if p.GetHistoryID() != uint64(i+1) {
			t.Errorf("part %d history id = %d, want %d", i, p.GetHistoryID(), i+1)
		}
	}
	// Old files carry no per-message time; the migrated parts carry none either.
	if !data.Contents[0].GetTime().IsZero() {
		t.Errorf("migrated part carries time %v, want zero", data.Contents[0].GetTime())
	}
}

// TestSessionFileOmitsHistoryIDAndRoundTripsTime pins two v14 invariants: the
// session file never carries a history id (loading re-issues it), and a part's
// message time survives save + load.
func TestSessionFileOmitsHistoryIDAndRoundTripsTime(t *testing.T) {
	stamp := time.Date(2026, 10, 14, 9, 30, 0, 0, time.UTC)
	contents := []llm.ContentPart{
		&llm.TextPart{Text: "hi", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser, HistoryID: 7, Time: stamp}},
		&llm.TextPart{Text: "hello", ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant, HistoryID: 8, Time: stamp}},
		// A call for the result below: the loader accepts a tool record only in
		// its pair (invalidToolPair), and this test is about ids and times.
		&llm.ToolInputPart{ID: "call_1", Name: "read_file", Input: []byte("{}"),
			ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleAssistant, HistoryID: 9, Time: stamp}},
		&llm.ToolOutputPart{ID: "call_1", Output: []llm.ContentPart{&llm.TextPart{Text: "ok"}},
			ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleTool, HistoryID: 10, Time: stamp}},
	}

	s := newSaveSession()
	path := filepath.Join(t.TempDir(), "time.alaya")
	if err := s.saveContentToFile(path, contents); err != nil {
		t.Fatalf("save: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"id":`) {
		t.Errorf("session file carries a history id (must be omitted):\n%s", raw)
	}

	loaded, err := loadSession(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for i, p := range loaded.Contents {
		if !p.GetTime().Equal(stamp) {
			t.Errorf("part %d time = %v, want %v", i, p.GetTime(), stamp)
		}
	}
}

// TestVideoSettingsSnapshotPerPart pins the reason this whole change exists: a
// video's fps/resolution is fixed on the part, so it cannot be rewritten by a
// later default change. A part that already carries settings is left alone by
// the default, and its serialization is a pure function of the part.
func TestVideoSettingsSnapshotPerPart(t *testing.T) {
	s := newSaveSession()
	s.modelService = &modelService{}
	s.modelService.SetVideoConfig(5, 1)

	plain := &llm.VideoPart{URI: "data:video/mp4;base64,AAAA"}
	s.applyVideoDefault(plain)
	if plain.FPS != 5 || plain.Res != 1 {
		t.Fatalf("unset video got fps/res %d/%d, want 5/1", plain.FPS, plain.Res)
	}

	explicit := &llm.VideoPart{URI: "data:video/mp4;base64,BBBB", FPS: 8, Res: 0}
	s.applyVideoDefault(explicit)
	if explicit.FPS != 8 {
		t.Fatalf("video with its own fps was overwritten to %d", explicit.FPS)
	}

	// Changing the default does not touch a part already stamped: this is the
	// property that stops :video_config_set from rewriting earlier messages.
	s.modelService.SetVideoConfig(2, 0)
	_, body, err := contentPartJSON(explicit, "")
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	if !strings.Contains(body, `"fps":8`) {
		t.Errorf("serialized body %s lost the part's own fps after the default changed", body)
	}
}

// TestVideoSettingsLiveOnThePartNotTheFrontmatter: the frontmatter is session
// metadata — a video's fps/res rides on the content item that carries it, so a
// saved file needs no key beside it, and a loaded video keeps the settings it was
// saved with.
func TestVideoSettingsLiveOnThePartNotTheFrontmatter(t *testing.T) {
	s := newSaveSession()
	s.modelService = &modelService{}
	s.modelService.SetVideoConfig(5, 1)

	contents := []llm.ContentPart{
		&llm.VideoPart{URI: "data:video/mp4;base64,AAAA", FPS: 5, Res: 1,
			ContentPartMeta: llm.ContentPartMeta{Role: llm.RoleUser}},
	}
	path := filepath.Join(t.TempDir(), "video.alaya")
	if err := s.saveContentToFile(path, contents); err != nil {
		t.Fatalf("save: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	front, _, err := parseFrontmatter(string(raw))
	if err != nil {
		t.Fatalf("frontmatter: %v", err)
	}
	if strings.Contains(front, "video_fps") || strings.Contains(front, "video_res") {
		t.Errorf("frontmatter carries a video default (the video's own item does):\n%s", front)
	}

	loaded, err := loadSession(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded.Contents) != 1 {
		t.Fatalf("loaded %d parts, want 1", len(loaded.Contents))
	}
	v, ok := loaded.Contents[0].(*llm.VideoPart)
	if !ok {
		t.Fatalf("part = %#v, want a VideoPart", loaded.Contents[0])
	}
	if v.FPS != 5 || v.Res != 1 {
		t.Errorf("loaded video fps/res = %d/%d, want 5/1", v.FPS, v.Res)
	}
}
