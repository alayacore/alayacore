package mcp

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/chat"
)

func TestBuildToolName(t *testing.T) {
	got := buildToolName("my server", "do_something")
	want := "my-server--do_something"
	if got != want {
		t.Errorf("buildToolName() = %q, want %q", got, want)
	}
}

func TestInjectedToolName(t *testing.T) {
	got := injectedToolName("my server", "list_resources")
	want := "my-server-list_resources"
	if got != want {
		t.Errorf("injectedToolName() = %q, want %q", got, want)
	}
}

// TestInjectedConstructorsUseTheDeclaredVerbs: the four verbs are a list in one
// place, and the tools the client actually offers are four constructors. This
// ties the list to the constructors — a verb added to InjectedVerbs with no
// constructor behind it, or a constructor whose name was left as a literal that
// drifted from the list, fails here rather than at the model reading a name the
// docs do not have.
func TestInjectedConstructorsUseTheDeclaredVerbs(t *testing.T) {
	ctors := map[string]func(string, *Manager) chat.Tool{
		verbReadResource:  newReadResourceTool,
		verbListResources: newListResourcesTool,
		verbListPrompts:   newListPromptsTool,
		verbGetPrompt:     newGetPromptTool,
	}
	if len(ctors) != len(InjectedVerbs) {
		t.Fatalf("%d constructors for %d declared verbs — a verb with no constructor, or one the list forgot", len(ctors), len(InjectedVerbs))
	}
	for _, verb := range InjectedVerbs {
		ctor, ok := ctors[verb]
		if !ok {
			t.Errorf("InjectedVerbs names %q, which has no constructor", verb)
			continue
		}
		got := ctor("db", nil).Definition.Name
		if want := "db-" + verb; got != want {
			t.Errorf("the constructor for %q builds a tool named %q, want %q", verb, got, want)
		}
	}
}

// TestNamespacesAreDisjoint is the property the two naming schemes exist for:
// no name a server can give its own tool ever equals an injected tool's name.
// It holds because sanitizeName never emits "--" and no injected verb contains
// one — so a server's tool name always has a double hyphen and an injected
// name never does. The hostile names below are the ones that break a scheme
// where both sides share the "{server}-" prefix.
//
// Some of these server names are refused long before a server starts
// (parseServerBlock) and some tool names no real server would send. They are
// here because the naming functions take a ServerConfig as they find it, and a
// property that only holds for names that passed a check somewhere else is not a
// property of the functions that build names.
func TestNamespacesAreDisjoint(t *testing.T) {
	long := strings.Repeat("long-server-name-", 6) // 102 characters
	servers := []string{"db", "my server", "a/b", "a  b", "a__b", "db_", "a.b:c", "数据库", "", long, long + "_x"}
	tools := []string{
		"list_resources", "read_resource", "get_prompt", "list_prompts",
		"-list_resources", "--list_resources", "-read_resource", "-get_prompt",
		"", "-", "--", "x", long, "-" + long,
	}
	injectedVerbs := InjectedVerbs

	for _, server := range servers {
		injected := make(map[string]string, len(injectedVerbs))
		for _, verb := range injectedVerbs {
			name := injectedToolName(server, verb)
			if strings.Contains(name, "--") {
				t.Errorf("injectedToolName(%q, %q) = %q: an injected name must not contain %q", server, verb, name, "--")
			}
			if prev, dup := injected[name]; dup {
				t.Errorf("injectedToolName(%q, %q) and (%q) both = %q", server, prev, verb, name)
			}
			injected[name] = verb
		}
		for _, tool := range tools {
			name := buildToolName(server, tool)
			if verb, collides := injected[name]; collides {
				t.Errorf("server %q's own tool %q is named %q, which is also the injected %q tool",
					server, tool, name, verb)
			}
			if !strings.Contains(name, "--") {
				t.Errorf("buildToolName(%q, %q) = %q: a server tool name must contain the %q marker", server, tool, name, "--")
			}
		}
	}
}

// TestNamesAreWithinTheProviderLimit: a name longer than the provider's cap
// does not cost that tool, it costs the request the whole tool array is part of
// — so nothing the session sends gets through until it is fixed. No name this
// client builds may exceed it, however long the server name or the tool name is.
func TestNamesAreWithinTheProviderLimit(t *testing.T) {
	long := strings.Repeat("x", 300)
	for _, server := range []string{"db", strings.Repeat("s", 40), strings.Repeat("s", 60), strings.Repeat("s", 63), long} {
		for _, tool := range []string{"q", strings.Repeat("t", 30), strings.Repeat("t", 55), strings.Repeat("t", 58), long} {
			if name := buildToolName(server, tool); len(name) > maxToolNameLen {
				t.Errorf("buildToolName(%d-byte server, %d-byte tool) = %d bytes: %q",
					len(server), len(tool), len(name), name)
			}
		}
		for _, verb := range InjectedVerbs {
			if name := injectedToolName(server, verb); len(name) > maxToolNameLen {
				t.Errorf("injectedToolName(%d-byte server, %q) = %d bytes: %q",
					len(server), verb, len(name), name)
			}
		}
	}
}

// TestShortenedNamesStayDistinctAndStable: what shortening must not do is turn
// two tools into one (the model would get one tool's answer for another tool's
// call) or name the same tool differently on the next run (saved sessions refer
// to tool names).
func TestShortenedNamesStayDistinctAndStable(t *testing.T) {
	shared := strings.Repeat("shared-prefix-", 8) // 112 characters
	a := buildToolName("db", shared+"one")
	b := buildToolName("db", shared+"two")
	if a == b {
		t.Errorf("two tools sharing a 112-byte prefix shortened to one name %q", a)
	}
	if a != buildToolName("db", shared+"one") {
		t.Errorf("buildToolName is not deterministic: %q then %q", a, buildToolName("db", shared+"one"))
	}
	// The marker survives the cut, so which namespace a name is in is still
	// readable, and a shortened injected name is still free of "--".
	if !strings.Contains(a, "--") {
		t.Errorf("%q: the server namespace marker did not survive shortening", a)
	}
	if n := injectedToolName(shared, verbListResources); strings.Contains(n, "--") {
		t.Errorf("%q: a shortened injected name contains %q", n, "--")
	}
}

// TestDedupeToolNamesRespectsTheLimit: a name already at the cap has no room
// for the "-2" a collision adds, so the suffix path has to make room itself.
func TestDedupeToolNamesRespectsTheLimit(t *testing.T) {
	name := buildToolName(strings.Repeat("s", 40), strings.Repeat("t", 22))
	if len(name) != maxToolNameLen {
		t.Fatalf("setup: name is %d bytes, want exactly %d: %q", len(name), maxToolNameLen, name)
	}

	tools := dedupeToolNames([]chat.Tool{
		chat.NewTool(name, "first").Build(),
		chat.NewTool(name, "second").Build(),
	})
	if tools[0].Definition.Name != name {
		t.Errorf("first name changed to %q; the first occurrence keeps its name", tools[0].Definition.Name)
	}
	second := tools[1].Definition.Name
	if second == tools[0].Definition.Name {
		t.Fatalf("both tools are named %q", second)
	}
	if len(second) > maxToolNameLen {
		t.Errorf("renamed tool is %d bytes, over the limit: %q", len(second), second)
	}
	if !strings.HasSuffix(second, "-2") {
		t.Errorf("renamed tool = %q, want it to end in -2", second)
	}
}

// TestSanitizeNameHoldsTheInvariant pins what the disjointness above rests on:
// a prefix contains no "--" and neither begins nor ends in "-", so appending the
// single-hyphen divider cannot produce the server namespace's double hyphen,
// nor the divider a second one.
//
// The non-ASCII cases are unreachable from mcp.conf — parseServerBlock refuses
// those names — and are here to keep sanitizeName total: whatever it is handed,
// it hands back something the invariant holds for.
func TestSanitizeNameHoldsTheInvariant(t *testing.T) {
	cases := map[string]string{
		"my server": "my-server",
		"a/b":       "a-b",
		"a  b":      "a-b",
		"a--b":      "a-b",
		"db-":       "db",
		"db -":      "db",
		"-db":       "db",
		"a.b:c":     "a-b-c",
		"数据库":       "",
		"a 日 b":     "a-b",
		"a__b":      "a__b", // "_" is a character a tool name holds, not a separator
	}
	for in, want := range cases {
		got := sanitizeName(in)
		if got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
		if strings.Contains(got, "--") {
			t.Errorf("sanitizeName(%q) = %q, contains %q", in, got, "--")
		}
		if strings.HasPrefix(got, "-") {
			t.Errorf("sanitizeName(%q) = %q, begins with %q", in, got, "-")
		}
		if strings.HasSuffix(got, "_") == false && strings.HasSuffix(got, "-") {
			t.Errorf("sanitizeName(%q) = %q, ends in %q", in, got, "-")
		}
	}
}

// TestSanitizeNameLosesNothingButSeparators: for a name that passes the
// configuration check, sanitizing may only rewrite separators — the letters of
// the name it was given all come out the other side, in order. This is the
// property "db数据库 must not quietly become db" is made of, stated the way the
// two functions can be held to it: the classifier decides what is refused, and
// what is not refused has to survive.
func TestSanitizeNameLosesNothingButSeparators(t *testing.T) {
	separators := " . / :-"
	strip := func(s string) string {
		return strings.Map(func(r rune) rune {
			if strings.ContainsRune(separators, r) {
				return -1
			}
			return r
		}, s)
	}

	for _, name := range []string{
		"db", "my server", "a.b:c/d", " a ", "a  b", "a--b", "a-b", "DB_1", "db.",
	} {
		if bad := unusableNameRunes(name); len(bad) != 0 {
			t.Fatalf("unusableNameRunes(%q) = %q, want none: this name is meant to load", name, string(bad))
		}
		if got, want := strip(sanitizeName(name)), strip(name); got != want {
			t.Errorf("sanitizeName(%q) = %q loses %q", name, sanitizeName(name), want)
		}
	}

	// And the other direction: a name with a character nothing can be made of
	// is refused, so nothing is dropped behind the user's back.
	for _, name := range []string{"数据库", "db数据库", "müller", "db 🚀", "a日b"} {
		if bad := unusableNameRunes(name); len(bad) == 0 {
			t.Errorf("unusableNameRunes(%q) = none, want the characters it would have to drop", name)
		}
	}
}

func TestDedupeToolNames(t *testing.T) {
	mk := func(name string) chat.Tool {
		return chat.NewTool(name, "desc").Build()
	}

	// The namespaces keep a server's own tools apart from the injected ones,
	// so what is left is one source: sanitized server names mapping to the
	// same prefix ("a/b" and "a-b").
	tools := dedupeToolNames([]chat.Tool{
		mk("a-b--query"),          // server "a/b", tool "query"
		mk("a-b--query"),          // server "a-b", tool "query" → collides
		mk("git--list_resources"), // server "git" own tool, same verb as injected
		mk("git-list_resources"),  // injected catalog tool → no collision by design
		mk("unique"),
	})

	got := make([]string, len(tools))
	for i := range tools {
		got[i] = tools[i].Definition.Name
	}
	want := []string{"a-b--query", "a-b--query-2", "git--list_resources", "git-list_resources", "unique"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dedupeToolNames() = %v, want %v", got, want)
	}
}

func TestDedupeToolNamesTripleCollision(t *testing.T) {
	mk := func(name string) chat.Tool {
		return chat.NewTool(name, "desc").Build()
	}

	tools := dedupeToolNames([]chat.Tool{
		mk("x-t"),
		mk("x-t"),
		mk("x-t"),
	})

	got := make([]string, len(tools))
	for i := range tools {
		got[i] = tools[i].Definition.Name
	}
	want := []string{"x-t", "x-t-2", "x-t-3"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dedupeToolNames() = %v, want %v", got, want)
	}
}

func TestBuildDescription(t *testing.T) {
	got := buildDescription("db", "Query the database", nil)
	if got != `MCP tool from server "db": Query the database` {
		t.Errorf("buildDescription() = %q", got)
	}

	got = buildDescription("db", "", nil)
	if got != `MCP tool from server "db"` {
		t.Errorf("buildDescription(empty) = %q", got)
	}

	// With annotations: ReadOnly + Idempotent, others use spec defaults.
	yes := true
	no := false
	got = buildDescription("db", "Query the database", &ToolAnnotations{
		ReadOnlyHint:   &yes,
		IdempotentHint: &yes,
	})
	want := `MCP tool from server "db": Query the database [Read-only, Destructive, Idempotent, Open-world]`
	if got != want {
		t.Errorf("buildDescription(with annotations) = %q, want %q", got, want)
	}

	// Destructive only (explicit true), OpenWorld uses spec default (true).
	got = buildDescription("git", "Delete branch", &ToolAnnotations{
		DestructiveHint: &yes,
	})
	want = `MCP tool from server "git": Delete branch [Destructive, Open-world]`
	if got != want {
		t.Errorf("buildDescription(destructive) = %q, want %q", got, want)
	}

	// All explicitly false → no hint appended (overrides spec defaults).
	got = buildDescription("db", "Query", &ToolAnnotations{
		ReadOnlyHint:    &no,
		DestructiveHint: &no,
		IdempotentHint:  &no,
		OpenWorldHint:   &no,
	})
	if got != `MCP tool from server "db": Query` {
		t.Errorf("buildDescription(all false) = %q, want without hint", got)
	}

	// Empty annotations (all nil) → spec defaults apply (Destructive + Open-world).
	got = buildDescription("db", "Query", &ToolAnnotations{})
	want = `MCP tool from server "db": Query [Destructive, Open-world]`
	if got != want {
		t.Errorf("buildDescription(empty annotations) = %q, want %q", got, want)
	}
}

func TestToolJSON(t *testing.T) {
	tool := Tool{
		Name:        "read",
		Description: "Read contents of a file",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
	}

	data, err := json.Marshal(tool)
	if err != nil {
		t.Fatalf("Marshal Tool: %v", err)
	}

	var decoded Tool
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal Tool: %v", err)
	}

	if decoded.Name != tool.Name {
		t.Errorf("Name = %q, want %q", decoded.Name, tool.Name)
	}
	if decoded.Description != tool.Description {
		t.Errorf("Description = %q, want %q", decoded.Description, tool.Description)
	}
}

func TestCallToolResultJSON(t *testing.T) {
	result := CallToolResult{
		Content: []ToolContent{
			{Type: "text", Text: "Hello from MCP"},
		},
		IsError: false,
	}

	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("Marshal CallToolResult: %v", err)
	}

	var decoded CallToolResult
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("Unmarshal CallToolResult: %v", err)
	}

	if len(decoded.Content) != 1 {
		t.Fatalf("Content length = %d, want 1", len(decoded.Content))
	}
	if decoded.Content[0].Text != "Hello from MCP" {
		t.Errorf("Text = %q, want %q", decoded.Content[0].Text, "Hello from MCP")
	}
}
