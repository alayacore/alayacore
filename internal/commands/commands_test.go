package commands

import (
	"slices"
	"testing"
)

func TestCanonical(t *testing.T) {
	tests := []struct {
		name string
		want string
	}{
		{"q", CommandNameQuit},
		{"quit", CommandNameQuit},
		{"save", CommandNameSave}, // a name with no alias is its own canonical form
		{"nope", "nope"},          // unknown names are returned unchanged
		{"", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Canonical(tt.name); got != tt.want {
				t.Errorf("Canonical(%q) = %q, want %q", tt.name, got, tt.want)
			}
		})
	}
}

func TestDefinitionSplit(t *testing.T) {
	fork := def("fork", "", Token("history-id"), Rest("filename"))
	save := def("save", "", Optional(Rest("filename")))
	two := def("two", "", Token("a"), Token("b"))
	opt := def("opt", "", Token("a"), Optional(Token("b")))
	none := def("none", "")

	// A rest argument is taken verbatim, so the values that contain whitespace —
	// a path with spaces, a JSON payload, a multi-line blob — survive intact.
	// Splitting the tail into words instead turns `{"a": "b c"}` into three
	// arguments and a model name into two.
	payload := `{"name": "my model", "k": [1, 2]}`
	multiLine := "{\n  \"a\": \"b c\",\n  \"d\": 2\n}"

	tests := []struct {
		name string
		def  Definition
		args string
		want []string
		ok   bool
	}{
		{"rest takes the remainder", fork, "1 my report.alaya", []string{"1", "my report.alaya"}, true},
		{"rest keeps doubled inner spaces", fork, "1 my  report.alaya", []string{"1", "my  report.alaya"}, true},
		{"rest trims both ends", fork, "  1   my report.alaya  ", []string{"1", "my report.alaya"}, true},
		{"rest keeps a JSON payload intact", fork, "1 " + payload + "  ", []string{"1", payload}, true},
		{"rest keeps multi-line JSON intact", fork, "1 " + multiLine, []string{"1", multiLine}, true},
		{"both arguments required", fork, "1", nil, false},
		{"optional rest may be absent", save, "", []string{""}, true},
		{"optional rest may be present", save, "out.alaya", []string{"out.alaya"}, true},
		{"optional rest keeps spaces", save, "my out.alaya", []string{"my out.alaya"}, true},
		{"two tokens", two, "a b", []string{"a", "b"}, true},
		{"two tokens: too few", two, "a", nil, false},
		{"two tokens: too many", two, "a b c", nil, false},
		{"optional absent", opt, "a", []string{"a", ""}, true},
		{"optional present", opt, "a b", []string{"a", "b"}, true},
		{"optional: too many", opt, "a b c", nil, false},
		{"no arguments", none, "", []string{}, true},
		{"no arguments, but given one", none, "x", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := tt.def.Split(tt.args)
			if ok != tt.ok {
				t.Fatalf("Split(%q) ok = %v, want %v", tt.args, ok, tt.ok)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("Split(%q) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}

// TestDefinitionSplitRejectsARestThatIsNotLast: the shape itself is checked, so
// a definition cannot declare a middle argument that swallows the line.
func TestDefinitionSplitRejectsARestThatIsNotLast(t *testing.T) {
	bad := def("bad", "", Rest("first"), Token("second"))
	if _, ok := bad.Split("a b"); ok {
		t.Error("a Rest argument in a non-final position was accepted")
	}
}

func TestSignatureRendersTheShape(t *testing.T) {
	tests := []struct {
		def  Definition
		want string
	}{
		{def("x", "", Token("a"), Rest("b")), "<a> <b>"},
		{def("x", "", Optional(Rest("f"))), "[f]"},
		{def("x", "", Token("0|1|2")), "<0|1|2>"},
		{def("x", "", Token("a"), Token("b"), Token("c"), Optional(Token("d"))), "<a> <b> <c> [d]"},
		{def("x", ""), ""},
	}
	for _, tt := range tests {
		if got := tt.def.Signature(); got != tt.want {
			t.Errorf("Signature() = %q, want %q", got, tt.want)
		}
	}
}

// TestDefsAreWellFormed is the check no Definition can pass by accident: a
// label, a unique name, a Rest and an optional only in the last position. The
// dispatcher trusts the shape, so a malformed one would be enforced as written.
func TestDefsAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, d := range Defs {
		if d.Name == "" || d.Description == "" {
			t.Errorf("definition %q has no name or no description", d.Name)
		}
		if seen[d.Name] {
			t.Errorf("%s is defined twice", d.Name)
		}
		seen[d.Name] = true

		labels := map[string]bool{}
		for i, a := range d.Args {
			if a.label == "" {
				t.Errorf("%s: argument %d has no label", d.Name, i)
			}
			if labels[a.label] {
				t.Errorf("%s: %q is declared twice", d.Name, a.label)
			}
			labels[a.label] = true
			last := i == len(d.Args)-1
			if a.rest && !last {
				t.Errorf("%s: only the last argument may take the rest of the line", d.Name)
			}
			if a.optional && !last {
				t.Errorf("%s: optional arguments must come last", d.Name)
			}
		}
	}
}

// The MCP authorize/decline commands carry the server name as one token, and a
// configured name may hold a space: QuoteArg writes the quoted spelling and
// Split reads it back, so the value that arrives is the name the adapter held.
func TestQuotedTokenIsOneValue(t *testing.T) {
	if got := QuoteArg("my server"); got != `"my server"` {
		t.Fatalf("QuoteArg(%q) = %q, want the quoted spelling", "my server", got)
	}
	authz, _ := DefinitionOf(CommandNameMCPAuthorize)
	values, ok := authz.Split(QuoteArg("my server") + " code http://127.0.0.1:4242/callback")
	if !ok || len(values) != 4 {
		t.Fatalf("Split = %q ok=%v, want 4 values", values, ok)
	}
	if values[0] != "my server" {
		t.Errorf("server = %q, want %q", values[0], "my server")
	}
	decline, _ := DefinitionOf(CommandNameMCPDecline)
	one, ok := decline.Split(QuoteArg("my server"))
	if !ok || len(one) != 1 || one[0] != "my server" {
		t.Fatalf(":mcp-decline with a quoted name = %q ok=%v, want one value %q", one, ok, "my server")
	}

	// A value that needs no quoting keeps the spelling every earlier client
	// sent, so a CI written before quoting existed still names its server.
	for _, name := range []string{"github", "db_1", "a.b", "svc-2"} {
		if got := QuoteArg(name); got != name {
			t.Errorf("QuoteArg(%q) = %q, want it unchanged", name, got)
		}
	}
}

// A quoted token is one value whatever it holds: whitespace of any kind, a
// quote, a backslash. The escapes are \" and \\, and nothing else — a
// backslash before any other byte is that backslash.
func TestQuotedTokenRoundTripsAnyValue(t *testing.T) {
	decline, _ := DefinitionOf(CommandNameMCPDecline)
	for _, value := range []string{
		"my server",
		"two  spaces",
		"a\tb",
		"a\nb",
		`say "hi"`,
		`back\slash`,
		`"`,
		`\"`,
		" pad ",
		"",
	} {
		args := QuoteArg(value)
		got, ok := decline.Split(args)
		if !ok || len(got) != 1 || got[0] != value {
			t.Errorf("Split(QuoteArg(%q)=%q) = %q ok=%v, want %q", value, args, got, ok, value)
		}
	}
}

// A quote opens a token only where a token starts; inside one it is an
// ordinary byte, so a value holding a quote needs no escape unless it begins
// with one. A quoted token that never closes is refused rather than read on.
func TestQuoteIsADelimiterOnlyAtATokenStart(t *testing.T) {
	video, _ := DefinitionOf(CommandNameVideoConfigSet) // two tokens
	got, ok := video.Split(`5" pipe`)
	if !ok || len(got) != 2 || got[0] != `5"` || got[1] != "pipe" {
		t.Errorf("Split(`5\" pipe`) = %q ok=%v, want [`5\"` pipe]", got, ok)
	}
	if _, ok := video.Split(`"unterminated`); ok {
		t.Error("an unterminated quoted token was accepted")
	}

	// A rest argument reads its tail verbatim, except that a tail opening a
	// quote is one quoted token: the same value, and the only way to write one
	// that starts or ends with a space.
	save, _ := DefinitionOf(CommandNameSave)
	for args, want := range map[string]string{
		`my report.alaya`:   "my report.alaya",
		`"my report.alaya"`: "my report.alaya",
		`" pad "`:           " pad ",
		`a "b" c`:           `a "b" c`,
		`{"name": "x"}`:     `{"name": "x"}`,
	} {
		got, ok := save.Split(args)
		if !ok || len(got) != 1 || got[0] != want {
			t.Errorf(":save %q = %q ok=%v, want %q", args, got, ok, want)
		}
	}
	for _, args := range []string{`"a" b`, `"unterminated`} {
		if _, ok := save.Split(args); ok {
			t.Errorf(":save %q was accepted, want refused: a tail opening a quote is one quoted token", args)
		}
	}
}

func TestSplitCommand(t *testing.T) {
	tests := []struct {
		name     string
		cmd      string
		wantName string
		wantArgs string
	}{
		{"no args", "save", "save", ""},
		{"empty", "", "", ""},
		{"space", "save /tmp/x", "save", "/tmp/x"},
		{"tab", "save\t/tmp/x", "save", "/tmp/x"},
		{"multiple spaces", "save   /tmp/x", "save", "/tmp/x"},
		{"CRLF", "save\r\n/tmp/x", "save", "/tmp/x"},
		{"args keep inner spaces", "mcp-authorize srv code uri", "mcp-authorize", "srv code uri"},
		{"newline inside args preserved", "save\nline1\nline2", "save", "line1\nline2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, args := SplitCommand(tt.cmd)
			if name != tt.wantName {
				t.Errorf("SplitCommand(%q) name = %q, want %q", tt.cmd, name, tt.wantName)
			}
			if args != tt.wantArgs {
				t.Errorf("SplitCommand(%q) args = %q, want %q", tt.cmd, args, tt.wantArgs)
			}
		})
	}
}
