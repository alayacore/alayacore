package config

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type TestConfig struct {
	Name    string `config:"name"`
	Port    int    `config:"port"`
	Enabled bool   `config:"enabled"`
}

func TestParseKeyValue(t *testing.T) {
	content := `# Test config
name: "test-app"
port: 8080
enabled: true
`
	var cfg TestConfig
	ParseKeyValue(content, &cfg)

	if cfg.Name != "test-app" {
		t.Errorf("Expected Name 'test-app', got %q", cfg.Name)
	}
	if cfg.Port != 8080 {
		t.Errorf("Expected Port 8080, got %d", cfg.Port)
	}
	if !cfg.Enabled {
		t.Errorf("Expected Enabled true, got %v", cfg.Enabled)
	}
}

func TestParseKeyValueUnquoted(t *testing.T) {
	content := `name: myapp
port: 3000
enabled: yes
`
	var cfg TestConfig
	ParseKeyValue(content, &cfg)

	if cfg.Name != "myapp" {
		t.Errorf("Expected Name 'myapp', got %q", cfg.Name)
	}
	if cfg.Port != 3000 {
		t.Errorf("Expected Port 3000, got %d", cfg.Port)
	}
	if !cfg.Enabled {
		t.Errorf("Expected Enabled true, got %v", cfg.Enabled)
	}
}

func TestParseKeyValueSingleQuotes(t *testing.T) {
	content := `name: 'my-app'`
	var cfg TestConfig
	ParseKeyValue(content, &cfg)

	if cfg.Name != "my-app" {
		t.Errorf("Expected Name 'my-app', got %q", cfg.Name)
	}
}

func TestParseKeyValueComments(t *testing.T) {
	content := `# This is a comment
name: test
# Another comment
port: 80
# name: commented-out
`
	var cfg TestConfig
	ParseKeyValue(content, &cfg)

	if cfg.Name != "test" {
		t.Errorf("Expected Name 'test', got %q", cfg.Name)
	}
	if cfg.Port != 80 {
		t.Errorf("Expected Port 80, got %d", cfg.Port)
	}
}

func TestParseKeyValueCommentWithColon(t *testing.T) {
	// Lines starting with # are explicitly skipped as comments,
	// even if they contain a colon.
	content := `# name: "should-be-ignored"
name: real-value
`
	var cfg TestConfig
	errors := ParseKeyValue(content, &cfg)

	if cfg.Name != "real-value" {
		t.Errorf("Expected Name 'real-value', got %q", cfg.Name)
	}
	if len(errors) != 0 {
		t.Errorf("Expected 0 errors, got %d: %v", len(errors), errors)
	}
}

func TestParseKeyValueMissingColon(t *testing.T) {
	content := `name "test"
port: 80
`
	var cfg TestConfig
	errors := ParseKeyValue(content, &cfg)

	if cfg.Port != 80 {
		t.Errorf("Expected Port 80, got %d", cfg.Port)
	}
	// name line has no colon → should produce an error
	found := false
	for _, e := range errors {
		if e.Key == `name "test"` && e.Err == "line without ':' separator (missing colon?)" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Expected error for missing colon, got %v", errors)
	}
}

func TestParseKeyValueInvalidKeyFormat(t *testing.T) {
	content := `name: valid
invalid key: value
port: 80
`
	var cfg TestConfig
	errors := ParseKeyValue(content, &cfg)

	if cfg.Name != "valid" {
		t.Errorf("Expected Name 'valid', got %q", cfg.Name)
	}
	if cfg.Port != 80 {
		t.Errorf("Expected Port 80, got %d", cfg.Port)
	}
	// "invalid key" contains a space → should produce an error
	found := false
	for _, e := range errors {
		if e.Key == "invalid key" && strings.Contains(e.Err, "invalid key format") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("Expected error for invalid key format, got %v", errors)
	}
}

func TestParseKeyValueValueWithColons(t *testing.T) {
	content := `url: http://example.com:8080/path?q=1
name: test
`
	var cfg struct {
		URL  string `config:"url"`
		Name string `config:"name"`
	}
	ParseKeyValue(content, &cfg)

	if cfg.URL != "http://example.com:8080/path?q=1" {
		t.Errorf("Expected URL 'http://example.com:8080/path?q=1', got %q", cfg.URL)
	}
	if cfg.Name != "test" {
		t.Errorf("Expected Name 'test', got %q", cfg.Name)
	}
}

func TestParseKeyValueDashSeparatorSkipped(t *testing.T) {
	// "---" lines are block separators and should be silently skipped
	// in parseConfig (they are handled by ParseKeyValueBlocks). The two
	// name keys therefore live in the same block: the duplicate is
	// reported and the first occurrence is kept.
	content := `name: first
---
name: second
`
	var cfg TestConfig
	errors := ParseKeyValue(content, &cfg)

	if cfg.Name != "first" {
		t.Errorf("Expected Name 'first' (first occurrence kept), got %q", cfg.Name)
	}
	if len(errors) != 1 {
		t.Fatalf("Expected 1 duplicate-key error, got %d: %v", len(errors), errors)
	}
	if !strings.Contains(errors[0].String(), "duplicate key") {
		t.Errorf("expected duplicate-key error, got: %s", errors[0].String())
	}
}

func TestParseKeyValueUnknownField(t *testing.T) {
	content := `name: test
unknown_field: ignored
port: 80
`
	var cfg TestConfig
	ParseKeyValue(content, &cfg)

	if cfg.Name != "test" {
		t.Errorf("Expected Name 'test', got %q", cfg.Name)
	}
	if cfg.Port != 80 {
		t.Errorf("Expected Port 80, got %d", cfg.Port)
	}
}

func TestParseKeyValueBlocks(t *testing.T) {
	content := `name: first
---
name: second
---
name: third`
	blocks := ParseKeyValueBlocks(content)

	if len(blocks) != 3 {
		t.Fatalf("Expected 3 blocks, got %d", len(blocks))
	}

	var cfg1, cfg2, cfg3 TestConfig
	ParseKeyValue(blocks[0], &cfg1)
	ParseKeyValue(blocks[1], &cfg2)
	ParseKeyValue(blocks[2], &cfg3)

	if cfg1.Name != "first" {
		t.Errorf("Expected cfg1.Name 'first', got %q", cfg1.Name)
	}
	if cfg2.Name != "second" {
		t.Errorf("Expected cfg2.Name 'second', got %q", cfg2.Name)
	}
	if cfg3.Name != "third" {
		t.Errorf("Expected cfg3.Name 'third', got %q", cfg3.Name)
	}
}

func TestParseKeyValueBlocks_CRLF(t *testing.T) {
	// CRLF line endings (e.g. Windows editors) must split identically
	// to LF. Before normalization, "\r\n---\r\n" never matched the
	// "\n---\n" separator and the whole file became a single block.
	content := "name: first\r\n---\r\nname: second\r\n---\r\nname: third\r\n"
	blocks := ParseKeyValueBlocks(content)

	if len(blocks) != 3 {
		t.Fatalf("Expected 3 blocks, got %d", len(blocks))
	}

	var cfg1, cfg2, cfg3 TestConfig
	ParseKeyValue(blocks[0], &cfg1)
	ParseKeyValue(blocks[1], &cfg2)
	ParseKeyValue(blocks[2], &cfg3)

	if cfg1.Name != "first" {
		t.Errorf("Expected cfg1.Name 'first', got %q", cfg1.Name)
	}
	if cfg2.Name != "second" {
		t.Errorf("Expected cfg2.Name 'second', got %q", cfg2.Name)
	}
	if cfg3.Name != "third" {
		t.Errorf("Expected cfg3.Name 'third', got %q", cfg3.Name)
	}
}

func TestParseKeyValue_DuplicateKey(t *testing.T) {
	// Duplicate keys in one block are reported and the first occurrence
	// is kept (later values are ignored).
	content := `name: first
name: second
name: third
`
	var cfg TestConfig
	errs := ParseKeyValue(content, &cfg)

	if len(errs) != 2 {
		t.Fatalf("expected 2 duplicate-key errors, got %d: %v", len(errs), errs)
	}
	for i, e := range errs {
		if !strings.Contains(e.String(), "duplicate key") {
			t.Errorf("error %d should mention duplicate key, got: %s", i, e.String())
		}
	}
	if cfg.Name != "first" {
		t.Errorf("expected first occurrence kept, got %q", cfg.Name)
	}
}

func TestParseKeyValue_EmptyValueDoesNotClaimKey(t *testing.T) {
	// An empty value is "unset" and must not count as a duplicate for a
	// later real value.
	content := `name:
name: real
`
	var cfg TestConfig
	errs := ParseKeyValue(content, &cfg)
	if len(errs) != 0 {
		t.Fatalf("expected no errors, got %v", errs)
	}
	if cfg.Name != "real" {
		t.Errorf("expected name 'real', got %q", cfg.Name)
	}
}

func TestParseKeyValueBoolVariants(t *testing.T) {
	tests := []struct {
		input    string
		expected bool
	}{
		{"enabled: true", true},
		{"enabled: false", false},
		{"enabled: yes", true},
		{"enabled: no", false},
		{"enabled: on", true},
		{"enabled: off", false},
		{"enabled: 1", true},
		{"enabled: 0", false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			var cfg TestConfig
			ParseKeyValue(tt.input, &cfg)
			if cfg.Enabled != tt.expected {
				t.Errorf("Expected %v, got %v", tt.expected, cfg.Enabled)
			}
		})
	}
}

// An unparsable boolean is reported and leaves the field as it was — the other
// typed fields do not write on a parse error either, and the bool branch used to
// store false before checking, quietly clearing whatever the field held.
func TestParseKeyValueInvalidBoolLeavesTheFieldAlone(t *testing.T) {
	cfg := TestConfig{Enabled: true}
	errs := ParseKeyValue("enabled: maybe", &cfg)
	if len(errs) != 1 || !strings.Contains(errs[0].Err, "invalid boolean") {
		t.Fatalf("errs = %v, want one invalid-boolean error", errs)
	}
	if !cfg.Enabled {
		t.Error("an invalid boolean cleared the field to false")
	}
}

type TimeConfig struct {
	CreatedAt time.Time `config:"created-at"`
}

func TestParseKeyValueTime(t *testing.T) {
	content := `created-at: 2024-01-15T10:30:00Z`
	var cfg TimeConfig
	ParseKeyValue(content, &cfg)

	expected := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
	if !cfg.CreatedAt.Equal(expected) {
		t.Errorf("Expected %v, got %v", expected, cfg.CreatedAt)
	}
}

type JSONConfig struct {
	Scopes []string          `config:"scopes"`
	Env    map[string]string `config:"env"`
	Tags   []string          `config:"tags"`
}

func TestParseKeyValueJSON(t *testing.T) {
	content := `scopes: ["read", "write"]
env: {"TOKEN": "abc123", "HOST": "localhost"}
tags: ["prod", "us-east"]
`
	var cfg JSONConfig
	if errs := ParseKeyValue(content, &cfg); len(errs) > 0 {
		t.Fatalf("unexpected parse errors: %v", errs)
	}

	if len(cfg.Scopes) != 2 || cfg.Scopes[0] != "read" || cfg.Scopes[1] != "write" {
		t.Errorf("Expected scopes [read write], got %v", cfg.Scopes)
	}
	if len(cfg.Env) != 2 || cfg.Env["TOKEN"] != "abc123" || cfg.Env["HOST"] != "localhost" {
		t.Errorf("Expected env {TOKEN: abc123, HOST: localhost}, got %v", cfg.Env)
	}
	if len(cfg.Tags) != 2 || cfg.Tags[0] != "prod" || cfg.Tags[1] != "us-east" {
		t.Errorf("Expected tags [prod us-east], got %v", cfg.Tags)
	}
}

// TestParseKeyValueSliceRequiresJSON pins that JSON is the only spelling a
// slice or map field accepts. A comma-separated list used to be a second one,
// and its fallthrough was silent and wrong: "[read, write]" became
// ["[read", "write]"], "{TOKEN: abc}" was dropped, and a malformed
// json.RawMessage left the field empty — all without a parse error.
func TestParseKeyValueSliceRequiresJSON(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"bare comma list", `tags: prod,us-east`},
		{"unquoted bracket list", `tags: [prod, us-east]`},
		{"unquoted object", `env: {TOKEN: abc123}`},
		{"scalar on a slice", `tags: prod`},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var cfg JSONConfig
			errs := ParseKeyValue(tt.content, &cfg)
			if len(errs) != 1 {
				t.Fatalf("expected one parse error, got %v", errs)
			}
			if !strings.Contains(errs[0].String(), "invalid JSON") {
				t.Errorf("error does not name the problem: %s", errs[0].String())
			}
			if cfg.Tags != nil || cfg.Env != nil {
				t.Errorf("a rejected value must not be stored: tags=%v env=%v", cfg.Tags, cfg.Env)
			}
		})
	}
}

// TestParseKeyValueRawMessageRequiresJSON covers the field that lives in
// model.conf: reasoning_N is a json.RawMessage, so a dropped quote is a parse
// error rather than a silently empty reasoning block.
func TestParseKeyValueRawMessageRequiresJSON(t *testing.T) {
	type Cfg struct {
		Reasoning json.RawMessage `config:"reasoning-0"`
	}

	var bad Cfg
	if errs := ParseKeyValue(`reasoning-0: {thinking:{"type":"disabled"}}`, &bad); len(errs) != 1 {
		t.Fatalf("expected one parse error, got %v", errs)
	}
	if bad.Reasoning != nil {
		t.Errorf("a rejected value must not be stored: %s", bad.Reasoning)
	}

	var good Cfg
	if errs := ParseKeyValue(`reasoning-0: {"thinking":{"type":"disabled"}}`, &good); len(errs) > 0 {
		t.Fatalf("unexpected parse errors: %v", errs)
	}
	if string(good.Reasoning) != `{"thinking":{"type":"disabled"}}` {
		t.Errorf("raw JSON not preserved: %s", good.Reasoning)
	}
}

func TestParseKeyValueJSONPlainString(t *testing.T) {
	// JSON values like ["single"] should not break plain string parsing.
	content := `name: ["hello"]`
	var cfg struct {
		Name string `config:"name"`
	}
	ParseKeyValue(content, &cfg)
	if cfg.Name != "[\"hello\"]" {
		t.Errorf("Expected plain string '[\"hello\"]', got %q", cfg.Name)
	}
}

func TestParseKeyValueSkipsDashTag(t *testing.T) {
	// Fields tagged with config:"-" must not be settable via key-value parsing.
	type Cfg struct {
		ID   int    `config:"-"`
		Name string `config:"name"`
	}
	content := `name: "hello"
-: 42
`
	var cfg Cfg
	ParseKeyValue(content, &cfg)
	if cfg.Name != "hello" {
		t.Errorf("Name = %q, want %q", cfg.Name, "hello")
	}
	if cfg.ID != 0 {
		t.Errorf("ID should remain 0 (config:\"-\" should be unsettable), got %d", cfg.ID)
	}
}

// A block separator is a line, whatever surrounds it. The exact "\n---\n"
// substring the split used to look for missed a separator on the first line, a
// trailing one, one with spaces after it and two of them touching — and each of
// those produced an empty block, which counts as a block wherever the count is
// used and shifts the block numbers in every error message about the file.
func TestParseKeyValueBlocksSeparatorIsALine(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    []string
	}{
		{"one block", "name: a", []string{"name: a"}},
		{"leading separator", "---\nname: a", []string{"name: a"}},
		{"trailing separator", "name: a\n---\n", []string{"name: a"}},
		{"trailing spaces", "name: a\n---  \nname: b", []string{"name: a", "name: b"}},
		{"touching separators", "name: a\n---\n---\nname: b", []string{"name: a", "name: b"}},
		{"blank block", "name: a\n---\n\n---\nname: b", []string{"name: a", "name: b"}},
		{"only a separator", "---\n", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseKeyValueBlocks(tc.content)
			if len(got) != len(tc.want) {
				t.Fatalf("blocks = %q, want %q", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("block %d = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// A line whose value fails to parse has set nothing, so it must not claim the
// key: the old order claimed first, and a valid second line was then reported as
// a duplicate "first occurrence kept" while the field held nothing at all.
func TestParseKeyValueInvalidValueDoesNotClaimTheKey(t *testing.T) {
	content := "port: abc\nport: 4096\n"
	var cfg TestConfig
	errs := ParseKeyValue(content, &cfg)
	if len(errs) != 1 || !strings.Contains(errs[0].String(), "invalid integer") {
		t.Fatalf("errs = %v, want one invalid-integer error", errs)
	}
	if cfg.Port != 4096 {
		t.Errorf("port = %d, want 4096 (the value that parsed)", cfg.Port)
	}
}

// ParseKeyValueSet answers which keys the content gave a value for. A key that
// is absent, commented out, empty or unparsable is not in it — that is how a
// caller tells "the file said 0" from "the file said nothing".
func TestParseKeyValueSetReportsTheKeysItSet(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"a value", "name: x\n", "name"},
		{"explicit zero", "port: 0\n", "port"},
		{"empty value", "name:\n", ""},
		{"commented out", "# name: x\n", ""},
		{"unknown key", "unknown: 1\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg TestConfig
			_, set := ParseKeyValueSet(tc.content, &cfg)
			if tc.want == "" {
				if len(set) != 0 {
					t.Errorf("set = %v, want nothing set", set)
				}
				return
			}
			if len(set) != 1 || !set[tc.want] {
				t.Errorf("set = %v, want only %q", set, tc.want)
			}
		})
	}
}
