package mcp

// The Injected Tools table in docs/mcp.md is where a reader learns the four
// names this client adds on top of a server's own tools, and nothing kept it in
// step with the verbs the constructors build: the table said `{server}_list_resources`
// while the tool was called `db_list_resources` only as long as somebody
// remembered to edit both. This check compares the table to InjectedVerbs, in
// both directions — a verb the docs omit is a name a reader never learns, and a
// row the code does not build is a name the model can never call.

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

const mcpDocPath = "../../docs/mcp.md"

// TestInjectedToolsTableMatchesTheVerbs checks docs/mcp.md's "Injected Tools"
// table against the four verbs the constructors declare.
func TestInjectedToolsTableMatchesTheVerbs(t *testing.T) {
	raw, err := os.ReadFile(mcpDocPath)
	if err != nil {
		t.Fatalf("read %s: %v", mcpDocPath, err)
	}
	doc := string(raw)

	start := strings.Index(doc, "## Injected Tools")
	if start < 0 {
		t.Fatal(`docs/mcp.md has no "## Injected Tools" section`)
	}

	// A row is "| `{server}-<verb>` | ... |" — the first cell carries the name.
	rowRE := regexp.MustCompile("^\\| `\\{server\\}-([a-z0-9-]+)` \\|")
	var documented []string
	for _, line := range strings.Split(doc[start:], "\n") {
		if line != "## Injected Tools" && strings.HasPrefix(line, "## ") {
			break // next section
		}
		if m := rowRE.FindStringSubmatch(line); m != nil {
			documented = append(documented, m[1])
		}
	}
	if len(documented) == 0 {
		t.Fatal("no `{server}-<verb>` rows found under \"## Injected Tools\" — the table moved, so the check went quiet")
	}

	sort.Strings(documented)
	want := append([]string(nil), InjectedVerbs...)
	sort.Strings(want)

	if strings.Join(documented, ",") != strings.Join(want, ",") {
		t.Errorf("docs/mcp.md's Injected Tools table and the constructed verbs disagree:\n  table: %v\n  code : %v", documented, want)
	}
}
