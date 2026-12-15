#!/usr/bin/env bash
#
# model_conf_upgrade_v22.sh — rewrite a v21-era model.conf to the v22 vocabulary.
#
# Usage:
#   ./misc/model_conf_upgrade_v22.sh [file.conf ...]
#
# With no arguments it upgrades ~/.alayacore/model.conf.
#
# v22 renamed two things in this file, and the core carries no compatibility
# layer for either: a config that still speaks the old vocabulary names a
# protocol the factory does not dispatch on, and a block whose key is
# `model_name` is missing the one required field it now has.
#
#   1. protocol_type values. They name a wire, and the old words named a vendor:
#        openai    → openai-chat-completions
#        anthropic → anthropic-messages
#   2. the key `model_name` → `model_id`. A block already had a `name` (the label
#      a user reads); the other one was the identifier the endpoint resolves,
#      which is what `id` says.
#
# Nothing else in the file is read or rewritten — not another line, not a
# comment, and not the quoting style: a value that was quoted stays quoted. The
# rewrite goes through a temp file in the same directory, so a crash leaves
# either the old file or the new one, and it keeps the file's own permissions
# (a model.conf holds API keys). Running it twice is a no-op: a value already new
# does not match, and a block with no `model_name` line has nothing to rename.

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

# The two rewrites are anchored to the whole line — a key, a colon, one value —
# so a protocol name that appears in a URL or in a label is out of reach.
rewrite() {
	sed -E \
		-e 's|^(protocol_type[[:space:]]*:[[:space:]]*)"openai"([[:space:]]*)$|\1"openai-chat-completions"\2|' \
		-e 's|^(protocol_type[[:space:]]*:[[:space:]]*)openai([[:space:]]*)$|\1openai-chat-completions\2|' \
		-e "s|^(protocol_type[[:space:]]*:[[:space:]]*)'openai'([[:space:]]*)\$|\\1'openai-chat-completions'\\2|" \
		-e 's|^(protocol_type[[:space:]]*:[[:space:]]*)"anthropic"([[:space:]]*)$|\1"anthropic-messages"\2|' \
		-e 's|^(protocol_type[[:space:]]*:[[:space:]]*)anthropic([[:space:]]*)$|\1anthropic-messages\2|' \
		-e "s|^(protocol_type[[:space:]]*:[[:space:]]*)'anthropic'([[:space:]]*)\$|\\1'anthropic-messages'\\2|" \
		-e 's|^model_name([[:space:]]*:)|model_id\1|' \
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
