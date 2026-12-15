package agent

// The protocol reference is what an adapter is implemented from, and nothing in
// the build read it: a command renamed in Go left the guide's table saying the
// old name, and a struct field renamed in Go left the guide's schema table
// saying the old key. Both were found by hand, twice. These checks compare the
// tables to the declarations, so the next one is found by `go test`.
//
// What is checked, and why it is exact:
//
//   - A command name in either table must be in the vocabulary (commands.Defs),
//     and that table is itself pinned to the session's handler table by
//     TestCommandVocabularyMatchesTheRegistry — so this compares the docs to the
//     declarations rather than to a list kept here.
//   - The arguments in docs/commands.md's command cell must equal the
//     vocabulary's usage string, character for character once the table's `\|`
//     is unescaped.
//   - An SM type in the guide's table must be one protocol declares.
//   - A field name in an SM table's schema column must be a JSON key of that
//     message's payload. "Field name" is exact: a backticked identifier
//     immediately followed by " (" — which is how the table writes a field's
//     type. Values inside those parentheses (`ready`, `queued`), nested object
//     keys (`{id:int, ...}`) and command names mentioned in prose are not
//     followed by " (", so they are not fields and are not checked here. The
//     nested model-list object is covered by
//     TestModelListSampleMatchesModelInfo, which compares the sample to the
//     struct itself.
//   - Every .txt named in the guide's sample column must exist.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/protocol"
)

// smPayloads maps an SM type to the payload struct that carries it, so the
// schema table can be checked against the real JSON tags. A type with no entry
// fails the test rather than being skipped: a new SM type must state its
// payload here, or its table row goes unchecked.
func smPayloads() map[string]any {
	return map[string]any{
		string(protocol.MsgTypeVersion):            protocol.MessageVersionMsg{},
		string(protocol.MsgTypeModel):              protocol.ModelMsg{},
		string(protocol.MsgTypeModelList):          protocol.ModelListMsg{},
		string(protocol.MsgTypeTheme):              protocol.ThemeMsg{},
		string(protocol.MsgTypeThemeList):          protocol.ThemeListMsg{},
		string(protocol.MsgTypeReasoningLevel):     protocol.ReasoningLevelMsg{},
		string(protocol.MsgTypeVideoConfig):        protocol.VideoConfigMsg{},
		string(protocol.MsgTypeTask):               protocol.TaskMsg{},
		string(protocol.MsgTypeError):              protocol.ErrorMsg{},
		string(protocol.MsgTypeNotice):             protocol.NoticeMsg{},
		string(protocol.MsgTypeToolConfirmRequest): protocol.ToolConfirmMsg{},
		string(protocol.MsgTypeMCP):                protocol.MCPMsg{},
		string(protocol.MsgTypeSession):            protocol.SessionMsg{},
		string(protocol.MsgTypeSteering):           protocol.SteeringMsg{},
	}
}

// jsonTags returns the JSON keys a payload struct declares.
func jsonTags(v any) map[string]bool {
	tags := map[string]bool{}
	t := reflect.TypeOf(v)
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name != "" && name != "-" {
			tags[name] = true
		}
	}
	return tags
}

// dispatchedCommands is the command names, taken from the vocabulary table
// (commands.Defs): every name an adapter may send and a help list may show.
// TestCommandVocabularyMatchesTheRegistry pins that table to the handler table.
func dispatchedCommands(t *testing.T) map[string]bool {
	t.Helper()
	known := map[string]bool{}
	for _, d := range commands.Defs {
		known[d.Name] = true
	}
	return known
}

// TestCommandVocabularyMatchesTheRegistry is the link between the two halves of
// a command: commands.Defs holds the name, the description and the usage; the
// agent's registry holds the handler and its policy. A name in one and not the
// other is a command that cannot run, or a handler nothing can reach.
//
// The two task commands are the one allowed difference: handleInputMsg starts
// them before it reaches the registry, so they have no handler entry. The set is
// asserted exactly, which is what makes a third one visible here.
func TestCommandVocabularyMatchesTheRegistry(t *testing.T) {
	inRegistry := map[string]bool{}
	for _, c := range commandDefs {
		inRegistry[c.Name] = true
		if _, ok := commands.DefinitionOf(c.Name); !ok {
			t.Errorf("the registry handles %q, which commands.Defs does not define", c.Name)
		}
	}

	unhandled := map[string]bool{}
	for _, d := range commands.Defs {
		if !inRegistry[d.Name] {
			unhandled[d.Name] = true
		}
	}
	for _, name := range []string{commands.CommandNameContinue, commands.CommandNameSummarize} {
		if !unhandled[name] {
			t.Errorf("%q is dispatched before the registry, so it must have no handler entry", name)
		}
		delete(unhandled, name)
	}
	for name := range unhandled {
		t.Errorf("%q is in commands.Defs with no handler in the registry", name)
	}
}

// tableAfter returns the rows of the Markdown table that follows the first line
// containing header, up to the first blank line. Failing to find it is an error:
// a silently missing table would silently stop checking.
func tableAfter(t *testing.T, text, header string) []string {
	t.Helper()
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if !strings.Contains(line, header) {
			continue
		}
		var rows []string
		for _, row := range lines[i+1:] {
			if !strings.HasPrefix(row, "|") {
				break
			}
			if strings.HasPrefix(row, "|---") || strings.Contains(row, "---|--") {
				continue
			}
			rows = append(rows, row)
		}
		if len(rows) == 0 {
			t.Fatalf("the table after %q has no rows", header)
		}
		return rows
	}
	t.Fatalf("no table after %q — the check cannot run, so the doc must have moved", header)
	return nil
}

// cells splits a table row on its cell separators. A `\|` inside a cell is an
// escaped pipe — Markdown's way of putting an alternation in a table — so it is
// protected before the split and restored after.
func cells(row string) []string {
	const escaped = "\x00pipe\x00"
	row = strings.ReplaceAll(row, `\|`, escaped)
	parts := strings.Split(strings.Trim(row, "|"), "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(strings.ReplaceAll(parts[i], escaped, `\|`))
	}
	return parts
}

func readDoc(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// TestDocsCommandsTableMatchesTheRegistry checks docs/commands.md: every command
// it lists is dispatched, and its arguments are the registry's usage string.
func TestDocsCommandsTableMatchesTheRegistry(t *testing.T) {
	known := dispatchedCommands(t)
	usage := map[string]string{}
	for _, d := range commands.Defs {
		usage[d.Name] = d.Signature()
	}

	doc := readDoc(t, "../../docs/commands.md")
	// The page splits its commands across two tables (the ones an adapter
	// intercepts, and the configuration ones), so every command-shaped row in
	// the file is checked rather than one table.
	rowPattern := regexp.MustCompile("^\\| `:([a-z_-]+)([^`]*)`")
	checked := 0
	documented := map[string]bool{}
	for _, row := range strings.Split(doc, "\n") {
		m := rowPattern.FindStringSubmatch(row)
		if m == nil {
			continue
		}
		// A command-table row has three cells (command, action, CO result). The
		// page's other table has five — it says what each adapter does with a
		// command, and its `:help`/`:suspend` rows are TUI-local controls with no
		// session command behind them.
		if n := len(cells(row)); n != 3 {
			continue
		}
		name, args := m[1], strings.TrimSpace(m[2])
		// The table escapes the alternation's pipe so Markdown does not split the
		// cell; the registry writes it plainly.
		args = strings.ReplaceAll(args, `\|`, "|")
		canonical := commands.Canonical(name)
		if !known[canonical] {
			t.Errorf("docs/commands.md lists :%s, which the session does not dispatch", name)
			continue
		}
		if want := usage[canonical]; args != want {
			t.Errorf("docs/commands.md :%s says arguments %q; the registry says %q", name, args, want)
		}
		documented[canonical] = true
		checked++
	}
	for name := range known {
		if !documented[name] {
			t.Errorf("docs/commands.md does not document :%s", name)
		}
	}
	if checked == 0 {
		t.Error("no command rows were checked — the table's shape changed, so the check went quiet")
	}
}

// TestAdapterGuideCommandTableMatchesTheRegistry checks the guide's full command
// list, where a name is a CI `name` value and carries no colon. Both directions:
// a name in the table that the session does not dispatch is a client sending a
// command that can only fail, and a command missing from the table is one a
// client built from the guide never learns — `quit` was missing while the count
// below hid it behind the two async commands, so the check is now membership,
// not a number.
func TestAdapterGuideCommandTableMatchesTheRegistry(t *testing.T) {
	known := dispatchedCommands(t)
	guide := readDoc(t, "../../adapter-guide/README.md")

	rowPattern := regexp.MustCompile("^\\| `([a-z_-]+)`(?:\\s*/\\s*`([a-z_-]+)`)?\\s*\\|")
	documented := map[string]bool{}
	checked := 0
	for _, row := range tableAfter(t, guide, "| Command | args | CO result (success) |") {
		m := rowPattern.FindStringSubmatch(row)
		if m == nil {
			continue
		}
		for _, name := range []string{m[1], m[2]} {
			if name == "" {
				continue
			}
			if !known[commands.Canonical(name)] {
				t.Errorf("adapter-guide lists %q, which the session does not dispatch", name)
			}
			documented[commands.Canonical(name)] = true
			checked++
		}
	}
	if checked == 0 {
		t.Error("no command rows were checked — the table's shape changed, so the check went quiet")
	}
	for name := range known {
		if !documented[name] {
			t.Errorf("adapter-guide's command table does not document %q", name)
		}
	}
}

// TestAdapterGuideSMTablesMatchTheProtocol checks the system-message table: the
// type is one protocol declares, every field is a JSON key of its payload, and
// every sample it names exists.
func TestAdapterGuideSMTablesMatchTheProtocol(t *testing.T) {
	guide := readDoc(t, "../../adapter-guide/README.md")
	payloads := smPayloads()

	fieldPattern := regexp.MustCompile("`([a-z_][a-z0-9_-]*)` \\(")
	samplePattern := regexp.MustCompile("`([A-Za-z0-9._-]+\\.txt)`")

	seen := map[string]bool{}
	fieldChecks := 0
	for _, row := range tableAfter(t, guide, "| Type | JSON Schema (data fields) |") {
		cols := cells(row)
		if len(cols) < 3 {
			t.Fatalf("system-message row has %d columns, want 3: %s", len(cols), row)
		}
		smType := strings.Trim(cols[0], "`")
		payload, ok := payloads[smType]
		if !ok {
			t.Errorf("adapter-guide documents SM type %q, which has no payload here — add it to smPayloads", smType)
			continue
		}
		seen[smType] = true

		tags := jsonTags(payload)
		for _, m := range fieldPattern.FindAllStringSubmatch(cols[1], -1) {
			fieldChecks++
			if !tags[m[1]] {
				t.Errorf("adapter-guide: SM %q lists field %q, which %T does not declare",
					smType, m[1], payload)
			}
		}
		for _, m := range samplePattern.FindAllStringSubmatch(cols[2], -1) {
			path := filepath.Join("../../adapter-guide/wire-samples", m[1])
			if _, err := os.Stat(path); err != nil {
				t.Errorf("adapter-guide names sample %s, which is not there: %v", m[1], err)
			}
		}
	}

	for smType := range payloads {
		if !seen[smType] {
			t.Errorf("protocol declares SM type %q, which the adapter-guide's table does not document", smType)
		}
	}
	if fieldChecks == 0 {
		t.Error("no field names were checked — the schema column's shape changed, so the check went quiet")
	}
}

// TestSMPayloadsAnnounceDeclaredTypes is the producer half of the guide check:
// the type a payload puts on the wire must be one protocol declares, and the
// same one the guide's table uses. It exists because reasoningMsg returned the
// literal "reasoning" while protocol's type became "reasoning-level": the
// session broadcast a frame no adapter could match, and the TUI's status bar
// stopped showing level changes.
func TestSMPayloadsAnnounceDeclaredTypes(t *testing.T) {
	declared := map[string]bool{}
	for _, v := range []string{
		string(protocol.MsgTypeError), string(protocol.MsgTypeNotice), string(protocol.MsgTypeTask),
		string(protocol.MsgTypeModel), string(protocol.MsgTypeModelList), string(protocol.MsgTypeTheme),
		string(protocol.MsgTypeThemeList), string(protocol.MsgTypeReasoningLevel),
		string(protocol.MsgTypeVideoConfig), string(protocol.MsgTypeToolConfirmRequest),
		string(protocol.MsgTypeMCP), string(protocol.MsgTypeSession), string(protocol.MsgTypeVersion),
		string(protocol.MsgTypeSteering),
	} {
		declared[v] = true
	}

	for want, payload := range smPayloads() {
		msg, ok := payload.(protocol.SystemMsg)
		if !ok {
			t.Errorf("%T does not implement protocol.SystemMsg", payload)
			continue
		}
		got := msg.SystemMsgType()
		if !declared[got] {
			t.Errorf("%T announces %q, which protocol does not declare — the type must come from protocol.MsgType*", payload, got)
		}
		if got != want {
			t.Errorf("%T announces %q but is registered here as %q", payload, got, want)
		}
	}
}

// TestShortFormsResolveToDispatchedCommands: a short form is an adapter's
// convenience, so its target must be a command the session dispatches, and it
// must not shadow one — a short form equal to a command name would make that
// name untypeable.
func TestShortFormsResolveToDispatchedCommands(t *testing.T) {
	known := dispatchedCommands(t)
	forms := commands.ShortForms()
	if len(forms) == 0 {
		t.Fatal("no short forms — the table moved, so the check went quiet")
	}
	seen := map[string]string{}
	for short, name := range forms {
		if !known[name] {
			t.Errorf("short form %q expands to %q, which the session does not dispatch", short, name)
		}
		if known[short] {
			t.Errorf("short form %q shadows the command of the same name", short)
		}
		if prev, dup := seen[name]; dup {
			t.Errorf("%q and %q both expand to %q; the help list shows one short form per command", prev, short, name)
		}
		seen[name] = short
	}
}

// TestCommandsDocErrorCodesMatchTheProtocol pins the code vocabulary in both
// directions: a code the agent can send but the doc omits is one a client
// cannot branch on, and a row the agent never sends is a promise nothing keeps.
// The doc table is the contract clients read; protocol.CmdErrorCodes is the
// list the producers use, so the two are compared exactly.
func TestCommandsDocErrorCodesMatchTheProtocol(t *testing.T) {
	doc := readDoc(t, "../../docs/commands.md")

	documented := map[string]bool{}
	for _, row := range tableAfter(t, doc, "| Code | Meaning |") {
		cols := cells(row)
		if len(cols) != 2 {
			t.Fatalf("error-code row has %d columns, want 2: %s", len(cols), row)
		}
		code := strings.Trim(cols[0], "`")
		if documented[code] {
			t.Errorf("%s is documented twice", code)
		}
		documented[code] = true
	}

	declared := map[string]bool{}
	for _, code := range protocol.CmdErrorCodes {
		if declared[code] {
			t.Errorf("protocol.CmdErrorCodes lists %s twice", code)
		}
		declared[code] = true
		if !documented[code] {
			t.Errorf("%s is sent by the agent but missing from docs/commands.md's table", code)
		}
	}
	for code := range documented {
		if !declared[code] {
			t.Errorf("docs/commands.md documents %s, which protocol.CmdErrorCodes does not declare", code)
		}
	}

	if len(documented) != len(protocol.CmdErrorCodes) {
		t.Errorf("documented %d codes, declared %d", len(documented), len(protocol.CmdErrorCodes))
	}
}

// TestAdapterGuideMCPStatusesMatchTheProtocol pins the "mcp" row's status list
// against protocol.MCPStatuses in both directions: a value the session can send
// but the guide omits is one a client will not handle, and a value the guide
// promises but nothing sends is a branch that can never run. "canceled" is the
// case that made this worth checking — it is an init event, translated to
// "done" before the frame, so it belongs to neither list.
func TestAdapterGuideMCPStatusesMatchTheProtocol(t *testing.T) {
	guide := readDoc(t, "../../adapter-guide/README.md")

	var row string
	for _, line := range strings.Split(guide, "\n") {
		if strings.HasPrefix(line, "| `mcp` |") {
			row = line
			break
		}
	}
	if row == "" {
		t.Fatal("the guide has no `mcp` row — this check cannot run")
	}
	const intro = "one of "
	i := strings.Index(row, intro)
	if i < 0 {
		t.Fatalf("the mcp row no longer lists its statuses: %s", row)
	}
	list := row[i+len(intro):]
	if j := strings.Index(list, ")"); j >= 0 {
		list = list[:j]
	}

	documented := map[string]bool{}
	for _, m := range regexp.MustCompile("`([a-z_-]+)`").FindAllStringSubmatch(list, -1) {
		if documented[m[1]] {
			t.Errorf("%s is listed twice in the mcp row", m[1])
		}
		documented[m[1]] = true
	}
	if len(documented) == 0 {
		t.Fatalf("no statuses parsed out of the mcp row: %q", list)
	}

	declared := map[string]bool{}
	for _, status := range protocol.MCPStatuses {
		declared[status] = true
		if !documented[status] {
			t.Errorf("%s is sent by the session but missing from the guide's mcp row", status)
		}
	}
	for status := range documented {
		if !declared[status] {
			t.Errorf("the guide documents mcp status %s, which protocol.MCPStatuses does not declare", status)
		}
	}
}

// TestSMPayloadsRoundTripThroughTheDecoder checks the other end of the table
// above: every payload smPayloads names is one protocol.DecodeSystemMsg can
// decode, and it decodes to the value that was encoded.
//
// Without this, a type could join the vocabulary with a payload and no decoder
// case, and every adapter would drop it in silence — the failure mode
// protocol/sm.go exists to end. There is no exception list: every SM type the
// vocabulary declares has a payload protocol decodes, the two theme ones
// included (their palette travels as raw JSON, protocol.ThemeEntry says why).
func TestSMPayloadsRoundTripThroughTheDecoder(t *testing.T) {
	for smType, payload := range smPayloads() {
		data, err := json.Marshal(payload)
		if err != nil {
			t.Errorf("%q: marshal payload: %v", smType, err)
			continue
		}
		msg, err := protocol.DecodeSystemMsg(protocol.SystemMsgEnvelope{Type: smType, Data: data})
		if err != nil {
			t.Errorf("%q: decode: %v", smType, err)
			continue
		}
		if msg == nil {
			t.Errorf("%q has a payload in smPayloads but no case in protocol.DecodeSystemMsg", smType)
			continue
		}
		if !reflect.DeepEqual(msg, payload) {
			t.Errorf("%q decoded to %#v, want %#v", smType, msg, payload)
		}
	}
}
