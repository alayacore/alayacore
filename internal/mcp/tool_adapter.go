package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alayacore/alayacore/internal/chat"
	"github.com/alayacore/alayacore/internal/tools"
)

// AdaptTools converts a map of server→tools into a flat list
// of chat.Tool instances. Tool names are prefixed with the server name
// to avoid collisions (e.g. "db__query" for server "db", tool "query").
//
// The returned tools delegate execution to the original MCP server
// via the Manager.
func AdaptTools(serverTools map[string][]Tool, manager *Manager) []chat.Tool {
	var result []chat.Tool
	for serverName, tools := range serverTools {
		for _, tool := range tools {
			adapted, err := adaptTool(serverName, tool, manager)
			if err != nil {
				// Skip tools with invalid schemas. A single malformed tool
				// should not prevent other valid tools from being used.
				continue
			}
			result = append(result, adapted)
		}
	}
	return result
}

// dedupeToolNames ensures every tool name in the list is unique. The first
// occurrence keeps its plain name; later duplicates get a stable numeric
// suffix ("-2", "-3", ...).
//
// A server's own tools and the injected ones live in two namespaces that
// cannot overlap (buildToolName, injectedToolName), so what is left is the two
// cases no naming scheme can prevent: a server that lists one tool name twice,
// and two configured server names that sanitizeName maps to the same prefix
// ("a/b" vs "a-b") — the latter a configuration mistake that would otherwise
// put two servers' tools in one prefix and hand the provider two definitions
// under one name. Order in the input slice decides who keeps the plain name,
// and the mapping is deterministic across runs — important for saved sessions
// that reference tool names.
func dedupeToolNames(tools []chat.Tool) []chat.Tool {
	seen := make(map[string]bool, len(tools))
	for i := range tools {
		name := tools[i].Definition.Name
		if !seen[name] {
			seen[name] = true
			continue
		}
		for n := 2; ; n++ {
			suffix := fmt.Sprintf("-%d", n)
			candidate := name + suffix
			if len(candidate) > maxToolNameLen {
				// A name already at the limit has no room for the suffix: cut
				// the name, keeping the tag that tells it from its twin.
				candidate = shortened(name, maxToolNameLen-len(suffix)-nameTagLen) + suffix
			}
			if !seen[candidate] {
				tools[i].Definition.Name = candidate
				seen[candidate] = true
				break
			}
		}
	}
	return tools
}

// adaptTool converts a single MCP tool to a chat.Tool.
// Returns a zero-value Tool and an error if the tool has an invalid schema.
func adaptTool(serverName string, tool Tool, manager *Manager) (chat.Tool, error) {
	name := buildToolName(serverName, tool.Name)
	description := buildDescription(serverName, tool.Description, tool.Annotations)

	schema, err := sanitizeInputSchema(tool.InputSchema)
	if err != nil {
		return chat.Tool{}, fmt.Errorf("tool %q on server %q: invalid inputSchema: %w",
			tool.Name, serverName, err)
	}

	return chat.NewTool(name, description).
		WithSchema(schema).
		WithExecute(func(ctx context.Context, input json.RawMessage) ([]chat.ContentPart, error) {
			return executeMCPTool(ctx, manager, serverName, tool.Name, input)
		}).
		Build(), nil
}

// buildToolName names one of the server's own tools: "{server}--{tool}", a
// double hyphen. This namespace belongs to the server: what follows the prefix is
// the name the server gave the tool, unsanitized — shortened only when the whole
// would not fit the provider's limit (see composeToolName).
//
// The double hyphen is the whole point. sanitizeName never emits "--", so a name
// containing one can only have come from here — which is what keeps a server's
// tool, whatever it is called, out of the injected namespace below.
func buildToolName(serverName, toolName string) string {
	return composeToolName(sanitizeName(serverName), "--", toolName)
}

// injectedToolName names a tool this client adds on top of a server's own
// tools (the resource and prompt catalogs): "{server}-{verb}", one hyphen.
//
// The verb is the protocol's own method name with "/" turned into "-":
// resources/list, resources/read, prompts/list, prompts/get. So the four names are
// predictable from the spec, and the asymmetry in them is the spec's —
// get-prompt answers with a prompt rendered from its arguments, where
// read-resource answers with the contents stored at a URI.
//
// The verbs are a closed set, none contains "--", and sanitizeName emits none
// either — so an injected name never contains a double hyphen. A server's tool
// therefore cannot spell an injected name however it is called: "list-resources",
// "-list-resources" and "--list-resources" land in the server's namespace as
// "db--list-resources", "db---list-resources" and "db----list-resources". The
// model can tell which side a name belongs to from the name alone, and
// dedupeToolNames is never what keeps the two apart. Shortening a name keeps
// this: what it appends is a tag of hex digits, and it trims the hyphen a cut
// might leave (see shortened).
func injectedToolName(serverName, verb string) string {
	return composeToolName(sanitizeName(serverName), "-", verb)
}

// The four verbs this client adds on top of a server's own tools. The names are
// this project's, so they are spelled the way docs/vocabulary.md says every name
// we choose is, and they live here once: the constructors below, the naming
// check in internal/session and docs/mcp.md's Injected Tools table all read this
// list rather than a copy of it.
const (
	verbListResources = "list-resources"
	verbReadResource  = "read-resource"
	verbListPrompts   = "list-prompts"
	verbGetPrompt     = "get-prompt"
)

// InjectedVerbs is the closed set above, for the checks that read it from
// outside this package. A fifth injected tool adds its name here and nowhere
// else; the test over the constructors fails if the two drift apart.
var InjectedVerbs = []string{verbListResources, verbReadResource, verbListPrompts, verbGetPrompt}

const (
	// maxToolNameLen is the cap on a tool name: the OpenAI protocols and
	// Anthropic both document 64 characters of [a-zA-Z0-9_-] for a function
	// name, and an endpoint compatible with either is not more generous (Gemini
	// and the Responses API allow 128, so 64 is the tightest of the four). A
	// name over
	// it does not disable that one tool — the provider rejects the request the
	// tool array is part of, so nothing the session sends gets through from then
	// on. The total is nobody's to see: the user picks the server name, the
	// server picks the tool name, and the limit applies to the two joined.
	maxToolNameLen = 64

	// nameTagLen is what shortening appends to stay unique: "-" and 8 hex
	// characters of a hash of the whole name.
	nameTagLen = 9

	// shortPrefixBudget is the server-name prefix shortening keeps for itself
	// when a configured name leaves no room for the tool name after it.
	shortPrefixBudget = 32

	// minTailBudget is the least room worth leaving for the tool name before
	// the prefix gives up some of its own.
	minTailBudget = 8
)

// composeToolName joins a prefix to a name with sep and keeps the result inside
// the provider's limit.
//
// What must survive shortening is the prefix and the marker: one says which
// server answers, the other says which of the two namespaces the name is in.
// The tool name after the marker is what gives way, and if a configured server
// name leaves no room for even that, the prefix gives way too.
func composeToolName(prefix, sep, tail string) string {
	if len(prefix)+len(sep)+len(tail) <= maxToolNameLen {
		return prefix + sep + tail
	}
	budget := maxToolNameLen - len(prefix) - len(sep) - nameTagLen
	if budget < minTailBudget {
		prefix = shortened(prefix, shortPrefixBudget)
		budget = maxToolNameLen - len(prefix) - len(sep) - nameTagLen
	}
	return prefix + sep + shortened(tail, budget)
}

// shortened keeps the first budget bytes of s and appends a tag of all of s.
//
// The tag is what makes cutting a name safe. It hashes the whole of s, so two
// long names that share a beginning stay two names — the alternative, cutting
// both and letting the model sort out the duplicate, hands it one tool's answer
// for another tool's call. It is deterministic, because saved sessions refer to
// tool names. And it trims the cut of trailing hyphens, so a shortened prefix
// cannot supply a "--" of its own and the namespaces stay apart after shortening
// as before it.
func shortened(s string, budget int) string {
	if len(s) <= budget {
		return s // nothing to cut, so nothing to tag
	}
	if budget < 0 {
		budget = 0
	}
	sum := sha256.Sum256([]byte(s))
	return strings.TrimRight(s[:budget], "-") + "-" + hex.EncodeToString(sum[:4])
}

// buildDescription formats the tool description including origin info
// and behavior annotations.
func buildDescription(serverName, description string, annotations *ToolAnnotations) string {
	var b strings.Builder
	if description == "" {
		b.WriteString(fmt.Sprintf("MCP tool from server %q", serverName))
	} else {
		b.WriteString(fmt.Sprintf("MCP tool from server %q: %s", serverName, description))
	}

	if hint := formatAnnotations(annotations); hint != "" {
		b.WriteString(" ")
		b.WriteString(hint)
	}

	return b.String()
}

// formatAnnotations returns a short bracketed hint string describing
// the tool's behavior annotations, or empty string if none are set.
// Examples: "[read-only]" "[destructive]" "[idempotent]" "[read-only, idempotent]"
//
// Spec defaults (when pointer is nil):
//
//	readOnlyHint:    false — skip
//	destructiveHint: true  — include
//	idempotentHint:  false — skip
//	openWorldHint:   true  — include
func formatAnnotations(a *ToolAnnotations) string {
	if a == nil {
		return ""
	}

	var hints []string

	if a.ReadOnlyHint != nil && *a.ReadOnlyHint {
		hints = append(hints, "read-only")
	}
	if a.DestructiveHint == nil || *a.DestructiveHint {
		hints = append(hints, "destructive")
	}
	if a.IdempotentHint != nil && *a.IdempotentHint {
		hints = append(hints, "idempotent")
	}
	if a.OpenWorldHint == nil || *a.OpenWorldHint {
		hints = append(hints, "open-world")
	}

	if len(hints) == 0 {
		return ""
	}
	return "[" + strings.Join(hints, ", ") + "]"
}

// nameRune says what a configured server name's character may become in a tool
// name. One function answers it, for both the mapping (sanitizeName) and the
// refusal (parseServerBlock), so the two cannot disagree about which characters
// are allowed.
type nameRune int

const (
	nameRuneKeep   nameRune = iota // a tool name can hold it
	nameRuneFold                   // a separator: it becomes "-"
	nameRuneReject                 // nothing can be made of it
)

func classifyNameRune(r rune) nameRune {
	switch {
	case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_':
		// "_" is a character a tool name can hold, so it stays as it comes: it
		// is not a separator, and "my_db" and "my-db" are two servers.
		return nameRuneKeep
	case r == '-' || r == ' ' || r == '.' || r == '/' || r == ':':
		// "-" is a separator too, not a character to keep as it comes: a run of
		// them has to collapse, or a prefix could carry the "--" that means
		// "the server's own namespace" and the two namespaces would meet.
		return nameRuneFold
	}
	return nameRuneReject
}

// toolNameStartOK reports whether a tool name may begin with r.
//
// The character set inside a name is [a-zA-Z0-9_-] on all four providers, but
// the first character is not symmetric across them: OpenAI and Anthropic allow
// any of that set, while Gemini's FunctionDeclaration.name must begin with a
// letter or "_". A name that begins otherwise is refused there, and the refusal
// is of the whole request — the tool array is one field, so every tool the
// session sends goes with it. What is allowed here is therefore the tightest of
// the four, not the union.
func toolNameStartOK(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
}

// unusableNameRunes returns the characters of a configured server name that
// neither a tool name can hold nor sanitizeName rewrites — the ones it would
// drop. A name is accepted only when this is empty: the tool-name prefix is the
// only thing that says which server answered, so a name that arrives at the
// prefix with pieces missing names a server the user did not configure.
// "db数据库" would lose "数据库", and "müller" would lose "ü" and come out as
// "mller" — a name nobody wrote and nobody would recognize in the tool list.
func unusableNameRunes(name string) []rune {
	var bad []rune
	for _, r := range name {
		if classifyNameRune(r) == nameRuneReject {
			bad = append(bad, r)
		}
	}
	return bad
}

// sanitizeName turns a configured server name into the prefix tool names are
// built from.
//
// Beyond replacing characters that are problematic in a tool name, it holds the
// invariant the two namespaces rest on: the result contains no "--" and neither
// begins nor ends in a "-". That is what makes "{server}-{verb}" and
// "{server}--{tool}" disjoint for every possible tool name — see buildToolName.
// Runs of separators collapse to one hyphen ("a  b" and "a--b" both become
// "a-b", so neither can smuggle a double hyphen into a prefix), and a leading or
// trailing separator is dropped so a prefix can never end in "-" and so produce a
// "--" when the single-hyphen divider is appended.
//
// It drops nameRuneReject characters, which is why a configured name is checked
// for them before it gets here: dropping is the one thing this function does
// that a user cannot see.
func sanitizeName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	lastHyphen := true // a leading separator is dropped like a trailing one
	put := func(r rune) {
		b.WriteRune(r)
		lastHyphen = r == '-'
	}
	for _, r := range name {
		switch classifyNameRune(r) {
		case nameRuneKeep:
			put(r)
		case nameRuneFold:
			if !lastHyphen {
				put('-')
			}
			// A run of separators is one hyphen.
		}
		// nameRuneReject characters are dropped.
	}
	return strings.TrimRight(b.String(), "-")
}

// executeMCPTool routes execution to the MCP server and converts results.
// Error wrapping is done by client.CallTool (which adds server + tool name),
// so this function passes through errors as-is.
// maxToolResultText is how much text one MCP tool call may put in the
// conversation. It is the same context budget read applies to a file
// (internal/tools' maxToolTextBytes, unexported): 64KB, roughly 16K tokens.
//
// The cap has to exist here rather than only in the built-in tools because the
// text is chosen by the remote server and is resent on every later turn of the
// conversation — a documentation server that answers a query with its whole
// corpus is otherwise deciding how much context this session spends.
const maxToolResultText = 64 * 1024

// toolTimeoutNote returns the stop's reason when the deadline this client
// installed is what ended the call — and err unchanged for any other failure,
// so a server's own refusal is left exactly as it arrived.
//
// The reason is the one classification every tool uses (tools.StoppedBy) rather
// than an appendage to the transport's error: at a deadline the transport's
// error is the deadline, and what a caller branches on — errors.Is against
// context.DeadlineExceeded — survives in the chain either way.
//
// It is one sentence for all five MCP executors because the deadline and the
// sentence reporting it are one fact. Spelling that out per executor is how
// four of them came to install no deadline at all.
func toolTimeoutNote(callCtx context.Context, limit time.Duration, err error) error {
	if err == nil || limit <= 0 || !errors.Is(callCtx.Err(), context.DeadlineExceeded) {
		return err
	}
	return tools.StoppedBy(callCtx, limit)
}

// executeMCPTool calls a tool and bounds what it may contribute.
func executeMCPTool(ctx context.Context, manager *Manager, serverName, toolName string, input json.RawMessage) ([]chat.ContentPart, error) {
	// The same deadline every tool call runs under. A server that stops answering
	// is otherwise waited on for as long as the session lives, and the client
	// tells it to stand down when the deadline fires (methodNotificationsCanceled,
	// reason "timeout").
	callCtx, releaseDeadline, limit := tools.BoundCall(ctx)
	defer releaseDeadline()

	result, err := manager.CallTool(callCtx, serverName, toolName, input)
	if err != nil {
		return nil, toolTimeoutNote(callCtx, limit, err)
	}

	parts := make([]chat.ContentPart, 0, len(result.Content))
	textBytes := 0
	truncated := false

	for _, content := range result.Content {
		if truncated {
			break
		}

		// Media is bounded on its own: it cannot be truncated meaningfully, so a
		// payload over the ceiling is described instead of attached.
		if content.Data != "" && len(content.Data) > tools.MaxMediaBytes {
			parts = append(parts, &chat.TextPart{Text: tools.MediaOverLimitNote(
				fmt.Sprintf("%s content from %s", content.Type, serverName),
				int64(len(content.Data)), "")})
			continue
		}

		part := convertToolContent(content, serverName)
		if part == nil {
			continue
		}

		if text, ok := part.(*chat.TextPart); ok {
			remaining := maxToolResultText - textBytes
			if len(text.Text) > remaining {
				// Cut on a rune boundary, then say what happened and where the
				// rest went.
				kept := strings.ToValidUTF8(text.Text[:remaining], "")
				parts = append(parts, &chat.TextPart{Text: kept + fmt.Sprintf(
					"\n[MCP tool output truncated: %dKB of %dKB shown]", maxToolResultText>>10, (textBytes+len(text.Text))>>10)})
				truncated = true
				continue
			}
			textBytes += len(text.Text)
		}

		parts = append(parts, part)
	}

	return parts, nil
}

// convertToolContent converts a single MCP ToolContent to a ContentPart. It
// never returns nil: a block the agent cannot be given anything for is still a
// part saying so, because a nil is skipped by its caller and a result with a hole
// in it is indistinguishable from a server that said nothing.
//
// Three of the protocol's block types are shapes rather than media — text, and
// the two resource forms — and each has its own conversion. Everything else is a
// block carrying base64 data: image and audio are the types the protocol
// defines, and a server may carry media in a type of its own (video, say), so
// what decides the part is the block's own MIME type and not the label it
// arrived under.
func convertToolContent(content ToolContent, serverName string) chat.ContentPart {
	switch content.Type {
	case "text":
		return &chat.TextPart{Text: content.Text}
	case "resource":
		return convertResourceContent(content, serverName)
	case "resource_link":
		return convertResourceLinkContent(content, serverName)
	}
	return convertMediaContent(content, serverName)
}

// convertMediaContent turns a block carrying base64 data into the media part its
// MIME type names, or into the note saying what arrived and that none of it
// could be delivered.
//
// Every way out says something, and that is the point: a block returned as nil is
// skipped by its caller, and a result with a hole in it and no account of the hole
// is indistinguishable from a server that said nothing.
func convertMediaContent(content ToolContent, serverName string) chat.ContentPart {
	kind := content.Type
	if kind == "" {
		kind = "content"
	}
	switch {
	case content.Data != "" && content.MIMEType != "":
		dataURI := fmt.Sprintf("data:%s;base64,%s", content.MIMEType, content.Data)
		return chat.MediaContentPart(content.MIMEType, dataURI)
	case content.Data != "":
		return &chat.TextPart{Text: fmt.Sprintf(
			"[%s from %s: %d bytes of base64 data with no MIME type — the content was NOT delivered to you "+
				"and you have not perceived it. Do not describe or quote it.]",
			kind, serverName, len(content.Data))}
	case content.Text != "":
		// A block whose payload is text under a label this build does not know.
		// The words arrived, so they are the content.
		return &chat.TextPart{Text: content.Text}
	default:
		return &chat.TextPart{Text: fmt.Sprintf(
			"[%s from %s: no content]", kind, serverName)}
	}
}

// convertResourceContent converts an embedded resource content part.
func convertResourceContent(content ToolContent, serverName string) chat.ContentPart {
	if content.Resource == nil {
		return &chat.TextPart{Text: fmt.Sprintf(
			"[resource from %s: no content]", serverName)}
	}
	return convertResourceContents(content.Resource, serverName)
}

// convertResourceContents converts a ResourceContents to an AlayaCore ContentPart.
func convertResourceContents(rc *ResourceContents, serverName string) chat.ContentPart {
	switch {
	case rc.Blob != "" && rc.MIMEType != "":
		// Text MIME → decode base64 and return as text.
		if strings.HasPrefix(rc.MIMEType, "text/") {
			if decoded, err := base64.StdEncoding.DecodeString(rc.Blob); err == nil {
				return &chat.TextPart{Text: string(decoded)}
			}
		}
		// A blob over the media ceiling is described rather than attached: it
		// cannot be truncated meaningfully, and as a data URI it would overflow
		// the frame budget (and the model's limit). The same sentence
		// executeMCPTool uses for a top-level block, applied here because an
		// embedded resource bypasses that loop's check.
		if len(rc.Blob) > tools.MaxMediaBytes {
			return &chat.TextPart{Text: tools.MediaOverLimitNote(
				fmt.Sprintf("%s content from %s", rc.MIMEType, serverName),
				int64(len(rc.Blob)), "")}
		}
		// Known media type (image, video, audio, etc.) → data URI.
		dataURI := fmt.Sprintf("data:%s;base64,%s", rc.MIMEType, rc.Blob)
		return chat.MediaContentPart(rc.MIMEType, dataURI)

	case rc.Blob != "":
		// Blob without MIME type.
		return &chat.TextPart{
			Text: fmt.Sprintf("[resource from %s: %s (base64, %d bytes)]",
				serverName, rc.URI, len(rc.Blob)),
		}

	case rc.Text != "":
		// Text content.
		return &chat.TextPart{Text: rc.Text}

	case rc.URI != "":
		// URI reference only.
		return &chat.TextPart{
			Text: fmt.Sprintf("[resource from %s: %s]", serverName, rc.URI),
		}

	default:
		// A resource that carried no blob, no text and no URI has nothing to
		// report but that it was empty.
		return &chat.TextPart{Text: fmt.Sprintf(
			"[resource from %s: no content]", serverName)}
	}
}

// convertResourceLinkContent converts a ResourceLink content to a ContentPart.
// ResourceLink is a reference to a resource without its content inline.
func convertResourceLinkContent(content ToolContent, serverName string) chat.ContentPart {
	if content.URI == "" {
		return &chat.TextPart{Text: fmt.Sprintf(
			"[resource from %s: no content]", serverName)}
	}
	name := content.Name
	if name == "" {
		name = content.URI
	}
	label := fmt.Sprintf("[resource from %s: %s]", serverName, name)
	if content.MIMEType != "" {
		label = fmt.Sprintf("[resource from %s: %s (%s)]", serverName, name, content.MIMEType)
	}
	return &chat.TextPart{
		Text: fmt.Sprintf("%s\nURI: %s", label, content.URI),
	}
}

// newReadResourceTool creates a read_resource tool for a server that
// supports the Resource capability.
func newReadResourceTool(serverName string, manager *Manager) chat.Tool {
	name := injectedToolName(serverName, verbReadResource)
	description := fmt.Sprintf("Read a resource from MCP server %q by URI. "+
		"Call %s first when you do not already know which URIs exist.", serverName, injectedToolName(serverName, verbListResources))
	schema := json.RawMessage(`{"type":"object","properties":{"uri":{"type":"string","description":"Resource URI to read"}},"required":["uri"]}`)

	return chat.NewTool(name, description).
		WithSchema(schema).
		WithExecute(func(ctx context.Context, input json.RawMessage) ([]chat.ContentPart, error) {
			var params struct {
				URI string `json:"uri"`
			}
			if err := json.Unmarshal(input, &params); err != nil {
				return nil, fmt.Errorf("invalid arguments: %w", err)
			}
			return executeReadResource(ctx, manager, serverName, params.URI)
		}).
		Build()
}

// catalogEntries is how many entries one listing shows before it says there are
// more. A catalog is a hint about what exists, and a model reading the two
// hundredth URI is not going to read the two thousandth.
const catalogEntries = 200

// newListResourcesTool creates a list_resources tool for a server that declares
// the Resource capability.
//
// The catalog is a tool call rather than prompt content: what a server exposes
// is data, it is fetched when something needs it, and it then costs one result
// rather than every request for the life of the session. Templates come back with
// it — both answer "what can I read", and a second tool for the second half would
// be a step with no decision in it.
func newListResourcesTool(serverName string, manager *Manager) chat.Tool {
	name := injectedToolName(serverName, verbListResources)
	description := fmt.Sprintf("List the resources and resource templates MCP server %q exposes. "+
		"Call this before %s when you need a resource whose URI you do not know.",
		serverName, injectedToolName(serverName, verbReadResource))

	return chat.NewTool(name, description).
		WithSchema(json.RawMessage(`{"type":"object","properties":{}}`)).
		WithExecute(func(ctx context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return executeListResources(ctx, manager, serverName)
		}).
		Build()
}

// executeListResources renders a server's catalog for the model.
func executeListResources(ctx context.Context, manager *Manager, serverName string) ([]chat.ContentPart, error) {
	callCtx, releaseDeadline, limit := tools.BoundCall(ctx)
	defer releaseDeadline()

	resources, err := manager.ListResources(callCtx, serverName)
	if err != nil {
		return nil, toolTimeoutNote(callCtx, limit, err)
	}
	templates, err := manager.ListResourceTemplates(callCtx, serverName)
	if err != nil {
		// The resources already listed are real; the templates are the rest of
		// the catalog, and losing them is worth a line rather than the answer.
		// The line is where the limit is named when the limit is what lost
		// them, as everywhere else a stop is reported (see toolTimeoutNote).
		return []chat.ContentPart{&chat.TextPart{Text: renderResourceCatalog(resources, nil) +
			fmt.Sprintf("\n\n[templates unavailable: %v]", toolTimeoutNote(callCtx, limit, err))}}, nil
	}
	return []chat.ContentPart{&chat.TextPart{Text: renderResourceCatalog(resources, templates)}}, nil
}

// renderResourceCatalog writes one entry per line, then says how many were left.
func renderResourceCatalog(resources []Resource, templates []ResourceTemplate) string {
	var b strings.Builder
	if len(resources) > 0 {
		b.WriteString(fmt.Sprintf("Resources (%d):", len(resources)))
		for i, r := range resources {
			if i == catalogEntries {
				b.WriteString(fmt.Sprintf("\n… and %d more", len(resources)-i))
				break
			}
			b.WriteString(resourceEntry(r.URI, r.Name, r.Description, r.MIMEType))
		}
	}
	if len(templates) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(fmt.Sprintf("Resource templates (%d) — fill in the template, then read the resulting URI:", len(templates)))
		for i, t := range templates {
			if i == catalogEntries {
				b.WriteString(fmt.Sprintf("\n… and %d more", len(templates)-i))
				break
			}
			b.WriteString(resourceEntry(t.URITemplate, t.Name, t.Description, t.MIMEType))
		}
	}
	if b.Len() == 0 {
		return "This server exposes no resources or resource templates."
	}
	return b.String()
}

// newListPromptsTool creates a list_prompts tool for a server that declares the
// Prompt capability.
func newListPromptsTool(serverName string, manager *Manager) chat.Tool {
	name := injectedToolName(serverName, verbListPrompts)
	description := fmt.Sprintf("List the prompts MCP server %q exposes, with their arguments. "+
		"Call this before %s when you need a prompt whose name you do not know.",
		serverName, injectedToolName(serverName, verbGetPrompt))

	return chat.NewTool(name, description).
		WithSchema(json.RawMessage(`{"type":"object","properties":{}}`)).
		WithExecute(func(ctx context.Context, _ json.RawMessage) ([]chat.ContentPart, error) {
			return executeListPrompts(ctx, manager, serverName)
		}).
		Build()
}

// executeListPrompts renders a server's prompt catalog for the model.
func executeListPrompts(ctx context.Context, manager *Manager, serverName string) ([]chat.ContentPart, error) {
	callCtx, releaseDeadline, limit := tools.BoundCall(ctx)
	defer releaseDeadline()

	prompts, err := manager.ListPrompts(callCtx, serverName)
	if err != nil {
		return nil, toolTimeoutNote(callCtx, limit, err)
	}
	return []chat.ContentPart{&chat.TextPart{Text: renderPromptCatalog(prompts)}}, nil
}

// renderPromptCatalog writes one entry per prompt, then says how many were left.
func renderPromptCatalog(prompts []Prompt) string {
	if len(prompts) == 0 {
		return "This server exposes no prompts."
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("Prompts (%d):", len(prompts)))
	for i, p := range prompts {
		if i == catalogEntries {
			b.WriteString(fmt.Sprintf("\n… and %d more", len(prompts)-i))
			break
		}
		b.WriteString(promptEntry(p))
	}
	return b.String()
}

// resourceEntry renders one resource or template: its identifier, then the name,
// description and MIME type it carries.
func resourceEntry(id, name, description, mimeType string) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("\n- %s", id))
	if name != "" {
		b.WriteString(fmt.Sprintf(" (name: %q", name))
		if description != "" {
			b.WriteString(fmt.Sprintf(", description: %q", description))
		}
		if mimeType != "" {
			b.WriteString(fmt.Sprintf(", mimeType: %q", mimeType))
		}
		b.WriteString(")")
	} else if description != "" {
		b.WriteString(fmt.Sprintf(" (description: %q)", description))
	}
	return b.String()
}

// promptEntry renders one prompt and its arguments.
func promptEntry(p Prompt) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("\n- %s", p.Name))
	if p.Description != "" {
		b.WriteString(fmt.Sprintf(" (description: %q)", p.Description))
	}
	for _, a := range p.Arguments {
		required := ""
		if a.Required {
			required = " (required)"
		}
		b.WriteString(fmt.Sprintf("\n  - %s: %s%s", a.Name, a.Description, required))
	}
	return b.String()
}

// boundMCPTextParts caps the text a catalog-shaped result may put in the
// conversation at maxToolResultText — the same budget executeMCPTool applies to
// a tools/call result. A resource or a prompt is chosen by the remote server
// (and a prompt can carry many messages), and the text is re-sent on every later
// turn, so the server must not be able to decide how much context the read
// costs. The text part that crosses the budget is cut on a rune boundary and
// says so; parts after it are dropped, as they are in executeMCPTool.
func boundMCPTextParts(parts []chat.ContentPart) []chat.ContentPart {
	total := 0
	out := make([]chat.ContentPart, 0, len(parts))
	for _, part := range parts {
		tp, ok := part.(*chat.TextPart)
		if !ok {
			out = append(out, part)
			continue
		}
		remaining := maxToolResultText - total
		if len(tp.Text) > remaining {
			kept := strings.ToValidUTF8(tp.Text[:remaining], "")
			out = append(out, &chat.TextPart{Text: kept + fmt.Sprintf(
				"\n[MCP tool output truncated: %dKB of %dKB shown]", maxToolResultText>>10, (total+len(tp.Text))>>10)})
			break
		}
		total += len(tp.Text)
		out = append(out, part)
	}
	return out
}

// executeReadResource reads a resource and converts the result to content parts.
func executeReadResource(ctx context.Context, manager *Manager, serverName, uri string) ([]chat.ContentPart, error) {
	callCtx, releaseDeadline, limit := tools.BoundCall(ctx)
	defer releaseDeadline()

	result, err := manager.ReadResource(callCtx, serverName, uri)
	if err != nil {
		return nil, toolTimeoutNote(callCtx, limit, err)
	}

	parts := make([]chat.ContentPart, 0, len(result.Contents))
	for _, rc := range result.Contents {
		part := convertResourceContents(&rc, serverName)
		if part != nil {
			parts = append(parts, part)
		}
	}
	return boundMCPTextParts(parts), nil
}

// newGetPromptTool creates a get_prompt tool for a server that supports
// the Prompt capability.
func newGetPromptTool(serverName string, manager *Manager) chat.Tool {
	name := injectedToolName(serverName, verbGetPrompt)
	description := fmt.Sprintf("Get a prompt from MCP server %q by name. "+
		"Prompts are templated message sequences that can be injected into the conversation. "+
		"Call %s first when you do not already know which names exist.", serverName, injectedToolName(serverName, verbListPrompts))
	schema := json.RawMessage(`{
		"type":"object",
		"properties":{
			"name":{"type":"string","description":"Prompt name"},
			"arguments":{"type":"object","description":"Optional template arguments","additionalProperties":{"type":"string"}}
		},
		"required":["name"]
	}`)

	return chat.NewTool(name, description).
		WithSchema(schema).
		WithExecute(func(ctx context.Context, input json.RawMessage) ([]chat.ContentPart, error) {
			var params struct {
				Name      string            `json:"name"`
				Arguments map[string]string `json:"arguments,omitempty"`
			}
			if err := json.Unmarshal(input, &params); err != nil {
				return nil, fmt.Errorf("invalid arguments: %w", err)
			}
			return executeGetPrompt(ctx, manager, serverName, params.Name, params.Arguments)
		}).
		Build()
}

// executeGetPrompt fetches a prompt and converts the messages to content parts.
func executeGetPrompt(ctx context.Context, manager *Manager, serverName, name string, args map[string]string) ([]chat.ContentPart, error) {
	callCtx, releaseDeadline, limit := tools.BoundCall(ctx)
	defer releaseDeadline()

	result, err := manager.GetPrompt(callCtx, serverName, name, args)
	if err != nil {
		return nil, toolTimeoutNote(callCtx, limit, err)
	}

	var parts []chat.ContentPart
	if result.Description != "" {
		parts = append(parts, &chat.TextPart{Text: fmt.Sprintf("[prompt: %s]", result.Description)})
	}
	for _, msg := range result.Messages {
		role := msg.Role
		content := convertToolContent(msg.Content, serverName)
		if content != nil {
			if role == RoleAssistant {
				parts = append(parts, &chat.TextPart{Text: "[assistant]"}, content)
			} else {
				parts = append(parts, &chat.TextPart{Text: "[user]"}, content)
			}
		}
	}
	return boundMCPTextParts(parts), nil
}

// maxSchemaDepth is the maximum allowed nesting depth for an MCP tool's
// inputSchema. This prevents DoS attacks via deeply nested JSON Schema.
const maxSchemaDepth = 20

// sanitizeInputSchema validates and sanitizes an MCP tool's inputSchema
// before passing it to the LLM provider. Returns the original schema
// unchanged if valid, or an error if it violates security constraints.
//
// Security checks:
//   - Root must be a JSON object (not null, array, or primitive).
//   - No external $ref URIs (http/https) — prevents SSRF if the LLM
//     provider attempts to dereference them.
//   - Nesting depth limited to maxSchemaDepth — prevents DoS via
//     deeply nested schemas (anyOf/allOf/oneOf bombs).
func sanitizeInputSchema(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("schema is empty")
	}

	var schema any
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}

	// Root must be an object.
	rootObj, ok := schema.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("root must be a JSON object, got %T", schema)
	}

	// Per MCP spec, inputSchema must have type: "object" at the root.
	typeVal, hasType := rootObj["type"]
	if !hasType {
		return nil, fmt.Errorf("schema must have a 'type' field at the root")
	}
	typeStr, ok := typeVal.(string)
	if !ok || typeStr != "object" {
		return nil, fmt.Errorf("root type must be \"object\", got %T=%v", typeVal, typeVal)
	}

	// Walk the schema tree checking for external $ref and depth.
	if err := walkSchema(rootObj, 0); err != nil {
		return nil, err
	}

	// Schema passes all checks — return it unchanged.
	return raw, nil
}

// walkSchema recursively walks a JSON Schema tree checking for:
//   - External $ref values (http/https)
//   - Nesting depth exceeding maxSchemaDepth
//
// It returns an error if any constraint is violated.
func walkSchema(node map[string]any, depth int) error {
	if depth > maxSchemaDepth {
		return fmt.Errorf("schema nesting exceeds maximum depth of %d", maxSchemaDepth)
	}

	if ref, ok := node["$ref"]; ok {
		refStr, ok := ref.(string)
		if ok && (len(refStr) > 0) {
			if strings.HasPrefix(refStr, "http://") || strings.HasPrefix(refStr, "https://") {
				return fmt.Errorf("external $ref not allowed: %q", refStr)
			}
		}
	}

	// Recurse into all sub-objects and arrays of objects.
	for _, val := range node {
		switch v := val.(type) {
		case map[string]any:
			if err := walkSchema(v, depth+1); err != nil {
				return err
			}
		case []any:
			for _, item := range v {
				if itemObj, ok := item.(map[string]any); ok {
					if err := walkSchema(itemObj, depth+1); err != nil {
						return err
					}
				}
			}
		}
	}

	return nil
}
