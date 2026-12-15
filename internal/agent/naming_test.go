package agent

// The spelling rule docs/vocabulary.md states has a mechanical half: a name this
// project invents is lower-case kebab-case. Nothing in the compiler notices a
// `protocol_type` written into a struct tag, and a tag is read by a reflection
// loop rather than by name — so a key with an underscore in it parses, works,
// and becomes the second spelling of one concept.
//
// The names checked below are the ones a test can enumerate from the
// declaration itself: struct tags by reflection, and the value vocabularies by
// the slices their owners keep for exactly this kind of check. A name that is
// *not* ours — a provider's wire field, an OAuth parameter, an environment
// variable — is in none of these lists, which is what lets the rule be exact
// rather than a convention with exceptions.

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/alayacore/alayacore/internal/commands"
	"github.com/alayacore/alayacore/internal/mcp"
	"github.com/alayacore/alayacore/internal/protocol"
	"github.com/alayacore/alayacore/internal/theme"
	"github.com/alayacore/alayacore/internal/tools"
)

// kebabNameRE is the whole rule: lower case, words joined by single hyphens, no
// leading, trailing or doubled hyphen.
var kebabNameRE = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// tagNames returns the keys of one struct tag across every field of t that
// carries it, recursing into embedded structs (ContentData embeds its metadata
// that way).
func tagNames(t reflect.Type, tag string) []string {
	var names []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			names = append(names, tagNames(f.Type, tag)...)
		}
		value := f.Tag.Get(tag)
		if value == "" || value == "-" {
			continue
		}
		name, _, _ := strings.Cut(value, ",")
		if name != "" && name != "-" {
			names = append(names, name)
		}
	}
	return names
}

// TestNamesWeChooseAreKebabCase is the guard for the rule: every key of every
// config file, every field of every frame payload, every SM type, command name,
// status, error code, built-in tool name and tool argument is kebab-case.
func TestNamesWeChooseAreKebabCase(t *testing.T) {
	check := func(kind string, names []string) {
		t.Helper()
		if len(names) == 0 {
			t.Errorf("%s: no names found — the reflection helper broke, not the naming", kind)
		}
		for _, name := range names {
			if !kebabNameRE.MatchString(name) {
				t.Errorf("%s: %q is not kebab-case (every name this project invents is; see docs/vocabulary.md)", kind, name)
			}
		}
	}

	// Config files: the keys a user writes, and the JSON tags that mirror them
	// on the wire (modelConfig's two spellings are one word in both places).
	for _, tc := range []struct {
		kind string
		typ  reflect.Type
		tag  string
	}{
		{"model.conf config key", reflect.TypeOf(modelConfig{}), "config"},
		{"model_list JSON field", reflect.TypeOf(modelConfig{}), "json"},
		{"runtime.conf config key", reflect.TypeOf(runtimeConfig{}), "config"},
		{"session frontmatter key", reflect.TypeOf(sessionMeta{}), "config"},
		{"mcp.conf config key", reflect.TypeOf(mcp.ServerConfigFile{}), "config"},
		{"theme key", reflect.TypeOf(theme.Theme{}), "config"},
	} {
		check(tc.kind, tagNames(tc.typ, tc.tag))
	}

	// Frame and command payloads: every SM payload the guide knows, plus the
	// content, tool-plane and command-plane payloads around them.
	payloads := smPayloads()
	for name, payload := range payloads {
		check("SM type", []string{name})
		check("SM "+name+" field", tagNames(reflect.TypeOf(payload), "json"))
	}
	for _, tc := range []struct {
		kind string
		val  any
	}{
		{"content frame field", protocol.ContentData{}},
		{"content item field", protocol.ContentItem{}},
		{"content meta field", protocol.ContentMeta{}},
		{"tool input field", protocol.ToolInputData{}},
		{"tool output field", protocol.ToolOutputData{}},
		{"tool input delta field", protocol.ToolInputDeltaData{}},
		{"tool output delta field", protocol.ToolOutputDeltaData{}},
		{"command request field", protocol.CmdMsg{}},
		{"command result field", protocol.CmdResultMsg{}},
		{"command error field", protocol.CmdError{}},
		{"protocol state field", protocol.PartState{}},
		{"model info field", protocol.ModelInfo{}},
		{"theme entry field", protocol.ThemeEntry{}},
	} {
		check(tc.kind, tagNames(reflect.TypeOf(tc.val), "json"))
	}

	// Value vocabularies: the lists their owners keep so a value declared one
	// place is checked in another.
	check("MCP status", protocol.MCPStatuses)
	check("CO error code", protocol.CmdErrorCodes)
	check("protocol type", protocol.ProtocolTypes)
	check("session state", []string{protocol.SessionStateReady, protocol.SessionStateClosed})
	check("steering phase", []string{
		protocol.SteeringQueued, protocol.SteeringDelivered,
		protocol.SteeringDropped, protocol.SteeringRefused,
	})
	check("steering reason", []string{
		protocol.SteeringDroppedCanceled, protocol.SteeringDroppedFailed, protocol.SteeringDroppedQuit,
	})
	check("command argument", []string{commands.CancelArgKeepSteering})

	cmdNames := make([]string, 0, len(commands.Defs))
	for _, d := range commands.Defs {
		cmdNames = append(cmdNames, d.Name)
	}
	check("command name", cmdNames)

	// Tools: the built-in names, the JSON arguments their schemas are generated
	// from, and the injected MCP catalogs' verbs.
	toolNames := make([]string, 0, len(tools.BuiltinTools))
	for _, reg := range tools.BuiltinTools {
		toolNames = append(toolNames, reg.Name)
	}
	check("built-in tool name", toolNames)
	for _, tc := range []struct {
		kind string
		val  any
	}{
		{"read-file argument", tools.ReadFileInput{}},
		{"edit-file argument", tools.EditFileInput{}},
		{"write-file argument", tools.WriteFileInput{}},
		{"execute-command argument", tools.ExecuteCommandInput{}},
		{"search-content argument", tools.SearchContentInput{}},
	} {
		check(tc.kind, tagNames(reflect.TypeOf(tc.val), "json"))
	}
	check("injected tool verb", mcp.InjectedVerbs)
}
