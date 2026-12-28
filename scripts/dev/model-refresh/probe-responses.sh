#!/usr/bin/env bash
# probe-responses.sh — probes of a model on an OpenAI Responses endpoint
# for a model refresh (docs/model-refresh.md).
#
# Usage: API_KEY=... BASE_URL=https://api.openai.com/v1 probe-responses.sh <model> [effort ...]
#
# Prints one line per probe: the HTTP status, then the error message or
# the response status, output item types and reasoning tokens. Probes:
# the default effort, temperature, each effort level (default: none
# minimal low medium high xhigh max), forced tool_choice by "required"
# and by name, a strict tool with encrypted reasoning, structured output,
# and the first turn of hosted tool search. The two cache probes each run
# a tool call over two turns with a long system prompt, sent as
# instructions or as a developer message, and print the cached input
# tokens of turn 2. The key is passed to curl through a header file
# descriptor, so it never appears in the process list, and is never
# printed.

# jq filters are single-quoted on purpose.
# shellcheck disable=SC2016
set -euo pipefail

model="${1:?usage: probe-responses.sh <model> [effort ...]}"
shift
efforts=("$@")
[ "${#efforts[@]}" -gt 0 ] || efforts=(none minimal low medium high xhigh max)
: "${API_KEY:?API_KEY must be set}"
: "${BASE_URL:?BASE_URL must be set, e.g. https://api.openai.com/v1}"
command -v jq >/dev/null 2>&1 || { echo "jq is required" >&2; exit 1; }

out="$(mktemp)"
trap 'rm -f "$out"' EXIT
code=""

send() {
    code=$(curl -sS -o "$out" -w '%{http_code}' "${BASE_URL%/}/responses" \
        -H @<(printf 'Authorization: Bearer %s\n' "$API_KEY") \
        -H 'content-type: application/json' -d "$1")
}

report() {
    local detail
    detail=$(jq -r '.error.message? // "status=\(.status) items=\([.output[]?.type] | join(",")) reasoning_tokens=\(.usage.output_tokens_details.reasoning_tokens // "-")"' "$out" 2>/dev/null) ||
        detail=$(head -c 200 "$out")
    printf '%s\t%s\t%s\t%s\n' "$model" "$1" "$code" "$detail"
}

probe() {
    send "$2"
    report "$1"
}

# amend <body> <filter> [jq args ...] prints body transformed by filter.
amend() {
    local body=$1 filter=$2
    shift 2
    jq -c "$@" "$filter" <<<"$body"
}

base=$(jq -nc --arg model "$model" \
    '{model: $model, store: false, max_output_tokens: 2000, input: [{role: "user", content: "Reply with the single word ok."}]}')
params='{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}'
read_tool=$(jq -nc --argjson p "$params" '{type: "function", name: "read_file", description: "Read a file.", parameters: $p, strict: true}')
list_tool=$(jq -nc --argjson p "$params" '{type: "function", name: "list_dir", description: "List a directory.", parameters: $p, strict: true}')
tool_body=$(amend "$base" '. + {tools: [$t], input: [{role: "user", content: "Read go.mod with the tool."}], reasoning: {effort: "low"}}' --argjson t "$read_tool")

probe default "$base"
probe temperature "$(amend "$base" '. + {temperature: 0.1}')"
for effort in "${efforts[@]}"; do
    probe "effort-$effort" "$(amend "$base" '. + {reasoning: {effort: $e}}' --arg e "$effort")"
done
probe tool-choice-required "$(amend "$tool_body" '. + {tool_choice: "required"}')"
probe tool-choice-named "$(amend "$tool_body" '. + {tool_choice: {type: "function", name: "read_file"}}')"
probe strict-encrypted "$(amend "$tool_body" '. + {parallel_tool_calls: false, include: ["reasoning.encrypted_content"], prompt_cache_key: "model-refresh-probe"}')"
probe structured-output "$(amend "$base" '. + {input: [{role: "user", content: "Is 7 prime?"}], text: {format: {type: "json_schema", name: "verdict", strict: true, schema: {type: "object", properties: {passed: {type: "boolean"}}, required: ["passed"], additionalProperties: false}}}}')"
probe tool-search "$(amend "$base" '. + {tools: [{type: "tool_search"}, $r, ($l + {defer_loading: true})], input: [{role: "user", content: "Search for the tool that lists a directory, then use it to list src."}], reasoning: {effort: "low"}, parallel_tool_calls: false, include: ["reasoning.encrypted_content"]}' --argjson r "$read_tool" --argjson l "$list_tool")"

# cache_probe <instructions|developer> measures how much of turn 2 is read
# from the cache. The random salt keeps one probe from reading another's.
cache_probe() {
    local placement=$1 name="cache-$1" salt="$RANDOM$RANDOM$RANDOM" system body next i
    system="Probe $salt."
    for i in $(seq 1 200); do
        system+=" Rule $i: record the file path, the line number and the reason for change number $i."
    done
    body=$(amend "$tool_body" '. + {tool_choice: "required", include: ["reasoning.encrypted_content"], prompt_cache_key: $key}' --arg key "probe-$salt")
    if [ "$placement" = developer ]; then
        body=$(amend "$body" '.input = [{type: "message", role: "developer", content: [{type: "input_text", text: $s}]}] + .input' --arg s "$system")
    else
        body=$(amend "$body" '. + {instructions: $s}' --arg s "$system")
    fi
    send "$body"
    if [ "$code" != 200 ]; then
        report "$name"
        return
    fi
    if ! jq -e 'any(.output[]?; .type == "function_call")' "$out" >/dev/null; then
        printf '%s\t%s\t%s\t%s\n' "$model" "$name" "$code" "no tool call on turn 1, so turn 2 was not sent"
        return
    fi
    next=$(amend "$body" 'del(.tool_choice) | .input += $r[0].output + [$r[0].output[] | select(.type == "function_call") | {type: "function_call_output", call_id, output: "module example"}]' --slurpfile r "$out")
    send "$next"
    if [ "$code" != 200 ]; then
        report "$name"
        return
    fi
    printf '%s\t%s\t%s\t%s\n' "$model" "$name" "$code" \
        "$(jq -r '"turn2 input_tokens=\(.usage.input_tokens) cached_tokens=\(.usage.input_tokens_details.cached_tokens // "-")"' "$out")"
}

cache_probe instructions
cache_probe developer
