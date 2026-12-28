# Provider quirks layer

**Status:** implemented (Wave 2)

The quirks layer encapsulates per-(provider, model) wire-shape and
behaviour divergences, keyed also on the endpoint profile for
OpenAI-wire providers, that the canonical `ProviderAdapter` interface
cannot express. Adapters resolve a `ProviderQuirks` value at the top
of every `Stream()` call and apply it to request marshalling and
response parsing. The registry is a first-party Go construct;
operators do not author quirk rules, but can introspect resolution
via `stirrup providers quirks --provider X --model Y`.

This document is the canonical specification of the layer. The
design history (the problem framing, the prior-art survey, the open
risks) lives in §1 and §9 below. The procedure for adding rules when
vendors ship new models is the [model refresh runbook](model-refresh.md).

## 1. Problem

A coding-agent harness has to talk to several model providers, and
several model families within each provider. Each surface diverges
in small ways that the canonical `ProviderAdapter` interface cannot
absorb without either:

- carrying a knob per divergence on the interface (bloat the surface),
- branching on model substrings inside adapters (drift across adapters), or
- letting the operator patch the request shape (RunConfig becomes
  wire-shape).

Concrete v1 divergences:

- OpenAI's reasoning-class models (o-series, gpt-5 except `gpt-5-chat*`)
  reject `temperature` / `top_p` / `presence_penalty` /
  `frequency_penalty` / `logprobs` / `top_logprobs` / `logit_bias`
  with HTTP 400. They require `max_completion_tokens` rather than
  `max_tokens`.
- Z.ai's GLM endpoint speaks the OpenAI Chat Completions wire format
  but requires `max_tokens` (the legacy key) and accepts a
  proprietary `tool_stream: true` extension. The GLM-4.5-and-above
  thinking family (`glm-4.5`/`4.6`/`4.7` and the `glm-5` line)
  additionally emits `reasoning_content` on the assistant delta and
  accepts a top-level `thinking: {"type":"enabled"}` object; the
  reasoning is replayed back outbound (same `ReplayFields` threading
  as DeepSeek). The legacy hyphenated line (`glm-4-plus` etc.) has no
  thinking mode and receives only the base quirks.
- Vertex AI's Gemini 3.x stream emits a `thoughtSignature` blob on
  every `parts[]` entry that the harness must preserve verbatim for
  multi-turn reasoning continuity. Issue #194 traced the symptom; the
  fix is a registry-driven `ReplayFields` capture.
- DeepSeek's first-party v4 family surfaces chain-of-thought
  through a `reasoning_content` sibling field on the assistant
  delta. DeepSeek v4 and V4.1 thinking mode (default-on) additionally
  *requires* the field replayed for every prior assistant turn once a
  request carries tools — the API returns 400 otherwise — so the `ReplayFields`
  capture is threaded back outbound on the openai-compatible
  adapter (see [§3.1](#31-replayfields-rules)). Through OpenRouter the
  same models stream the reasoning as `reasoning` instead, and
  replaying it is not required (probed 2026-10-18), so the gateway
  rules set no `ReplayFields`.

### 1.1 Prior art

LiteLLM, LangChain, the Vercel AI SDK, OpenRouter, and vLLM all
solve variants of the same problem with a registry of per-model
rules. The cross-cutting findings their implementations share:

- **One source of truth for send and parse.** Rules that govern
  request shape and response parsing must be in the same data
  structure; splitting them produces silent drift when one side is
  updated and the other is not.
- **Forward-compatible defaults.** A model id that matches no rule
  must produce a working request — the zero-rule path is the
  baseline, not an error.

The quirks layer adopts both invariants. The Codec invariant (one
resolved `ProviderQuirks` drives both send and parse paths) is the
load-bearing structural property; the empty-registry path produces
the same wire body as today's hand-rolled adapters.

## 2. Naming and shape

The layer lives at `harness/internal/provider/quirks/`:

```
harness/internal/provider/quirks/
    quirks.go       — ProviderQuirks, Value, ProviderBehaviourFlags,
                      OpenAIBehaviourFlags, GeminiBehaviourFlags,
                      OpenAITokenField, GeminiStreamArgsShape types
    registry.go     — Rule, Registry, Resolve, Date helper
    builtin.go      — BuiltinRules() — the first-party rule set
    helpers.go      — applyOpenAIReasoningClass, removeFromOmit,
                      shared helper fns for rules
    replay.go       — ReplayFields path parser + walker
    quirks_test.go  — Resolve, TestBuiltinRulesValidate, TestRuleCarveOuts,
                      TestNoMetacharsInKnownModelIDs, TestRuleStaleness
    replay_test.go  — ReplayFields path parser + walker tests
    testdata/
        model-ids.txt — catalogue for TestNoMetacharsInKnownModelIDs
```

Compatibility profiles (operator-selected via
`provider.compatProfile`) live in a parallel tree:

```
harness/internal/provider/compat/
    zai/
        zai.go      — CompatRules() returning the Z.ai GLM rule set
        zai_test.go — httptest contract test
```

Fixture trees for the wire-shape contract tests:

```
harness/internal/provider/testdata/quirks/
    openai-compatible/<model>/{request.json, response.sse}
    openai-compatible/<deepseek-model>/{request.json, response.sse, replay.json}
    openai-compatible/deepseek/<model>/response.sse   # live OpenRouter capture
    openai-compatible/z-ai/<model>/response.sse       # live OpenRouter capture
    gemini/<model>/{request.json, response.sse[, replay.json]}
    openai-responses/<model>/{request.json[, response.sse, replay.json]}
    openai-responses/openai/<model>/response.sse      # live OpenRouter capture
```

A gateway-prefixed model id (e.g. `deepseek/deepseek-v4.1-flash-1017`)
maps onto a nested fixture directory; the `<model>` path component is
the id verbatim. A fixture captured from a live stream starts with a
`# captured:` line recording the date and host in place of the
`# synthetic:` line.

### 2.1 ProviderQuirks

`ProviderQuirks` is the in-memory result of resolving the registry
for a (providerType, model) pair. Adapters read it when building a
request and (for paths that diverge) when interpreting a response.

```go
type ProviderQuirks struct {
    // Wire-shape overrides.
    FieldRenames    map[string]string         // canonical adapter field → wire JSON key
    OmitFields      []string                  // canonical fields the adapter MUST NOT emit
    ValueOverrides  map[string]Value          // forced serialised value, ignoring StreamParams
    EnumCoercions   map[string]map[string]string // caller value → wire value
    ReplayFields    []string                  // assistant-message paths to preserve across turns

    // Cross-provider capabilities (top-level, not per-adapter).
    ToolChoice            ToolChoiceCapability           // native tool_choice support (auto/required/none/named)
    StructuredToolResults StructuredToolResultCapability // accepts a non-string tool-result payload, and in which shape
    ParallelToolCalls     ParallelToolCallsCapability    // native parallel-tool-call control (#222)
    ToolExamples          ToolExamplesCapability         // accepts worked tool-input examples: the JSON-Schema `examples` keyword, or a native wire field when Native is set (#222)
    ToolSearch            ToolSearchCapability           // native tool search for deferred tool definitions under lazy tool loading, and its Variant (#235)
    OutputSchema          OutputSchemaCapability         // enforces a JSON Schema on the response text (structured outputs) (#638)

    // Behaviour flags (per-adapter typed sub-structs).
    BehaviourFlags  ProviderBehaviourFlags
}
```

A **capability** is a top-level field rather than a per-adapter
behaviour flag when it expresses a concept the loop reasons about
uniformly across families even though each provider encodes it
differently. `ToolChoice`, `StructuredToolResults`,
`ParallelToolCalls`, `ToolExamples`, `ToolSearch`, and `OutputSchema`
are the six: every family has *some* form of (or lack of) each, so
modelling any of them under
one provider's sub-struct would force the other adapters to reach
across family boundaries to read it, which the behaviour-flag
ownership rule forbids. Each capability's zero value advertises no
support, so an adapter resolving a provider with no rule emits the
pre-capability wire shape — the graceful default the
`StreamParams`/`ToolResult` contracts require.

The two `#222` capabilities gate the tool-reliability controls the
model-facing contract added on top of tool-choice and strict mode:

| Control | Source | OpenAI Chat | OpenAI Responses | Anthropic | Gemini | Bedrock |
|---|---|---|---|---|---|---|
| Parallel-tool-call policy | `StreamParams.ParallelToolCalls` | `parallel_tool_calls` | `parallel_tool_calls` | `tool_choice.disable_parallel_tool_use` | — | — |
| Input examples | `ToolDefinition.Presentation.InputExamples` | schema `examples`¹ | schema `examples`¹ | `input_examples`⁴ | —² | — |
| Tool annotations | `ToolDefinition.Presentation.Annotations` | —³ | —³ | —³ | —³ | —³ |

¹ Folded only on non-strict tools: OpenAI's structured-outputs
subset rejects the `examples` keyword, so strict tools rely on the
description text (which carries the same example).
² Gemini's function-declaration Schema dialect rejects `examples`, so
the capability stays off and the description text is the carrier.
³ No first-party provider has a tool-annotation wire field; annotations
are carried for internal use and round-tripped from MCP servers (see
[#222](architecture.md)), and are a deliberate no-op on every adapter.
⁴ Sent on the tool definition's native `input_examples` field, leaving
`input_schema` untouched: the Anthropic rule sets
`ToolExamplesCapability.Native`. Accepted without a beta header on
`claude-opus-5-5`, `claude-sonnet-5-5`, `claude-sonnet-4-6` and
`claude-haiku-4-5` (probed 2026-09-30); the rule matches every Claude
model, and older families are documented, not probed. A capability with
`Supported` but not `Native` falls back to the schema fold.

`OutputSchema` (issue #638) gates whether a `StreamParams.OutputSchema`
reaches the provider as a structured-output constraint; the wire shapes,
rules and probe status are in [§3.4](#34-structured-outputs).

`StructuredToolResults` (issue #231) gates whether the structured
tool-result envelope is serialised onto the wire. The first-party
rules opt in Anthropic (content-block array form) and Gemini
(`functionResponse.response` object); OpenAI and any unruled provider
stay text-only. See the
[structured tool results](architecture.md#structured-tool-results)
section of the architecture doc for the per-provider wire shapes.

```go
type ProviderBehaviourFlags struct {
    OpenAI          OpenAIBehaviourFlags
    Gemini          GeminiBehaviourFlags
    OpenAIResponses OpenAIResponsesBehaviourFlags
    Anthropic       AnthropicBehaviourFlags
}
```

`Registry.Resolve` always returns a `ProviderQuirks` with every map
and slice pre-initialised so Apply closures can read-modify-write
without nil guards.

Behaviour-flag sub-structs:

```go
type OpenAIBehaviourFlags struct {
    TokenField            OpenAITokenField // max_completion_tokens (default) or max_tokens
    OmitSamplingParams    bool             // suppress temperature, top_p, penalties, log* fields
    ExtraBodyFields       map[string]any   // gateway-specific top-level keys (Z.ai's tool_stream)
    StrictMode            bool             // strict: true tools with a normalised schema
    ReasoningEffortLevels []string         // reasoning_effort allow-list; empty sends nothing (§3.2)
    ToolsRequireResponses bool             // a request with tools fails before send (GPT-5.6 and GPT-6 on Chat Completions)
}

type GeminiBehaviourFlags struct {
    StreamFunctionCallArgsShape GeminiStreamArgsShape // off (post-#191 default) / v2_snapshot / v3_deltas
    ToolResultRole              GeminiToolResultRole  // function (pre-3.6 default) / user
    OmitSamplingParams          bool                  // suppress temperature (deprecated and ignored from 3.6 on)
    ThinkingLevels              []string              // levels the model accepts; empty means unprobed, so anything passes
}

type OpenAIResponsesBehaviourFlags struct {
    TokenField                OpenAIResponsesTokenField // max_output_tokens (default; distinct from Chat's keys)
    StoreMode                 OpenAIResponsesStoreMode  // store_false (default): always emit explicit store:false
    InputItemShape            OpenAIResponsesInputShape // typed_input_items (default): #172 + #199 discriminated union
    OmitSamplingParams        bool                      // suppress temperature (GPT-6 rejects it whenever reasoning is on)
    ReasoningEffortLevels     []string                  // reasoning.effort allow-list; empty sends nothing (§3.2)
    PromptCacheKey            bool                      // forward StreamParams.CacheKey as prompt_cache_key
    IncludeEncryptedReasoning bool                      // include:["reasoning.encrypted_content"] (reasoning families only)
    ReplayOutputItems         bool                      // replay captured output items verbatim (reasoning families only)
    SystemAsDeveloperMessage  bool                      // system prompt as a developer input item, not instructions (gpt-6.2+)
}

type AnthropicBehaviourFlags struct {
    OmitSamplingParams bool     // suppress temperature (400 on non-default value from Opus 4.7 on)
    EffortLevels       []string // output_config.effort allow-list; empty sends nothing (§3.2)
    PromptCaching      bool     // system as a cached text block; top-level cache_control on keyed requests
}
```

`AnthropicBehaviourFlags` mirrors `OpenAIBehaviourFlags.OmitSamplingParams`
for the Anthropic sampling divergence: Claude Opus 4.7, 4.8, 5 and 5.5,
Claude Sonnet 5 and 5.5, and Claude Fable 5 / 5.1 and Mythos 5 return an HTTP 400
on a non-default `temperature` rather than ignoring it, and the harness
loop unconditionally resolves a non-nil default temperature
(`core.defaultTemperature = 0.1`) for every provider call when
`RunConfig.Temperature` is unset — so without this flag every request to
one of those models 400s on its first turn. `buildAnthropicRequest` forces
`anthropicRequest.Temperature` to `nil` when the flag is set, relying on
the existing `omitempty` tag rather than a custom `MarshalJSON` (unlike
`openaiRequest`, which needs one for unrelated token-field-selection
reasons). `StreamParams` carries no `top_p`/`top_k` fields today; the flag
will cover them too if those are added later.

`AnthropicBehaviourFlags.PromptCaching` turns on prompt caching, which
the Messages API does only when a request marks a breakpoint. When set,
`buildAnthropicRequest` sends `system` as a single text block carrying
`cache_control: {"type": "ephemeral"}` on every request. A request that
also carries a `StreamParams.CacheKey` (only main-loop turns do) gets a
top-level `cache_control` of the same shape (automatic caching, which
moves the breakpoint to the last cacheable block of each request). An
empty system prompt leaves only the top-level field, on keyed requests.
The zero value keeps `system` a plain string and sends no
`cache_control`, byte-for-byte the uncached shape; the batch serialiser
clears the flag, so batch bodies take that shape too. The
`anthropic / *` rule sets it for every Claude model; the
[Anthropic section of the provider guide](providers.md#anthropic)
covers what is cached, the per-model minimum sizes and what invalidates
the cache.

`OpenAIResponsesBehaviourFlags.PromptCacheKey` forwards a non-empty
`StreamParams.CacheKey` as the top-level `prompt_cache_key`, emitted
last so every other key keeps its position. The loop sets `CacheKey`
once per run to a digest of the run ID (not an anonymiser), or to the
previous run's key for a follow-up continuing its history; see the
[Responses section of the provider guide](providers.md#openai-responses-api).
The Chat Completions adapter has no equivalent flag, because compatible
servers may reject an unknown top-level key.

`GeminiBehaviourFlags` gained three fields for the 3.6/3.7 families:

- `ToolResultRole` selects the `contents[].role` carrying a
  `functionResponse` part. From 3.6 on, the AI Studio surface rejects
  the historical `function` role with an HTTP 400 (`Role 'function' is
  not supported`) on the second turn of every tool-using run. Vertex AI
  — the surface this adapter calls — still accepts `function` for 3.6
  and 3.7, so the flag is forward-compatibility rather than a fix for a
  live failure: `user` is accepted by both surfaces across 3.5, 3.6 and
  3.7, making it the shape that survives Vertex adopting the stricter
  validator. The flag is scoped to the families whose API generation
  dropped the role rather than applied globally, so older families keep
  the shape their fixtures and live captures were taken against.
- `OmitSamplingParams` mirrors the Anthropic and OpenAI flags of the
  same name, with a weaker justification: Gemini 3.6+ *ignores* a
  deprecated `temperature` rather than rejecting it, so suppression is
  trace hygiene, not a fix for a failing request. Without it a trace
  records a sampling parameter the model never applied.
- `ThinkingLevels` is the per-model allow-list for
  `generationConfig.thinkingConfig.thinkingLevel`. The levels a model
  accepts are model-specific — Gemini 3.7 Flash returns a 400 for
  `minimal`, which 3.6 Flash accepts — so the adapter validates the
  configured level against the resolved list and fails before any wire
  bytes are sent, in the same spirit as `LintGeminiSchema`. An empty
  list means the model has not been probed and any level passes
  through: an unverified guess must not block a run.

The typed per-adapter sub-struct is the design choice that replaces
PR #196's original `StructuralFlags any`: it preserves compile-time
type safety and removes the runtime type-assertion every adapter
would otherwise need.

`OpenAIResponsesBehaviourFlags` carries the wire divergences the OpenAI
Responses API (`POST /v1/responses`) has over Chat Completions that the
`OpenAIBehaviourFlags` sub-struct cannot express (#332). It is owned by
the Responses adapter; the Chat adapter never reads it. The zero value
of every field reproduces the adapter's pre-quirks hard-coded shape, so
a Responses request resolved with no rule is byte-identical:

- `TokenField` selects the token-budget key. The Responses API uses
  `max_output_tokens` — a distinct key from Chat Completions'
  `max_completion_tokens` / `max_tokens`, which is why it is a separate
  enum rather than a shared `OpenAITokenField`.
- `StoreMode` controls the top-level `store` field, always emitted
  explicitly. `store_false` (the default) sends `"store":false` because
  the harness manages its own conversation history and never opts into
  server-side state — leaving the key unset would default to
  persistence on some endpoints (a privacy concern for self-hosted
  gateways, a billing concern for long-running runs).
- `InputItemShape` selects how conversation history is serialised into
  the `input` array. `typed_input_items` (the default) emits the
  per-variant discriminated-union shape — the structural fix for #199
  (stricter validators reject `"output":""` on message / function_call
  items) that preserves the #172 invariant (a `function_call_output`
  item always carries the `output` key, even when empty). No alternative
  shape ships in v1; the flag exists so the resolved quirks struct is
  the single source of truth for the input-item decision and a future
  divergent gateway shape branches in the adapter's `MarshalJSON` rather
  than re-shaping the adapter. A turn whose output items are replayed
  verbatim (§3.1) bypasses the typed variants: the stored items are
  emitted as semantically identical JSON (compacted; HTML-escaped).
- `IncludeEncryptedReasoning` adds
  `"include":["reasoning.encrypted_content"]`, so that each reasoning
  item carries the `encrypted_content` that stateless replay needs.
  First-party OpenAI returns it by default under `store:false` and
  still accepts the include value. A secondary report says Azure
  Foundry does not populate it reliably unless it is requested; whether
  Bedrock and other gateways do is an open question. Only the
  reasoning-family rules set the flag (`o[1-9]*`, `gpt-5*` without
  `gpt-5-chat*`, and `gpt-6*`). An HTTP 400 on non-reasoning models is
  reported but unverified, so gpt-4o and gpt-4.1 keep a body without
  `include`.
- `ReplayOutputItems` makes the adapter capture each turn's output items
  and `translateMessagesResponses` emit them verbatim on later requests
  ([§3.1](#31-replayfields-rules)). The same rules set it as
  `IncludeEncryptedReasoning`: replay is documented for stateless
  reasoning models, and replaying item ids and `status` to a
  non-reasoning model is unverified, so gpt-4o, gpt-4.1, and gpt-5-chat
  retain no output items and keep the reconstructed shape. The two
  flags are separate because the include value and verbatim replay can
  fail independently on a future model; the rules test pins that they
  are set together.
- `SystemAsDeveloperMessage` sends the system prompt as the first `input`
  item, `{"type":"message","role":"developer","content":[{"type":"input_text","text":…}]}`,
  and omits `instructions`. From GPT-6.2 on, OpenAI places `instructions`
  after the input, so the system prompt is billed uncached on every turn:
  with a prompt of about 3,400 tokens in a tool loop, the second turn
  cached 1,901 of 5,360 input tokens on `gpt-6.2-sol` and 1,881 of 5,340 on
  `gpt-6.3-astra`, against 5,276 and 5,256 with the developer item (probed
  2026-12-28). GPT-6.1, GPT-6 and GPT-5.6 cache the prompt either way and
  keep `instructions`. Without a system prompt no item is added. The batch
  path builds the same shape.

  Because the system prompt then sits inside `input`, a changed system
  prompt counts as a history edit ([§3.1](#31-replayfields-rules)): the
  replayed reasoning is removed and nothing is read from the cache (probed
  2026-12-28 on `gpt-6.2-sol` and `gpt-6.3-astra`). A change to
  `instructions` leaves the reasoning in place (probed).

Like the Chat Completions `openaiRequest`, the Responses adapter's
`responsesRequest` carries the resolved flags as steering fields and a
`MarshalJSON` that projects the wire body they select — the Codec
invariant (one resolved quirks struct drives both the send and parse
paths) now holds for Responses as it does for Chat, Anthropic, and
Gemini.

### 2.2 Rule and Registry

```go
type Rule struct {
    ProviderType string        // exact RunConfig provider.type
    ModelMatch   string        // path.Match glob; "" matches all models
    Endpoint     string        // exact endpoint profile; "" matches every endpoint
    Description  string        // required; surfaces in traces and CLI introspection
    LastVerified time.Time     // set via Date("YYYY-MM-DD"); see LastVerified below
    Apply        func(*ProviderQuirks)
}

type Target struct {
    ProviderType string
    Endpoint     string // endpoint profile; "" means not stated
    Model        string
}

type Registry struct { /* unexported */ }
func NewRegistry(rules []Rule) *Registry
func DefaultRegistry() *Registry
func (r *Registry) Resolve(t Target) ProviderQuirks
func (r *Registry) ResolveWithRules(t Target) (ProviderQuirks, []Rule)
func RuleMatches(rule Rule, t Target) bool
```

<a id="lastverified"></a>
**`LastVerified`.** The date the rule's evidence was last checked, and
the Description says which kind of evidence that was:

- **probed**: a live request on the stated surface returned the
  behaviour the rule encodes. The date is the probe's date, and the
  Description names what was probed (model, surface, and the scope, such
  as "first turn only") where it is narrower than the rule's glob.
- **documented**: the behaviour comes from vendor documentation only.
  The date is when the documentation was read, and the Description
  says `(documented, not probed)` or `(documented)`.
- **inferred**: no direct source; the behaviour is reasoned from a
  sibling model or a documented default. The Description says
  `(inferred)`.

Changing a rule's behaviour, or re-checking its evidence, moves the
date; editing only its wording does not. `TestRuleStaleness` logs every
rule more than 180 days old as a prompt to re-verify, fails a date in
the future, and fails a rule dated 2026-10-29 or later whose
Description contains none of the words `probed`, `documented` or
`inferred`. Rules dated earlier predate the convention and gain a label
when they are next re-verified. `stirrup providers quirks` reports the
same 180-day flag as `stale`.

`Target.Endpoint` is the provider's
[endpoint profile](providers.md#endpoint-profiles)
(`provider.EndpointProfileFor`): the declared
`provider.endpointProfile`, or `openai` / `generic` derived from
`baseUrl`, and empty for provider types that do not speak the OpenAI
wire, except that the Bedrock adapter resolves Claude models under
`bedrock` (see [Bedrock](#bedrock)). A rule with an empty `Endpoint`
matches every endpoint; a rule
with an `Endpoint` matches only that profile. An empty
`Target.Endpoint` means the endpoint is not stated, and endpoint-scoped
rules do not fire for it, so a capability only some endpoints implement
resolves as unsupported. Every lookup passes the endpoint: the OpenAI
adapters, the batch body marshaller (which receives the profile at
construction), and the loop-side context window, tool choice,
structured result, tool search and judge structured-output lookups, so
for the built-in rules adapters and the loop resolve identically,
Bedrock excepted. The loop-side lookups use
the built-in registry only: an `openai-compatible` adapter with a
`compatProfile` also applies that profile's rules, which the loop does
not see. The `openai quirks resolved` and
`openai-responses quirks resolved` DEBUG lines carry the profile as
`provider.endpoint_profile`.

Composition is **specificity-then-declaration-order**: rules with a
longer `ModelMatch` glob run later so their writes override earlier
rules. At equal glob length an endpoint-agnostic rule runs before an
endpoint-scoped one, so the rule naming the endpoint wins; remaining
ties break on declaration order. An empty `ModelMatch` is treated as
length 0 and matches every model, so a "default for this provider" rule
can be declared once and overridden by a specific glob. The `gpt-5*` +
`gpt-5-chat*` carve-out in `BuiltinRules()` is the worked example. Glob
length dominates endpoint scope: an endpoint-scoped rule cannot outrank
a longer endpoint-agnostic glob unless it repeats that longer glob.

<a id="bedrock"></a>
**Bedrock.** The Bedrock adapter reuses the `anthropic` rules rather
than carrying its own. `provider.BedrockQuirksTarget` takes the last
`/`-separated segment of the model id (so a foundation-model or
inference-profile ARN reduces to its model id), drops one leading
label other than `anthropic` (in practice a cross-region prefix such
as `us.`, `eu.` or `global.`), and resolves an id of the form
`anthropic.<id>` as
`Target{ProviderType: "anthropic", Endpoint: "bedrock", Model: <id>}`.
The rules match the remainder by glob, so a version suffix such as
`-v1:0` does not stop a `claude-sonnet-5*` rule from firing. Every
other id, including an application inference profile ARN, resolves as
provider type `bedrock`, which no built-in rule names. An `anthropic`
rule scoped to the `bedrock` endpoint (`quirks.EndpointBedrock`)
applies to Claude on Bedrock only; no built-in rule uses it yet.

The Converse request carries none of the Messages API features most
`anthropic` flags gate (tool choice, prompt caching, tool search,
structured tool results, tool examples, effort), so
`provider.ResolveBedrockQuirks` keeps only
`Anthropic.OmitSamplingParams` and the rules whose writes changed it in
apply order. The `bedrock quirks resolved` line, the
`provider.quirk.applied` span attribute and
`stirrup providers quirks --provider bedrock` report that reduced
result. A kept rule's description may also name an effort level the
reduction discarded. The loop-side capability lookups resolve a Bedrock
selection as provider type `bedrock`, so they see no tool choice,
structured results or tool search, which matches what the adapter
sends.

`DefaultRegistry()` is constructed once via `sync.Once` and is
read-only after construction. Tests inject custom registries via
each adapter's exported `Registry *quirks.Registry` field.

### 2.3 ReplayFields path syntax

`ReplayFields` lists assistant-message field paths to capture from a
provider response. The path grammar is intentionally narrow:

```
path     := segment ( "." segment )*
segment  := key ( "[]" )?
key      := [A-Za-z_][A-Za-z0-9_]*
```

`[]` always means "iterate every element" of an array. A path that
ends in `[]` is a syntax error (it would name a value rather than a
field). Indexed access (`[0]`) is intentionally NOT supported in v1:
a rule that pins a single index is almost certainly modelling
provider behaviour wrong.

The parser sits in `quirks/replay.go` so both adapters share one
implementation. `BuiltinRulesValidate` and the
`TestBuiltinRulesValidate_ReplayFieldsPathsAreSyntacticallyValid`
test catch malformed paths at registry-build time.

## 3. Wave 2 rules (`BuiltinRules`)

| ProviderType        | ModelMatch         | Description                                                          |
|---------------------|--------------------|----------------------------------------------------------------------|
| `openai-compatible` | `o[1-9]*`          | OpenAI reasoning-class (o-series): omit sampling params              |
| `openai-compatible` | `gpt-5*`           | OpenAI gpt-5 family: omit sampling params                            |
| `openai-compatible` | `gpt-5-chat*`      | OpenAI gpt-5-chat carve-out: chat-class accepts sampling params      |
| `openai-compatible` | `*/o[1-9]*`        | OpenAI reasoning-class via gateway prefix (OpenRouter-style ids): same as `o[1-9]*` |
| `openai-compatible` | `*/gpt-5*`         | OpenAI gpt-5 family via gateway prefix (OpenRouter-style ids): same as `gpt-5*` |
| `openai-compatible` | `*/gpt-5-chat*`    | OpenAI gpt-5-chat carve-out via gateway prefix: same as `gpt-5-chat*` |
| `openai-compatible` | `gpt-5.6*`         | OpenAI gpt-5.6 family: a request with tools fails before send (tool calling needs `openai-responses`; probed on `gpt-5.6-sol` and `gpt-5.6-luna`). Endpoint profile `openai` only |
| `openai-compatible` | `gpt-6*`           | OpenAI gpt-6 family: omit sampling params, strict tools, `reasoning_effort` `low`..`xhigh` (`max` is a 400 on Chat Completions); a request with tools fails before send (tool calling needs `openai-responses`) |
| `openai-compatible` | `*/gpt-6*`         | OpenAI gpt-6 family via gateway prefix: omit sampling params, `reasoning_effort` `low`..`max`; tools are allowed (OpenRouter accepted tools with `low` and `high`, probed 2026-10-29, and with `low`, `xhigh` and `max`, probed 2026-12-28) |
| `openai-compatible` | `~openai/gpt-[alst]*-latest` | OpenRouter's `astra`, `sol`, `terra` and `luna` latest aliases, which the `*/gpt-6*` globs miss: same quirk set, structured outputs included (effort probed 2026-12-28; `~openai/gpt-mini-latest` stays unmatched) |
| `openai-compatible` | `deepseek-v4*`     | DeepSeek v4: replay `reasoning_content`, omit sampling params, legacy `max_tokens`, `reasoning_effort` (threaded) |
| `openai-compatible` | `deepseek-flash*`  | DeepSeek V4.1 Flash: same quirk set as `deepseek-v4*` (threaded) |
| `openai-compatible` | `deepseek/deepseek-flash*` | DeepSeek V4.1 Flash via OpenRouter: omit sampling params, legacy `max_tokens`, `reasoning_effort`; no replay (probed 2026-10-18) |
| `openai-compatible` | `deepseek/deepseek-v4*` | DeepSeek v4 via OpenRouter: same quirk set as `deepseek/deepseek-flash*` (probed 2026-10-18) |
| `openai-compatible` | `~deepseek/deepseek-flash-latest`, `~deepseek/deepseek-v4-flash-latest`, `~deepseek/deepseek-pro-latest` | DeepSeek via OpenRouter `~`-prefixed latest aliases (the `~` defeats the two globs above), one exact rule per alias: same quirk set, taken from the probed gateway ids; listed by OpenRouter 2026-10-18, aliases themselves not probed |
| `gemini`            | `*`                | Gemini: off `streamFunctionCallArguments` (post-#191 default)        |
| `gemini`            | `gemini-3*`        | Gemini 3: preserve `thoughtSignature` as a sibling of `functionCall` on each `parts[]` element (parse-side only) |
| `gemini`            | `gemini-3.6*`      | Gemini 3.6: tool results on `role:"user"` (`role:"function"` is a 400 on AI Studio, still accepted by Vertex); omit deprecated sampling params; thinking levels `minimal`/`low`/`medium`/`high` |
| `gemini`            | `gemini-3.7*`      | Gemini 3.7: tool results on `role:"user"` (same surface split as 3.6); omit deprecated sampling params; thinking levels `low`/`medium`/`high` (`minimal` is a 400 on Vertex and AI Studio alike) |
| `gemini`            | `gemini-3.8*`      | Gemini 3.8: identical to `gemini-3.7*` (probed on both surfaces 2026-09-29) |
| `openai-responses`  | `*`                | OpenAI Responses: typed input items, `max_output_tokens`, `store:false`; top-level `parallel_tool_calls`; accepts schema examples (#222, #332) |
| `openai-responses`  | `*`                | OpenAI Responses: `prompt_cache_key` from the per-run cache key (probed 2026-12-28) |
| `openai-responses`  | `*`                | OpenAI Responses: native `tool_choice` (`auto`/`required`/`none`/named function); a history ending on an assistant message is accepted (`required`, `none` and named probed 2026-12-28) |
| `openai-responses`  | `o[1-9]*`          | OpenAI Responses o-series: strict tools; request `reasoning.encrypted_content`; replay output items; omit sampling params (documented, not probed) |
| `openai-responses`  | `gpt-5*`           | OpenAI Responses gpt-5 family: strict tools; request `reasoning.encrypted_content`; replay output items; omit sampling params (strict and include probed on `gpt-5.4` to `gpt-5.6`, replay on `gpt-5.6-sol`; `temperature` is a 400 on `gpt-5.5` and `gpt-5.6`, and its omission is conservative on `gpt-5.4`, which accepts it; earlier ids documented) |
| `openai-responses`  | `gpt-5.4*`         | OpenAI Responses gpt-5.4: `reasoning.effort` `low`..`xhigh` (probed 2026-12-28) |
| `openai-responses`  | `gpt-5.5*`         | OpenAI Responses gpt-5.5: `reasoning.effort` `low`..`xhigh`; omit sampling params (probed 2026-12-28) |
| `openai-responses`  | `gpt-5.6*`         | OpenAI Responses gpt-5.6 family: `reasoning.effort` `low`..`max`; omit sampling params (probed 2026-12-28) |
| `openai-responses`  | `gpt-5-chat*`      | OpenAI Responses gpt-5-chat carve-out: accepts sampling params; no `reasoning.encrypted_content` include or output replay (inferred, not probed) |
| `openai-responses`  | `gpt-6.[2-9]*`     | OpenAI Responses gpt-6.2 and later 6.x: system prompt as a leading `developer` input message in place of `instructions` (probed on `gpt-6.2-sol` and `gpt-6.3-astra`, 2026-12-28) |
| `openai-responses`  | `gpt-6*`           | OpenAI Responses gpt-6 family: the `gpt-5*` reasoning rules plus omit sampling params and `reasoning.effort` `low`..`max` (probed 2026-12-28) |
| `anthropic`         | `*`                | Anthropic: `tool_choice.disable_parallel_tool_use` (#222) |
| `anthropic`         | `*`                | Anthropic: tool examples on the native `input_examples` field (probed 2026-09-30) |
| `anthropic`         | `*`                | Anthropic: prompt caching via `system` `cache_control` breakpoint plus top-level automatic `cache_control` (the latter on keyed requests only) |
| `anthropic`         | `claude-opus-4-5*` | Anthropic Claude Opus 4.5: effort `low`/`medium`/`high` |
| `anthropic`         | `claude-opus-4-6*` | Anthropic Claude Opus 4.6: effort `low`/`medium`/`high`/`max` |
| `anthropic`         | `claude-sonnet-4-6*` | Anthropic Claude Sonnet 4.6: effort `low`/`medium`/`high`/`max` |
| `anthropic`         | `claude-opus-4-7*` | Anthropic Claude Opus 4.7: omit sampling params (400 on non-default temperature/top_p); effort `low`..`max` |
| `anthropic`         | `claude-opus-4-8*` | Anthropic Claude Opus 4.8: same as `claude-opus-4-7*` |
| `anthropic`         | `claude-sonnet-5*` | Anthropic Claude Sonnet 5.x: same as `claude-opus-4-7*` (probed on 5, 5.5 and 5.6) |
| `anthropic`         | `claude-opus-5*`   | Anthropic Claude Opus 5.x: same as `claude-opus-4-7*` (probed on 5, 5.5 and 5.6) |
| `anthropic`         | `claude-fable-5*`  | Anthropic Claude Fable 5.x: same as `claude-opus-4-7*` (probed on 5, 5.1 and 5.2) |
| `anthropic`         | `claude-mythos-5*` | Anthropic Claude Mythos 5.x: same as `claude-opus-4-7*` (documented, not probed) |
| `anthropic`         | `claude-sonnet-5-[5-9]*`, `claude-opus-5-[5-9]*` | `tool_choice` auto only (`any`/`tool` are a 400; probed on 5.5 and 5.6, inferred for later 5.x) |
| `anthropic`         | `claude-fable-5-[1-9]`, `claude-fable-5-[1-9][^0-9]*`, `claude-mythos-5-[1-9]`, `claude-mythos-5-[1-9][^0-9]*` | `tool_choice` auto only (probed on Fable 5.1 and 5.2, documented for Mythos 5.1 and 5.2, inferred for later 5.x) |
| `anthropic`         | `claude-opus-4-[5-8]*` | Anthropic Claude Opus 4.5–4.8: native BM25 tool search with `defer_loading` (probed on `claude-opus-4-5`, first turn only) |
| `anthropic`         | `claude-sonnet-4-[5-6]*` | Anthropic Claude Sonnet 4.5–4.6: native BM25 tool search with `defer_loading` (probed on `claude-sonnet-4-6` including the `pause_turn` resend; Sonnet 4.5 not probed) |
| `anthropic`         | `claude-haiku-4-5*` | Anthropic Claude Haiku 4.5: native BM25 tool search with `defer_loading` (probed: stream, replay, router switch, `pause_turn`, batch) |
| `anthropic`         | `claude-opus-5*`   | Anthropic Claude Opus 5.x: native BM25 tool search with `defer_loading` (probed on `claude-opus-5-5`, first turn only, and `claude-opus-5-6`, first turn and replay) |
| `anthropic`         | `claude-sonnet-5*` | Anthropic Claude Sonnet 5.x: native BM25 tool search with `defer_loading` (probed on `claude-sonnet-5-5`: first turn, unanswered-call resend (no paused turn produced), trimmed history; `claude-sonnet-5-6`: first turn and replay) |
| `anthropic`         | `claude-haiku-5*`  | Anthropic Claude Haiku 5.5: native BM25 tool search with `defer_loading` (probed, first turn only) |
| `anthropic`         | `claude-fable-5*`  | Anthropic Claude Fable 5.x: native BM25 tool search with `defer_loading` (probed on `claude-fable-5-1`, first turn only, and `claude-fable-5-2`, first turn and replay) |
| `anthropic`         | `claude-mythos-5*` | Anthropic Claude Mythos 5.x: native BM25 tool search with `defer_loading` (documented, not probed) |
| `openai-responses`  | `gpt-5.[4-9]*`     | OpenAI Responses gpt-5.4 and later 5.x: hosted `tool_search` with `defer_loading` (probed on `gpt-5.4-mini`: stream, verbatim replay, namespaces, batch; `gpt-5.5` first turn only; see [providers.md](providers.md#hosted-tool-search)). Endpoint profile `openai` only |
| `openai-responses`  | `gpt-6*`           | OpenAI Responses gpt-6 family: hosted `tool_search` with `defer_loading` (probed on `gpt-6-luna`, `gpt-6.1-terra` and the 6.2 and 6.3 models: first turn and verbatim replay; `gpt-6-astra` first turn only). Endpoint profile `openai` only |
| `anthropic`         | `claude-opus-4-[7-8]*`, `claude-mythos-5*` | Structured outputs via `output_config.format` `json_schema` (documented, not probed) |
| `anthropic`         | `claude-opus-5*`, `claude-sonnet-5*`, `claude-fable-5*` | Structured outputs via `output_config.format` `json_schema` (probed beside `effort` on `claude-opus-5-6`, `claude-sonnet-5-6` and `claude-fable-5-2`, 2026-12-28; inferred for the other ids) |
| `anthropic`         | `claude-haiku-5*`  | Anthropic Claude Haiku 5.5: structured outputs via `output_config.format` `json_schema`, alone and beside `effort` (probed 2026-10-29: schema-conformant verdict) |
| `openai-compatible` | `gpt-5*`, `gpt-6*` | Structured outputs via `response_format` `json_schema` with `strict: true` (probed on `gpt-5.4` onwards, 2026-12-28; earlier ids documented) |
| `openai-compatible` | `*/gpt-5*`         | OpenAI gpt-5 family via gateway prefix: structured outputs via `response_format`; enforcement depends on the gateway (probed on `openai/gpt-5-nano` via OpenRouter 2026-10-29: schema-conformant verdict) |
| `openai-compatible` | `*/gpt-6*`         | OpenAI gpt-6 family via gateway prefix: structured outputs via `response_format`; enforcement depends on the gateway (documented, not probed) |
| `openai-compatible` | `~openai/gpt-[alst]*-latest` | The same for OpenRouter's GPT latest aliases (inferred) |
| `openai-responses`  | `gpt-5*`, `gpt-6*` | Structured outputs via `text.format` `json_schema` with `strict: true` (probed on `gpt-5.4` onwards, 2026-12-28; earlier ids documented) |

The structured-output rows set `OutputSchemaCapability`, described in
[§3.4](#34-structured-outputs); no Gemini model carries one.

The ten tool search rules set `ToolSearchCapability`, which the loop
reads under [lazy tool loading](configuration.md#lazy-tool-loading) to
choose the provider's native search over the harness `tool_search`
tool. They are positive allow-lists: Claude Opus 4.1 and earlier,
Sonnet 4, Bedrock, Gemini, OpenAI Chat Completions and Responses models
before gpt-5.4 match none of them and keep the harness search. Bedrock
keeps the harness search because the adapter uses Converse, and
Anthropic documents server-side tool search on Bedrock only through
InvokeModel. The two `openai-responses` rules carry
`Endpoint: "openai"`, so a provider whose endpoint profile is `generic`
(any custom `baseUrl` with no declared profile), `azure-openai`, or
`bedrock-mantle` keeps the harness search. `azure-openai` and
`bedrock-mantle` are accepted but resolve like `generic` until probed:
no rule is scoped to either because neither has been probed with hosted
`tool_search`. `generic` has no rules by design, because a gateway can
return 200 while stripping the hosted search entry and every
`defer_loading`. The Anthropic rules select the `bm25` variant; the
adapter also accepts `regex`. See
[Anthropic tool search](providers.md#tool-search) for the Anthropic
wire shape.

`claude-opus-4-6*`, `claude-sonnet-4-6*`, and `claude-haiku-4-5*` get no
sampling rule — those models still accept a non-default temperature — and
`claude-haiku-4-5*` and `claude-sonnet-4-5*` get no effort rule because
they reject the `output_config.effort` key itself. `claude-mythos-preview` (the Mythos 5 predecessor) is also
unmatched: its sampling-param behaviour is not confirmed against a live
capture, so a rule is added once verified rather than assumed from the
Fable 5 family resemblance.

The `gpt-4o-mini*` strict-mode rule is deliberately narrower than
`gpt-4o*`: OpenAI's structured-outputs guide lists bare `gpt-4o` as
supporting strict mode too, but that has not been verified against a
current snapshot, and a wider glob risks a 400 on a deployment whose
`gpt-4o` snapshot diverges from the guide. `TestBuiltinRulesStrictMode`
pins the negative case (bare `gpt-4o` gets no rule) so widening the
glob is a deliberate, tested edit rather than an accidental regression.

Claude Sonnet and Opus from 5.5 on, and Fable and Mythos from 5.1 on,
reject forced tool choice (`tool_choice` `any` or `tool`) with an HTTP
400, while `auto`, `none`, and `auto` with `disable_parallel_tool_use`
still work. Their rules narrow `ToolChoice` to `{Supported, Auto}`, which
makes the missed-tool escalation policy pick its prompt fallback instead of
forcing a tool, and makes the adapter emit no `tool_choice` for a forced
request. The rules also cover later 5.x ids, which is inferred: a missing
rule ends the run with a 400, while a needless one costs only the prompt
fallback. Fable and Mythos take two globs each, `-5-[1-9]` and
`-5-[1-9][^0-9]*`, because `-5-[1-9]*` would match a dated Fable 5 id such
as `claude-fable-5-20260607`. The second glob also covers suffixed ids such
as `claude-fable-5-1@20260901` and `claude-fable-5-1:beta`. Mythos is covered from documentation only.
Claude Opus 5, Sonnet 5, Fable 5 and every Haiku still accept forced tool
choice. A Claude id on Bedrock resolves the same rules behind its
`anthropic.` and cross-region prefixes.

GPT-5.6 on Chat Completions rejects every request with tools, including one
with no `reasoning_effort`. The `gpt-5.6*` rule sets `ToolsRequireResponses`
on the `openai` endpoint profile only, because no other host has been
probed; elsewhere the request is sent as built.

GPT-6 tool calling is Responses-only for Astra and 6.1 Sol, and available
on Chat Completions for Sol and Luna only at `reasoning_effort: "none"`,
which the harness never sends. The first-party `gpt-6*` rule therefore
sets `ToolsRequireResponses`, and a request with tools fails before send
with an error naming `openai-responses`. The gateway `*/gpt-6*` rule does
not, because a gateway may translate to the Responses API itself.

On `openai-responses`, the `o[1-9]*`, `gpt-5*`, and `gpt-6*` rules set
`StrictMode`. An omitted `strict` on that surface means strict when
possible with a silent non-strict fallback, so the harness pins
`strict: true` and the strict-schema rewriter rejects a construct it
cannot express (`$ref`, `oneOf`, `anyOf`, `allOf`, `patternProperties`,
tuple `items`), matching the Chat Completions `gpt-5*` rule. MCP servers
built on FastMCP or Pydantic declare an `Optional[...]` parameter as an
`anyOf` with `null`, so such a tool cannot be normalised. Both adapters
send that one tool with its original schema and an explicit
`strict: false` rather than failing the request, and keep every other
tool strict. The fallback is explicit because an omitted `strict` would
mean strict-when-possible on this surface, and it is not configurable.
The cost is that the affected tool loses constrained decoding; the
harness still validates each tool input against the original schema
before dispatch, so the input guarantee is unchanged. Each fallback
logs one WARN ([§5](#5-operator-surface)). Only a schema that does not
parse as JSON still fails the request before send. The same
three rules set `IncludeEncryptedReasoning` and `ReplayOutputItems`
([§3.1](#31-replayfields-rules)); the `gpt-5-chat*` carve-out clears
both because the chat snapshots do not reason. `StrictMode` and
`IncludeEncryptedReasoning` are probed on OpenAI's API from `gpt-5.4` on;
`ReplayOutputItems` is probed on `gpt-5.6-sol` and the 6.x ids only
(`gpt-6-luna`, `gpt-6.1-terra`, `gpt-6.2-sol`, `gpt-6.3-astra`) and
documented for the rest. The o-series and earlier `gpt-5` ids are
documented only, and the carve-out is inferred.

Strict normalisation makes every optional property required and
nullable, so a model omits an optional argument by sending an explicit
`null`. The harness validates each call against the tool's original
schema, which has no `null` for that property. Both OpenAI adapters
(streaming, and the batch path that fabricates the same events) therefore
drop a top-level argument whose value is `null` when the tool was sent
with `strict: true`, the property was not in the original `required`
list, and its original `type` does not admit `null`. A `null` for a
required property, or for a property the original schema declares
nullable, is kept and reaches validation unchanged, and a tool sent with
`strict: false` is never touched. Only top-level arguments are affected;
the original schema and the harness-side validation are not modified.
Stored Responses output items keep the model's `null` values, so verbatim
replay sends exactly what the model produced. The replay consistency
check ignores those stripped `null` values when it compares a stored
`function_call` with the persisted `tool_use` input, so stripping alone
never forces a turn to be reconstructed.

Temperature on `openai-responses` follows the model and the projected
effort. The `o[1-9]*`, `gpt-5*` and `gpt-6*` rules set
`OmitSamplingParams`, so no o-series, GPT-5.x or GPT-6 model receives
`temperature`; only the `gpt-5-chat*` carve-out clears it. OpenAI
documents that its reasoning models reject sampling parameters unless
the effort is `none`, and omitting them is accepted at every effort,
so the rules omit them even for models whose default effort is `none`,
such as GPT-5.4. On any other Responses model the adapter drops
`temperature` whenever it sends a `reasoning.effort`, applying the
GPT-6 guidance ("when reasoning effort is not none, remove
temperature") to every model, and logs the same suppression warning.
The
`temperature` rejection is probed on OpenAI's Responses API for `gpt-5.5`,
`gpt-5.6` and the `gpt-6.x` models; the `gpt-5.4` family accepts it at its
default effort (2026-12-28).

The `gemini-3.6*` and `gemini-3.7*` rules sit alongside the broader
`gemini-3*` rule rather than replacing it: glob resolution sorts by
length ascending, so a 3.7 model accumulates the `gemini-3*`
`thoughtSignature` replay *and* the family-specific flags. The two
rules are separate despite sharing two of three flags because the
thinking-level allow-lists differ, and merging them behind a wider glob
would assert that `minimal` works on 3.7 — the one level it rejects.

The `gemini-3*` schema-lint rule (`SchemaUnsupportedFeatures: pattern,
format`) takes a conservative reject-at-build-time position: Gemini's
function-declaration Schema dialect does not reliably honour the
JSON-Schema `pattern` and `format` keywords across the Gemini 3.x
rollout — some surfaces silently ignore them, others reject the
request outright — so the harness rejects a tool schema that uses
either keyword rather than risk the wire transform silently dropping
a validation rule. The built-in tool schemas do not use either
keyword, so the rule only catches operator-supplied or MCP-imported
schemas.

The first `openai-responses / *` rule pins the Responses-specific
behaviour flags (`OpenAIResponsesBehaviourFlags`) to their zero values so
the resolved struct, not the adapter, is the source of truth for the
Responses send path; the pinned values reproduce the adapter's prior
hard-coded shape byte-for-byte. The second sets `PromptCacheKey`; it is
a separate rule so its `LastVerified` date covers only that claim. See
[§2.1](#21-providerquirks).

The compat profile rules for Z.ai GLM are registered separately via
`harness/internal/provider/compat/zai/CompatRules()`; they are not in
`BuiltinRules()` and only load when `provider.compatProfile =
"zai-glm"` is set. See [§6](#6-zai-compat-placement) for the rule set.

### 3.1 ReplayFields rules

`ReplayFields` rules are no longer uniformly parse-side. Every
adapter captures the named paths from its decoded stream into a
per-stream accumulator; what happens next splits into two classes,
recorded by a mandatory Description suffix:

- **`(threaded)`** — the openai-compatible adapter additionally
  round-trips the capture. When the stream completes, the
  accumulator is flattened onto the `message_complete` event's
  `ReplayFields` (per path: if every captured value is a string,
  the pieces are concatenated in arrival order and marshalled as
  one JSON string — the streamed-string case, e.g.
  `reasoning_content` arriving across many chunks; otherwise the
  last captured value is marshalled verbatim, snapshot semantics).
  The agentic loop attaches the map to the assistant `Message` it
  persists, and on subsequent requests the adapter emits each
  qualifying entry as a top-level key on the assistant wire
  message. Qualifying means: the path is named by the quirks
  resolved for *that* stream (the registry stays the single source
  of truth — state captured under another model's rules is never
  replayed), the path is single-segment (no `.`, no `[]`), and it
  does not collide with a canonical message key (`role`, `content`,
  `tool_calls`, `tool_call_id`, `name`). Non-qualifying paths are
  silently skipped at runtime; first-party rules that declare one
  fail the registry's build-time test instead.
- **`(parse-side only)`** — the capture surfaces in the length-only
  observability summaries below but is not round-tripped via this
  surface. The Gemini 3 `thoughtSignature` rule stays in this
  class: Gemini's real round-trip is the typed block-level
  `ContentBlock.ThoughtSignature`, and the ReplayFields capture is
  corroborating observability.

`TestBuiltinRulesReplayFieldsSuffix` enforces the convention: a
ReplayFields rule's Description must end in exactly one of the two
markers, openai-compatible rules must be `(threaded)` with
threadable paths, and other providers must be `(parse-side only)`.

The `openai-responses` adapter owns two further keys outside the rule
registry. It writes them only when the resolved rules set
`ReplayOutputItems` (the reasoning families; see
[§3](#3-wave-2-rules-builtinrules)); on any other model nothing is
captured and every turn is reconstructed.

- `openai_responses.output` holds the turn's ordered `reasoning`,
  `message`, and `function_call` output items as a JSON array. The
  `response.completed` event's `output` array is preferred because it
  carries the final `encrypted_content`; the
  `response.output_item.done` items, ordered by `output_index`, are the
  fallback. The output-only `created_by` field is stripped from every
  item, as the official SDK does before resending one.
- `openai_responses.origin` records where the items came from: the
  model id and the first 12 hex characters of the SHA-256 of the
  adapter's base URL. The URL itself is never stored.

The next request's `translateMessagesResponses` emits the stored items
verbatim, as semantically identical JSON (compacted; HTML-escaped): ids,
`status`, assistant `phase`, and `encrypted_content` included, in place
of the reconstructed phase-less message. It does so only when all of the
following hold, and reconstructs the turn otherwise:

- the stored origin equals the request's model and endpoint, so a
  router switch to another model or provider never sends reasoning
  minted elsewhere;
- every stored item passes the same checks as capture (below), so an
  edited array is refused;
- the items still describe the persisted message: each `tool_use` block
  matches one stored `function_call` by `call_id`, name, and arguments
  (compared as JSON values), no id is duplicated or left unmatched, and
  the stored `output_text` equals the concatenated text blocks.

Replay is all-or-nothing per turn, because partial replay (ids without
their partner items, or reasoning without `encrypted_content`) is
reported to return HTTP 400. A turn is not stored (one WARN naming the
reason, with sizes and item types only) when it is incomplete
(`response.incomplete`, an item whose `status` is not `completed`, or a
trailing `reasoning` item); when it has an item of any other type, a
`reasoning` item without `encrypted_content`, a `function_call` without
`call_id`, or a `message` that is not assistant output made of
`output_text` and `refusal` parts; or when its items exceed 1 MiB.
Incomplete items are therefore never stored. The size of
`encrypted_content` is unmeasured: the 1 MiB cap is a guard, not a
measurement. The missing-`encrypted_content` WARN fires once per adapter
and logs at DEBUG afterwards, since an endpoint that never returns the
field would otherwise warn on every turn.

Stored items are resent with their message, so the loop's context
estimate and the sliding window count every `ReplayFields` value at four
bytes per token; the same rule covers DeepSeek and GLM
`reasoning_content`. A context strategy that summarises or drops an
assistant message drops its stored items with it, and one that edits
the message's text or tool calls triggers the reconstruction fallback.

From GPT-6.2 on, OpenAI drops replayed reasoning after a history edit,
such as a change to an earlier input item or an added tool: the request
still returns 200 and the final response lists each removal in
`input_transformations` with the reason `prefix_mismatch`. Earlier models
keep the reasoning. Reasoning replayed to a different model is removed
with the reason `model_mismatch` (both probed 2026-12-28). The adapter
logs the removals ([§5](#5-operator-surface)).

The dotted keys are never threaded by the Chat Completions adapter
(they are not single-segment paths and no rule names them), and the
JSONL trace drops them with the rest of `ReplayFields`. The batch path
never captures output items: `fabricateStream` produces no
`ReplayFields`, so a batched turn is reconstructed on the next request
even on a reasoning model. The eval `ReplayProvider` gap below applies
the same way.

Known limitation: the gRPC `BatchAdapter` shares the
openai-compatible request builder, so the outbound half rides along
for batch submissions — but its result-parse path
(`fabricateStream`) has no ReplayFields capture, so nothing is
accumulated to replay. Multi-turn tool-calling against DeepSeek v4
thinking mode through the batch path therefore still fails with 400
on the turn after a tool call; see §9 risk 7.

A related gap exists in the eval `ReplayProvider`
(`provider/replay.go`), which replays recorded `TurnRecord`s as
streaming model responses for eval testing without live API calls.
`TurnRecord` does not carry the message-level ReplayFields state —
the trace scrubber deliberately drops it as provider-opaque — so a
live-continuation run seeded from a recording (e.g. `mineFailureTasks`)
against DeepSeek v4 thinking mode will miss `reasoning_content` on the
replayed turn and 400 on the first real tool-call request. Closing it
needs a `TurnRecord` schema change (a recording-side carrier exempt
from the scrub drop); live continuation against v4 thinking mode is
not a supported workflow today. This contrasts with
`ContentBlock.ThoughtSignature`, which rides the typed block and is
forwarded by `ReplayProvider` today, so Gemini 3 live-continuation
seeded from a recording does carry the model's prior reasoning state
into the next Vertex request — pure eval replay never resubmits it
anywhere, so forwarding it adds no leakage surface. `ReplayProvider`
also forwards Anthropic `thinking` and `redacted_thinking` blocks.
The JSONL emitter drops `ThoughtSignature` from every persisted block,
and the Anthropic adapter drops an unsigned thinking block on egress,
so a live continuation seeded from a persisted recording sends no
thinking rather than a block the API cannot verify.

The captured-fields debug log line is `quirks replay fields
captured` at slog DEBUG level. It records a per-path summary of
`{count, total_len}` only — captured values themselves are
provider-private (DeepSeek `reasoning_content`, Gemini
`thoughtSignature` — the latter is a sibling of `functionCall` on
each `parts[]` element, not a child; see `geminiPart` in
`harness/internal/provider/gemini_types.go`) and never appear in
log sinks. The same totals are mirrored onto the OTel span as
`replay_fields_captured.count` and `replay_fields_captured.total_len`,
so trace-only consumers see the rule fired without correlating
back to slog. `TestReplayFields_DeepSeekV4Flash_LogIsLengthOnly`
pins the side-channel guard on the slog side.

### 3.2 Reasoning effort

`RunConfig.reasoningEffort` is projected per adapter onto the model's
native control, gated by a per-model allow-list the rules populate:

| Adapter | Wire field | Allow-list flag | Empty list |
|---|---|---|---|
| `anthropic` | `output_config.effort` | `Anthropic.EffortLevels` | send nothing, log a warning |
| `openai-compatible` | top-level `reasoning_effort` | `OpenAI.ReasoningEffortLevels` | send nothing, log a warning |
| `openai-responses` | `reasoning.effort` | `OpenAIResponses.ReasoningEffortLevels` | send nothing, log a warning |
| `gemini` | `generationConfig.thinkingConfig.thinkingLevel` | `Gemini.ThinkingLevels` | pass through (`minimal`..`high` only) |
| `bedrock` | none | none | send nothing, log a warning |

A configured level outside a non-empty list fails before any wire bytes
are sent, with an error naming the accepted levels. The empty-list
behaviour differs by provider on purpose. Claude Haiku 4.5 and Sonnet
4.5 return a 400 on the `output_config.effort` key itself, and
non-reasoning OpenAI-compatible models reject `reasoning_effort`, so an
unprobed model on those adapters must not receive the key; the adapter
logs `reasoningEffort ignored: model has no known effort control` each
turn so the omission is visible. Every Gemini 3
model has a `thinkingLevel` control, so an unprobed Gemini model gets the
level; `xhigh` and `max` have no Gemini spelling and are always rejected.

Probed or documented acceptance (rows dated where probed):

| Models | Levels |
|---|---|
| Claude Opus 4.7 / 4.8 / 5 / 5.5 / 5.6, Sonnet 5 / 5.5 / 5.6, Fable 5 / 5.1 / 5.2 | `low` `medium` `high` `xhigh` `max` (probed) |
| Claude Mythos 5 / 5.1 / 5.2 | `low` `medium` `high` `xhigh` `max` (documented) |
| Claude Opus 4.6, Sonnet 4.6 | `low` `medium` `high` `max` (probed) |
| Claude Opus 4.5 | `low` `medium` `high` (probed) |
| GPT-6.x on `openai-responses` | `low` `medium` `high` `xhigh` `max` (probed 2026-12-28) |
| GPT-6.x on OpenAI's Chat Completions | `low` `medium` `high` `xhigh` (probed 2026-12-28; `max` is a 400) |
| GPT-5.6 Sol / Terra / Luna (`openai-responses` only) | `low` `medium` `high` `xhigh` `max` (probed on Sol and Luna 2026-12-28) |
| GPT-5.4 / 5.5 (`openai-responses` only) | `low` `medium` `high` `xhigh` (probed 2026-12-28) |
| DeepSeek v4 / V4.1 Flash (first-party) | all six; DeepSeek folds them onto `low`/`high`/`max` (documented) |
| DeepSeek v4 / V4.1 Flash via OpenRouter | all six (probed 2026-10-18; some hosts return no reasoning at the lower levels) |
| GLM-5.3 (`zai-glm` profile) | `low` `high` `max`; any other value silently becomes `max` (documented) |
| GLM-5.3 via OpenRouter (`zai-glm` profile, `z-ai/glm-5.3*`) | `low` `high` `max` (`high` and `max` accepted, probed 2026-10-29) |
| GPT-6 family via OpenRouter (`*/gpt-6*`, `~openai/gpt-[alst]*-latest`) | `low` `medium` `high` `xhigh` `max` (`low`, `xhigh` and `max` accepted, probed 2026-12-28; `high` accepted on `openai/gpt-6-luna`, probed 2026-10-29) |
| Gemini 3.6 | `minimal` `low` `medium` `high` (probed) |
| Gemini 3.7 / 3.8 | `low` `medium` `high` (probed) |

No Claude or GPT-6 model accepts `minimal`, the GPT-5.4-onward models
document no `minimal` level, and `none` is not in the `reasoningEffort`
enum. On `openai-responses` a sent
`reasoning.effort` also removes `temperature` from the request; see
[§3](#3-wave-2-rules-builtinrules). The GPT-5.x lists apply to the
Responses adapter only: the Chat Completions `gpt-5*` rules set no
effort allow-list, so an effort there is dropped with the warning above.

### 3.3 Reasoning summaries

`RunConfig.reasoningSummary` (`auto` or `off`) is projected per adapter
the same way. Each adapter also decides what an unset value projects
to; the knob stays provider-neutral because the unset case is part of
the projection, not a provider-specific field:

| Adapter | `auto` on the wire | Unset on the wire | Probed |
|---|---|---|---|
| `anthropic` | nothing; thinking is configured by `reasoningEffort` | as `auto` | n/a |
| `openai-compatible` | nothing; `reasoning_content` deltas are streamed as sent | as `auto` | no request control exists |
| `openai-responses` | `reasoning.summary: "auto"`, only beside a projected `reasoning.effort` | nothing, as `off` | `openai/gpt-5.6-luna` through OpenRouter, summary streamed (2026-10-29); OpenAI's API, `gpt-5.4` onwards, request accepted, no summary text captured (2026-12-28) |
| `gemini` | `generationConfig.thinkingConfig.includeThoughts: true`, for models whose quirks accept a thinking config or when `reasoningEffort` is set | as `auto` | Gemini 3.6 / 3.7 / 3.8 Flash and 3.1 Pro on Vertex AI and AI Studio, and 2.5 Flash on Vertex AI (2026-10-17) |
| `bedrock` | nothing; the adapter streams no reasoning text | nothing | n/a |

Gemini models that do not think reject a `thinkingConfig`, so the
Gemini adapter sends `includeThoughts` by default only where the
registry says the model accepts one: a model with a `thinkingLevels`
allow-list (the `gemini-3.6*`, `gemini-3.7*` and `gemini-3.8*` rules),
or one whose rule sets `includeThoughts` (`gemini-3.1-pro*`, and
`gemini-2.5-flash`, whose probe covered the first turn only, not a
replayed tool-calling turn). Any other model receives `includeThoughts`
only beside a configured `reasoningEffort`, which already sends a
`thinkingConfig`.

`openai-responses` requests summaries only on an explicit `auto`
because OpenAI may require organisation verification before it returns
them on its newest reasoning models. OpenAI's API accepted
`reasoning.summary: "auto"` on every model probed on 2026-12-28, but the
probe account's verification status was not recorded, so a default-on
summary could still make requests from an unverified organisation fail.
OpenRouter's Responses
endpoint accepts `reasoning.summary: "auto"` and streams the summary as
`response.reasoning_summary_text.delta` events (see
[§9](#9-open-risks) risk 12).

### 3.4 Structured outputs

`StreamParams.OutputSchema` (a name and a JSON Schema) asks the
provider to constrain the response text to the schema. It is the
alternative to forced `tool_choice` as a way to obtain a JSON verdict:
Claude Opus and Sonnet from 5.5 on, and Fable and Mythos from 5.1 on,
return a 400 on `any`/`tool`, while structured outputs are GA on every
first-party wire. The `cloud-judge` guard and the `llm-judge` verifier set it on
every call. No `RunConfig` field exposes it, and it is distinct from
`RunConfig.outputSchema`, which the loop validates harness-side on the
final answer.

Each adapter projects the schema onto its native field only when the
resolved `OutputSchema` capability advertises support and
`OutputSchema.Validate` passes: the name matches
`^[a-zA-Z0-9_-]{1,64}$` (the grammar the OpenAI wires enforce on a
schema name) and the schema is a JSON object. Otherwise the request
goes out without a schema, the adapter logs `outputSchema ignored` at
debug (unadvertised control) or warn (invalid schema), and the caller's
prompt-only JSON contract applies. The schema body is never logged.

| Adapter | Wire field | Probed |
|---|---|---|
| `anthropic` | `output_config.format: {type: json_schema, schema}`, beside `output_config.effort`; the API takes no schema name and needs no beta header | `claude-haiku-5-5`, 2026-10-29: schema alone and beside `effort: low`, both returned a bare conformant object. `claude-opus-5-6`, `claude-sonnet-5-6` and `claude-fable-5-2`, 2026-12-28: beside `effort: low`, schema-conformant |
| `openai-compatible` | `response_format: {type: json_schema, json_schema: {name, strict: true, schema}}` | `openai/gpt-5-nano` via OpenRouter, 2026-10-29: bare conformant object. OpenAI's API, `gpt-5.4` onwards, 2026-12-28: accepted |
| `openai-responses` | `text.format: {type: json_schema, name, strict: true, schema}` | OpenAI's API, `gpt-5.4` onwards, 2026-12-28: accepted; not probed on any gateway |
| `gemini` | `generationConfig.responseFormat: [{text: {mimeType: APPLICATION_JSON, schema}}]`, the repeated field the Vertex AI v1 `GenerationConfig` reference documents; sent only when a rule advertises the capability, and no built-in rule does | not probed on Vertex AI, the only surface the adapter calls |
| `bedrock` | nothing; logged at debug | n/a |
| `replay` | nothing; the recorded response is replayed | n/a |

`strict` is pinned to `true` on both OpenAI wires because the harness
only requests a schema it wants enforced; the judges' schemas are
already in the strict subset (every property required,
`additionalProperties: false`).

The Gemini projection follows the Vertex AI v1 reference (fetched
2026-10-29), which documents `responseFormat` as a repeated field and
marks the older `responseMimeType` / `responseSchema` pair and
`responseJsonSchema` as deprecated. The AI Studio `generateContent`
reference documents the same `text: {mimeType, schema}` members as a
single object, not an array. The schema is standard JSON Schema, not
the OpenAPI-subset `Schema` type that tool declarations use, so
`additionalProperties` is accepted. Until a Vertex probe confirms the
shape, no rule grants a Gemini model, so every Gemini judge stays
prompt-only. Bedrock's Converse API exposes `outputConfig.textFormat`
(the SDK carries it), but the adapter projects no structured-output
field and its [reduced resolution](#bedrock) drops the `OutputSchema`
capability the Claude rules grant, so wiring it is deferred and every
Bedrock judge is prompt-only.

The rules are positive allow-lists: Claude 5.x and Opus 4.7 and 4.8;
and gpt-5 and gpt-6 on both OpenAI wires, gateway-prefixed on Chat
Completions too. Anthropic also documents the 4.5 and 4.6 generation;
those carry no rule until probed. A model with no rule never receives
the field. Some rules are documented, not probed, and a gateway may
accept the field without enforcing it or reject it outright. Two
defences cover that: the judges' text parse runs on every response,
and a judge whose schema-bearing request is refused with a 4xx (other
than 429) re-sends it once without the schema and records the verdict
as `prompt_only`. The `openai-responses` rules are not endpoint-scoped,
and `text.format` has not been probed on the `generic`, `azure-openai`
or `bedrock-mantle` profiles; a rejection there takes the retry path.
`stirrup providers quirks --provider X --model Y` prints the resolved
`outputSchema.supported` and the rules that set it.

### 3.5 Probe record

Live probes behind the rules above, and what remains unprobed.
A probe through a gateway shows what the gateway accepts, not what the
vendor's own API does. OpenRouter returned 200 for `temperature` on a
GPT-6 model its models list marks as not supporting it, and for effort
values (`minimal` on GPT-6, `medium` on GLM-5.3) outside the vendors'
documented lists, so a 200 there is not evidence that the vendor accepts
the parameter, or that an effort value took effect: no GPT-6 probe
reported any reasoning tokens. The gateway rules therefore take their
allow-lists from the vendors' documentation, and a configured effort
outside them fails before send, where before these rules it was dropped
with a warning.

`scripts/dev/model-refresh/probe-chat.sh` reproduces the Chat
Completions rows (see the [model refresh runbook](model-refresh.md)).

| Date | Model | Surface | Request | Result |
|---|---|---|---|---|
| 2026-10-29 | `openai/gpt-6-luna` | OpenRouter Chat Completions | `tools` + `reasoning_effort: high` | 200, tool call returned; 0 reasoning tokens reported |
| 2026-10-29 | `openai/gpt-6.1-sol` | OpenRouter Chat Completions | `tools` + `reasoning_effort: low` | 200, tool call returned |
| 2026-10-29 | `openai/gpt-6-luna` | OpenRouter Chat Completions | `reasoning_effort: max`, then `minimal` | 200 for both |
| 2026-10-29 | `openai/gpt-6-luna` | OpenRouter Chat Completions | `temperature: 0.1` | 200; OpenRouter lists no `temperature` support for GPT-6, so the parameter is probably dropped before OpenAI |
| 2026-10-29 | `openai/gpt-6*` | OpenRouter models list | `supported_parameters` | `max_tokens`, `max_completion_tokens` (absent on the `gpt-6.1-terra` and `:batch` ids), `reasoning_effort`, `tools`, `tool_choice`, `structured_outputs`; no `temperature` |
| 2026-10-29 | `z-ai/glm-5.3` | OpenRouter Chat Completions, Z.AI host | streaming, `reasoning_effort: high` | 200; reasoning streamed as `delta.reasoning` plus `reasoning_details`, never `reasoning_content` |
| 2026-10-29 | `z-ai/glm-5.3` | OpenRouter Chat Completions, Relace host | `reasoning_effort: high` (streaming) and `medium` | 200 for both; no reasoning returned |
| 2026-10-29 | `z-ai/glm-5.3-flash` | OpenRouter Chat Completions, Relace host | `tools` + `reasoning_effort: max` | 200, tool call returned; `reasoning` and `reasoning_details` on the message |
| 2026-10-29 | `z-ai/glm-5.3-flash` | OpenRouter Chat Completions, Relace host | streaming, `tools` + `reasoning_effort: high` | 200, tool call streamed; no reasoning returned |
| 2026-12-28 | `openai/gpt-6.3-astra`, `openai/gpt-6.2-sol`, `~openai/gpt-{astra,sol,terra,luna}-latest` | OpenRouter Chat Completions | `tools` with `temperature: 0.1`, and with effort `low`, `xhigh`, `max` | 200 with a tool call for all; the aliases served `gpt-6.3-astra`, `gpt-6.2-sol`, `gpt-6.1-terra` and `gpt-6-luna` |

First-party probes of 2026-12-28 called `api.anthropic.com`
(`anthropic-version: 2023-06-01`, no beta header) and `api.openai.com`.
The Anthropic rows cover `claude-opus-5-6`, `claude-sonnet-5-6` and
`claude-fable-5-2`, with the same result on all three unless stated.

| Messages API request | Result |
|---|---|
| `temperature: 0.1` | 400, "`temperature` is deprecated for this model" |
| `output_config.effort` `low`, `medium`, `high`, `xhigh`, `max` | 200; `minimal` is a 400 listing `low`..`max` |
| `tool_choice` `any` or a named tool | 400; `auto` with `disable_parallel_tool_use`, and `none`, are 200 |
| Trailing assistant message; `thinking` disabled | 400 |
| `output_config.format` `json_schema` beside `effort: low` | 200, schema-conformant |
| Native BM25 tool search, first turn and second-turn replay | 200 |
| Tool `input_examples` | 200 |
| Non-strict `input_schema` with `nullable`, `examples`, `format`, `pattern`, `default` and vendor keywords | 200 |
| Strict tool with `nullable` | 400 on Opus 5.6 and Sonnet 5.6, 200 on Fable 5.2 |
| Signed thinking replayed after an edit to the system prompt, the tools or an earlier message | 400, "bound to a different conversation" (see [§9](#9-open-risks) risk 12) |
| A replayed search result with one `tool_reference` removed, thinking after it | 400, the same error |
| A replayed search result naming a tool the request does not carry (`claude-opus-5-6`, `claude-haiku-5-5`) | 400, "Tool reference … not found in available tools"; an eager tool's name or the search tool's own is 200 |

The OpenAI Responses rows cover `gpt-6.3-astra`, `gpt-6.2-astra`,
`gpt-6.2-sol`, `gpt-6.1-terra`, `gpt-6.1-sol`, `gpt-6-astra`, `gpt-6-luna`,
`gpt-5.6-sol`, `gpt-5.6-luna`, `gpt-5.5`, `gpt-5.4`, `gpt-5.4-mini` and
`gpt-5.4-nano`, except where a row names fewer.

| OpenAI request | Result |
|---|---|
| Responses, `temperature: 0.1` | 400 on `gpt-5.5`, `gpt-5.6` and `gpt-6.x`; 200 on the `gpt-5.4` family |
| Responses, `reasoning.effort` | `low`..`xhigh` 200 on all; `max` 200 on `gpt-5.6` and `gpt-6.x`, 400 on 5.4 and 5.5; `minimal` 400 on all |
| Responses, strict tools, `parallel_tool_calls: false`, encrypted-reasoning include, `prompt_cache_key` | 200 |
| Responses, `tool_choice` `required` and named, reasoning on (also `gpt-5.2`, `gpt-4.1`, `gpt-4o`) | 200 with a call, including on a history ending with the model's own no-tool answer |
| Responses, `tool_choice` `none` | 200, no call |
| Responses, `text.format` strict `json_schema` | 200 |
| Responses, hosted `tool_search`, first and second turn (6.3 Astra, 6.2 Astra and Sol, 6.1 Terra, 6 Luna) | 200 |
| Responses, verbatim replay with encrypted reasoning (6.3 Astra, 6.2 Sol, 6.1 Terra, 6 Luna, 5.6 Sol) | 200 |
| Responses, replay after edited history or an added tool | 200; 6.2 Sol and 6.3 Astra remove the reasoning (`prefix_mismatch`), earlier models keep it |
| Responses, replay after the leading `developer` message changed (6.2 Sol, 6.3 Astra) | 200; the reasoning is removed (`prefix_mismatch`) and nothing is read from the cache |
| Responses, reasoning from another model | 200, removed as `model_mismatch` |
| Responses, system prompt as `instructions` or as a `developer` item, tool loop | 5.6 Sol, 6 Luna and 6.1 Terra cache it either way; 6.2 Sol and 6.3 Astra cache it only as a `developer` item |
| Chat Completions, `tools` with no `reasoning_effort` | 400 on `gpt-5.6` and `gpt-6.x`; 200 on 5.4 and 5.5 |
| Chat Completions, `tools` with effort `low`..`xhigh` | 400 on every model from 5.4 on |
| Chat Completions, `reasoning_effort: max` without tools | 400 on every model, `gpt-6.x` included |
| Chat Completions, `temperature: 0.1` | 400 on 5.5, 5.6 and 6.x; 200 on the 5.4 family |
| Chat Completions, `max_tokens`; strict `response_format` `json_schema` | `max_tokens` 400; `response_format` 200 |

Unprobed, with the reason:

- **Claude Mythos 5.2.** The API returned 404 for the probe account, so
  its rules rest on documentation.
- **OpenAI ids that returned 404.** `gpt-6.2-cyber` and `gpt-6-cyber` are
  not available to the account. `gpt-5`, `gpt-5-nano` and `gpt-4.1-nano`
  are reported as deprecated, and `o3`, `o4-mini` and `gpt-5-chat-latest`
  were not served, so the o-series and `gpt-5-chat*` rules remain documented
  or inferred.
- **Bedrock and Azure OpenAI.** Neither surface was probed with these
  models. The `gpt-6.[2-9]*` developer-message rule and the Responses
  `tool_choice` rule are not endpoint-scoped, so both apply on Azure too.
- **Vendor-prefixed ids on Responses.** A gateway id such as
  `openai/gpt-6.2-sol` on `openai-responses` matches no `tool_choice`
  rule.
- **GLM-5.3 on Z.ai's own API.** No Z.ai credential is available, so
  `tool_stream`, `thinking: {"type": "enabled"}` and the `low`/`high`/`max`
  allow-list on `glm-5.3*` remain documented only, as do the FlashX
  (`glm-5.3-flashx`) and Prime (`glm-5.3-prime`) tiers. OpenRouter lists
  both tiers.
- **OpenRouter's handling of GPT-6 request fields.** Whether OpenRouter
  forwards `reasoning_effort` to OpenAI unchanged or normalises it, and
  whether it honours `max_completion_tokens` for the `openai/gpt-6.1-terra`
  and `:batch` ids, whose `supported_parameters` list only `max_tokens`
  while the `*/gpt-6*` rule sends `max_completion_tokens`. Answering
  either needs a request that produces measurable reasoning or a long
  output, which the short probes above did not.
- **Gemini 3.8 Flash in a harness run.** The wire facts behind the
  `gemini-3.8*` rule are probed on both surfaces, but no run of the
  harness itself has used the model: the harness refuses user-mode ADC,
  and no service account or workload identity credential is available.
  The same session would also capture parallel function calls with
  `thoughtSignature` on parts after the first, which Vertex reportedly
  rejects on replay, and the Vertex Gemini 3.x stream that enabling
  `StreamArgsV3Deltas` needs. Google's docs give two different default
  `thinkingLevel` values (`medium` on the thinking page, `high` on the
  Gemini 3 page); the harness sends a level only when one is configured.
- **Gemini 4.** The `gemini-4-*` and `gemini-helium` ids that OpenRouter
  lists match no `gemini-3*` rule, so they resolve only the provider-wide
  Gemini rules: no `thoughtSignature` replay, tool results on
  `role:"function"`, and no thinking levels.
- **Families not researched.** Qwen 3.8 (`preserve_thinking` on by
  default, `reasoning_effort` supported; the Qwen 3.6 finding that no
  wire quirk is needed has not been re-checked), Kimi K3 (Moonshot),
  MiniMax M3 and Gemma 4 have no family rules. They resolve only the
  provider-wide `*` rules, or the `*/*` gateway rules when served with a
  vendor prefix, until someone probes them.

## 4. Composition with the NormalizingAdapter

The `NormalizingAdapter` (PR #303, merged) wraps the concrete
adapter and sits **outside** the quirks layer in the call stack. The
quirks resolution is *inside* the concrete adapter's `Stream()`.
The factory order is:

```
loop.Provider
  └── NormalizingAdapter          ← outermost; tool-name normalization
        └── OpenAICompatibleAdapter
              └── quirks.Resolve  ← innermost; wire-shape/behaviour per model
```

Two separate responsibilities: tool-name normalization is a
loop→adapter concern; quirk resolution is an adapter→wire concern.
The factory composes both without either knowing about the other.

### 4.1 Strict-schema normalisation cache (`provider/strictschema_cache.go`)

`NormalizeStrictSchema` (the OpenAI structured-outputs rewrite —
`additionalProperties: false`, all properties required, optional
fields nullable-wrapped) is an expensive recursive walk, and the same
tool schema is re-sent on every turn of a run. `strictSchemaCache`
memoises the result within a single adapter instance; the factory
builds one adapter per run, so per-adapter scope matches "per-run"
caching: a tool's schema is stable within a run, and different runs
route through different adapter instances, so a cache entry from one
run cannot leak into another.

The cache key is `(model, tool-name, schema-bytes-hash)`. Including
`model` is load-bearing: a dynamic-router run can switch models turn
to turn, and a strict-mode rule may pin different models to different
strict-mode contracts (e.g. a future model with stricter
`additionalProperties` semantics). Hashing the raw schema bytes
protects against a runtime overwrite of a tool's canonical schema —
if the bytes change, the hash changes, and the stale rewrite is
bypassed.

A schema the lint rejects is cached as a fallback entry: the tool is
sent with `strict: false` on every turn, and the WARN fires only on the
call that records the entry, so it appears once per
`(model, tool-name, schema-hash)` key rather than every turn. A changed
schema or a model switch is a new key and warns again. Batch runs
build each request without the cache, so every submitted request warns.
The `schema.path` of a fallback WARN is truncated to 256 runes.

A malformed schema, meaning one that is not valid JSON or whose
`properties` or `required` has the wrong shape, cannot validate tool
input either. It is NOT cached and fails the request each time, so a
transient parse problem is not papered over.

The miss path takes a
write lock and re-checks for the key after acquiring it, so concurrent
first-misses on the same key produce exactly one normalisation call and
one `Misses` increment — this gives the cache singleflight semantics
without a separate singleflight dependency.

## 5. Operator surface

| Surface | How | Notes |
|---|---|---|
| `provider.compatProfile` on `ProviderConfig` | `RunConfig` string field | Closed enum. Only legal value in v1: `"zai-glm"`. Unknown values fail at startup via `ValidateRunConfig`. |
| `provider.endpointProfile` on `ProviderConfig` | `RunConfig` string field | Closed enum: `openai`, `azure-openai`, `bedrock-mantle`, `generic`; empty derives `openai` for OpenAI's own API and `generic` otherwise. Legal only on `openai-compatible` and `openai-responses`; `azure-openai` and `bedrock-mantle` require `baseUrl`. Selects which endpoint-scoped rules fire. See [Endpoint profiles](providers.md#endpoint-profiles). |
| `stirrup providers quirks --provider X --model Y [--base-url U] [--endpoint-profile Z]` | CLI subcommand | Prints the effective endpoint profile and resolved `ProviderQuirks` as JSON, plus `Description`, `LastVerified`, staleness flag of every contributing rule. For `--provider bedrock` the output is the reduced [Bedrock](#bedrock) resolution, lists only the rules that changed the sampling-param omission, and adds `resolvedTarget` (the provider type, endpoint and model the rules matched); `endpointProfile` stays empty because Bedrock has no RunConfig endpoint profile. For an OpenAI-wire provider the profile is derived as a run derives it: a declared `--endpoint-profile` wins, otherwise `--base-url` derives `openai` (unset or OpenAI's own API) or `generic`. `--base-url` and `--endpoint-profile` are rejected for other provider types. Side-effect-free. |
| `openai quirks resolved` / `openai-responses quirks resolved` / `gemini quirks resolved` / `anthropic quirks resolved` / `bedrock quirks resolved` slog DEBUG line (per-adapter prefix, identical body shape) | structured log | One line per Stream call, listing every contributing rule's Description in apply order. The two OpenAI lines also carry the endpoint profile as `provider.endpoint_profile`. Last entry is the rule whose writes won on overlapping fields. Emitted even when no rule fired (rules:[]) so a missing line unambiguously means "the resolution did not run". Operators writing log filters should match the exact per-adapter prefix; a generic `"quirks resolved"` substring will not find every record. |
| `provider.quirk.applied` OTel span attribute | trace attribute | Set on the active `provider.stream` span at the same point the slog DEBUG line is emitted. Carries the same `[]string` of rule Descriptions. Lets a trace-only consumer (Datadog, Honeycomb, Jaeger) see which rules fired without needing to correlate with a separate log sink. |
| `quirks replay fields captured` slog DEBUG line | structured log | Per-stream summary of `{count, total_len}` per captured ReplayFields path, emitted on stream exit. Length-only — captured values themselves are not logged. |
| `replay_fields_captured.count` / `replay_fields_captured.total_len` OTel span attributes | trace attributes | Set on the active `provider.stream` span on stream exit, in parallel with the slog DEBUG record above. Totals across every captured path; length-only invariant matches the slog surface. |
| `openai-responses removed input items` slog INFO line | structured log | One line per Responses stream whose final response lists `input_transformations` removals, such as reasoning dropped after a history edit. Carries `provider.type`, `provider.model` and a `removed` group with a count per reason: `prefix_mismatch`, `model_mismatch`, `end_user_mismatch`, `organization_mismatch`, `turn_boundary`, or `other`. Item ids are never logged. Batch results are not inspected. |
| `openai quirks suppressed caller temperature` / `anthropic quirks suppressed caller temperature` / `gemini quirks suppressed caller temperature` / `bedrock quirks suppressed caller temperature` slog WARN line | structured log | Fires when `OmitSamplingParams` suppresses a caller-supplied non-nil `Temperature`. Names the rule that caused the suppression. The suppressed value itself is not logged. |
| `strict-mode schema lint rejected tool; sending it with strict:false` slog WARN line | structured log | Fires on the `openai-compatible` and `openai-responses` adapters when a tool schema cannot be normalised for strict mode, once per `(model, tool, schema)` per adapter instance. Carries `provider.type`, `provider.model`, `tool.name`, `schema.path` and `reason` (the rejected keyword or structural issue); schema descriptions and enum values are never logged. The tool is sent non-strict; every other tool stays strict. |
| `outputSchema ignored: model has no known structured output control` slog DEBUG line / `outputSchema ignored: invalid schema` slog WARN line | structured log | Fires on every adapter, Bedrock included, when a `StreamParams.OutputSchema` stays off the wire: at debug when the resolved `OutputSchema` capability is unsupported (the judges then run prompt-only), at warn when the schema fails `OutputSchema.Validate`. Carries `provider.type` and `provider.model`; the schema body is never logged. See [§3.4](#34-structured-outputs). |
| `anthropic prompt cache` slog DEBUG line | structured log | One line per Anthropic stream whose usage reports any input, carrying `cache.read`, `cache.write` and `input.uncached` (input total minus both cache counts) as they appear on the emitted `message_complete` event, so the line matches the trace, plus `provider.model`. Counts only. A turn after the first with `cache.read` at zero means the cached prefix was invalidated or the prompt is below the model's cacheable minimum. |

### 5.1 Read-only registry

Operators cannot author arbitrary quirk rules. Quirks are first-party
Go code (`harness/internal/provider/quirks/builtin.go`), tested
exhaustively, and shared across every operator targeting the same
(provider, model) pair. The introspection subcommand makes the
registry transparent enough for debugging without needing authoring
capability.

A future `provider.quirkOverrides` emergency-override field is
sketched but remains deferred. If operational pressure justifies it,
the surface must be narrow (only `OmitFields` and `FieldRenames`,
not `BehaviourFlags`, `ValueOverrides`, or `ReplayFields`) and every
applied override must fire a `SecurityLogger` event.

## 6. Z.ai compat placement

Z.ai/GLM is a compatibility-only target. The rules live at
`harness/internal/provider/compat/zai/zai.go` and are exported by
`CompatRules()`, which returns a composing set rather than a single
rule. The factory injects the set into the registry when
`provider.compatProfile = "zai-glm"` is set; `resolveCompatProfile`
returns the whole slice and the injection site spreads it after
`BuiltinRules()`.

The set composes — `quirks.Registry.Resolve` runs every matching
rule's `Apply` in specificity-then-declaration order, so the more
specific thinking-family rules ADD to the base rule without re-setting
its fields:

| ModelMatch       | Quirks                                                       | Notes |
|------------------|--------------------------------------------------------------|-------|
| `glm-*`          | legacy `max_tokens`; `tool_stream: true`                     | all GLM, incl. the legacy hyphenated line (`glm-4-plus`) |
| `glm-4.[5-9]*`   | + replay `reasoning_content`; + `thinking: {"type":"enabled"}` | GLM-4.5/4.6/4.7 thinking family; the dot excludes the hyphenated legacy line |
| `glm-5*`         | same as `glm-4.[5-9]*`                                        | GLM-5/5.1/5.3 thinking family |
| `glm-5.3*`       | + `reasoning_effort` allow-list `low`/`high`/`max`           | GLM-5.3 defaults to `max` and maps any unlisted value to `max`, so `medium` is rejected before send |
| `z-ai/glm-*`     | legacy `max_tokens`                                          | OpenRouter gateway-prefixed ids (`*` does not cross `/`); OpenRouter streams the reasoning as `delta.reasoning` and needs no replay (probed 2026-10-29); no `tool_stream`/`thinking` — vendor extras unverified through gateways |
| `z-ai/glm-5.3*`  | + `reasoning_effort` allow-list `low`/`high`/`max`           | Same allow-list as `glm-5.3*` through a gateway (OpenRouter accepted `high` and `max`, probed 2026-10-29) |

The gateway effort probes are recorded in [§3.5](#35-probe-record), and
the reasoning replay probes in [§9](#9-open-risks) risk 12.

`reasoning_content` threading (the `(threaded)` ReplayFields suffix in
[§3.1](#31-replayfields-rules)) now applies to the GLM-4.5+ thinking
family: the captured reasoning is round-tripped onto subsequent
openai-compatible requests, with zero adapter code — the rule only
appends the path to `ReplayFields`. Sampling params are NOT suppressed
for GLM (it accepts and recommends `temperature`/`top_p`), unlike the
DeepSeek and OpenAI reasoning-class rules.

`CompatProfile` does not violate the "no wire-shape on `RunConfig`"
invariant: it is a named profile selector from a closed enum (only
`""` and `"zai-glm"` are accepted; unknown values fail at startup),
not a free-form wire-shape patch. The wire-shape knowledge stays in
the `compat/` package; `RunConfig` carries only a string
discriminator. This is the same pattern as `provider.type` itself.

`RunConfig.Redact()` is unaffected — `CompatProfile` contains no
credentials.

Z.ai tests live entirely in
`harness/internal/provider/compat/zai/zai_test.go` and use
`httptest.Server` to capture the request body. No live Z.ai calls
in CI.

## 7. Wire-shape fixture format

Contract tests for the wire-shape rules use real captures (or
explicitly-marked synthetics) under:

```
harness/internal/provider/testdata/quirks/<provider-type>/<model>/
    request.json   — canonical JSON body the adapter produces;
                     stored in go-sorted-key form (unmarshal →
                     re-marshal). Updated whenever the rule's Apply
                     changes.
    response.sse   — real SSE response body captured from the
                     upstream, sanitised of auth headers and run
                     IDs. Synthetic equivalents carry a top-of-file
                     comment:
                       "# synthetic: derived from <source> because <reason>"
    replay.json    — present only for ReplayFields rules; the
                     post-parse assistant-message snapshot showing
                     the preserved field shape per captured path.
```

Capture discipline:

- Secrets (API keys, session tokens, project IDs in URLs, GCP `ya29.*`
  OAuth tokens) must be scrubbed before committing. The helper
  `quirkstest.ScrubFixture` enforces the scrub pass; the CI gate
  `TestFixturesScrubbed` fails the build if a fixture contains a
  substring the scrubber would rewrite.
- `quirkstest.AssertWireEqual(t, wantPath, got)` is the canonical
  form check: unmarshal → re-marshal → byte-compare. Used by every
  adapter's contract test.
- Fixtures live in the `provider` module at
  `harness/internal/provider/testdata/`. They are excluded from the
  binary via the `_test` convention.

## 8. Adjacent concerns (not part of this layer)

The quirks layer is deliberately scoped to per-(provider, model)
request-shape and response-parsing divergence, with the endpoint
profile as a third input for OpenAI-wire providers. Several adjacent
concerns are tracked separately:

- **Tool-contract metadata (#222, landed).** Provider-facing tool
  metadata splits along its two cardinalities. The per-tool payload —
  input examples and annotations — lives on
  `types.ToolDefinition.Presentation`, keyed by tool name. Whether a
  (provider, model) *accepts* a given control is a check against the
  resolved `ProviderQuirks`: strict mode is `OpenAIBehaviourFlags.StrictMode`,
  and the parallel-call and examples controls are the top-level
  `ParallelToolCalls` / `ToolExamples` capabilities documented in
  [§2.1](#21-providerquirks). Each adapter's `translateTools()`
  consults the resolved capability before projecting the per-tool
  payload onto its wire shape — the per-provider mapping in the §2.1
  table.
- **Toolset profiles and aliases (#234, Wave 5).** Operator-facing
  toolset selection is a `RunConfig` concern, not a per-model
  one.
- **Tool error budgets (#230) and tool-call deduplication (#231,
  Wave 4).** Loop-level concerns that observe tool-call behaviour
  across turns, distinct from per-model wire shape.

## 9. Open risks

1. **`openai.go` `max_completion_tokens` is already unconditional on main.**
   The quirks integration does not restore `max_tokens` for providers
   that now work fine with `max_completion_tokens`. The Z.ai compat
   rule deliberately sets `TokenFieldMaxTokens`; all other
   `openai-compatible` providers default to the existing field.
   `TestNoRegressionMaxCompletionTokensDefault` pins this.

2. **`OmitSamplingParams` and a caller-supplied non-nil `Temperature`.**
   When an operator sets `--temperature 0.5` and the model is
   `o1-mini`, the quirks layer suppresses the temperature field.
   Mitigation: the debug log line at the top of `Stream()` lists the
   applied rules, and a warn-level log line fires when a non-nil
   `Temperature` is suppressed, naming the rule responsible. The
   suppressed value itself is not logged.

3. **`CompatProfile` string enum vs long-term extensibility.**
   Starting with a single value (`"zai-glm"`) is fine. The risk is
   that this field becomes a dumping ground for provider-specific
   workarounds that should instead be first-party rules. Any new
   `CompatProfile` value requires both an entry in
   `validCompatProfiles` and a matching `harness/internal/core/factory.go`
   switch arm; undocumented strings are errors at startup.

4. **`ExtraBodyFields` and the secrets invariant.** A compat rule
   that accidentally stored a secret reference in `ExtraBodyFields`
   would violate the `RunConfig.Redact()` invariant even though
   `RunConfig` is not involved. Mitigated by
   `TestBuiltinRulesExtraBodyFieldsNoSecrets`, which asserts no
   value in any registered rule's `ExtraBodyFields` contains the
   `secret://` prefix.

5. **Z.ai `tool_stream` semantics ambiguity.** The Z.ai docs
   describe `tool_stream: true` as enabling streaming tool call
   results, but it is unclear whether this affects all tool calls or
   only specific tool types, and whether it changes the SSE event
   shape on the inbound side. If a live verification finds the
   inbound shape differs, an `OpenAIBehaviourFlags.StreamToolCallShape`
   flag will be needed alongside the send-side `ExtraBodyFields`
   entry.

6. **Glob carve-out fragility.** The `gpt-5-chat*` carve-out depends
   on specificity ordering; `TestRuleCarveOuts` is the load-bearing
   negative test.

7. **ReplayFields threading scope.** Outbound threading is
   implemented for the openai-compatible adapter (see
   [§3.1](#31-replayfields-rules)): captured values ride the
   `message_complete` event onto the persisted assistant message and
   are echoed back as top-level wire keys on subsequent requests.
   Gemini ReplayFields rules remain parse-side observability — the
   typed block-level `ThoughtSignature` is Gemini's actual
   round-trip — and no rules target the Anthropic or OpenAI
   Responses adapters. The Description suffix (`(threaded)` vs
   `(parse-side only)`) is the load-bearing observability signal;
   `TestBuiltinRulesReplayFieldsSuffix` enforces it. Remaining gap:
   the BatchAdapter's result-parse path has no capture, so batch
   submissions against DeepSeek v4 thinking mode cannot sustain
   multi-turn tool-calling (§3.1).

8. **`DefaultRegistry()` singleton and test isolation.** The
   singleton is constructed once via `sync.Once` and is read-only
   after construction. Tests that need a custom rule set use
   `NewRegistry` and inject via the adapter's exported `Registry`
   field. `TestDefaultRegistryConcurrentAccess` stresses the
   singleton under `-race`.

9. **DeepSeek verification status.** The first-party rules
   (`deepseek-v4*`, `deepseek-flash*`) rest on documentation only:
   the `reasoning_content` path and the v4 replay requirement are
   doc-verified as of 2026-06-07 against the DeepSeek thinking-mode
   guide (https://api-docs.deepseek.com/guides/thinking_mode), and
   no live first-party capture exists yet. Remaining first-party
   gaps: the real stream shape and the 400-on-missing-replay
   behaviour, whether the v4 endpoint also accepts
   `max_completion_tokens` (the rules pin the doc-consistent legacy
   `max_tokens`), and where `reasoning_effort` sits on the wire (the
   API reference and the guide disagree on nested-vs-top-level
   placement; the rules send the top-level form). If a live capture
   surfaces a different shape (e.g. a structured `thinking` object
   rather than a flat string), the rule's path and the corresponding
   `replay.json` fixture need to be adjusted in lockstep.

   The OpenRouter rules (`deepseek/deepseek-flash*`,
   `deepseek/deepseek-v4*`) were probed live on 2026-10-18 against
   `deepseek/deepseek-v4.1-flash-1017` and `deepseek/deepseek-v4-flash`,
   on default routing and pinned to DeepInfra and Fireworks. The three
   `~deepseek/...-latest` alias rules were not probed: OpenRouter lists
   the aliases, and they take the quirk set of the probed ids. OpenRouter emits reasoning as
   `delta.reasoning` plus a `reasoning_details` array and never as
   `reasoning_content`; every replay variant (as `reasoning_content`,
   as `reasoning`, as `reasoning_details`, and none) returned 200;
   all seven `reasoning_effort` values, `temperature`, `top_p`,
   `max_tokens` and `max_completion_tokens` were accepted. The
   gateway rules therefore set no replay path and keep the sampling
   and token-field flags only because they are harmless there. The
   replay paths were dropped on the evidence of the verified hosts
   only (DeepInfra, Fireworks, Relace and OpenInference). If
   OpenRouter routes to DeepSeek's own host and passes
   `reasoning_content` through, the gateway rules do not replay it.
   Unverified: requests that OpenRouter routes to DeepSeek's own
   host (the probe account's privacy setting excluded it, again on
   2026-10-29 with a new key: "Filter by Guardrails removed deepseek
   (Paid model training violation (account settings))"), and
   whether a replay is required on that route. The Chat Completions
   adapter shows `delta.reasoning` as thinking deltas beside
   `reasoning_content`; it is never replayed. The 180-day staleness
   window flags the rules for re-verification.

   Operators who want v4 *non-thinking* behaviour can inject a rule
   via `NewRegistry` whose `ExtraBodyFields` carries the documented
   toggle, `{"thinking": {"type": "disabled"}}`. No builtin rule
   sets it: thinking default-on is the desired behaviour for a
   coding agent, and disabling it also forfeits the documented
   reasoning quality. The legacy `deepseek-chat` /
   `deepseek-reasoner` ids were first-party aliases for v4-flash
   non-thinking / thinking modes, fully retired after 2026-07-24
   15:59 UTC; no rule exists for either.

10. **Gemini 3.6/3.7 verification surface, and the role split
    between it and Vertex.** Every rule here was probed live on
    2026-08-13 against both surfaces: Vertex AI
    (`aiplatform.googleapis.com`, `locations/global`), which the
    adapter calls, and AI Studio
    (`generativelanguage.googleapis.com/v1beta`), which shares the
    `GenerateContentRequest` schema. The two disagree on exactly one
    rule. A tool result on `role:"function"` is a 400 on AI Studio from
    3.6 on, but Vertex accepts it for 3.5, 3.6 and 3.7 alike and
    consumes the tool output normally, so `ToolResultRole` fixes
    nothing that is broken on Vertex today. It ships because
    `role:"user"` is accepted in all six probed cells, which makes it
    the only shape that survives Vertex adopting AI Studio's validator
    — and because the reverse migration, discovering the rejection
    from a production 400, costs a broken agentic loop on turn two.
    The consequence to keep in mind: no Vertex run fails if this flag
    regresses, so `TestGeminiQuirks_ToolResultRole_ByFamily` is the
    only thing standing between the intent and a silent revert.

    The thinking-level rejection agrees across both surfaces
    (`MINIMAL` is a 400 on 3.7, accepted on 3.6), as does the
    sampling-param tolerance (`temperature` returns 200 and is
    ignored). Each 400 was confirmed by sending it against an
    otherwise-valid body — the rejected value the only variable —
    rather than inferred from an error message or a release note, and
    the accepting path was exercised as a two-turn exchange in which
    the model consumed a tool result. The allow-lists cover only the
    levels probed on each family; a level Google adds later resolves
    as unsupported until the rule is updated, which fails closed with
    a message naming the model and the accepted set. The 180-day
    staleness window flags both rules for re-verification.

11. **Native tool-choice escalation and a history that ends on an
    assistant message.** When the escalation policy picks the native
    strategy, the loop appends the model's no-tool reply and retries
    with required tool choice (`core/loop.go::applyEscalation`). With
    nothing after that reply, the next request ends on an assistant
    turn, which Anthropic treats as a prefill. The native strategy is
    chosen for every Anthropic model whose `ToolChoice` capability
    advertises `Required`, which is every model except Sonnet and Opus
    from 5.5 on and Fable and Mythos from 5.1 on
    (`applyAnthropicAutoToolChoiceOnly` routes those to the prompt
    strategy). The base Anthropic and Gemini rules therefore set
    `ToolChoice.RejectsTrailingAssistant`, and for a provider with
    that flag the policy adds a short synthetic user message on the
    native path, so the retry ends on a user turn. The Anthropic
    adapter sends no `thinking` parameter, so a thinking-enabled
    variant is not reachable from a stirrup request; the only
    reachable controls are `tool_choice` and `output_config.effort`.

    Probed 2026-10-10 against the Messages API
    (`anthropic-version: 2023-06-01`, non-streaming, `max_tokens`
    128, one `read_file` tool, no `thinking` parameter). The
    trailing-assistant history is `user`, `assistant` (plain text, no
    tool use). The fixed history appends the synthetic user message
    the quirk adds. The two `server_tool_use` rows were probed on
    2026-10-26 instead, with the search tool, `read_file` and one
    deferred tool.

    | Provider | Model | `tool_choice` | History | Status | Result |
    |---|---|---|---|---|---|
    | `anthropic` | `claude-haiku-4-5` | `any` | user only (control) | probed | 200, `tool_use` |
    | `anthropic` | `claude-haiku-4-5` | `any` | trailing assistant | probed | 200, `tool_use`: the prefill is accepted |
    | `anthropic` | `claude-haiku-4-5` | `any` | with synthetic user turn | probed | 200, `tool_use` |
    | `anthropic` | `claude-haiku-4-5` | `tool` (named) | trailing assistant | probed | 200, `tool_use` |
    | `anthropic` | `claude-haiku-4-5` | `tool` (named) | with synthetic user turn | probed | 200, `tool_use` |
    | `anthropic` | `claude-sonnet-4-6` | `any` | user only (control) | probed | 200, `tool_use` |
    | `anthropic` | `claude-sonnet-4-6` | `any` | trailing assistant | probed | 400 `invalid_request_error`: "This model does not support assistant message prefill. The conversation must end with a user message." |
    | `anthropic` | `claude-sonnet-4-6` | `any` | with synthetic user turn | probed | 200, `tool_use` |
    | `anthropic` | `claude-sonnet-4-6` | `tool` (named) | trailing assistant | probed | 400 `invalid_request_error`, same message |
    | `anthropic` | `claude-sonnet-4-6` | `tool` (named) | with synthetic user turn | probed | 200, `tool_use` |
    | `anthropic` | `claude-sonnet-4-6`, `claude-sonnet-5-5` | `auto` | trailing assistant ending on an unanswered `server_tool_use` | probed | 200: the request continues a paused turn instead of being a prefill (`claude-haiku-4-5` also 200) |
    | `anthropic` | `claude-sonnet-4-6` | `auto` | the same message with the unanswered `server_tool_use` removed | probed | 400 `invalid_request_error`, same prefill message |
    | `anthropic` | Opus 4.6 / 4.7 / 4.8, Sonnet 5, Opus 5 | any | trailing assistant | documentation only | Anthropic's API documentation states that a trailing assistant message returns 400 on these models; Sonnet 4.6, probed above, matches the documentation |
    | `anthropic` | `claude-haiku-4-5`, `claude-sonnet-4-6` | thinking on / adaptive thinking | any | unprobed | not reachable from a stirrup request |

    Probed 2026-10-18 for Gemini and OpenAI. The Gemini probe was a
    two-turn exchange. Turn 1 sent one user message, one `read_file`
    tool and `functionCallingConfig.mode: NONE`, and kept the model's
    plain-text answer verbatim, including its `thoughtSignature`.
    Turn 2 resent the user message and that model content with
    `mode: ANY`, with and without `allowedFunctionNames:
    ["read_file"]`, and `maxOutputTokens` 2048. The control repeated
    turn 2 with one extra user text turn appended. Vertex AI was
    called through `aiplatform.googleapis.com` (`locations/global`)
    and AI Studio through `generativelanguage.googleapis.com/v1beta`.
    The OpenAI rows used `tool_choice: "required"` and a named
    function; the result was identical for both.

    | Provider | Model | Surface | Trailing model turn | With synthetic user turn |
    |---|---|---|---|---|
    | `gemini` | `gemini-3.8-flash` | Vertex AI | 400 | 200, one `functionCall` |
    | `gemini` | `gemini-3.8-flash` | AI Studio | 400 | 200, one `functionCall` |
    | `gemini` | `gemini-3.7-flash` | Vertex AI | 400 | 200, one `functionCall` |
    | `gemini` | `gemini-3.7-flash` | AI Studio | 400 | 200, one `functionCall` |
    | `gemini` | `gemini-3.6-flash` | Vertex AI | 400 | 200, one `functionCall` |
    | `gemini` | `gemini-3.6-flash` | AI Studio | 400 | 200, one `functionCall` |
    | `gemini` | `gemini-3.5-flash` | Vertex AI | 200, one `functionCall` | 200, one `functionCall` |
    | `gemini` | `gemini-3.5-flash` | AI Studio | 400 | 200, one `functionCall` |
    | `gemini` | `gemini-3.1-pro-preview` | Vertex AI | 200, one `functionCall` | 200, one `functionCall` |
    | `gemini` | `gemini-3.1-pro-preview` | AI Studio | 200, one `functionCall` | 200, one `functionCall` |
    | `openai-compatible` | `gpt-5.5` (OpenAI direct) | Chat Completions | 200, tool call | 200, tool call |
    | `openai-compatible` | `openai/gpt-5.5` (OpenRouter) | Chat Completions | 200, tool call | 200, tool call |
    | `openai-responses` | `gpt-4.1` to `gpt-6.3-astra` (OpenAI direct) | Responses | 200, tool call (probed 2026-12-28) | not probed |

    Every Gemini 400 carried `Requests ending with a model turn are
    not supported.`, with and without `allowedFunctionNames`.

    A trailing assistant message is rejected on Sonnet 4.6 for both
    `any` and a named `tool` choice, and accepted on Haiku 4.5, so
    the rejection is a per-model property rather than an effect of
    the tool choice. The flag stays on the base Anthropic rule: the
    synthetic user turn is accepted on both probed models, so it is
    harmless where a prefill would be allowed, and the Opus and
    Sonnet 5 rows rest on documentation that the Sonnet 4.6 result
    corroborates. Narrowing the flag to named models would trade that
    margin for one fewer short message on Haiku-class models.

    The Gemini rejection applies to 3.6 Flash and later on both
    surfaces and to 3.5 Flash on AI Studio. Vertex AI still accepts a
    trailing model turn on 3.5 Flash, and 3.1 Pro accepts it on both
    surfaces. The flag is set on the whole `gemini` family rather
    than on the 3.6 and later models: the synthetic user turn was
    accepted in every probed cell, so it is harmless where a trailing
    model turn would be allowed, and the family-wide flag covers AI
    Studio on 3.5 Flash and any later model without another registry
    change.

    `openai-compatible` does not set the flag: `gpt-5.5` accepts a
    history ending on an assistant message both directly and through
    OpenRouter, so its retry still ends on the assistant answer.
    Third-party OpenAI-compatible endpoints (DeepSeek, GLM, local
    servers) were not probed; if one rejects a trailing assistant
    message, set the flag on a model-scoped `openai-compatible` rule.
    `openai-responses` does not set the flag either: the `*` rule
    advertises `auto`, `required`, `none` and named choices, and the
    2026-12-28 probe returned a call on a history ending with the
    model's own no-tool answer on `gpt-6.3-astra`, `gpt-6.2-sol`,
    `gpt-6.1-terra`, `gpt-6-luna`, `gpt-5.6-sol`, `gpt-5.5`,
    `gpt-5.4-mini`, `gpt-5.2`, `gpt-4.1` and `gpt-4o`. The rule does
    not match a vendor-prefixed id such as `openai/gpt-5.6-luna`,
    where the adapter logs a downgrade to `auto` and the policy takes
    the prompt strategy. First-party `gpt-5.6*` and `gpt-6*` cannot
    reach the native path on Chat Completions, where a request with
    tools fails before send. Probe procedure for a new row:
    send a request with one tool, a history of `user`, `assistant`
    (plain text, no tool use), a required tool choice, and a small
    output cap; record the HTTP status and the error body (never the
    request headers). If the row returns 400, set the flag on a rule
    scoped to that provider and model.

12. **Reasoning streaming and carried-history replay.** Probed live on
    2026-10-29. The Anthropic rows called the Messages API directly
    (`anthropic-version: 2023-06-01`, non-streaming, `max_tokens` 2000,
    no `thinking` parameter, `output_config.effort` `high`). The turn
    that produced the `claude-sonnet-5-5` thinking block ran at `max`,
    because that model returned no thinking block at `high` on two
    prompts; the replaying requests ran at `high`. Both models returned
    signed thinking blocks with empty thinking text. The OpenRouter rows
    called `https://openrouter.ai/api/v1` on default routing; they show
    OpenRouter's wire, not the first-party Z.ai, Alibaba or OpenAI APIs.

    | Probe | Model | Surface | Result |
    |---|---|---|---|
    | Assistant message holding only signed thinking, mid-history: user, thinking-only assistant, user | `claude-haiku-5-5`, `claude-sonnet-5-5` | Messages API | 200 |
    | The same followed by a text turn and another user turn | `claude-haiku-5-5` | Messages API | 200 |
    | Carried signed thinking, same system prompt and tools: a plain turn, and a turn ending in an answered `tool_use` | `claude-haiku-5-5` | Messages API | 200 |
    | Carried signed thinking under a changed system prompt | `claude-haiku-5-5`, `claude-sonnet-5-5` | Messages API | 400 `invalid_request_error`: "Invalid `signature` in `thinking` block. The block is bound to a different conversation. … The `system` prompt differs from the one this block was created with." |
    | The same with one tool added, or with every tool removed | `claude-haiku-5-5` | Messages API | 400, "The `tools` list differs from the one this block was created with." |
    | The same with the user message before the block edited | `claude-haiku-5-5` | Messages API | 400, "Content before this block differs from when it was created" |
    | The same `claude-haiku-5-5` block with `output_config.effort` changed, or with the request sent to `claude-sonnet-5-5` | `claude-haiku-5-5`, `claude-sonnet-5-5` | Messages API | 200; whether `claude-sonnet-5-5` used or dropped the block is not observable |
    | Changed system prompt with the thinking block removed | `claude-haiku-5-5` | Messages API | 200 |
    | Changed system prompt with `anthropic-beta: thinking-binding-controls-2026-08-01` and `thinking: {"type": "adaptive", "block_binding": {"prefix_mismatch_behavior": "drop_block"}}` | `claude-haiku-5-5` | Messages API | 200; without `thinking.type` the request is a 400 ("thinking.type: Field required") |
    | `reasoning: {"effort": "low", "summary": "auto"}`, streamed | `openai/gpt-5.6-luna` | OpenRouter `/responses` | 200; one `reasoning_summary_part.added`, 81 `reasoning_summary_text.delta`, then the answer; the reasoning item carries the summary and `encrypted_content`. Every record is `data:` only, with no `event:` line. With `reasoning: {"effort": "low"}` and no `summary`: 200, no summary events. With no `reasoning` object at all: 200, and a summary streams (70 deltas); the response echoes `reasoning: null` |
    | Harness run, `--provider openai-responses`, `--reasoning-summary auto` | `openai/gpt-5.6-luna` | OpenRouter `/responses` | Before the data-only fix: outcome `error`, "provider returned an empty stop reason". After it: `success`, with the summary streamed as `thinking_delta`. The adapter sent no `reasoning` object (no effort rule matches the `openai/` id, so the effort was dropped with a warning), which is the case where OpenRouter streams a summary by default |
    | Reasoning field, streamed with one tool | `z-ai/glm-5.3` (served by Relace) | OpenRouter Chat Completions | `delta.reasoning` plus `reasoning_details`; no `reasoning_content` |
    | Tool-result turn replaying the reasoning as `reasoning_content`, as `reasoning`, or not at all | `z-ai/glm-5.3` (served by Relace) | OpenRouter Chat Completions | 200 for all three |
    | Reasoning field, streamed with one tool | `qwen/qwen3.6-27b` (served by Reka) | OpenRouter Chat Completions | `delta.reasoning` plus `reasoning_details`; no `reasoning_content`. Replay not probed: the model answered without a tool call, and no `qwen/` rule replays anything |
    | Harness run, `--provider openai-compatible` | `z-ai/glm-5.3` | OpenRouter Chat Completions | `success`; the reasoning streamed as 8 `thinking_delta` events |
    | Harness run, `--lazy-tools --lazy-tools-strategy harness`, one search then a loaded tool | `claude-haiku-5-5` | Messages API | Before the binding fix: the turn after the search failed with the `tools` 400. After it: `success` in 3 turns, with the thinking stripped from the `tool_use` turn the request answers. Other Claude models are unprobed for that shape |
    | First-party DeepSeek through OpenRouter (`provider.order: ["DeepSeek"]`) | `deepseek/deepseek-v4.1-flash-1017` | OpenRouter Chat Completions | unprobed: 404, the account's privacy setting removes the DeepSeek host (see risk 9) |
    | `reasoning_content` from first-party Z.ai and Alibaba endpoints | GLM, Qwen | Z.ai, DashScope | unprobed: no credential for either |
    | A thinking-only turn followed by a tool round trip | Claude 5.5 | Messages API | unprobed: the one attempt placed a `tool_use` turn after content that was not present when its block was created, so its 400 ("content before this block that was not present when it was created") reflects the probe's construction, not the thinking-only turn |
    | `reasoning: {"effort": "low", "summary": "auto"}` on OpenAI's own API | `gpt-5.4` to `gpt-6.3-astra`, every id in the [2026-12-28 record](#35-probe-record) | OpenAI Responses | 200 on every model (2026-12-28); the text of a summary was not captured, and the organisation-verification requirement is documented only |

    A signed thinking block is bound to the system prompt, the tool
    list, and all content before it, in earlier messages and in its own.
    The loop (`core/thinkingbinding.go`) therefore records each request's
    system prompt and tool definitions, as sent, and strips the history's
    thinking blocks before a request where either differs from the
    request the history was last sent with. This happens on a follow-up that
    continues the history (the system prompt is rebuilt per run and
    lists the workspace's files and git status), and within a run whose
    tool list changes, as harness-strategy lazy loading does after a
    search, or as native tool search does when it un-defers a loaded
    tool that no search result in the request references. Probed on
    2026-12-28 against `claude-opus-5-6`, `claude-sonnet-5-6` and
    `claude-fable-5-2`: removing `defer_loading` from a tool is a 400
    ("The `tools` list differs from the one this block was created
    with."), whether or not a search referenced it. On the same models,
    adding a deferred tool nothing references and reordering the tools
    are accepted, and dropping one `tool_reference` from a search result
    rejects the thinking after it, so the loop stores every reference to a
    tool on the request and to the search tool. When a turn stops on
    anything but `tool_use`, its tool calls do not enter the history, and
    neither does the thinking after the first of them; that the API would
    reject that thinking is inferred from the dropped-reference probe,
    since no captured response had the shape.

    A rejection the loop did not prevent is recovered once per turn: the
    adapter recognises a 400 `invalid_request_error` whose message
    contains "bound to a different conversation", and the loop strips the
    history's thinking and resends the turn. The API sends no error code
    for this, and Anthropic documents that the end of the message can
    change. No registry rule or adapter fixture is
    involved in the strip: only the Anthropic streaming and batch adapters produce
    thinking blocks, the adapter sends what the loop gives it, and the
    rejection depends on what earlier requests carried, which a
    single-request wire fixture cannot express. The core tests pin the
    strip instead. The loop strips rather than sending the
    `drop_block` beta because the strip needs no beta header or
    `thinking` parameter, which the adapter does not send, and behaves
    the same on accounts that do not enforce the check. A thinking-only
    turn followed by more text turns needs no change; the same turn
    followed by a tool round trip is unprobed.

    The `openai-compatible` adapter already streams `delta.reasoning` as
    `thinking_delta`; the GLM capture is now a fixture beside the
    DeepSeek one. The `z-ai/glm-*` rule no longer replays
    `reasoning_content`, which OpenRouter never sends. The
    `openai-responses` adapter reads a data-only record's event name
    from its payload `type`, so it streams from OpenRouter's Responses
    endpoint; gateway-prefixed `openai/gpt-5*` ids still resolve no
    effort, replay or tool-search rules there.
