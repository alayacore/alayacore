package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/config"
)

func TestLoadConfigs_FileNotFound(t *testing.T) {
	cfg := &config.Settings{MCPConfigPath: "/nonexistent/mcp.conf"}
	configs, errs := LoadConfigs(cfg)
	if configs != nil {
		t.Errorf("expected nil configs, got %v", configs)
	}
	if errs != nil {
		t.Errorf("expected no errors, got %v", errs)
	}
}

func TestLoadConfigs_ValidFile(t *testing.T) {
	content := `---
server: myapi
url: "https://mcp.example.com"
auth-type: static
auth-token: "test-token"
auth-scopes: ["read", "write"]
---
server: filesystem
command: "npx"
args: ["@anthropic/mcp-fs-server"]
env: {"TOKEN": "abc123"}
---
server: public
url: "https://public.example.com/mcp"
---
`

	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Settings{MCPConfigPath: path}
	configs, errs := LoadConfigs(cfg)
	if len(errs) > 0 {
		t.Errorf("unexpected errors: %v", errs)
	}
	if len(configs) != 3 {
		t.Fatalf("expected 3 configs, got %d", len(configs))
	}

	c0 := configs[0]
	if c0.Name != "myapi" {
		t.Errorf("expected name 'myapi', got %q", c0.Name)
	}
	if c0.URL != "https://mcp.example.com" {
		t.Errorf("expected URL 'https://mcp.example.com', got %q", c0.URL)
	}
	if c0.Auth == nil {
		t.Fatal("expected auth config")
	}
	if c0.Auth.Type != "static" {
		t.Errorf("expected auth type 'static', got %q", c0.Auth.Type)
	}
	if c0.Auth.Token != "test-token" {
		t.Errorf("expected token 'test-token', got %q", c0.Auth.Token)
	}
	if c0.Auth.TokenEndpoint != "" {
		t.Errorf("expected empty token_endpoint for static auth, got %q", c0.Auth.TokenEndpoint)
	}
	if len(c0.Auth.Scopes) != 2 || c0.Auth.Scopes[0] != "read" || c0.Auth.Scopes[1] != "write" {
		t.Errorf("expected scopes [read write], got %v", c0.Auth.Scopes)
	}

	c1 := configs[1]
	if c1.Name != "filesystem" {
		t.Errorf("expected name 'filesystem', got %q", c1.Name)
	}
	if c1.Command != "npx" {
		t.Errorf("expected command 'npx', got %q", c1.Command)
	}
	if len(c1.Args) != 1 || c1.Args[0] != "@anthropic/mcp-fs-server" {
		t.Errorf("expected args ['@anthropic/mcp-fs-server'], got %v", c1.Args)
	}
	if c1.Env["TOKEN"] != "abc123" {
		t.Errorf("expected env TOKEN=abc123, got %q", c1.Env["TOKEN"])
	}
	if c1.Auth != nil {
		t.Errorf("expected no auth for filesystem, got %v", c1.Auth)
	}

	c2 := configs[2]
	if c2.Name != "public" {
		t.Errorf("expected name 'public', got %q", c2.Name)
	}
	if c2.Auth != nil {
		t.Errorf("expected no auth for public, got %v", c2.Auth)
	}
}

func TestLoadConfigs_EmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Settings{MCPConfigPath: path}
	configs, errs := LoadConfigs(cfg)
	if len(configs) != 0 {
		t.Errorf("expected 0 configs, got %d", len(configs))
	}
	if len(errs) > 0 {
		t.Errorf("unexpected errors: %v", errs)
	}
}

func TestLoadConfigs_CommentsOnly(t *testing.T) {
	content := `# This is a comment
# Another comment
`
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Settings{MCPConfigPath: path}
	configs, errs := LoadConfigs(cfg)
	if len(configs) != 0 {
		t.Errorf("expected 0 configs, got %d", len(configs))
	}
	if len(errs) > 0 {
		t.Errorf("unexpected errors: %v", errs)
	}
}

func TestLoadConfigs_EmptyServerName(t *testing.T) {
	content := `---
url: "https://example.com"
---
server: valid
url: "https://valid.example.com"
---
`
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Settings{MCPConfigPath: path}
	configs, errs := LoadConfigs(cfg)
	if len(configs) != 1 {
		t.Errorf("expected 1 config, got %d", len(configs))
	}
	if len(errs) != 1 {
		t.Errorf("expected 1 error for empty server name, got %d", len(errs))
	}
}

func TestLoadConfigs_BlockWithLeadingComment(t *testing.T) {
	// A "#" comment is line-level: a block that starts with a comment line
	// but contains real config must still be parsed (not discarded whole).
	content := `---
server: my-db
command: npx
args: ["@anthropic/mcp-db-server"]
---
#server: my-db-deep
server: my-db
url: "https://example.com/mcp/deep"
---
#server: github
#url: "https://api.githubcopilot.com/mcp/"
---
server: other
url: "https://other.example.com/mcp"
---
`
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Settings{MCPConfigPath: path}
	configs, errs := LoadConfigs(cfg)

	// The leading-comment block must be parsed: 2 configs (my-db, other).
	if len(configs) != 2 {
		t.Fatalf("expected 2 configs (comment-prefixed block must be parsed), got %d: %v", len(configs), configs)
	}

	// ...which means the duplicate my-db is now detected.
	found := false
	for _, w := range errs {
		if strings.Contains(w, "duplicate server name") && strings.Contains(w, "my-db") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected duplicate error for 'my-db' (comment-prefixed block dropped before fix), got: %v", errs)
	}

	// Pure-comment blocks are still skipped entirely.
	for _, c := range configs {
		if c.Name == "github" {
			t.Errorf("pure-comment block 'github' should be skipped, got config: %+v", c)
		}
	}
}

func TestLoadConfigs_DuplicateServerName(t *testing.T) {
	content := `---
server: my-db
command: npx
args: ["@anthropic/mcp-db-server"]
---
server: my-db
url: "https://example.com/mcp"
---
server: other
url: "https://other.example.com/mcp"
---
`
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Settings{MCPConfigPath: path}
	configs, errs := LoadConfigs(cfg)
	if len(configs) != 2 {
		t.Fatalf("expected 2 configs (first occurrence of my-db + other), got %d", len(configs))
	}
	if configs[0].Name != "my-db" {
		t.Errorf("expected first config name 'my-db', got %q", configs[0].Name)
	}
	if configs[1].Name != "other" {
		t.Errorf("expected second config name 'other', got %q", configs[1].Name)
	}

	// Verify the first my-db is the stdio one (first occurrence preserved)
	if configs[0].Command != "npx" {
		t.Errorf("expected first my-db to be stdio (npx), got command=%q url=%q", configs[0].Command, configs[0].URL)
	}

	// Check duplicate error — must point at the offending block (block 2)
	found := false
	for _, w := range errs {
		if strings.Contains(w, "mcp.conf block 2") && strings.Contains(w, "duplicate server name") && strings.Contains(w, "my-db") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected error about duplicate server name 'my-db' in block 2, got: %v", errs)
	}
}

func TestLoadConfigs_ReportsSharedToolPrefix(t *testing.T) {
	// Names that differ but sanitize to one prefix are distinct servers, so
	// both are kept — but their tools share a namespace, and the later ones
	// come out with a "-2" suffix that tells the model nothing. Naming the
	// servers is the only place that can explain it. "_" is a character a tool
	// name holds, so "my_db" is a prefix of its own and only the separators
	// collide.
	content := `---
server: my/db
url: "https://a.example.com/mcp"
---
server: my-db
url: "https://b.example.com/mcp"
---
server: my.db
url: "https://c.example.com/mcp"
---
server: my_db
url: "https://d.example.com/mcp"
---
`
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	configs, errs := LoadConfigs(&config.Settings{MCPConfigPath: path})
	if len(configs) != 4 {
		t.Fatalf("expected all 4 servers kept (they are distinct), got %d: %v", len(configs), configs)
	}

	for _, want := range []struct{ block, name, prev string }{
		{"mcp.conf block 2", "my-db", "my/db"},
		{"mcp.conf block 3", "my.db", "my/db"},
	} {
		found := false
		for _, w := range errs {
			if strings.Contains(w, want.block) && strings.Contains(w, "shares the tool-name prefix") &&
				strings.Contains(w, `"`+want.name+`"`) && strings.Contains(w, `"`+want.prev+`"`) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected %q to report the prefix it shares with %q, got: %v", want.name, want.prev, errs)
		}
	}
}

func TestLoadConfigs_RefusesServerNameItWouldHaveToCut(t *testing.T) {
	// A name that does not survive its own sanitizing is refused: the tool-name
	// prefix is the only thing saying which server answered, so "db数据库" must
	// not quietly become "db" — and "müller" must not become "mller", a name
	// nobody wrote.
	content := `---
server: 数据库
url: "https://a.example.com/mcp"
---
server: db数据库
url: "https://b.example.com/mcp"
---
server: müller
url: "https://c.example.com/mcp"
---
server: "db 🚀"
url: "https://d.example.com/mcp"
---
server: ".:"
url: "https://e.example.com/mcp"
---
server: db
url: "https://f.example.com/mcp"
---
`
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	configs, errs := LoadConfigs(&config.Settings{MCPConfigPath: path})
	if len(configs) != 1 || configs[0].Name != "db" {
		t.Fatalf("expected only the usable server to load, got %v", configs)
	}

	for _, want := range []struct{ block, name, why string }{
		{"mcp.conf block 1", "数据库", "'数'"},
		{"mcp.conf block 2", "db数据库", "'数'"},
		{"mcp.conf block 3", "müller", "'ü'"},
		{"mcp.conf block 4", "db 🚀", "'🚀'"},
		{"mcp.conf block 5", ".:", "nothing but separators"},
	} {
		found := false
		for _, w := range errs {
			if strings.Contains(w, want.block) && strings.Contains(w, "skipping server") &&
				strings.Contains(w, want.name) && strings.Contains(w, want.why) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected %s to refuse %q over %s, got: %v", want.block, want.name, want.why, errs)
		}
	}
}

func TestLoadConfigs_RefusesServerNameToolNameCannotStartWith(t *testing.T) {
	// The prefix opens every tool name the server gets, and Gemini requires a
	// tool name to begin with a letter or "_" — a prefix beginning with a digit
	// is refused there, and the refusal covers the whole request the tool array
	// is part of. OpenAI and Anthropic would accept it, and the check is the
	// tightest of the four rather than the union: which endpoint a model talks
	// to is not something a server name can know.
	//
	// A leading separator is a different matter: it is dropped like a trailing
	// one, so `-other` loads under the prefix `other` and the prefix still opens
	// with a letter.
	content := `---
server: 3d
url: "https://a.example.com/mcp"
---
server: -other
url: "https://b.example.com/mcp"
---
server: _db
url: "https://c.example.com/mcp"
---
server: db
url: "https://d.example.com/mcp"
---
`
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	configs, errs := LoadConfigs(&config.Settings{MCPConfigPath: path})
	if len(configs) != 3 || configs[0].Name != "-other" || configs[1].Name != "_db" || configs[2].Name != "db" {
		t.Fatalf("expected -other, _db and db to load, got %v (errors: %v)", configs, errs)
	}
	if got := sanitizeName(configs[0].Name); got != "other" {
		t.Errorf("sanitizeName(%q) = %q, want %q", configs[0].Name, got, "other")
	}

	found := false
	for _, w := range errs {
		if strings.Contains(w, "mcp.conf block 1") && strings.Contains(w, "skipping server") &&
			strings.Contains(w, "3d") && strings.Contains(w, "'3'") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected block 1 to refuse %q over %q, got: %v", "3d", "'3'", errs)
	}
	if len(errs) != 1 {
		t.Errorf("expected exactly the one refusal, got %v", errs)
	}
}

func TestLoadConfigs_KeepsServerNamesThatOnlyNeedRewriting(t *testing.T) {
	// Separators become "_", which loses no identity: the name still reads as
	// the one that was written, so these load.
	content := `---
server: "my server"
url: "https://a.example.com/mcp"
---
server: "a.b:c/d"
url: "https://b.example.com/mcp"
---
`
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	configs, errs := LoadConfigs(&config.Settings{MCPConfigPath: path})
	if len(configs) != 2 {
		t.Fatalf("expected both names to load, got %d: %v", len(configs), errs)
	}
	if len(errs) != 0 {
		t.Errorf("errors = %v, want none", errs)
	}
	if got := sanitizeName(configs[0].Name); got != "my-server" {
		t.Errorf("sanitizeName(%q) = %q, want %q", configs[0].Name, got, "my-server")
	}
	if got := sanitizeName(configs[1].Name); got != "a-b-c-d" {
		t.Errorf("sanitizeName(%q) = %q, want %q", configs[1].Name, got, "a-b-c-d")
	}
}

func TestLoadConfigs_DuplicateKeyInBlock(t *testing.T) {
	// Two server: keys in the SAME block: reported as duplicate-key
	// errors, first occurrence kept. (Block-level dedupe is tested in
	// TestLoadConfigs_DuplicateServerName.)
	content := `---
server: first
command: npx
server: second
args: ["x"]
---
`
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Settings{MCPConfigPath: path}
	configs, errs := LoadConfigs(cfg)

	if len(configs) != 1 {
		t.Fatalf("expected 1 config, got %d: %v", len(configs), configs)
	}
	if configs[0].Name != "first" {
		t.Errorf("expected first server name kept, got %q", configs[0].Name)
	}

	found := false
	for _, w := range errs {
		if strings.Contains(w, "duplicate key") && strings.Contains(w, "server") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected duplicate-key error, got: %v", errs)
	}
}

func TestParseServerConfigs(t *testing.T) {
	// Pure-content variant: no file IO. Covers comment-prefixed blocks
	// (line-level "#") and duplicate server names.
	content := `---
server: exa
url: https://mcp.exa.ai/mcp
---
#server: exa-deep
server: exa
url: https://mcp.exa.ai/mcp?tools=deep_search_exa
---
server: vercel
url: https://mcp.vercel.com
---
`
	configs, errs := parseServerConfigs(content, "mcp.conf")

	if len(configs) != 2 {
		t.Fatalf("expected 2 configs (exa + vercel), got %d: %v", len(configs), configs)
	}
	if configs[0].Name != "exa" || configs[1].Name != "vercel" {
		t.Errorf("unexpected configs: %+v", configs)
	}

	found := false
	for _, w := range errs {
		if strings.Contains(w, "duplicate server name") && strings.Contains(w, "exa") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected duplicate error for 'exa', got: %v", errs)
	}
}

func TestLoadConfigs_CRLF(t *testing.T) {
	// A CRLF-saved mcp.conf must be parsed the same as LF: duplicate
	// server names are detected and reported (before CRLF normalization
	// the whole file collapsed into one block and duplicates were hidden).
	content := "---\r\nserver: my-db\r\ncommand: npx\r\nargs: [\"x\"]\r\n---\r\nserver: my-db\r\nurl: \"https://example.com/mcp\"\r\n---\r\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.conf")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Settings{MCPConfigPath: path}
	configs, errs := LoadConfigs(cfg)
	if len(configs) != 1 {
		t.Fatalf("expected 1 config (first my-db kept), got %d", len(configs))
	}
	if configs[0].Command != "npx" {
		t.Errorf("expected first my-db (stdio), got command=%q url=%q", configs[0].Command, configs[0].URL)
	}
	found := false
	for _, w := range errs {
		if strings.Contains(w, "duplicate server name") && strings.Contains(w, "my-db") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected duplicate error for 'my-db' in CRLF file, got: %v", errs)
	}
}

// url and command are the two transports, so a block naming both names no
// transport: createTransport's switch reaches Command first, and an HTTP server
// with a leftover command line silently started a process instead of
// connecting. A block naming neither could not connect at all, and its failure
// would have arrived later from inside the connection attempt. Both are
// refused at load, by block, where the line can be fixed.
func TestLoadConfigs_TransportMustBeNamedOnce(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"both url and command", "server: both\ncommand: npx\nurl: \"https://example.com/mcp\"\n", "both url and command"},
		{"neither url nor command", "server: neither\nargs: [\"x\"]\n", "neither url nor command"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := "---\n" + tc.body + "---\n"
			configs, errs := parseServerConfigs(content, "mcp.conf")
			if len(configs) != 0 {
				t.Fatalf("configs = %+v, want none: a block with no one transport must not load", configs)
			}
			found := false
			for _, e := range errs {
				if strings.Contains(e, tc.want) && strings.Contains(e, "mcp.conf block 1") {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("errs = %v, want one saying %q for block 1", errs, tc.want)
			}
		})
	}

	// A block naming one of the two is untouched by the rule.
	configs, errs := parseServerConfigs("---\nserver: ok\nurl: \"https://example.com/mcp\"\n---\n", "mcp.conf")
	if len(configs) != 1 || len(errs) != 0 {
		t.Errorf("configs = %+v, errs = %v, want the url server to load cleanly", configs, errs)
	}
}
