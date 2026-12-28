package types

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// StreamEvent represents a single event from the model's streaming response.
//
// A "thinking" event carries one complete reasoning block: Text is the
// reasoning text (empty when the provider omits it) and ThoughtSignature
// its signature. A "redacted_thinking" event carries only opaque data in
// ThoughtSignature. Adapters emit each once per block, in stream order,
// so the loop persists them between the surrounding text and tool calls.
//
// A "thinking_delta" event carries one fragment of reasoning text in Text,
// for live display only: the loop never persists it, so an adapter whose
// reasoning belongs in history or must be replayed also emits the complete
// "thinking" block or ReplayFields. Reasoning text never rides on
// "text_delta".
//
// StopReason is only populated on a "message_complete" event: one of
// "end_turn", "tool_use", "max_tokens", "error", "incomplete", or a
// provider-specific value (e.g. Anthropic's "refusal") passed through
// verbatim as the run's outcome. StopReasonContextWindowExceeded instead
// makes the loop compact and retry the turn. Adapters MUST emit
// "tool_use" whenever the stream contains a
// tool call, regardless of the provider's native finish-reason vocabulary
// (see docs/providers.md for the Vertex AI STOP-remapping example).
//
// Token counts are populated only on "message_complete" (zero means not
// reported; see TokenUsage.MergeEvent). InputTokens is the whole prompt,
// CacheReadTokens and CacheWriteTokens included. ReasoningTokens is a
// subset of OutputTokens.
//
// A "tool_search" event (ID, Name, Input) and its "tool_search_result"
// (ID echoed, ToolReferences) record one provider-side search; a failed
// search sets IsError, Name to the error code and Text to the message.
// See docs/configuration.md#lazy-tool-loading.
type StreamEvent struct {
	Type         string         `json:"type"` // "text_delta" | "tool_call" | "thinking_delta" | "thinking" | "redacted_thinking" | "tool_search" | "tool_search_result" | "message_complete" | "error"
	Text         string         `json:"text,omitempty"`
	ID           string         `json:"id,omitempty"`
	Name         string         `json:"name,omitempty"`
	Input        map[string]any `json:"input,omitempty"`
	StopReason   string         `json:"stopReason,omitempty"`
	OutputTokens int            `json:"outputTokens,omitempty"`
	Content      []ContentBlock `json:"content,omitempty"`
	Error        error          `json:"-"`

	InputTokens      int `json:"inputTokens,omitempty"`
	CacheReadTokens  int `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens int `json:"cacheWriteTokens,omitempty"`
	ReasoningTokens  int `json:"reasoningTokens,omitempty"`

	// StopDetails qualifies StopReason with provider-reported detail.
	// Populated only on "message_complete" events; nil when the provider
	// reported none.
	StopDetails *StopDetails `json:"stopDetails,omitempty"`

	// ResponseModel is the model identifier the provider reports having
	// answered with, which can be a dated snapshot of the requested model
	// alias. Populated only on "message_complete" events; empty when the
	// provider reports none.
	ResponseModel string `json:"responseModel,omitempty"`

	// ThoughtSignature is the opaque provider-private blob captured for
	// round-trip on the next turn: Gemini's thoughtSignature on "tool_call"
	// events, and Anthropic's signature or redacted data on "thinking" /
	// "redacted_thinking" events. The agentic loop copies it onto the
	// persisted assistant ContentBlock verbatim; adapters with no such
	// state leave it at the zero value. See docs/provider-quirks.md.
	ThoughtSignature string `json:"thought_signature,omitempty"`

	// ReplayFields carries message-level provider-opaque state captured by
	// a quirks ReplayFields rule, keyed by the rule's path string.
	// Populated only on "message_complete" events; provider-opaque, so the
	// harness must not introspect or mutate the values. See
	// docs/provider-quirks.md for the flattening rule and threading design.
	ReplayFields map[string]json.RawMessage `json:"replay_fields,omitempty"`

	// InvalidInput marks a "tool_call" event whose streamed arguments did
	// not decode to a JSON object; Input is nil when it is set. The raw
	// text is model output that has not been scrubbed, so it never
	// serialises.
	InvalidInput *InvalidToolInput `json:"-"`

	// ToolReferences lists the wire names a "tool_search_result" event
	// references, as the provider returned them: deferred and eager tools and
	// the search tool itself. The NormalizingAdapter maps them back to
	// registry names as it does tool_call names; the loop drops any that
	// name no tool on the request.
	ToolReferences []string `json:"toolReferences,omitempty"`

	// IsError marks a failed "tool_search_result", including one with
	// neither an error code nor a message.
	IsError bool `json:"isError,omitempty"`
}

// InvalidToolInput describes tool-call arguments that are not a JSON
// object: Raw is the argument text exactly as the provider streamed it and
// Error is the decoder's message.
type InvalidToolInput struct {
	Raw   string
	Error string
}

// StopReasonSchemaEnforcementFailed is the stop reason a provider reports
// when the response did not match a schema the request enforced. Its content
// may be malformed, so its tool calls must not run.
const StopReasonSchemaEnforcementFailed = "schema_enforcement_failed"

// StopDetails is a provider's structured explanation of why a model
// response stopped. Anthropic reports it for "refusal" stops: Type is
// "refusal", Category names the policy area ("cyber", "bio",
// "frontier_llm", "reasoning_extraction", "general_harms",
// "cryptanalysis", "other" for an undocumented value, or empty when the
// refusal maps to no named category), and Explanation is the provider's
// human-readable reason,
// empty when none was given. The Anthropic adapter caps Type at 64 bytes
// and Explanation at 1 KiB.
type StopDetails struct {
	Type        string `json:"type"`
	Category    string `json:"category,omitempty"`
	Explanation string `json:"explanation,omitempty"`
}

// ToolChoiceMode is a closed enum selecting how the model is steered
// toward (or away from) tool use on a single turn. It is a
// provider-neutral control: each adapter projects it onto the provider's
// native tool_choice / functionCallingConfig shape, gated on the resolved
// provider capability. The zero value (ToolChoiceAuto) reproduces the
// historical behaviour — the model decides whether to call a tool — so
// every existing caller that never sets ToolChoice is unaffected.
type ToolChoiceMode int

const (
	// ToolChoiceAuto lets the model decide whether to call a tool. Zero
	// value: an adapter MUST treat it as "emit nothing on the wire" so
	// the request is byte-identical to the pre-tool-choice shape.
	ToolChoiceAuto ToolChoiceMode = iota

	// ToolChoiceRequired forces the model to call at least one tool on
	// this turn (Anthropic "any", OpenAI "required", Gemini "ANY"). The
	// loop escalation chunk (A2) drives this when a turn ended without a
	// tool call but one was expected.
	ToolChoiceRequired

	// ToolChoiceNone forbids tool calls on this turn (Anthropic "none"
	// has no native form and is handled by omitting tools; OpenAI
	// "none"; Gemini "NONE"). Reserved for callers that want a
	// text-only turn while leaving the tool definitions in place.
	ToolChoiceNone

	// ToolChoiceTool forces the model to call the tool named by
	// StreamParams.ToolChoiceName. An empty ToolChoiceName degrades to
	// ToolChoiceAuto at the adapter.
	ToolChoiceTool
)

// ToolChoiceAuto must stay the zero value: StreamParams.ToolChoice is
// omitempty, which only suppresses an integer zero. This array index
// fails to compile if a future reorder makes ToolChoiceAuto non-zero.
var _ = [1]struct{}{}[ToolChoiceAuto]

// String renders ToolChoiceMode as its stable lowercase wire form (the
// same tokens MarshalJSON/UnmarshalJSON use). An out-of-range value
// renders as "unknown(N)" rather than erroring; IsValid and MarshalJSON
// reject such values instead.
func (m ToolChoiceMode) String() string {
	switch m {
	case ToolChoiceAuto:
		return "auto"
	case ToolChoiceRequired:
		return "required"
	case ToolChoiceNone:
		return "none"
	case ToolChoiceTool:
		return "tool"
	default:
		return fmt.Sprintf("unknown(%d)", int(m))
	}
}

// IsValid reports whether m is one of the defined ToolChoiceMode members.
// Out-of-range integers (e.g. from a corrupt trace or a hostile JSON
// payload) are rejected rather than coerced to a default.
func (m ToolChoiceMode) IsValid() bool {
	switch m {
	case ToolChoiceAuto, ToolChoiceRequired, ToolChoiceNone, ToolChoiceTool:
		return true
	default:
		return false
	}
}

// MarshalJSON emits the lowercase string form; an out-of-range value is
// rejected rather than coerced. Mirrors OpenAITokenField and
// GeminiStreamArgsShape's marshalling style.
func (m ToolChoiceMode) MarshalJSON() ([]byte, error) {
	switch m {
	case ToolChoiceAuto:
		return []byte(`"auto"`), nil
	case ToolChoiceRequired:
		return []byte(`"required"`), nil
	case ToolChoiceNone:
		return []byte(`"none"`), nil
	case ToolChoiceTool:
		return []byte(`"tool"`), nil
	default:
		return nil, fmt.Errorf("types: invalid ToolChoiceMode %d", int(m))
	}
}

// UnmarshalJSON accepts only the defined string forms; an unknown string
// rejects with an error rather than silently mapping to ToolChoiceAuto.
func (m *ToolChoiceMode) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case `"auto"`:
		*m = ToolChoiceAuto
	case `"required"`:
		*m = ToolChoiceRequired
	case `"none"`:
		*m = ToolChoiceNone
	case `"tool"`:
		*m = ToolChoiceTool
	default:
		return fmt.Errorf("types: unknown ToolChoiceMode %s", truncateForError(data))
	}
	return nil
}

// truncateForError renders raw unmarshal input safely for an error message:
// quoted (escaping control bytes) and capped at 64 bytes so hostile input
// can't blow up a log line.
func truncateForError(data []byte) string {
	if len(data) > 64 {
		return fmt.Sprintf("%q…", data[:64])
	}
	return fmt.Sprintf("%q", data)
}

// toolChoiceNamePattern is the intersection of the Anthropic, OpenAI, and
// Gemini function-name grammars (Anthropic's is the tightest, so it governs).
var toolChoiceNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// ValidateToolChoiceName reports whether a named-tool choice's tool name is
// safe to emit onto a provider request body. Adapters call this to fail
// closed (degrade to auto) rather than emit an unvalidated value.
func ValidateToolChoiceName(name string) error {
	if !toolChoiceNamePattern.MatchString(name) {
		return fmt.Errorf("tool choice name %q must match %s", name, toolChoiceNamePattern.String())
	}
	return nil
}

// StreamParams holds the parameters for a model streaming request.
type StreamParams struct {
	Model     string           `json:"model"`
	System    string           `json:"system"`
	Messages  []Message        `json:"messages"`
	Tools     []ToolDefinition `json:"tools"`
	MaxTokens int              `json:"maxTokens"`
	// Temperature controls sampling randomness. A nil pointer means "use the
	// provider's default": adapters MUST NOT transmit temperature on the
	// wire in that case (some endpoints, e.g. OpenAI reasoning models on
	// Chat Completions, reject any temperature value including zero). Use
	// Float64Ptr to construct a pointer from a literal.
	Temperature *float64 `json:"temperature,omitempty"`

	// ReasoningEffort requests a reasoning depth: "minimal", "low",
	// "medium", "high", "xhigh", or "max" (validated upstream by
	// ValidateRunConfig). Empty means "say nothing on the wire". Adapters
	// project it onto their native control, gated by the per-model quirks
	// allow-list, and ignore it for models with no probed control, so a
	// config stays portable across providers.
	ReasoningEffort string `json:"reasoningEffort,omitempty"`

	// ReasoningSummary is RunConfig.ReasoningSummary: "auto" asks adapters
	// with a probed control to return reasoning text, which they stream as
	// "thinking_delta" events; "off" asks for none. Each adapter projects
	// an empty value itself.
	ReasoningSummary string `json:"reasoningSummary,omitempty"`

	// ToolChoice steers tool use for this turn. The zero value
	// (ToolChoiceAuto) is omitted from the wire by every adapter. An
	// adapter emits a native tool_choice field only when the resolved
	// provider capability supports the requested mode; otherwise it is a
	// no-op.
	ToolChoice ToolChoiceMode `json:"toolChoice,omitempty"`

	// ToolChoiceName names the specific tool to force when ToolChoice is
	// ToolChoiceTool. Ignored for every other mode. An empty value with
	// ToolChoiceTool degrades to ToolChoiceAuto at the adapter.
	ToolChoiceName string `json:"toolChoiceName,omitempty"`

	// ParallelToolCalls steers whether the provider may emit more than one
	// tool call in a single turn. A nil pointer means "say nothing on the
	// wire". Projected onto the provider's native control only when the
	// resolved capability advertises support (OpenAI `parallel_tool_calls`,
	// Anthropic `disable_parallel_tool_use`); a no-op on Gemini and Bedrock,
	// with no prompt-based fallback since it is an efficiency hint, not a
	// correctness lever.
	ParallelToolCalls *bool `json:"parallelToolCalls,omitempty"`

	// CacheKey is a provider-neutral prompt-cache affinity hint: stable
	// across every request of one conversation and distinct between
	// conversations. The loop sets it to a digest of the ID of the run that
	// began the conversation; a follow-up continuing the previous run's
	// history reuses that run's key. The digest is not an anonymiser (run
	// IDs are not secret) and is only as unique as the run ID; a collision
	// shares routing affinity, not cache contents.
	// Empty means "not a multi-turn conversation": OpenAI Responses omits
	// `prompt_cache_key` and Anthropic omits its top-level breakpoint.
	CacheKey string `json:"cacheKey,omitempty"`

	// ToolSearch asks the adapter to add the provider's native tool
	// search tool to the request and to send every ToolDefinition with
	// Deferred set as a deferred definition. The loop sets it only when
	// the resolved quirks advertise a ToolSearch capability; an adapter
	// whose resolved quirks do not ignores the flag and sends every tool
	// loaded. At least one tool in Tools is never deferred.
	ToolSearch bool `json:"toolSearch,omitempty"`

	// OutputSchema asks the provider to constrain the response text to a
	// JSON Schema (structured outputs). Nil means free text. An adapter
	// projects it onto its native field only when the resolved quirks
	// advertise an OutputSchema capability; otherwise it sends the request
	// without it, so the caller's prompt must state the same contract and
	// the caller must still parse the text. Distinct from
	// RunConfig.OutputSchema, which the loop validates harness-side on the
	// final answer.
	OutputSchema *OutputSchema `json:"outputSchema,omitempty"`
}

// OutputSchema is a JSON Schema a provider is asked to constrain one
// response to. Name labels the schema on the OpenAI wires, which require
// one; Schema is the JSON Schema object itself.
type OutputSchema struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
}

// Validate reports whether s is safe to emit onto a provider request body:
// the name matches the grammar the OpenAI wires enforce on a schema name
// (the tool-name grammar) and the schema is a JSON object. Adapters
// degrade to free text rather than send an invalid value.
func (s *OutputSchema) Validate() error {
	if s == nil {
		return errors.New("output schema is nil")
	}
	if !toolChoiceNamePattern.MatchString(s.Name) {
		return fmt.Errorf("output schema name %q must match %s", s.Name, toolChoiceNamePattern.String())
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(s.Schema, &obj); err != nil {
		return fmt.Errorf("output schema must be a JSON object: %w", err)
	}
	if obj == nil {
		return errors.New("output schema must be a JSON object, got null")
	}
	return nil
}

// Float64Ptr returns a pointer to the given float64 value. It is a
// readability helper for constructing StreamParams.Temperature literals
// without a temporary variable.
func Float64Ptr(v float64) *float64 {
	return &v
}

// HarnessEvent is an event emitted by the harness to the control plane.
//
// Type discriminates the event shape: "text_delta", "thinking_delta",
// "tool_call", "tool_result", "tools_loaded", "user_message", "turn_started",
// "turn_committed", "turn_abandoned", "done", "error", "warning", "heartbeat", "ready",
// "run_started", "permission_request", "tool_result_request",
// "batch_submission", "batch_waiting", "batch_cancel_request",
// "sandbox_token_request". The per-type field table is the HarnessEvent
// comment in proto/harness/v1/harness.proto.
//
// RequestID correlates a request event with its matching ControlEvent
// response. See docs/deployment.md for the gRPC sequence and
// docs/batch.md for the batch event correlation.
//
// "sandbox_token_request" carries no harness-asserted identity field:
// the control plane derives run identity from the authenticated stream,
// and Audience only names the intended JWT `aud` claim.
//
// "run_started" carries the run ID in ID and, when the trace emitter
// records an OTel run span, that span's TraceReference. It is sent once
// per run after setup, before the run's first "user_message". Rule-of-Two
// and continueOnError pre-run hook warnings raised during setup are held
// until it is sent, or until the "error" of a run that fails setup and so
// sends none. Under `stirrup job` "ready"
// is per session, so a follow-up run's "run_started" follows the
// previous run's "done".
//
// Source takes one of the UserMessageSource* values on a "user_message"
// and one of the ToolsLoadedSource* values on a "tools_loaded"; both
// vocabularies are open, so consumers preserve values they do not
// recognise. Turn is a pointer so turn 0 is present on the wire.
type HarnessEvent struct {
	Type           string          `json:"type"`
	Text           string          `json:"text,omitempty"`
	ID             string          `json:"id,omitempty"`
	Name           string          `json:"name,omitempty"`
	Input          json.RawMessage `json:"input,omitempty"`
	ToolUseID      string          `json:"toolUseId,omitempty"`
	Content        string          `json:"content,omitempty"`
	StopReason     string          `json:"stopReason,omitempty"`
	Message        string          `json:"message,omitempty"`
	Trace          *RunTrace       `json:"trace,omitempty"`
	RequestID      string          `json:"requestId,omitempty"`      // correlates permission/tool-result/sandbox-token requests with their responses; on a "warning", echoes the dropped user_response's requestId
	ToolName       string          `json:"toolName,omitempty"`       // tool name on permission_request and tool_result_request
	HarnessVersion string          `json:"harnessVersion,omitempty"` // harness build version (set on "ready" events); informational, not for feature gating
	Capabilities   []string        `json:"capabilities,omitempty"`   // contract features this harness implements (set on "ready" events); see HarnessCapabilities
	Audience       string          `json:"audience,omitempty"`       // intended JWT aud claim (sandbox_token_request only); informational, the control plane may override it
	TraceReference *TraceReference `json:"traceReference,omitempty"` // run span identity (run_started only); the done summary carries it on Trace
	TraceContext   *TraceContext   `json:"traceContext,omitempty"`   // the tool call's span context (tool_result_request only)

	Source          string      `json:"source,omitempty"`          // where a user_message's text came from, or which search loaded tools (user_message and tools_loaded)
	Turn            *int        `json:"turn,omitempty"`            // run-scoped turn number (turn_started, turn_committed, turn_abandoned and tools_loaded)
	Model           string      `json:"model,omitempty"`           // the routed model (turn_started only)
	Provider        string      `json:"provider,omitempty"`        // the routed provider's adapter type, never a providers-map key (turn_started only)
	Usage           *TokenUsage `json:"usage,omitempty"`           // the turn's token usage, nil when it reported none (turn_committed only)
	ToolResultCount int         `json:"toolResultCount,omitempty"` // tool results the turn appended (turn_committed only)
	IsError         bool        `json:"isError,omitempty"`         // the call failed (tool_result only)
	DurationMs      int64       `json:"durationMs,omitempty"`      // the call's run time, excluding dispatch queueing (tool_result only)
	AbandonReason   string      `json:"abandonReason,omitempty"`   // why the turn left no valid history, one of the TurnAbandoned* values (turn_abandoned only)
	Tools           []string    `json:"tools,omitempty"`           // internal IDs of the tools a search loaded (tools_loaded only)
	ConfigFields    []string    `json:"configFields,omitempty"`    // RunConfig field paths, in ConfigFieldPaths form, that a task_assignment can set (ready from `stirrup job` only)
	HarnessSemver   string      `json:"harnessSemver,omitempty"`   // HarnessVersion as a semantic version without the leading "v", empty for non-release builds (ready only)

	SessionPhase *SessionPhase `json:"sessionPhase,omitempty"` // what the session is doing (heartbeat from a harness advertising CapabilitySessionLiveness only)
	BuildFailure *BuildFailure `json:"buildFailure,omitempty"` // why the task could not be built into a run (error from `stirrup job` before any run started only)
}

// BuildFailure classifies a task that could not be built into a run.
// Reason is one of the BuildFailure* values. Reasons are only ever added;
// consumers preserve a value they do not recognise and handle it as
// BuildFailureUnclassified. Phase is where construction stopped.
type BuildFailure struct {
	Reason string       `json:"reason"`
	Phase  SessionPhase `json:"phase"`
}

// Values of BuildFailure.Reason.
const (
	// BuildFailureConfigInvalid: the RunConfig failed validation or sets a
	// field the harness does not know.
	BuildFailureConfigInvalid = "config_invalid"
	// BuildFailureHostFile: a file the RunConfig names could not be used
	// from the harness host.
	BuildFailureHostFile = "host_file"
	// BuildFailureCredential: a secret reference or provider credential
	// could not be resolved.
	BuildFailureCredential = "credential"
	// BuildFailureTokenExchange: the sandbox identity token exchange was
	// declined, timed out, or returned an unusable token.
	BuildFailureTokenExchange = "token_exchange"
	// BuildFailureSandboxPlatform: the cluster or container engine that
	// hosts the sandbox refused or could not serve a request, for example
	// RBAC, a missing namespace or RuntimeClass, a quota, or an
	// unreachable engine.
	BuildFailureSandboxPlatform = "sandbox_platform"
	// BuildFailureAdmissionMismatch: admission changed the sandbox Pod in
	// a way the executor's runtime does not accept.
	BuildFailureAdmissionMismatch = "admission_mismatch"
	// BuildFailureRuntimeDiagnosticFailed: the sandbox's runtime
	// diagnostics found it was not isolated as its runtime requires.
	BuildFailureRuntimeDiagnosticFailed = "runtime_diagnostic_failed"
	// BuildFailureSandboxImage: the sandbox image could not be pulled or
	// was not allowed, or the sandbox container exited before it was
	// ready.
	BuildFailureSandboxImage = "sandbox_image"
	// BuildFailureSandboxNotReady: the sandbox did not become ready or
	// reachable for commands, for example within the readiness timeout.
	BuildFailureSandboxNotReady = "sandbox_not_ready"
	// BuildFailureControlStreamLost: the control stream ended during
	// construction. Sent best-effort on a stream already found lost; the
	// "done" stop_reason is authoritative.
	BuildFailureControlStreamLost = "control_stream_lost"
	// BuildFailureInterrupted: a shutdown signal cut construction short,
	// whatever component was running.
	BuildFailureInterrupted = "interrupted"
	// BuildFailureUnclassified: any other construction failure; the
	// error message has the detail.
	BuildFailureUnclassified = "unclassified"
)

// SessionPhase names what a `stirrup job` session is doing when it sends a
// "heartbeat". Phase is one of the SessionPhase* values and Step, when set,
// one of the SessionStep* values; both vocabularies are open, so consumers
// preserve values they do not recognise.
type SessionPhase struct {
	Phase string `json:"phase"`
	Step  string `json:"step,omitempty"`
}

// Values of SessionPhase.Phase.
const (
	// SessionPhaseAwaitingAssignment: "ready" is sent and no
	// task_assignment has arrived.
	SessionPhaseAwaitingAssignment = "awaiting_assignment"
	// SessionPhaseConstructing: the task is being built into a run, from
	// the task_assignment to the run's "run_started".
	SessionPhaseConstructing = "constructing"
	// SessionPhaseRunning: from "run_started" until the run's turns and
	// verification end.
	SessionPhaseRunning = "running"
	// SessionPhasePostRun: the run's git finalisation, postRun hooks,
	// workspace export, trace upload and result delivery, before its
	// "done".
	SessionPhasePostRun = "post_run"
	// SessionPhaseIdleFollowUp: the follow-up grace window is open and no
	// run is active.
	SessionPhaseIdleFollowUp = "idle_followup"
)

// Values of SessionPhase.Step. An empty Step is the phase's work outside
// the named steps.
const (
	// SessionStepTokenExchange: waiting for a sandbox_token_response
	// (constructing).
	SessionStepTokenExchange = "token_exchange"
	// SessionStepSandboxCreate: creating the sandbox (constructing).
	SessionStepSandboxCreate = "sandbox_create"
	// SessionStepSandboxReady: waiting for a created sandbox to be
	// scheduled, pull its image, start and accept commands (constructing).
	SessionStepSandboxReady = "sandbox_ready"
	// SessionStepRuntimeDiagnostics: checking the sandbox's isolation
	// runtime from inside it (constructing).
	SessionStepRuntimeDiagnostics = "runtime_diagnostics"
	// SessionStepPreRunHooks: the run's preRun hooks (constructing).
	SessionStepPreRunHooks = "pre_run_hooks"
	// SessionStepRunSetup: the run's setup outside its preRun hooks, such
	// as repository guidance and git setup (constructing).
	SessionStepRunSetup = "run_setup"
	// SessionStepPostRunHooks: the run's postRun hooks (post_run).
	SessionStepPostRunHooks = "post_run_hooks"
)

// Contract capabilities a harness advertises on "ready".
const (
	// CapabilityLiveTranscript: user_message, turn_started, turn_committed
	// and thinking_delta events, tool_result name/is_error/duration_ms, and
	// run_started for every run.
	CapabilityLiveTranscript = "live_transcript"
	// CapabilityReasoningSummary: RunConfig.ReasoningSummary is honoured.
	CapabilityReasoningSummary = "reasoning_summary"
	// CapabilityFollowUpHistory: RunConfig.FollowUpHistory is honoured.
	CapabilityFollowUpHistory = "follow_up_history"
	// CapabilityTurnAbandoned: every turn_started is followed by exactly
	// one turn_committed or turn_abandoned.
	CapabilityTurnAbandoned = "turn_abandoned"
	// CapabilityLazyToolLoading: RunConfig.Tools.LazyLoading is honoured
	// and tools_loaded events report every search that loaded tools.
	CapabilityLazyToolLoading = "lazy_tool_loading"
	// CapabilityHeartbeatInterval: RunConfig.HeartbeatSeconds is honoured.
	CapabilityHeartbeatInterval = "heartbeat_interval"
	// CapabilityStrictTaskAssignment: a task_assignment whose RunConfig
	// carries a field the harness does not know, at any depth, is
	// rejected with "error" and "done" before the run is built.
	CapabilityStrictTaskAssignment = "strict_task_assignment"
	// CapabilitySessionLiveness: "heartbeat" events cover the whole
	// session, from "ready" to the session's last event, and carry
	// SessionPhase. Advertised by `stirrup job` only, so it is not in
	// HarnessCapabilities.
	CapabilitySessionLiveness = "session_liveness"
	// CapabilityBuildFailure: the "error" sent when a task cannot be built
	// into a run carries BuildFailure. Advertised by `stirrup job` only.
	CapabilityBuildFailure = "build_failure"
)

// HarnessCapabilities returns the capabilities this harness advertises on
// "ready", as a new slice on every call.
func HarnessCapabilities() []string {
	return []string{CapabilityLiveTranscript, CapabilityReasoningSummary, CapabilityFollowUpHistory, CapabilityTurnAbandoned, CapabilityLazyToolLoading, CapabilityHeartbeatInterval, CapabilityStrictTaskAssignment}
}

// Values of HarnessEvent.AbandonReason on a "turn_abandoned" event. The
// vocabulary is open, so consumers preserve values they do not recognise.
const (
	// TurnAbandonedNoResponse: the turn ended before a usable response
	// arrived (a provider error, cancellation, an exhausted context window
	// or token budget).
	TurnAbandonedNoResponse = "no_response"
	// TurnAbandonedEmptyResponse: the response held nothing that may enter
	// history, such as an empty message or one cut off before any text.
	TurnAbandonedEmptyResponse = "empty_response"
	// TurnAbandonedMissingToolCalls: the response stopped for tool use but
	// carried no tool calls.
	TurnAbandonedMissingToolCalls = "missing_tool_calls"
	// TurnAbandonedUnansweredToolCalls: dispatch stopped before every tool
	// call in the turn had a result.
	TurnAbandonedUnansweredToolCalls = "unanswered_tool_calls"
	// TurnAbandonedGuardrailBlocked: a post-turn guardrail rejected the
	// turn's answer.
	TurnAbandonedGuardrailBlocked = "guardrail_blocked"
)

// Values of HarnessEvent.Source on a "tools_loaded" event.
const (
	ToolsLoadedSourceNative  = "native"
	ToolsLoadedSourceHarness = "harness"
)

// Values of HarnessEvent.Source on a "user_message" event.
const (
	UserMessageSourceInitialPrompt              = "initial_prompt"
	UserMessageSourceFollowUpPrompt             = "followup_prompt"
	UserMessageSourceUserResponse               = "user_response"
	UserMessageSourceVerifierFeedback           = "verifier_feedback"
	UserMessageSourceStructuredOutputCorrection = "structured_output_correction"
	UserMessageSourceToolChoiceEscalation       = "tool_choice_escalation"
	UserMessageSourceStallNudge                 = "stall_nudge"
	UserMessageSourceWindDown                   = "wind_down"
	UserMessageSourceOutputLimitRecovery        = "output_limit_recovery"
)

// ControlEvent is an event received from the control plane.
//
// Type discriminates the event shape: "task_assignment", "user_response",
// "cancel", "permission_response", "tool_result_response", "batch_result",
// "sandbox_token_response". Each response type echoes RequestID from the
// HarnessEvent it completes. See docs/deployment.md and docs/batch.md.
//
// A "user_response" received during an active run is queued (bounded
// FIFO of 16) and injected as a user message at the run's next turn
// boundary, in arrival order; the run continues past end_turn while
// input is queued. Received in the follow-up grace window, the oldest
// queued event starts a fresh run with UserResponse as the prompt and
// anything queued behind it joins that run. UserResponse is sanitised
// like dynamic context on arrival (XML/HTML tags stripped, capped at
// 50,000 bytes), each alteration reported by a "warning" HarnessEvent
// whose Message starts "user_response sanitized:". An empty
// UserResponse, one arriving when the queue is full, one arriving after
// a "cancel", or one still queued when the session ends is dropped and
// reported by a "warning" whose Message starts "user_response
// dropped:". Every such "warning" echoes RequestID, which is otherwise
// optional on this type. A "cancel" ends the session: it discards
// queued input, cancels any active run, and opens no follow-up window.
//
// On "sandbox_token_response", Token is SENSITIVE: never log, trace,
// transcribe, or write it to a RunConfig.
//
// On "batch_result", Content is the canonical outcome: its `err` field
// discriminates failure from success. IsError is optional there and only
// ever cross-checked — a value disagreeing with Content makes the whole
// event an invalid_request_error.
type ControlEvent struct {
	Type         string     `json:"type"`
	Task         *RunConfig `json:"task,omitempty"`
	UserResponse string     `json:"userResponse,omitempty"`
	RequestID    string     `json:"requestId,omitempty"` // correlates response with the originating request; optional client token on user_response
	Allowed      *bool      `json:"allowed,omitempty"`   // permission decision (permission_response only)
	Reason       string     `json:"reason,omitempty"`    // explanation for denial (permission_response) or issuance failure (sandbox_token_response)
	Content      string     `json:"content,omitempty"`   // async tool result payload (tool_result_response) or BatchResult JSON (batch_result)
	IsError      *bool      `json:"isError,omitempty"`   // mark async tool result as an error (tool_result_response), a token issuance failure (sandbox_token_response), or redundantly restate Content's outcome (batch_result)

	// Token is the signed JWT sandbox identity token (sandbox_token_response
	// only, when IsError is not true). SENSITIVE: the harness must never
	// log, trace, transcribe, or write this to RunConfig — treat it as
	// opaque secret material scoped to the run's lifetime. The oidc_jwt
	// log-scrubber pattern (harness/internal/security/logscrubber.go) is a
	// backstop only; code on this path must not rely on it deliberately.
	Token string `json:"token,omitempty"`

	// ExpiresAt is the optional Unix-seconds expiry of Token
	// (sandbox_token_response only). A nil value means the control plane
	// did not report an expiry.
	ExpiresAt *int64 `json:"expiresAt,omitempty"`

	// TraceContext is the control plane's span for the task
	// (task_assignment only). A valid one parents the primary run's root
	// span. It is deliberately outside RunConfig so a replayed
	// configuration cannot re-parent a new run onto an old trace.
	TraceContext *TraceContext `json:"traceContext,omitempty"`

	// UnknownTaskFields describes each field of the task_assignment's
	// RunConfig that the harness's compiled-in protobuf schema does not
	// carry, with its field number and message path. The gRPC transport
	// sets it on decode; it is never read from the wire. A task_assignment
	// with any is rejected before the run is built.
	UnknownTaskFields []string `json:"-"`
}

// HarnessLifecycleEvent represents lifecycle signals sent on the transport.
type HarnessLifecycleEvent struct {
	Type     string     `json:"type"` // "ready" | "heartbeat" | "shutdown"
	RunID    string     `json:"runId"`
	Config   *RunConfig `json:"config,omitempty"`
	Turn     int        `json:"turn,omitempty"`
	UptimeMs int64      `json:"uptimeMs,omitempty"`
	Reason   string     `json:"reason,omitempty"`
}

// LogEvent is the structured log schema.
type LogEvent struct {
	Timestamp  string         `json:"timestamp"`
	Level      string         `json:"level"`
	RunID      string         `json:"runId"`
	Component  string         `json:"component"`
	Event      string         `json:"event"`
	Data       map[string]any `json:"data,omitempty"`
	DurationMs *int64         `json:"durationMs,omitempty"`
}
