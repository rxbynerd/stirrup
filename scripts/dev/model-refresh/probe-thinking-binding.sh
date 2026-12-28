#!/usr/bin/env bash
# probe-thinking-binding.sh — probes what a Claude model does when a
# thinking block is replayed after the history before it changes, for a
# model refresh (docs/model-refresh.md).
#
# Usage: ANTHROPIC_API_KEY=... probe-thinking-binding.sh <model>
#
# One tool turn produces a thinking block. The same history is then
# replayed unchanged, with the system prompt changed, with the first user
# message edited, and with a deferred tool un-deferred, printing the HTTP
# status and the error message or stop reason of each. Every request asks
# for a prefix mismatch to be an error, so the check applies whether or
# not the account enforces it by default. Exits 1 without replaying when
# no thinking block comes back beside a tool call. The model must support
# adaptive thinking and tool search. The key is passed to curl through a
# header file descriptor, so it never appears in the process list, and is
# never printed.

set -euo pipefail

model="${1:?usage: probe-thinking-binding.sh <model>}"
: "${ANTHROPIC_API_KEY:?ANTHROPIC_API_KEY must be set}"
command -v jq >/dev/null 2>&1 || { echo "jq is required" >&2; exit 1; }

out="$(mktemp)"
trap 'rm -f "$out"' EXIT
code=""

send() {
    code=$(curl -sS -o "$out" -w '%{http_code}' https://api.anthropic.com/v1/messages \
        -H @<(printf 'x-api-key: %s\n' "$ANTHROPIC_API_KEY") \
        -H 'anthropic-version: 2023-06-01' \
        -H 'anthropic-beta: thinking-binding-controls-2026-08-01' \
        -H 'content-type: application/json' -d "$1")
}

report() {
    local detail
    detail=$(jq -r '.error.message? // "stop=\(.stop_reason) blocks=\([.content[]?.type] | join(","))"' "$out" 2>/dev/null) ||
        detail=$(head -c 200 "$out")
    printf '%s\t%s\t%s\t%s\n' "$model" "$1" "$code" "$detail"
}

base=$(jq -nc --arg model "$model" '
    {type: "object", properties: {path: {type: "string"}}, required: ["path"]} as $path |
    {
        model: $model,
        max_tokens: 8000,
        system: "You are a careful coding agent working in a repository.",
        thinking: {type: "adaptive", block_binding: {prefix_mismatch_behavior: "error"}},
        output_config: {effort: "high"},
        tools: [
            {type: "tool_search_tool_bm25_20251119", name: "tool_search_tool_bm25"},
            {name: "read_file", description: "Read a file from the workspace.", input_schema: $path},
            {name: "stat_file", description: "Show the size and mode of a file.", input_schema: $path, defer_loading: true}
        ],
        messages: [{role: "user", content: "Work out carefully which of 7919, 7917 and 7927 are prime, then read the file named after the smallest prime (for example 11.txt) with read_file."}]
    }')

attempts=3
for attempt in $(seq 1 "$attempts"); do
    send "$base"
    if [ "$code" != 200 ]; then
        report turn1
        exit 1
    fi
    if jq -e 'any(.content[]; .type == "thinking" or .type == "redacted_thinking") and any(.content[]; .type == "tool_use")' "$out" >/dev/null; then
        break
    fi
    if [ "$attempt" -eq "$attempts" ]; then
        printf '%s\t%s\t%s\t%s\n' "$model" turn1 "$code" "no thinking block came back beside a tool call in $attempts attempts; replays skipped"
        exit 1
    fi
done
report turn1

history=$(jq -c --slurpfile r "$out" '
    .messages += [
        {role: "assistant", content: $r[0].content},
        {role: "user", content: [$r[0].content[] | select(.type == "tool_use") | {type: "tool_result", tool_use_id: .id, content: "ok"}]}
    ]' <<<"$base")

replay() {
    send "$(jq -c "$2" <<<"$history")"
    report "$1"
}

replay unchanged '.'
replay system-changed '.system += " Today is Monday."'
replay old-message-edited '.messages[0].content = "Read the file named after the smallest prime."'
replay tool-undeferred 'del(.tools[] | select(.name == "stat_file") | .defer_loading)'
