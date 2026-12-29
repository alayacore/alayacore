package commands

import "strings"

// Arg is one argument a command declares. It is a value rather than a word in a
// sentence, and it has no default kind: declaring an argument means saying
// whether it is one token or the rest of the line. That is what makes the shape
// enforceable — a command cannot be added with an argument whose reading nobody
// decided, which is how `:fork <history-id> <filename>` came to truncate
// filenames at the first space while every document agreed with it.
type Arg struct {
	label    string
	rest     bool
	optional bool
}

// Token declares an argument that ends at the first whitespace — or one quoted
// value ("…", spaces included), which is how a value that may hold a space is
// written (Split reads it).
func Token(label string) Arg { return Arg{label: label} }

// Rest declares an argument that takes the remainder of the line, spaces
// included: a filename, a theme name, a JSON blob. Only the last argument may
// be one, which Split enforces; a tail that opens a quote is one quoted token
// there too.
func Rest(label string) Arg { return Arg{label: label, rest: true} }

// Optional declares an argument that may be absent. An optional argument comes
// last: TestDefsAreWellFormed refuses a table where one does not, and Split
// trusts the shape it is given — a middle optional would leave the arguments
// after it empty rather than refuse them.
func Optional(a Arg) Arg { a.optional = true; return a }

// Definition is one command's vocabulary: what it is called, what it does, and
// what arguments it takes. The session owns the handler and its policy
// (internal/session/command_registry.go); an adapter that shows a list of commands
// reads this table, and the dispatcher refuses a request whose tail does not
// match it, so the three cannot disagree and none keeps a copy.
type Definition struct {
	Name        string
	Description string
	Args        []Arg
	// Hint explains what a value means, appended to the usage line a refusal
	// carries ("(0=off, 1=normal, 2=max)"). It is not part of the shape: an
	// adapter's command list shows Signature instead.
	Hint string
}

// def builds a table entry whose argument shape is the reading of the call.
func def(name, description string, args ...Arg) Definition {
	return Definition{Name: name, Description: description, Args: args}
}

// withHint adds the legend a refusal carries after the usage line.
func (d Definition) withHint(hint string) Definition {
	d.Hint = hint
	return d
}

// Signature renders the declared shape the way a usage line shows it: "<a> [b]",
// or "" when the command takes no arguments. It is derived from Args, so the
// prose a user reads cannot drift from the shape the dispatcher enforces.
func (d Definition) Signature() string {
	if len(d.Args) == 0 {
		return ""
	}
	parts := make([]string, len(d.Args))
	for i, a := range d.Args {
		if a.optional {
			parts[i] = "[" + a.label + "]"
		} else {
			parts[i] = "<" + a.label + ">"
		}
	}
	return strings.Join(parts, " ")
}

// Min is the fewest arguments the shape allows — the count of required ones.
func (d Definition) Min() int {
	required := 0
	for _, a := range d.Args {
		if !a.optional {
			required++
		}
	}
	return required
}

// Max is the most arguments the shape allows. A rest argument counts as one:
// it takes the remainder of the line, not a number of words.
func (d Definition) Max() int { return len(d.Args) }

// EndsWithRest reports whether the last argument takes the remainder of the
// line. Such a command has no "too many words" case: the extra words are its
// last argument.
func (d Definition) EndsWithRest() bool {
	return len(d.Args) > 0 && d.Args[len(d.Args)-1].rest
}

// Split reads args into one value per declared argument, reporting whether the
// tail has the declared shape. Absent optional arguments come back as "" — a
// declared value is never empty (a token is a non-empty run, and an empty rest
// counts as absent). Every value is trimmed at its ends and kept byte for byte
// inside, so a rest argument carries a JSON payload, a path with spaces, or a
// multi-line blob unchanged.
//
// A token may be quoted: "…" is one value, spaces included, with \" and \\ as
// its two escapes (QuoteArg writes that spelling). A quote is a delimiter only
// where a token starts — anywhere else it is an ordinary character, so a value
// holding one is written without escaping it unless it begins with it. A
// quoted token that never closes is not a token: the tail is refused, not
// passed on half-read. A rest argument reads its tail verbatim, except that a
// tail opening a quote is one quoted token and must parse as one — the same
// value either way, and the quoted form is the only way to write one that
// begins or ends with a space.
//
// It is the one place the shape is interpreted. The dispatcher asks it once —
// whether to refuse, and for the values — and hands those to the handler, which
// never sees the tail: a second reading of the same text is how four of them
// came to disagree, one of them splitting a JSON payload on its spaces.
func (d Definition) Split(args string) ([]string, bool) {
	values := make([]string, len(d.Args))
	rest := strings.Trim(args, cmdSpace)
	for i, a := range d.Args {
		if rest == "" {
			if a.optional {
				return values, true
			}
			return nil, false
		}
		if a.rest {
			if i != len(d.Args)-1 {
				return nil, false // only the last argument may take the remainder
			}
			v, ok := restValue(rest)
			if !ok {
				return nil, false
			}
			values[i] = v
			return values, true
		}
		head, tail, ok := splitToken(rest)
		if !ok {
			return nil, false
		}
		values[i] = head
		rest = strings.Trim(tail, cmdSpace)
	}
	if rest != "" {
		return nil, false // more words than the command declares
	}
	return values, true
}

// splitToken reads one token from the front of s, which is already trimmed on
// the left: the value, what follows it, and ok=false for a quoted token that
// never closes. Only a token that starts with a quote is quoted; a quote after
// its first character is an ordinary byte.
func splitToken(s string) (tok, rest string, ok bool) {
	if !strings.HasPrefix(s, `"`) {
		if i := strings.IndexAny(s, cmdSpace); i >= 0 {
			return s[:i], s[i:], true
		}
		return s, "", true
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
				b.WriteByte(s[i+1])
				i++
				continue
			}
			b.WriteByte('\\')
		case '"':
			return b.String(), s[i+1:], true
		default:
			b.WriteByte(s[i])
		}
	}
	return "", "", false
}

// restValue reads a rest argument's tail. A tail that does not open a quote is
// taken as it stands; one that does is a single quoted token, so `:save "my
// report.alaya"` names the file the unquoted spelling names, and a value that
// starts or ends with a space has a spelling at all.
func restValue(s string) (string, bool) {
	if !strings.HasPrefix(s, `"`) {
		return s, true
	}
	tok, tail, ok := splitToken(s)
	if !ok || strings.Trim(tail, cmdSpace) != "" {
		return "", false
	}
	return tok, true
}

// Defs is every command a session dispatches, in the order a command list should
// show — most-used first, the housekeeping last — which is not the dispatcher's
// order: that is a lookup and does not care.
//
// The two task commands (:continue, :summarize) are here and not in the
// session's handler table: the dispatcher starts them before it reaches the
// registry, but they are commands an adapter sends and a help list shows.
var Defs = []Definition{
	def(CommandNameMCPAuthorize, "Complete the pending MCP authorization",
		Token("server"), Token("code"), Token("redirect_uri"), Optional(Token("iss"))),
	def(CommandNameMCPDecline, "Decline the pending MCP authorization", Token("server")),
	def(CommandNameMCPSkip, "Skip MCP initialization"),
	def(CommandNameToolConfirm, "Confirm pending tool execution", Token("call-id")),
	def(CommandNameToolDecline, "Decline pending tool execution", Token("call-id")),
	def(CommandNameContinue, "Retry last prompt"),
	def(CommandNameReasoningLevelSet, "Set reasoning level", Token("0|1|2")).
		withHint("(0=off, 1=normal, 2=max)"),
	def(CommandNameCancel, "Cancel current task", Optional(Token(CancelArgKeepSteering))),
	def(CommandNameSummarize, "Summarize/compress history"),
	def(CommandNameThemeSet, "Switch theme by name", Rest("name")),
	def(CommandNameModelSet, "Switch model by ID", Token("id")),
	def(CommandNameModelLoad, "Reload model config"),
	def(CommandNameSave, "Save session", Optional(Rest("filename"))),
	def(CommandNameFork, "Fork session up to a history ID", Token("history-id"), Rest("filename")),
	def(CommandNameVideoConfigSet, "Set video FPS and resolution", Token("fps"), Token("res")).
		withHint("(fps: positive number, res: 0=default, 1=max)"),
	def(CommandNameQuit, "End the session"),
}

// DefinitionOf returns the definition of name, if it is a command.
func DefinitionOf(name string) (Definition, bool) {
	for _, d := range Defs {
		if d.Name == name {
			return d, true
		}
	}
	return Definition{}, false
}

// UsageLine renders the one-line usage a command's request-invalid-args message
// carries. The handler does not spell it: the argument shape is Defs', and a
// handler that repeated it drifted (":tool-confirm <id>" against a `<call-id>`
// in the table).
func UsageLine(name string) string {
	def, ok := DefinitionOf(name)
	if !ok {
		return "usage: :" + name
	}
	line := "usage: :" + def.Name
	if sig := def.Signature(); sig != "" {
		line += " " + sig
	}
	if def.Hint != "" {
		line += "  " + def.Hint
	}
	return line
}
