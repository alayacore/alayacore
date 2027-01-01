package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/config"
	"github.com/alayacore/alayacore/internal/protocol"
)

// newSaveSession returns a bare Session usable for save/load, mirroring the
// fixture session_id_renumber_test.go uses.
func newSaveSession() *Session {
	return &Session{
		Config: Config{Input: &nopInput{}, Output: &nopOutput{}},
	}
}

// TestSessionFileOmitsHistoryIDAndRoundTripsTime pins two file invariants: the
// session file never carries a history id (loading re-issues it), and a part's
// message time survives save + load.
func TestSessionFileOmitsHistoryIDAndRoundTripsTime(t *testing.T) {
	timestamp := time.Date(2026, 10, 14, 9, 30, 0, 0, time.UTC)
	contents := []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 7, Time: timestamp}},
		&chat.TextPart{Text: "hello", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: 8, Time: timestamp}},
		// A call for the result below: the loader accepts a tool record only in
		// its pair (invalidToolPair), and this test is about ids and times.
		&chat.ToolInputPart{ID: "call_1", Name: "read", Input: []byte("{}"),
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: 9, Time: timestamp}},
		&chat.ToolOutputPart{ID: "call_1", Output: []chat.ContentPart{&chat.TextPart{Text: "ok"}},
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool, HistoryID: 10, Time: timestamp}},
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
		if !p.GetTime().Equal(timestamp) {
			t.Errorf("part %d time = %v, want %v", i, p.GetTime(), timestamp)
		}
	}
}

// TestStoredToolArgumentsAreNotRevalidated pins the compatibility half of a
// tool argument rename: what a session file holds is replayed as it was written.
// Nothing on the load path reads a stored argument against the current schema —
// the repair layer runs where the model's *new* input arrives, and the loader
// checks only that a call has its result (invalidToolPair) — so a file written
// by a generation that spelled the arguments differently still loads, and its
// arguments reach the model under the spelling they were sent with.
//
// The bytes below are deliberately the retired ones: `start-line`/`num-lines`
// are what v26 wrote, and a v27 core must hand them back untouched rather than
// reject the file or quietly rewrite it.
func TestStoredToolArgumentsAreNotRevalidated(t *testing.T) {
	const oldArgs = `{"path":"main.go","start-line":10,"num-lines":20}`
	timestamp := time.Date(2026, 10, 14, 9, 30, 0, 0, time.UTC)
	contents := []chat.ContentPart{
		&chat.TextPart{Text: "read it", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 1, Time: timestamp}},
		&chat.ToolInputPart{ID: "call_1", Name: "read", Input: []byte(oldArgs),
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: 2, Time: timestamp}},
		&chat.ToolOutputPart{ID: "call_1", Output: []chat.ContentPart{&chat.TextPart{Text: "ok"}},
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool, HistoryID: 3, Time: timestamp}},
	}

	s := newSaveSession()
	path := filepath.Join(t.TempDir(), "old-args.alaya")
	if err := s.saveContentToFile(path, contents); err != nil {
		t.Fatalf("save: %v", err)
	}

	loaded, err := loadSession(path)
	if err != nil {
		t.Fatalf("a file from an earlier generation must still load: %v", err)
	}

	var got string
	for _, p := range loaded.Contents {
		if in, ok := p.(*chat.ToolInputPart); ok {
			got = string(in.Input)
		}
	}
	if got != oldArgs {
		t.Errorf("stored arguments = %q, want them byte for byte as written (%q)", got, oldArgs)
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
	// applyVideoDefault asks rather than reads, so the test needs run()'s stand-in.
	serveAsk(t, s)

	plain := &chat.VideoPart{URI: "data:video/mp4;base64,AAAA"}
	s.applyVideoDefault(plain)
	if plain.FPS != 5 || plain.Res != 1 {
		t.Fatalf("unset video got fps/res %g/%d, want 5/1", plain.FPS, plain.Res)
	}

	explicit := &chat.VideoPart{URI: "data:video/mp4;base64,BBBB", FPS: 8, Res: 0}
	s.applyVideoDefault(explicit)
	if explicit.FPS != 8 {
		t.Fatalf("video with its own fps was overwritten to %g", explicit.FPS)
	}

	// Changing the default does not touch a part that already carries its settings: this is the
	// property that stops :video-config-set from rewriting earlier messages.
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

	contents := []chat.ContentPart{
		&chat.VideoPart{URI: "data:video/mp4;base64,AAAA", FPS: 5, Res: 1,
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser}},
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
	v, ok := loaded.Contents[0].(*chat.VideoPart)
	if !ok {
		t.Fatalf("part = %#v, want a VideoPart", loaded.Contents[0])
	}
	if v.FPS != 5 || v.Res != 1 {
		t.Errorf("loaded video fps/res = %g/%d, want 5/1", v.FPS, v.Res)
	}
}

// A persisted tool call carries its name; the writer always writes it. A frame
// with no name is refused where it is read. Skipping it as an "AF start frame"
// would be reading it backwards — a start frame is the one with a name and no
// input — and the result left behind would then fail the whole file as an orphan
// ("tool result … answers no tool call"), hiding both the real defect and the
// frame it was on.
func TestSessionFileRefusesAToolCallFrameWithoutAName(t *testing.T) {
	raw := "---\ncreated-at: 2026-01-01T00:00:00Z\nupdated-at: 2026-01-01T00:00:00Z\nmessage-version: " + strconv.Itoa(protocol.MessageVersion) + "\nreasoning-level: 1\n---\n" +
		`AF{"call-id":"c1","input":{}}` + "\n" +
		`UF{"call-id":"c1","output":[{"type":"text","text":"ok"}]}` + "\n"

	_, err := parseSessionData([]byte(raw))
	if err == nil {
		t.Fatal("parseSessionData accepted a tool call frame with no name")
	}
	if !strings.Contains(err.Error(), "c1") || !strings.Contains(err.Error(), "no name") {
		t.Errorf("err = %v, want it to name the call and the missing name", err)
	}
}

// A tool call with no arguments is a valid call — its name is what makes the
// frame a record. The loader must not decide by the input being empty: that is
// exactly the shape a no-argument call has.
func TestSessionFileRoundTripsAToolCallWithNoArguments(t *testing.T) {
	contents := []chat.ContentPart{
		&chat.ToolInputPart{ID: "c1", Name: "noop", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant}},
		&chat.ToolOutputPart{ID: "c1", Output: []chat.ContentPart{&chat.TextPart{Text: "ok"}},
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool}},
	}
	s := newSaveSession()
	path := filepath.Join(t.TempDir(), "noargs.alaya")
	if err := s.saveContentToFile(path, contents); err != nil {
		t.Fatalf("save: %v", err)
	}

	loaded, err := loadSession(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded.Contents) != 2 {
		t.Fatalf("loaded %d parts, want 2", len(loaded.Contents))
	}
	tc, ok := loaded.Contents[0].(*chat.ToolInputPart)
	if !ok {
		t.Fatalf("part 0 = %T, want *chat.ToolInputPart", loaded.Contents[0])
	}
	if tc.Name != "noop" || len(tc.Input) != 0 {
		t.Errorf("round-tripped call = %+v, want name noop with empty input", tc)
	}
}

// A tool call's id is what pairs it with its result, so a body that names one
// call twice — or names it not at all — is not a conversation. The loop names
// every call before it runs (the assembler mints an id a provider left out or
// repeated), so no live path writes such a file; loading refuses it, by name,
// rather than at the provider's 400 on the first prompt.
func TestSessionFileRefusesAToolRecordWithoutOneIdentityPerCall(t *testing.T) {
	front := "---\ncreated-at: 2026-01-01T00:00:00Z\nupdated-at: 2026-01-01T00:00:00Z\nmessage-version: " + strconv.Itoa(protocol.MessageVersion) + "\nreasoning-level: 1\n---\n"
	call := func(id, name string) string {
		return fmt.Sprintf(`AF{"call-id":%q,"name":%q,"input":{}}`, id, name) + "\n"
	}
	result := func(id string) string {
		return fmt.Sprintf(`UF{"call-id":%q,"output":[{"type":"text","text":"ok"}]}`, id) + "\n"
	}

	cases := []struct {
		name string
		body string
		want string
	}{
		{"call without an id", call("", "read") + result("c1"), "has no id"},
		{"call id used twice", call("c1", "read") + call("c1", "noop") + result("c1"), "appears more than once"},
		{"result without an id", call("c1", "read") + result(""), "a tool result has no id"},
		{"result id used twice", call("c1", "read") + result("c1") + result("c1"), "appears more than once"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSessionData([]byte(front + tc.body))
			if err == nil {
				t.Fatal("parseSessionData accepted the body")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to say %q", err, tc.want)
			}
		})
	}
}

// The reasoning level a file did not give is the default (normal, 1), and what
// counts as "gave" is the parser's answer, not a search of the frontmatter text
// for the key. A key inside a comment and a key with an empty value both read as
// a mention to strings.Contains, and the zero the field then keeps is a level of
// its own — off — so either spelling loaded the file with reasoning switched
// off.
func TestSessionFileDefaultsAReasoningLevelTheFileDidNotGive(t *testing.T) {
	base := "created-at: 2026-01-01T00:00:00Z\nupdated-at: 2026-01-01T00:00:00Z\nmessage-version: " + strconv.Itoa(protocol.MessageVersion) + "\n"
	cases := []struct {
		name string
		line string
		want int
	}{
		{"absent", "", config.DefaultReasoningLevel},
		{"commented out", "# reasoning-level: 2\n", config.DefaultReasoningLevel},
		{"empty value", "reasoning-level:\n", config.DefaultReasoningLevel},
		{"explicit off", "reasoning-level: 0\n", config.ReasoningLevelOff},
		{"explicit normal", "reasoning-level: 1\n", config.ReasoningLevelNormal},
		{"explicit max", "reasoning-level: 2\n", config.ReasoningLevelMax},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := parseSessionMeta(base + tc.line)
			if err != nil {
				t.Fatalf("parseSessionMeta: %v", err)
			}
			if meta.ReasoningLevel != tc.want {
				t.Errorf("reasoning level = %d, want %d", meta.ReasoningLevel, tc.want)
			}
		})
	}
}
