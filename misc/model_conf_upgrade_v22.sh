#!/usr/bin/env bash
#
# model_conf_upgrade_v22.sh — rewrite a v21-era model.conf to the v22 vocabulary.
#
# Usage:
#   ./misc/model_conf_upgrade_v22.sh [file.conf ...]
#
# With no arguments it upgrades ~/.alayacore/model.conf.
#
# v22 moved three things in this file, and the core carries no compatibility
# layer for any of them: a config that still speaks the old vocabulary names a
# protocol the factory does not dispatch on, a block whose key is `model_name`
# is missing the one required field it now has, and a key spelled with an
# underscore is a key this build does not read as anything but unknown.
#
#   1. protocol_type values. They name a wire, and the old words named a vendor:
#        openai    → openai-chat-completions
#        anthropic → anthropic-messages
#   2. the key `model_name` → `model-id` (it was `model_id` for a while, and the
#      underscore spelling is v21's like every other key below). A block already
#      had a `name` (the label a user reads); the other one was the identifier
#      the endpoint resolves, which is what `id` says.
#   3. every key this file may hold is spelled with hyphens, not underscores:
#      protocol_type → protocol-type, base_url → base-url, api_key → api-key,
#      model_id → model-id, context_limit → context-limit, max_tokens →
#      max-tokens, reasoning_0/1/2 → reasoning-0/1/2, reasoning_field →
#      reasoning-field, serial_tool_calls → serial-tool-calls, input_modalities →
#      input-modalities.
#
# Nothing else in the file is read or rewritten — not another line, not a
# comment, and not the quoting style: a value that was quoted stays quoted. The
# rewrite goes through a temp file in the same directory, so a crash leaves
# either the old file or the new one, and it keeps the file's own permissions
# (a model.conf holds API keys). Running it twice is a no-op: a value already new
# does not match, and a key already renamed does not either.

set -euo pipefail

default_conf="$HOME/.alayacore/model.conf"

files=("$@")
if [ "${#files[@]}" -eq 0 ]; then
	files=("$default_conf")
fi

tmp_files=()
cleanup() {
	local t
	for t in "${tmp_files[@]:-}"; do
		rm -f -- "$t"
	done
}
trap cleanup EXIT INT TERM

# Every rewrite is anchored to the whole line — a key, a colon, one value — so a
# protocol name that appears in a URL or in a label is out of reach. The key
# rewrites come first, and the value rewrites are spelled against the key as it
# is by then (`protocol-type`), which is what makes a second run a no-op.
rewrite() {
	sed -E \
		-e 's|^protocol_type([[:space:]]*:)|protocol-type\1|' \
		-e 's|^base_url([[:space:]]*:)|base-url\1|' \
		-e 's|^api_key([[:space:]]*:)|api-key\1|' \
		-e 's|^model_id([[:space:]]*:)|model-id\1|' \
		-e 's|^model_name([[:space:]]*:)|model-id\1|' \
		-e 's|^context_limit([[:space:]]*:)|context-limit\1|' \
		-e 's|^max_tokens([[:space:]]*:)|max-tokens\1|' \
		-e 's|^reasoning_([012])([[:space:]]*:)|reasoning-\1\2|' \
		-e 's|^reasoning_field([[:space:]]*:)|reasoning-field\1|' \
		-e 's|^serial_tool_calls([[:space:]]*:)|serial-tool-calls\1|' \
		-e 's|^input_modalities([[:space:]]*:)|input-modalities\1|' \
		-e 's|^(protocol-type[[:space:]]*:[[:space:]]*)"openai"([[:space:]]*)$|\1"openai-chat-completions"\2|' \
		-e 's|^(protocol-type[[:space:]]*:[[:space:]]*)openai([[:space:]]*)$|\1openai-chat-completions\2|' \
		-e "s|^(protocol-type[[:space:]]*:[[:space:]]*)'openai'([[:space:]]*)\$|\\1'openai-chat-completions'\\2|" \
		-e 's|^(protocol-type[[:space:]]*:[[:space:]]*)"anthropic"([[:space:]]*)$|\1"anthropic-messages"\2|' \
		-e 's|^(protocol-type[[:space:]]*:[[:space:]]*)anthropic([[:space:]]*)$|\1anthropic-messages\2|' \
		-e "s|^(protocol-type[[:space:]]*:[[:space:]]*)'anthropic'([[:space:]]*)\$|\\1'anthropic-messages'\\2|" \
		-- "$1"
}

for file in "${files[@]}"; do
	if [ ! -f "$file" ]; then
		printf 'skipping %s: no such file\n' "$file" >&2
		continue
	fi

	tmp=$(mktemp "$(dirname -- "$file")/.model-conf-upgrade-XXXXXX")
	tmp_files+=("$tmp")
	rewrite "$file" >"$tmp"
	chmod --reference="$file" -- "$tmp" 2>/dev/null || true

	if cmp -s -- "$file" "$tmp"; then
		printf '%s: already v22 vocabulary\n' "$file"
		rm -f -- "$tmp"
		continue
	fi

	mv -- "$tmp" "$file"
	printf '%s: upgraded to the v22 vocabulary\n' "$file"
done
