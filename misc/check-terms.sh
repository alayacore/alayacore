#!/usr/bin/env bash
#
# check-terms.sh — assert the tree names one concept one way
#
# Usage:
#   ./misc/check-terms.sh
#   make check-terms
#
# The vocabulary is defined in docs/vocabulary.md. Every rule below is the
# mechanical half of a rule written there: a name that page retires, and a word
# it confines to the file that owns it. Each is exact — a hit is a name that
# must not exist, with nothing for a reviewer to argue about — and the file
# list is the page's own rule, not an allowlist of exceptions to it.
#
# Scope, matching check-docs.sh: this cannot tell you a *new* synonym has
# appeared. "Any two words might mean the same thing" is not decidable; the
# page and review are where a new concept gets its name.

set -u
cd "$(dirname "$0")/.."

fails=0
report() {
	[ -n "$1" ] && { printf '%s\n' "$1"; printf '  ^ %s\n' "$2"; fails=$((fails + 1)); }
}

pkg='internal/adapters/terminal'

# ── 1. Names retired by docs/vocabulary.md ─────────────────────────────────
# collapsed/expanded → folded/unfolded; the two floating "windows" → overlays;
# windowWidth/Height and WindowSizeMsg → the screen's; the three meanings of
# "cursor" → caret, windowCursor, screenCursor; the four meanings of "input" →
# prompt box, keys, session pipe, toolInput; handleSystemMsg → the frame it
# parses.
retired='\bcollaps'
retired="$retired"'|\b(Collapsed|BuildCollapsed|collapsedSummary|collapsedRow|CollapsedLabelWidth)\b'
retired="$retired"'|\b(buildExpandHeader|expandTitle|expandedCursor|Expanded|expanded)\b'
retired="$retired"'|\b(HelpWindow|AttachmentWindow|helpWindow|attachmentWindow)\b'
retired="$retired"'|\b(WindowSizeMsg|SetWindowWidth|handleWindowSize|windowWidth|windowHeight)\b'
retired="$retired"'|\b(InputParser|streamInput|readInput|pauseInput|stopInput|resumeInput|newInput|inputSource)\b'
retired="$retired"'|\b(focusInput|handleInputKeys|focusInputWithValueMsg)\b'
retired="$retired"'|\b(handleSystemMsg)\b'
retired="$retired"'|\b(CursorCell|CursorEnd|CursorPos|WithCursorPos|ensureCursorVisible|cursorCell)\b'
retired="$retired"'|\b(newCursor|cursorsEqual|lastCursor|sameCursor)\b'
retired="$retired"'|\b(ValidateCursor|ClampCursor|EnsureCursorVisible|setCursor|clearCursor|anchorCursorWindow)\b'
retired="$retired"'|\b(ScrollCursorToTop|WithCursorToLastWindow|GetCursorWindowContent|GetCursorWindowHistoryID)\b'
hits=$(grep -rnE "$retired" --include=*.go "$pkg" 2>/dev/null)
report "$hits" 'a name retired by docs/vocabulary.md — use its replacement'

# ── 1b. …and the page's prose retirements, where nothing reads a comment ────
# docs/vocabulary.md names the document the display shows the *transcript* and
# retires "scrollback" for it. Only that half of the pair is checked: "content
# area" is retired too but has a second, legitimate sense (a window's padded
# rows), and a word grep cannot tell from a claim is not one this script gets to
# report. Six mentions outlived the page, in Go comments and in prose, because
# nothing here read either — the page is a list, and a list is read by people.
hits=$(grep -rnE '\bscrollback' --include=*.go --include=*.md . 2>/dev/null |
	grep -v '^\./misc/' | grep -v '^\./docs/vocabulary\.md:')
report "$hits" 'the document the display shows is the transcript'

# ── 2. New declarations of the owned words, outside the files that own them ─
# the screen package (screen/) owns the terminal's cursor,
# display.go/window.go/window_buffer.go the window cursor, and
# input_field.go/prompt_input.go the caret.
# A *declaration* somewhere else is the failure this catches — prose is out of
# reach of a grep, which is why this class is declarations only.
decls=$(grep -rnE '^[[:space:]]*(cursor|caret)[[:space:]]+[*\[]?[A-Za-z]|\)[[:space:]]+(cursor|caret)\(' \
	--include=*.go "$pkg" 2>/dev/null)
hits=$(printf '%s\n' "$decls" |
	grep -vE '^'"$pkg"'/(display|window|window_buffer|input_field|prompt_input)\.go:' |
	grep -vE '^'"$pkg"'/screen/[a-z0-9_]*\.go:' |
	grep -vE '^'"$pkg"'/[a-z0-9_]*_test\.go:' |
	grep -v '^$')
report "$hits" 'a declaration using a word another file owns — say windowCursor, caret or screenCursor'

# ── 3. The retired word for "a run" ─────────────────────────────────────────
# A run is a task; what used to be spelled "turn" is task plus promptKind.
# The verb and the idioms ("turn it off", "turn a request into", "in turn",
# "turns out") are English, not the term, so only the noun signatures are
# banned — an article before it, a possessive, the compounds, and the phrase
# tails no verb would take. `pause_turn`/`end_turn` are Anthropic's field
# names and do not match.
#
# this and that are not in the article list, and the reason is a false positive
# that cost real time: both double as pronouns, so "the recover that turns a bug
# into the step's error" — where turns is a verb and that its subject — read as
# the noun. Nothing in the tree says "that turn" or "this turn" as a noun, and
# the tail branch below still catches them whenever a verb follows, which is the
# shape a noun phrase takes. The remaining entries are determiners that cannot
# head a verb phrase, so they stay.
turnnoun='\b(mid|multi|per|three|two)-turn\b|\b(assistant|user) turns?\b|\buserTurn\b|\bturn'"'"'s\b|\b(the|a|an|next|each|per|one|any|every|same|previous|new|own|first|last|whole|single|both|its) turns?\b|\bturns? (ended|never|boundary|is|was|starts|has|already|splices|spliced|takes|whose)\b'
hits=$(grep -rnE "$turnnoun" --include=*.go --include=*.md . 2>/dev/null)
report "$hits" 'a run is a task — say the kind (userPrompt/summarizeCall) when it matters'

# ── 3b. Docs, for the states whose two names this page settles ──────────────
hits=$(grep -rniE '\bcollaps' docs/tui.md docs/internal/virtual-rendering-performance.md 2>/dev/null)
report "$hits" 'the folded state is folded/unfolded'

hits=$(grep -rnE '\b(expanded|Expanded)\b' docs/tui.md docs/internal/virtual-rendering-performance.md 2>/dev/null)
report "$hits" 'the folded state is folded/unfolded'

# ── 4. A usage line is rendered, not spelled ───────────────────────────────
# commands.Defs owns a command's argument shape and commands.UsageLine renders
# it; a handler that wrote its own "usage: :name <args>" drifted from the table
# (:tool-confirm <id> against a <call-id>; the v19-removed :model_sync spelled
# <json> where the vocabulary said <content>).
# The renderer itself lives in internal/commands and is the one allowed spelling.
hits=$(grep -rn '"usage: :' --include=*.go internal/session internal/adapters 2>/dev/null)
report "$hits" 'a usage line spelled in a handler — render it with commands.UsageLine'

# ── 4b. …and the same line in prose ─────────────────────────────────────────
# The scan above reads Go. The two words it names are also the two a doc gets
# wrong, and a doc is what a user acts on: `:tool-confirm <id>` stood in three
# pages while the wire said call-id, and the adapter that read the frame agreed
# with the pages rather than with the protocol. `<id>` is legitimate for the one
# argument commands.Defs spells that way (:model-set's numeric id), so the rule
# is the pair of commands whose argument is a call-id, not the placeholder
# alone.
hits=$(grep -rnE ':(tool-confirm|tool-decline) <id>' \
	--include=*.md docs adapter-guide README.md README.zh-CN.md 2>/dev/null)
report "$hits" 'a tool call is <call-id>'

# ── 5. Wire values that have a name ────────────────────────────────────────
# A status or state string means one thing because it is written once, in
# protocol: the producer returns the constant and the adapter compares it. A
# literal comparison in an adapter is a second home for the same word, and the
# copy the producer changes is the one nobody sees. Exact quoted values only —
# a message that merely contains the word ("connecting %q") is not a comparison.
#
# The session's two phases before ready are not on the list: they never ride the
# wire, which SessionState.String says, so there is no constant for an adapter to
# reach for and no rule here to break.
wires='"(ready|closed|connecting|connected|failed|auth-required|auth-running|done|queued|delivered|dropped|refused|canceled)"'
hits=$(grep -rnE "$wires" --include=*.go internal/adapters 2>/dev/null |
	grep -vE '_test\.go:' | grep -vE ':[0-9]+:[[:space:]]*//')
report "$hits" 'a wire value spelled as a literal in an adapter — use the protocol constant'

# ── 5b. …and where the value is produced ───────────────────────────────────
# The rule is not about adapters; it is about any code that names a wire value.
# Five literals lived in the session and the MCP client — one of them a `case`
# for a value that never reaches the wire — because this scan stopped at
# internal/adapters. Only a *use* matches here (a case label, a comparison, a
# field or map value): a definition is where the literal belongs, so
# `InitCanceled = "canceled"` passes and `case "canceled"` does not.
wire_use="(case[[:space:]]+|==[[:space:]]*|!=[[:space:]]*|:[[:space:]]*)"$wires
hits=$(grep -rnE "$wire_use" --include=*.go internal/session internal/mcp 2>/dev/null |
	grep -vE '_test\.go:' | grep -vE ':[0-9]+:[[:space:]]*//')
report "$hits" 'a wire value spelled as a literal outside an adapter — use the constant'

# ── 6. Retired file names ──────────────────────────────────────────────────
# A rename in the vocabulary pass (0d1134ce) moved program_input*.go to
# program_keys*.go, attachment_window.go to attachment_overlay.go and
# help_window.go to help_overlay.go, and left 39 mentions of the old names in
# comments and docs — the files they named no longer existed, and nothing
# noticed, because a comment is not a link. check-docs.sh cannot see these
# (`internal/adapters/terminal`'s own comments are not prose), so the names are
# retired here, and the next rename adds its old name to this list.
#
# The bare verb is on the list too — read.go, edit.go, write.go, search.go —
# because a comment that drops the suffix names a file that never existed under
# either spelling, which is what three citations in internal/atomicfile wrote.
# shell.go is deliberately absent: internal/tools/shell/shell.go is a file that
# exists, so the word there would be a false positive.
retired_files='\b(program_input[a-z_]*\.go|attachment_window\.go|help_window\.go|cursor_probe_test\.go|read_file[a-z_]*\.go|edit_file[a-z_]*\.go|write_file[a-z_]*\.go|execute_command[a-z_]*\.go|search_content[a-z_]*\.go|search_tool[a-z_]*\.go|read\.go|edit\.go|write\.go|search\.go)\b'
hits=$(grep -rnE "$retired_files" --include=*.go . 2>/dev/null | grep -v '^\./misc/')
report "$hits" 'a file name that no longer exists — say what it is called now'

# ── 7. Retired CO error codes ──────────────────────────────────────────────
# Protocol v17 replaced twenty codes with eighteen, in five classes named by what
# a caller can do about them. docs/commands.md's table is checked against
# protocol.CmdErrorCodes by TestCommandsDocErrorCodesMatchTheProtocol; this is the
# copy that test cannot see — a literal in Go, and a name in prose anywhere else.
# `ERROR` is left out: it is also part of the UI label of the error window (the
# `SYS ERROR` row), so a word grep cannot tell the code from the label. The list's
# UNCLASSIFIED is the retired code, not what replaced it: the successor is
# protocol.ErrCodeInternalUnclassified, `internal-unclassified` since v22, which
# this uppercase list does not match and should not.
old_codes='INVALID_ARGS|UNKNOWN_COMMAND|NOT_FOUND|MODEL_NOT_FOUND|INVALID_STATE|NOT_CONFIGURED|MODEL_VALIDATION|MODEL_ERROR|UNAVAILABLE|BUSY|SHUTTING_DOWN|MCP_NOT_READY|NOT_IN_PROGRESS|NOTHING_TO_CANCEL|LOAD_FAILED|THEME_ERROR|IO_ERROR|PERSIST_FAILED|NOT_INITIALIZED|UNCLASSIFIED|BAD_FRAME'
hits=$(grep -rnE "\"($old_codes)\"" --include=*.go . 2>/dev/null | grep -v '^\./misc/')
report "$hits" 'a retired CO error code spelled as a literal — use protocol.ErrCode*'
hits=$(grep -rnE "\b($old_codes)\b" --include=*.md docs adapter-guide README.md README.zh-CN.md 2>/dev/null)
report "$hits" 'a retired CO error code in prose — docs/commands.md has the table'

# ── 8. Retired command names ───────────────────────────────────────────────
# Protocol v20 renamed :mcp_confirm to :mcp-authorize: the command carries the
# authorization code the browser produced, and "confirm" in this vocabulary
# already means answering a pending tool call (:tool-confirm). Protocol v21
# renamed :video_config to :video-config-set, matching the other setters.
# Nothing should spell either old name — a literal sends a command the core
# answers with request-unknown-command, and a comment teaches a name the wire
# no longer has. The colon form is matched because that is how a command is
# invoked; a bare snake_case `video_config` is 8c's.
# docs/message-versions.md is exempt because its version history is where a retired
# name belongs: it is the record of the rename, not a reader's instruction.
retired_cmds='\bmcp_confirm\b|:video_config\b'
hits=$(grep -rnE "$retired_cmds" --include=*.go . 2>/dev/null | grep -v '^\./misc/')
report "$hits" 'a command name retired by protocol v20/v21 — say :mcp-authorize or :video-config-set'
hits=$(grep -rnE "$retired_cmds" --include=*.md docs adapter-guide README.md README.zh-CN.md 2>/dev/null |
	grep -v '^docs/message-versions.md:')
report "$hits" 'a command name retired by protocol v20/v21 — say :mcp-authorize or :video-config-set'

# ── 8b. Retired SM type literals ───────────────────────────────────────────
# Protocol v21 renamed two SM types: notify is notice, and tool_confirm is
# tool-confirm-request (the request; a tool-confirm *command* answers it). The
# old spellings are matched as the envelope literal, the only shape they could
# take on the wire — the bare words stay in English prose and in the MCP
# notification API.
retired_sm='"type":"notify"|"type":"tool_confirm"'
hits=$(grep -rnE "$retired_sm" --include=*.go --include=*.md --include=*.txt . 2>/dev/null | grep -v '^\./misc/' | grep -v '^docs/message-versions.md:')
report "$hits" 'a retired SM type literal from protocol v21 — say notice or tool-confirm-request'

# ── 8c. v22 retirements: the names this generation respelled ───────────────
# v22 moved every name this project invents to kebab-case — the config keys, the
# fields of the frames and command payloads, the value vocabularies, the tool
# names and their arguments (docs/message-versions.md). The
# old snake_case spelling is a name this build does not read: a key spelled
# `protocol_type` is an unknown key, a field spelled `call_id` is one no decoder
# here has. Matched as a quoted Go literal only, and outside tests — the names
# appear legitimately in prose (message-versions.md is the record of the rename), in
# misc/, and in the doc tables the Go tests compare to the declarations.
retired_v22='"(protocol_type|base_url|api_key|model_id|context_limit|reasoning_field|input_modalities|active_model|active_theme|message_version|context_tokens|created_at|updated_at|reasoning_[012]|active_id|active_name|core_version|in_progress|current_step|max_steps|command_id|step_tps|ttft_ms|history_id|model_list|theme_list|video_config|tool_confirm_request|auth_required|auth_running|keep_steering|read_file|edit_file|write_file|execute_command|search_content|start_line|num_lines|max_lines|ignore_case|old_string|new_string|file_type|model_set|model_load|theme_set|reasoning_level_set|video_config_set|mcp_authorize|mcp_decline|mcp_skip|tool_confirm|tool_decline)"'
hits=$(grep -rnE "$retired_v22" --include=*.go . 2>/dev/null |
	grep -v '^\./misc/' | grep -v '_test\.go:' | grep -vE ':[0-9]+:[[:space:]]*//')
report "$hits" 'a v22-retired snake_case spelling in a Go literal — the kebab-case name is the one this build reads'

# ── 8d. v24 retirements: the five built-in tools renamed ───────────────────
# v24 shortened the five built-in tools to read, edit, write, shell and search
# (docs/message-versions.md). A Go literal spelling an old
# name is a --builtin-tools or --tool-confirm value that answers to nothing, or
# a prompt naming a tool the list does not hold; a doc spelling one is a reader
# acting on a name this build does not answer. docs/message-versions.md is exempt —
# its version history is where a retired name belongs — and misc/ is this list.
retired_v24='(read-file|edit-file|write-file|execute-command|search-content)'
hits=$(grep -rnE "$retired_v24" --include=*.go --include=*.md --include=*.txt . 2>/dev/null |
	grep -v '^\./misc/' | grep -v '^\./docs/message-versions\.md:')
report "$hits" 'a built-in tool name retired by protocol v24 — say read, edit, write or shell'

# ── 8e. v25 retirements: the search tool is gone ───────────────────────────
# v25 removed the search tool (docs/message-versions.md):
# code search is rg through the shell now, and the tool's names, its file and
# its temp prefix went with it. The word "search" is English and stays
# everywhere — a help hint says it too — so the name is retired in the shapes
# it took, not as a word.
retired_v25='\b(SearchInput|NewSearchTool|executeSearch|executeSearchStreaming|SearchHandler|searchScopeNote|buildSearchArgs|runSearch|formatSearchResult|searchResult|searchDir|searchPath)\b'
hits=$(grep -rnE "$retired_v25" --include=*.go . 2>/dev/null | grep -v '^\./misc/')
report "$hits" 'a name retired by protocol v25 — the search tool is gone: code search is rg through the shell'

retired_v25_tmp='search-\*\.txt'
hits=$(grep -rnE "$retired_v25_tmp" --include=*.go --include=*.md --include=*.txt . 2>/dev/null |
	grep -v '^\./misc/' | grep -v '^\./docs/message-versions\.md:')
report "$hits" 'the search tool is gone — a large search is the shell cap and cmd-*.txt now'

# ── 8f. The video-config SM type ───────────────────────────────────────────
# The session's video default has one writer (:video-config-set, sent by the
# adapter that would have received the frame) and no reader in any adapter: a
# video carries its own fps/res, and the command's CO result reports the value
# already. The frame was an echo, so the type is gone — matched as the envelope
# literal, the only shape it could take on the wire. No protocol version bump:
# no tag, state, payload or command changes shape, and the value the frame
# carried was one the adapter had just set itself.
retired_video_sm='"type":"video-config"'
hits=$(grep -rnE "$retired_video_sm" --include=*.go --include=*.md --include=*.txt . 2>/dev/null | grep -v '^\./misc/')
report "$hits" 'the video-config SM is gone — :video-config-set answers with a CO result'

# ── 9. The retired --command-timeout flag ──────────────────────────────────
# The flag is --tool-timeout: the limit bounds every tool call, and a name that
# says "command" promised a scope the flag never had — MCP calls were the
# clearest case of it, being waited on for as long as the session lives however
# the flag was set. The Go field that carried it went with the rename, so a
# comment or a doc spelling the old name sends a reader to a flag this build
# refuses at startup.
retired_flag='command-timeout|CommandTimeout'
# -e, not a bare pattern: one beginning with "--" is read as an option, grep
# refuses it, and a refused grep looks exactly like a clean tree. And no
# \b: the stale shape that got past a word-boundary version once was a test
# named TestParseCommandTimeoutFlag, where the retired name has a letter on
# each side and so is not a word.
hits=$(grep -rnE -e "$retired_flag" --include=*.go --include=*.md --include=*.sh . 2>/dev/null | grep -v '^\./misc/')
report "$hits" 'the flag is --tool-timeout — it bounds every tool call, not only the shell'

# ── 10. One spelling for English, everywhere ───────────────────────────────
# The British form of each pair; the American one is the tree's. Two deliberate
# absences. "cancelled" is an MCP spec method name (internal/mcp/types.go
# carries the same exemption for misspell). And "analyses" is the plural of
# "analysis" in both dialects, so the analyse family is matched as whole words
# rather than by stem. Scripts are scanned as well — a comment is prose wherever
# it lives — except this file, which is made of the list.
hits=$(grep -rniE '\b(behaviour|colour|honour|favour|labour|neighbour|defence|offence|licence|centre|metre|litre|organis|recognis|normalis|initialis|serialis|summaris|optimis|prioritis|minimis|maximis|customis|specialis|visualis|catalogue|dialogue|grey|judgement|whilst|amongst)[a-z]*\b|\b(analyse|analysed|analysing|labelled|labelling|modelled|modelling|travelled|travelling|fulfilment|enrolment|ageing|learnt|spelt)\b' \
	--include=*.go --include=*.md --include=*.sh . 2>/dev/null | grep -v '^\./misc/check-terms.sh:')
report "$hits" 'American spelling: behavior, honor, color, analyze, judgment'

# ── 11. A stop is one sentence ─────────────────────────────────────────────
# docs/vocabulary.md#a-stop-in-words fixes the shape a stopped call's result
# takes: sentence-case, no terminal period, no subject, a limit rendered once
# as "(30s)", and a sentence that names a person only where the caller attested
# one. What is below is the set of spellings that rule retired — a header that
# set a sentence in title case and ended it with a period, a limit spelled
# "(limit 30s)" beside shell's "(30s)", a cancel that wrapped the context's own
# words around its sentinel, a bracketed note that capitalized its first word.
# Each is one fact stated a second way, and a second way is how a stop comes to
# have several sentences for a reader to tell apart.
#
# It is a list of retired spellings, not a test of the rule, and the difference
# matters: a *new* spelling of a stop is invisible here. "[Line 5 is longer…"
# is not in the list because "[Line " also matches a Markdown link label, and a
# pattern that fires on prose is a pattern that gets exempted. The page and
# review are where a new one gets caught.
retired_stops='"Exit Code: "|"Command canceled\."|"Command timed out\."|"tool call did not complete"|"Tool execution denied|"\(limit %s\)"|\[Lines 1-|\[Warning:'
hits=$(grep -rnE "$retired_stops" --include=*.go --include=*.md --include=*.txt . 2>/dev/null | grep -v '^\./misc/')
report "$hits" 'a stop is one sentence — docs/vocabulary.md#a-stop-in-words fixes its shape'

# ── 12. A bracketed line is lower-case ─────────────────────────────────────
# docs/vocabulary.md#a-stop-in-words fixes the shape: the bracket marks a line
# as AlayaCore's rather than the payload's — which is what lets a truncation
# marker sit at the end of a line of a file, or a note follow a command's
# output — and its content is lower-case without exception, whether it states
# something or names a field.
#
# The check is the shape of the violation rather than a list of the strings that
# used to be here: a Go string literal opening with a quote, a bracket, a
# capital and then a lower-case letter. "[DONE]" is not matched (no lower-case
# after the capital) and neither is an escape sequence, so the pattern is exact
# about what it looks for.
#
# Tests and examples are out of reach and deliberately so: they bracket their own
# output — a stderr rendering of a command result, an example's "[Thinking]"
# marker — and none of it reaches a model. Prose is out of reach too: a doc
# quoting a retired spelling is invisible to a grep for a Go literal, which is
# why the retired list above exists.
bracket_case='"\[[A-Z][a-z]'
hits=$(grep -rnE "$bracket_case" --include=*.go . 2>/dev/null | grep -v '_test\.go:' | grep -v '^\./misc/')
report "$hits" 'a bracketed line is lower-case — docs/vocabulary.md#a-stop-in-words'

if [ "$fails" -gt 0 ]; then
	printf '\n%d term violation(s). docs/vocabulary.md says what each name is.\n' "$fails" >&2
	exit 1
fi
printf 'one name per concept: retired names absent, owned words confined, one spelling.\n'
