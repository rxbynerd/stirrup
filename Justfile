default: build test

build:
    go build -o stirrup ./harness/cmd/stirrup
    go build -o stirrup-eval ./eval/cmd/eval

test:
    go test ./harness/... ./types/... ./gen/... ./eval/... ./examples/controlplane/...

# The repository root is not a module, so `go build ./...` there fails.
# Compile every module listed in go.work.
build-modules:
    go build ./types/... ./gen/... ./harness/... ./eval/... ./examples/controlplane/...

# Run before pushing: build every workspace module, test, and lint.
check: build-modules test lint

# Race-detector pass over the goroutine-heavy packages (executor —
# which includes egressproxy — provider, core, and sandboxidentity,
# whose no-token-in-logs proof must hold against the live refresher
# goroutine). CI runs this in the Verify job; the full ./... sweep
# under -race is much slower, so the recipe targets the packages where
# concurrency bugs actually live.
test-race:
    go test -race ./harness/internal/executor/... ./harness/internal/provider/... ./harness/internal/core/... ./harness/internal/sandboxidentity/...

# Short fuzz runs of the secret scrubber, as CI's Verify job runs them.
fuzz-scrub:
    go test ./harness/internal/security/ -run '^$' -fuzz '^FuzzStreamCarry$' -fuzztime 20s -fuzzminimizetime 0
    go test ./harness/internal/security/ -run '^$' -fuzz '^FuzzScrubWithSpans$' -fuzztime 20s -fuzzminimizetime 0
    go test ./harness/internal/security/ -run '^$' -fuzz '^FuzzScrubFenced$' -fuzztime 20s -fuzzminimizetime 0

lint:
    golangci-lint run ./harness/... ./types/... ./gen/... ./eval/... ./examples/controlplane/...

# Go module vulnerability scan, mirroring the CI govulncheck job.
# govulncheck scans one module's build graph per invocation, so each
# workspace module (go.work) gets its own pass.
vuln:
    #!/usr/bin/env bash
    set -euo pipefail
    for mod in types gen harness eval examples/controlplane; do
        echo "==> govulncheck (${mod})"
        (cd "${mod}" && go run golang.org/x/vuln/cmd/govulncheck@v1.8.0 ./...)
    done

proto:
    buf generate

# Smoke test: tasks through examples/controlplane, a scripted
# OpenAI-compatible provider and the locally built `stirrup job` with the
# local executor: a successful run, a follow-up run on the same stream, and
# a turn reported as abandoned. Needs no container engine and no API key.
controlplane-smoke: build
    examples/controlplane/smoke.sh success
    examples/controlplane/smoke.sh followup
    examples/controlplane/smoke.sh abandoned-turn

# The same smoke test with a scripted provider failure; passes only when
# the run is reported as failed with a non-zero exit.
controlplane-smoke-failure: build
    #!/usr/bin/env bash
    set -euo pipefail
    if examples/controlplane/smoke.sh provider-error; then
        echo "FAIL: a failed run exited 0" >&2
        exit 1
    fi
    echo "ok: failed run exited non-zero"

buf-lint:
    buf lint

docker:
    docker build -t stirrup .

# Smoke test: confirm Granite Guardian (issue #43) is reachable on the
# OpenAI-compatible endpoint at 127.0.0.1:1234 with a granite-guardian
# model loaded. Used during #43 implementation to verify a healthy local
# server before exercising the adapter.
guardian-smoke:
    #!/usr/bin/env bash
    set -euo pipefail
    endpoint="http://127.0.0.1:1234"
    echo "checking Granite Guardian at ${endpoint}..."
    if ! response=$(curl -fsS --max-time 5 "${endpoint}/v1/models" 2>&1); then
        echo "FAIL: cannot reach ${endpoint}/v1/models" >&2
        echo "  ${response}" >&2
        exit 1
    fi
    if ! printf '%s' "${response}" | grep -qi 'granite-guardian'; then
        echo "FAIL: ${endpoint} responded but no granite-guardian model is listed" >&2
        echo "  /v1/models payload: ${response}" >&2
        exit 1
    fi
    echo "ok: granite-guardian available at ${endpoint}"

# Smoke test: confirm Shieldstral (issue #539) is reachable on the
# configured endpoint (default: http://127.0.0.1:8000 or MISTRAL_API_BASE).
# Supports optional MISTRAL_API_KEY / SHIELDSTRAL_API_KEY authentication.
shieldstral-smoke:
    #!/usr/bin/env bash
    set -euo pipefail
    endpoint="${SHIELDSTRAL_ENDPOINT:-${MISTRAL_API_BASE:-http://127.0.0.1:8000}}"
    # Normalise chat-completions / /v1 bases so the models probe never
    # doubles the path (MISTRAL_API_BASE conventionally ends in /v1).
    endpoint="${endpoint%/}"
    endpoint="${endpoint%/chat/completions}"
    endpoint="${endpoint%/v1}"
    # A custom path (reverse proxy, gateway) is the full chat-completions
    # target for the adapter; no /v1/models sibling is derivable from it.
    if [[ "${endpoint#*://}" == */* ]]; then
        echo "skip: ${endpoint} carries a custom path; no /v1/models probe is derivable — verify by running the harness against it"
        exit 0
    fi
    api_key="${SHIELDSTRAL_API_KEY:-${MISTRAL_API_KEY:-}}"
    auth_header=()
    if [ -n "${api_key}" ]; then
        auth_header=(-H "Authorization: Bearer ${api_key}")
    fi
    echo "checking Shieldstral at ${endpoint}..."
    # ${auth_header[@]+...} keeps the empty-array expansion legal under
    # `set -u` on bash 3.2 (stock macOS).
    if ! response=$(curl -fsS --max-time 5 ${auth_header[@]+"${auth_header[@]}"} "${endpoint}/v1/models" 2>&1); then
        echo "FAIL: cannot reach ${endpoint}/v1/models" >&2
        echo "  ${response}" >&2
        exit 1
    fi
    if ! printf '%s' "${response}" | grep -qi 'shieldstral'; then
        echo "FAIL: ${endpoint} responded but no shieldstral model is listed" >&2
        echo "  /v1/models payload: ${response}" >&2
        exit 1
    fi
    echo "ok: shieldstral available at ${endpoint}"

clean:
    rm -f stirrup stirrup-eval

# === Provider integration tests (issue #47) ===
#
# Validate each supported provider end-to-end by running `stirrup
# harness` with a minimal probe prompt. Credentials are injected at
# recipe runtime from 1Password via `op run --env-file .env.int-test`;
# nothing here runs in CI. Prerequisites on the host:
#   - `jq` installed.
#   - `op` (1Password CLI) installed and authenticated (`op signin`
#     or biometric unlock).
#   - `.env.int-test` populated with op:// references for each
#     credential the targeted recipe needs.
#   - For Bedrock: the IAM user behind AWS_ACCESS_KEY_ID must hold
#     `bedrock:InvokeModelWithResponseStream` for the model in the
#     config's region.
#
# Each probe asks the model to reply with the single word "ok". The
# text-only answer needs no tools, so the default read-only `planning`
# mode is sufficient for the three flag-driven providers; the Bedrock
# config opts into `execution` because it carries an `allow-all`
# permission policy in the file (read-only modes reject allow-all).
#
# Validation reads the run_finished event from the streaming JSONL
# trace and asserts its embedded RunTrace outcome is "success". The
# outcome lives at `.trace.outcome` on the run_finished line (not at
# the top level, and not on every line — the file is multi-line
# JSONL); `select(.kind == "run_finished")` isolates that line so
# `jq -e` exits non-zero on a non-success outcome OR on a run that
# never reached run_finished (crash / SIGKILL leaves no such line).

# Run every provider integration test in sequence; stops on first failure.
int-test: int-test-anthropic int-test-bedrock int-test-openai-chat int-test-openai-responses

int-test-anthropic: build
    op run --env-file .env.int-test -- \
    ./stirrup harness \
        --provider anthropic \
        --api-key-ref secret://ANTHROPIC_API_KEY \
        --model claude-haiku-5-5 \
        --max-turns 2 \
        --trace /tmp/stirrup-int-test-anthropic.jsonl \
        --prompt "Reply with the single word 'ok' and nothing else."
    jq -e 'select(.kind == "run_finished") | .trace.outcome == "success"' /tmp/stirrup-int-test-anthropic.jsonl

int-test-bedrock: build
    op run --env-file .env.int-test -- \
    ./stirrup harness \
        --config examples/runconfig/int-test-bedrock.json \
        --max-turns 2 \
        --trace /tmp/stirrup-int-test-bedrock.jsonl \
        --prompt "Reply with the single word 'ok' and nothing else."
    jq -e 'select(.kind == "run_finished") | .trace.outcome == "success"' /tmp/stirrup-int-test-bedrock.jsonl

# The run offers tools, which first-party gpt-5.6 and later models reject on
# Chat Completions.
int-test-openai-chat: build
    op run --env-file .env.int-test -- \
    ./stirrup harness \
        --provider openai-compatible \
        --api-key-ref secret://OPENAI_API_KEY \
        --model gpt-5.4-mini \
        --max-turns 2 \
        --trace /tmp/stirrup-int-test-openai-chat.jsonl \
        --prompt "Reply with the single word 'ok' and nothing else."
    jq -e 'select(.kind == "run_finished") | .trace.outcome == "success"' /tmp/stirrup-int-test-openai-chat.jsonl

int-test-openai-responses: build
    op run --env-file .env.int-test -- \
    ./stirrup harness \
        --provider openai-responses \
        --api-key-ref secret://OPENAI_API_KEY \
        --model gpt-6-luna \
        --max-turns 2 \
        --trace /tmp/stirrup-int-test-openai-responses.jsonl \
        --prompt "Reply with the single word 'ok' and nothing else."
    jq -e 'select(.kind == "run_finished") | .trace.outcome == "success"' /tmp/stirrup-int-test-openai-responses.jsonl

# === Live-probe keys ===
#
# Load provider keys from 1Password into a tmux session that live probes
# then run in, so one 1Password approval per key serves every command.
# Arguments are NAME=op://vault/item/field pairs, for example
# ANTHROPIC_API_KEY, OPENAI_API_KEY or OPENROUTER_API_KEY; the repository
# holds no vault paths. Each key is read inside the session, exported
# only when non-empty, and reported as KEY_OK or KEY_MISSING; a value is
# never printed or written to disk. The recipe waits up to 180 seconds for
# the 1Password approvals and exits non-zero when any key is missing; a key
# approved after that is exported but reported missing. op-session-check
# repeats the presence check later, and is the check to run before
# claiming a live probe ran. See CONTRIBUTING.md#live-provider-keys.

# Load NAME=op://... keys into tmux session `session`.
[positional-arguments]
op-session session +refs:
    #!/usr/bin/env bash
    set -euo pipefail
    session="$1"
    shift
    # 1Password references name vaults, items and fields by these
    # characters (others need IDs). Paths are typed into the session's
    # shell, so nothing else, control characters included, may pass.
    path_re='^op://[A-Za-z0-9 ._/?=-]+$'
    for ref in "$@"; do
        name="${ref%%=*}"
        path="${ref#*=}"
        if [[ ! "$name" =~ ^[A-Z_][A-Z0-9_]*$ || "$ref" != *=* ]]; then
            echo "op-session: ${ref%%=*} is not NAME=op://vault/item/field" >&2
            exit 2
        fi
        if [[ ! "$path" =~ $path_re ]]; then
            echo "op-session: the path for ${name} must be op:// followed by letters, digits, spaces and . _ / ? = -" >&2
            exit 2
        fi
    done
    status_dir="$(mktemp -d)"
    trap 'rm -rf "$status_dir"' EXIT
    status="${status_dir}/status"
    : > "$status"
    if ! tmux has-session -t "=${session}" 2>/dev/null; then
        tmux new-session -d -s "$session"
    fi
    for ref in "$@"; do
        name="${ref%%=*}"
        path="${ref#*=}"
        # The leading space keeps the line, which holds the vault path but
        # never the value, out of history in shells that ignore
        # space-prefixed commands.
        tmux send-keys -t "=${session}:" -l " __v=\"\$(op read '${path}')\"; if [ -n \"\$__v\" ]; then export ${name}=\"\$__v\"; echo KEY_OK ${name} >> '${status}'; else echo KEY_MISSING ${name} >> '${status}'; fi; unset __v"
        tmux send-keys -t "=${session}:" Enter
    done
    tmux send-keys -t "=${session}:" -l " echo DONE >> '${status}'"
    tmux send-keys -t "=${session}:" Enter
    for _ in $(seq 1 180); do
        grep -qx DONE "$status" && break
        sleep 1
    done
    missing=0
    for ref in "$@"; do
        name="${ref%%=*}"
        if grep -qx "KEY_OK ${name}" "$status"; then
            echo "KEY_OK ${name}"
        else
            echo "KEY_MISSING ${name}"
            missing=1
        fi
    done
    exit "$missing"

# Print KEY_OK or KEY_MISSING per variable in tmux session `session`.
[positional-arguments]
op-session-check session +names:
    #!/usr/bin/env bash
    set -euo pipefail
    session="$1"
    shift
    if ! tmux has-session -t "=${session}" 2>/dev/null; then
        echo "op-session-check: no tmux session ${session}" >&2
        exit 2
    fi
    for name in "$@"; do
        if [[ ! "$name" =~ ^[A-Z_][A-Z0-9_]*$ ]]; then
            echo "op-session-check: ${name} is not a variable name" >&2
            exit 2
        fi
    done
    status_dir="$(mktemp -d)"
    trap 'rm -rf "$status_dir"' EXIT
    status="${status_dir}/status"
    : > "$status"
    for name in "$@"; do
        tmux send-keys -t "=${session}:" -l " if [ -n \"\${${name}:-}\" ]; then echo KEY_OK ${name}; else echo KEY_MISSING ${name}; fi >> '${status}'"
        tmux send-keys -t "=${session}:" Enter
    done
    tmux send-keys -t "=${session}:" -l " echo DONE >> '${status}'"
    tmux send-keys -t "=${session}:" Enter
    for _ in $(seq 1 30); do
        grep -qx DONE "$status" && break
        sleep 1
    done
    missing=0
    for name in "$@"; do
        if grep -qx "KEY_OK ${name}" "$status"; then
            echo "KEY_OK ${name}"
        else
            echo "KEY_MISSING ${name}"
            missing=1
        fi
    done
    exit "$missing"

# Remove every local worktree whose branch has been merged into origin/main,
# then delete the now-orphaned local branch. Fetches first so the merged
# check reflects the current state of the remote.
worktree-clean:
    #!/usr/bin/env bash
    set -euo pipefail
    git fetch --prune origin
    removed=0
    first=1
    wt="" branch=""
    while IFS= read -r line; do
        if [[ "$line" == worktree\ * ]]; then
            wt="${line#worktree }"
        elif [[ "$line" == branch\ * ]]; then
            branch="${line#branch refs/heads/}"
        elif [[ -z "$line" ]]; then
            if [[ $first -eq 1 ]]; then
                first=0
            elif [[ -n "${wt:-}" && -n "${branch:-}" ]]; then
                if git branch -r --merged origin/main | grep -qF "origin/$branch"; then
                    echo "removing $wt (branch: $branch)"
                    git worktree remove --force "$wt"
                    git branch -d "$branch" 2>/dev/null || true
                    removed=$((removed + 1))
                fi
            fi
            wt="" branch=""
        fi
    done < <(git worktree list --porcelain; echo "")
    echo "removed $removed merged worktree(s)"

# === Kind sandbox ===

# Bring up the local K8sExecutor sandbox cluster (kind + gVisor +
# RuntimeClasses). See scripts/dev/README.md for prerequisites and
# the rationale behind the bring-up steps.
kind-up:
    ./scripts/dev/kind-up.sh

# Tear the sandbox cluster down. Idempotent — safe to run when no
# cluster is present.
kind-down:
    ./scripts/dev/kind-down.sh

# Smoke test: schedule Pods on RuntimeClass=gvisor and RuntimeClass=runc
# against the sandbox cluster and verify gVisor signatures in the
# kernel banner of the gvisor pod.
kind-smoke:
    ./scripts/dev/smoke-test.sh
