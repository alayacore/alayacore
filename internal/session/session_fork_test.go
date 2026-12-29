package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/commands"
)

// fork() must not cut a tool call away from its result: a file ending in a
// tool_use with no tool_result loads happily and is rejected by the provider on
// the next prompt, which is nowhere near the action that produced it.
func TestForkKeepsToolResults(t *testing.T) {
	user := func(id uint64) chat.ContentPart {
		return &chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: id}}
	}
	reasoning := func(id uint64) chat.ContentPart {
		return &chat.ReasoningPart{Text: "think", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: id}}
	}
	text := func(id uint64) chat.ContentPart {
		return &chat.TextPart{Text: "Answer.", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: id}}
	}
	call := func(cid string, id uint64) chat.ContentPart {
		return &chat.ToolInputPart{ID: cid, Name: "noop", Input: json.RawMessage(`{}`),
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: id}}
	}
	result := func(cid string, id uint64) chat.ContentPart {
		return &chat.ToolOutputPart{ID: cid, Output: []chat.ContentPart{&chat.TextPart{Text: "ok"}},
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleTool, HistoryID: id}}
	}

	oneCall := func() []chat.ContentPart {
		return []chat.ContentPart{user(1), reasoning(2), text(3), call("c1", 4), result("c1", 5)}
	}
	// A step's results follow all of its calls: call1, call2, result1, result2.
	twoCalls := func() []chat.ContentPart {
		return []chat.ContentPart{
			user(1), reasoning(2), call("c1", 3), call("c2", 4), result("c1", 5), result("c2", 6), text(7),
		}
	}

	tests := []struct {
		name     string
		contents []chat.ContentPart
		forkID   uint64
		wantIDs  []uint64 // history IDs expected in the forked prefix, in order
	}{
		{
			// The shape that must not reach a file: a fork ending in a bare tool_use.
			name:     "fork at a tool call pulls in its result",
			contents: oneCall(), forkID: 4,
			wantIDs: []uint64{1, 2, 3, 4, 5},
		},
		{
			name:     "fork at the result writes everything",
			contents: oneCall(), forkID: 5,
			wantIDs: []uint64{1, 2, 3, 4, 5},
		},
		{
			// No tool call is inside this prefix, so nothing to complete.
			name:     "fork at reasoning cuts there",
			contents: oneCall(), forkID: 2,
			wantIDs: []uint64{1, 2},
		},
		{
			name:     "fork at text cuts there, later calls excluded",
			contents: oneCall(), forkID: 3,
			wantIDs: []uint64{1, 2, 3},
		},
		{
			// Results of a message come after all of its calls, so completing the
			// first call necessarily reaches past the second: the whole group moves.
			name:     "fork at first of two calls keeps both calls and both results",
			contents: twoCalls(), forkID: 3,
			wantIDs: []uint64{1, 2, 3, 4, 5, 6},
		},
		{
			name:     "fork at second call keeps both results",
			contents: twoCalls(), forkID: 4,
			wantIDs: []uint64{1, 2, 3, 4, 5, 6},
		},
		{
			name:     "fork at first result still completes the second call",
			contents: twoCalls(), forkID: 5,
			wantIDs: []uint64{1, 2, 3, 4, 5, 6},
		},
		{
			// A trailing user part carries no calls.
			name:     "fork at a later step",
			contents: append(oneCall(), user(6), text(7)), forkID: 7,
			wantIDs: []uint64{1, 2, 3, 4, 5, 6, 7},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newForkTestSession(tt.contents)
			outPath := tempSessionPath(t, "fork")
			res, err := s.handleFork([]string{uitoa(tt.forkID), outPath})
			if err != nil {
				t.Fatalf("fork: %v", err)
			}
			if got := res.(map[string]any)["count"]; got != len(tt.wantIDs) {
				t.Fatalf("reported count = %v, want %d", got, len(tt.wantIDs))
			}

			loaded, err := loadSession(outPath)
			if err != nil {
				t.Fatalf("load forked session: %v", err)
			}
			assertNoOrphanToolUse(t, loaded.Contents)
			if len(loaded.Contents) != len(tt.wantIDs) {
				t.Fatalf("forked %d parts, want %d", len(loaded.Contents), len(tt.wantIDs))
			}
			// IDs are re-issued on load, so compare shape: part type per position.
			for i, wantID := range tt.wantIDs {
				src := findPart(tt.contents, wantID)
				if src == nil {
					t.Fatalf("fixture has no part with id %d", wantID)
				}
				if gotType, wantType := typeName(loaded.Contents[i]), typeName(src); gotType != wantType {
					t.Errorf("part %d = %s, want %s", i, gotType, wantType)
				}
			}
		})
	}
}

// A call whose result does not exist anywhere cannot be completed, so it is
// dropped rather than written as an orphan.
func TestForkDropsUncallableToolUse(t *testing.T) {
	contents := []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 1}},
		&chat.ToolInputPart{ID: "ghost", Name: "noop", Input: json.RawMessage(`{}`),
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: 2}},
	}
	s := newForkTestSession(contents)
	outPath := tempSessionPath(t, "orphan")
	if _, err := s.handleFork([]string{"2", outPath}); err != nil {
		t.Fatalf("fork: %v", err)
	}
	loaded, err := loadSession(outPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	assertNoOrphanToolUse(t, loaded.Contents)
	for _, p := range loaded.Contents {
		if _, ok := p.(*chat.ToolInputPart); ok {
			t.Fatalf("forked session still contains the unpaired tool call: %#v", loaded.Contents)
		}
	}
}

func TestForkUnknownID(t *testing.T) {
	s := newForkTestSession([]chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 1}},
	})
	if _, err := s.handleFork([]string{"99", tempSessionPath(t, "none")}); err == nil {
		t.Fatal("expected NOT_FOUND for an unknown history ID")
	}
}

// --- helpers -------------------------------------------------------------

func newForkTestSession(contents []chat.ContentPart) *Session {
	return &Session{
		runState:      runState{Contents: contents},
		sessionConfig: sessionConfig{Config: Config{Input: &nopInput{}, Output: &nopOutput{}}},
	}
}

func tempSessionPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), name+".alaya")
}

func uitoa(v uint64) string { return strconv.FormatUint(v, 10) }

func findPart(contents []chat.ContentPart, id uint64) chat.ContentPart {
	for _, p := range contents {
		if p.GetHistoryID() == id {
			return p
		}
	}
	return nil
}

func typeName(p chat.ContentPart) string { return fmt.Sprintf("%T", p) }

// assertNoOrphanToolUse fails if any tool call in parts lacks a result with the
// same call ID -- the shape a provider rejects.
func assertNoOrphanToolUse(t *testing.T, parts []chat.ContentPart) {
	t.Helper()
	calls, results := map[string]bool{}, map[string]bool{}
	for _, p := range parts {
		switch v := p.(type) {
		case *chat.ToolInputPart:
			calls[v.ID] = true
		case *chat.ToolOutputPart:
			results[v.ID] = true
		}
	}
	for id := range calls {
		if !results[id] {
			t.Errorf("forked session has tool_use %q with no tool_result", id)
		}
	}
}

// A dangling call in the middle of the history cannot be repaired by widening
// the cut -- its result does not exist -- and the existing cleaner only examines
// the trailing assistant segment. Writing anyway would produce a file that loads
// cleanly and fails on the next prompt, so :fork refuses and writes nothing.
func TestForkRefusesUnrepairableHistory(t *testing.T) {
	contents := []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 1}},
		&chat.ToolInputPart{ID: "ghost", Name: "noop", Input: json.RawMessage(`{}`),
			ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: 2}}, // no result, anywhere
		&chat.TextPart{Text: "next task", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 3}},
		&chat.TextPart{Text: "Answer.", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleAssistant, HistoryID: 4}},
	}
	s := newForkTestSession(contents)
	outPath := tempSessionPath(t, "unrepairable")

	if _, err := s.handleFork([]string{"4", outPath}); err == nil {
		t.Fatal("expected the fork to be refused, got success")
	} else if !strings.Contains(err.Error(), "ghost") {
		t.Errorf("error should name the dangling call, got: %v", err)
	}
	if _, statErr := os.Stat(outPath); !os.IsNotExist(statErr) {
		t.Errorf("refused fork wrote %s anyway", outPath)
	}

	// A cut before the dangling call is still valid and must succeed.
	if _, err := s.handleFork([]string{"1", outPath}); err != nil {
		t.Errorf("fork before the dangling call should succeed, got: %v", err)
	}
}

// ":fork <history-id> <filename>" takes everything after the id as the
// filename, because a path may contain spaces. Splitting the tail on
// whitespace instead turned ":fork 5 my report.alaya" into a write to the file
// "my" — the path the user did not ask for, reported back in the result. The
// reading is the declaration's (commands.Defs: Token, Rest) and the dispatcher
// is the only place it happens, so the proof drives a real request.
func TestForkFilenameIsTheRestOfTheLine(t *testing.T) {
	contents := []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 1}},
	}
	s := newForkTestSession(contents)
	outPath := tempSessionPath(t, "my report") // the space is the whole point

	joined := runCI(t, s, commands.CommandNameFork, "1 "+outPath)
	if !strings.Contains(joined, fmt.Sprintf(`"path":%q`, outPath)) {
		t.Fatalf("the reported path is not the one named: %s", joined)
	}
	if _, err := os.Stat(outPath); err != nil {
		t.Errorf("no file at the path the command named: %v", err)
	}
	loaded, err := loadSession(outPath)
	if err != nil {
		t.Errorf("load forked session: %v", err)
	} else if len(loaded.Contents) != 1 {
		t.Errorf("forked %d parts, want 1", len(loaded.Contents))
	}
}

// The arguments are trimmed of surrounding whitespace before the handler sees
// them: ":fork 1 out.alaya " names out.alaya. A path whose name ends in a space
// is not something a user can see, retype, or mean. The trimming belongs to the
// declaration's reader, so the proof is a real request rather than a call the
// handler's own string handling could satisfy.
func TestForkTrimsSurroundingWhitespace(t *testing.T) {
	contents := []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 1}},
	}
	s := newForkTestSession(contents)
	outPath := tempSessionPath(t, "trimmed")

	joined := runCI(t, s, commands.CommandNameFork, "  1 \t "+outPath+"  \n")
	if !strings.Contains(joined, fmt.Sprintf(`"path":%q`, outPath)) {
		t.Errorf("the reported path is not the trimmed one: %s", joined)
	}
	if _, err := os.Stat(outPath + " "); err == nil {
		t.Error("a file whose name ends in a space was written")
	}
}

// Both halves are required: the id without a filename has nothing to write. The
// refusal is the dispatcher's — the shape is the definition's (Token, Rest) —
// so the test drives the command the way the session receives it.
func TestForkRequiresAFilename(t *testing.T) {
	contents := []chat.ContentPart{
		&chat.TextPart{Text: "hi", ContentPartMeta: chat.ContentPartMeta{Role: chat.RoleUser, HistoryID: 1}},
	}
	s := newForkTestSession(contents)

	for _, args := range []string{"1", "1   ", "   ", ""} {
		joined := runCI(t, s, commands.CommandNameFork, args)
		if !strings.Contains(joined, `"code":"request-invalid-args"`) {
			t.Errorf(":fork %q should be REFUSED, got: %s", args, joined)
		}
	}
}
