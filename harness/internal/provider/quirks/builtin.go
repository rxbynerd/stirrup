package quirks

// BuiltinRules returns the first-party rule set baked into the harness.
// Rules compose under specificity-then-declaration-order (longer
// ModelMatch globs run last); see docs/provider-quirks.md for the
// full rule table and the composition examples.
func BuiltinRules() []Rule {
	return []Rule{
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "o[1-9]*",
			Description:  "OpenAI reasoning-class (o-series, single-digit prefix): omit sampling params",
			LastVerified: Date("2026-05-24"),
			Apply:        applyOpenAIReasoningClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-5*",
			Description:  "OpenAI gpt-5 family: omit sampling params (reasoning-class)",
			LastVerified: Date("2026-05-24"),
			Apply:        applyOpenAIReasoningClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-5-chat*",
			Description:  "OpenAI gpt-5-chat carve-out: chat-class accepts sampling params",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAI.OmitSamplingParams = false
			},
		},
		// GPT-6 tool calling is Responses-only for Astra and 6.1 Sol, and
		// Chat-Completions-only-at-effort-none for Sol and Luna, which the
		// harness never sends; tools on this surface are therefore rejected
		// up front for every first-party gpt-6 id.
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-6*",
			Description:  "OpenAI gpt-6 family: omit sampling params, strict tools, reasoning_effort low..xhigh (max is a 400 on Chat Completions); tools require openai-responses (probed on gpt-6-astra, gpt-6-luna and the 6.1 to 6.3 models)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				applyOpenAIReasoningClass(q)
				q.BehaviourFlags.OpenAI.StrictMode = true
				q.BehaviourFlags.OpenAI.ToolsRequireResponses = true
				q.BehaviourFlags.OpenAI.ReasoningEffortLevels = []string{"low", "medium", "high", "xhigh"}
			},
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-5.6*",
			Endpoint:     "openai",
			Description:  "OpenAI gpt-5.6 family: Chat Completions rejects every request with tools, so tools require openai-responses (probed on gpt-5.6-sol and gpt-5.6-luna)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAI.ToolsRequireResponses = true
			},
		},
		// The */... globs repeat the o-series and gpt-5 rules for one level of
		// vendor prefix, the form gateways such as OpenRouter serve.
		// path.Match's `*` does not cross `/`, so the bare globs cannot
		// match a prefixed id and a gateway-served reasoning model would
		// otherwise take zero-value behaviour.
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*/o[1-9]*",
			Description:  "OpenAI reasoning-class via gateway prefix: omit sampling params",
			LastVerified: Date("2026-07-30"),
			Apply:        applyOpenAIReasoningClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*/gpt-5*",
			Description:  "OpenAI gpt-5 family via gateway prefix: omit sampling params (reasoning-class)",
			LastVerified: Date("2026-07-30"),
			Apply:        applyOpenAIReasoningClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*/gpt-6*",
			Description:  "OpenAI gpt-6 family via gateway prefix: omit sampling params, reasoning_effort low..max (OpenRouter Chat Completions accepted, with tools, low and high on 2026-10-29 on openai/gpt-6.1-sol and openai/gpt-6-luna, and low, xhigh and max on 2026-12-28 on openai/gpt-6.3-astra and openai/gpt-6.2-sol; medium documented)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				applyOpenAIReasoningClass(q)
				q.BehaviourFlags.OpenAI.ReasoningEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}
			},
		},
		// [alst] is the astra, luna, sol and terra aliases; gpt-mini-latest
		// stays unmatched.
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "~openai/gpt-[alst]*-latest",
			Description:  "OpenAI gpt-6 family via OpenRouter latest aliases: omit sampling params, reasoning_effort low..max (low, xhigh and max accepted with tools, probed on the astra, sol, terra and luna aliases; medium and high inferred)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				applyOpenAIReasoningClass(q)
				q.BehaviourFlags.OpenAI.ReasoningEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}
			},
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*/gpt-5-chat*",
			Description:  "OpenAI gpt-5-chat carve-out via gateway prefix: chat-class accepts sampling params",
			LastVerified: Date("2026-07-30"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAI.OmitSamplingParams = false
			},
		},
		{
			ProviderType: "gemini",
			ModelMatch:   "*",
			Description:  "Gemini: off streamFunctionCallArguments (post-#191 default)",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.BehaviourFlags.Gemini.StreamFunctionCallArgsShape = StreamArgsOff
			},
		},
		// A rule that sets ReplayFields must end its Description with
		// "(threaded)" or "(parse-side only)" per docs/provider-quirks.md
		// §3.1; enforced by TestBuiltinRulesReplayFieldsSuffix.
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "deepseek-v4*",
			Description:  "DeepSeek v4: replay reasoning_content, omit sampling params, legacy max_tokens, reasoning_effort (threaded)",
			LastVerified: Date("2026-06-07"),
			Apply:        applyDeepSeekThinkingClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "deepseek-flash*",
			Description:  "DeepSeek V4.1 Flash: replay reasoning_content, omit sampling params, legacy max_tokens, reasoning_effort (threaded)",
			LastVerified: Date("2026-09-29"),
			Apply:        applyDeepSeekThinkingClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "deepseek/deepseek-flash*",
			Description:  "DeepSeek V4.1 Flash via OpenRouter: omit sampling params, legacy max_tokens, reasoning_effort (probed 2026-10-18)",
			LastVerified: Date("2026-10-18"),
			Apply:        applyDeepSeekGatewayClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "deepseek/deepseek-v4*",
			Description:  "DeepSeek v4 via OpenRouter: omit sampling params, legacy max_tokens, reasoning_effort (probed 2026-10-18)",
			LastVerified: Date("2026-10-18"),
			Apply:        applyDeepSeekGatewayClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "~deepseek/deepseek-flash-latest",
			Description:  "DeepSeek via OpenRouter latest alias: listed by OpenRouter 2026-10-18; quirk set taken from the probed deepseek/deepseek-v4* and deepseek/deepseek-flash* ids (alias itself not probed)",
			LastVerified: Date("2026-10-18"),
			Apply:        applyDeepSeekGatewayClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "~deepseek/deepseek-v4-flash-latest",
			Description:  "DeepSeek via OpenRouter latest alias: listed by OpenRouter 2026-10-18; quirk set taken from the probed deepseek/deepseek-v4* and deepseek/deepseek-flash* ids (alias itself not probed)",
			LastVerified: Date("2026-10-18"),
			Apply:        applyDeepSeekGatewayClass,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "~deepseek/deepseek-pro-latest",
			Description:  "DeepSeek via OpenRouter latest alias: listed by OpenRouter 2026-10-18; quirk set taken from the probed deepseek/deepseek-v4* and deepseek/deepseek-flash* ids (alias itself not probed)",
			LastVerified: Date("2026-10-18"),
			Apply:        applyDeepSeekGatewayClass,
		},

		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-4o-mini*",
			Description:  "OpenAI gpt-4o-mini: enable strict-mode structured outputs",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {
				// Narrower than gpt-4o* deliberately; see
				// docs/provider-quirks.md.
				q.BehaviourFlags.OpenAI.StrictMode = true
			},
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-4.1*",
			Description:  "OpenAI gpt-4.1 family: enable strict-mode structured outputs",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.BehaviourFlags.OpenAI.StrictMode = true
			},
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-5*",
			Description:  "OpenAI gpt-5 family: enable strict-mode structured outputs",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.BehaviourFlags.OpenAI.StrictMode = true
			},
		},
		{
			ProviderType: "gemini",
			ModelMatch:   "gemini-3*",
			Description:  "Gemini 3: preserve thoughtSignature on functionCall parts (parse-side only)",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.ReplayFields = append(q.ReplayFields,
					"candidates[].content.parts[].thoughtSignature",
				)
			},
		},

		{
			ProviderType: "anthropic",
			ModelMatch:   "*",
			Description:  "Anthropic: native tool_choice (auto/any/tool); no native none; a trailing assistant message is a prefill (400 probed on Sonnet 4.6; documented on Opus 4.6+), except one ending on an unanswered server_tool_use, which continues a paused turn (probed on Sonnet 4.6 and 5.5)",
			LastVerified: Date("2026-10-26"),
			Apply: func(q *ProviderQuirks) {

				q.ToolChoice = ToolChoiceCapability{
					Supported:                true,
					Auto:                     true,
					Required:                 true,
					None:                     false,
					NamedTool:                true,
					RejectsTrailingAssistant: true,
				}
			},
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*",
			Description:  "OpenAI-compatible: native tool_choice (auto/required/none/function)",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.ToolChoice = ToolChoiceCapability{
					Supported: true,
					Auto:      true,
					Required:  true,
					None:      true,
					NamedTool: true,
				}
			},
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "*",
			Description:  "OpenAI Responses: native tool_choice (auto/required/none/function); a history ending on an assistant message is accepted (probed: required and named on gpt-4.1 through gpt-6.3-astra, none on gpt-5.4 through gpt-6.3-astra)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				q.ToolChoice = ToolChoiceCapability{
					Supported: true,
					Auto:      true,
					Required:  true,
					None:      true,
					NamedTool: true,
				}
			},
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*/*",
			Description:  "OpenAI-compatible vendor-prefixed ids: native tool_choice (auto/required/none/function)",
			LastVerified: Date("2026-06-30"),
			Apply: func(q *ProviderQuirks) {

				q.ToolChoice = ToolChoiceCapability{
					Supported: true,
					Auto:      true,
					Required:  true,
					None:      true,
					NamedTool: true,
				}
			},
		},
		{
			ProviderType: "gemini",
			ModelMatch:   "*",
			Description:  "Gemini: native functionCallingConfig.mode (AUTO/ANY/NONE); a request ending on a model turn is a 400 on 3.6 Flash and later (and on AI Studio from 3.5 Flash)",
			LastVerified: Date("2026-10-18"),
			Apply: func(q *ProviderQuirks) {

				q.ToolChoice = ToolChoiceCapability{
					Supported:                true,
					Auto:                     true,
					Required:                 true,
					None:                     true,
					NamedTool:                true,
					RejectsTrailingAssistant: true,
				}
			},
		},

		{
			ProviderType: "anthropic",
			ModelMatch:   "*",
			Description:  "Anthropic: tool_result content accepts a content-block array (text + structured JSON block)",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.StructuredToolResults = StructuredToolResultCapability{
					Supported:         true,
					ContentBlockArray: true,
				}
			},
		},
		{
			ProviderType: "gemini",
			ModelMatch:   "*",
			Description:  "Gemini: functionResponse.response is a free-form JSON object (carries structured envelope)",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.StructuredToolResults = StructuredToolResultCapability{
					Supported:      true,
					ObjectResponse: true,
				}
			},
		},
		{
			ProviderType: "gemini",
			ModelMatch:   "gemini-3*",
			Description:  "Gemini 3: reject `pattern` and `format` keywords in tool schemas",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {
				// Conservative reject-at-build-time lint; see
				// docs/provider-quirks.md.
				q.BehaviourFlags.Gemini.SchemaUnsupportedFeatures = append(
					q.BehaviourFlags.Gemini.SchemaUnsupportedFeatures,
					"pattern", "format",
				)
			},
		},

		{
			ProviderType: "anthropic",
			ModelMatch:   "*",
			Description:  "Anthropic: disable_parallel_tool_use on tool_choice",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.ParallelToolCalls = ParallelToolCallsCapability{Supported: true, Disable: true}
			},
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "*",
			Description:  "Anthropic: tool examples on the native input_examples field",
			LastVerified: Date("2026-09-30"),
			Apply: func(q *ProviderQuirks) {
				q.ToolExamples = ToolExamplesCapability{Supported: true, Native: true}
			},
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "*",
			Description:  "Anthropic: prompt caching via system cache_control breakpoint plus top-level automatic cache_control",
			LastVerified: Date("2026-09-30"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.Anthropic.PromptCaching = true
			},
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*",
			Description:  "OpenAI-compatible: top-level parallel_tool_calls; accepts schema examples",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.ParallelToolCalls = ParallelToolCallsCapability{Supported: true, Disable: true}
				q.ToolExamples = ToolExamplesCapability{Supported: true}
			},
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*/*",
			Description:  "OpenAI-compatible vendor-prefixed ids: top-level parallel_tool_calls; accepts schema examples",
			LastVerified: Date("2026-06-30"),
			Apply: func(q *ProviderQuirks) {

				q.ParallelToolCalls = ParallelToolCallsCapability{Supported: true, Disable: true}
				q.ToolExamples = ToolExamplesCapability{Supported: true}
			},
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "*",
			Description:  "OpenAI Responses: typed input items, max_output_tokens, store:false; top-level parallel_tool_calls; accepts schema examples",
			LastVerified: Date("2026-05-24"),
			Apply: func(q *ProviderQuirks) {

				q.ParallelToolCalls = ParallelToolCallsCapability{Supported: true, Disable: true}
				q.ToolExamples = ToolExamplesCapability{Supported: true}

				q.BehaviourFlags.OpenAIResponses.TokenField = TokenFieldMaxOutputTokens
				q.BehaviourFlags.OpenAIResponses.StoreMode = StoreFalse
				q.BehaviourFlags.OpenAIResponses.InputItemShape = TypedInputItems
			},
		},
		// An omitted `strict` on Responses means strict-when-possible with a
		// silent non-strict fallback, so the reasoning families pin
		// strict:true and the harness's schema lint fails closed before send.
		// The same families request encrypted reasoning and replay output
		// items verbatim, and omit sampling params as the Chat Completions
		// rules do: the reasoning models reject them unless the effort is
		// none, and omitting them is accepted at every effort.
		{
			ProviderType: "openai-responses",
			ModelMatch:   "o[1-9]*",
			Description:  "OpenAI Responses o-series: strict tools, request encrypted reasoning, replay output items, omit sampling params (documented, not probed)",
			LastVerified: Date("2026-10-29"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAI.StrictMode = true
				q.BehaviourFlags.OpenAIResponses.IncludeEncryptedReasoning = true
				q.BehaviourFlags.OpenAIResponses.ReplayOutputItems = true
				q.BehaviourFlags.OpenAIResponses.OmitSamplingParams = true
			},
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-5*",
			Description:  "OpenAI Responses gpt-5 family: strict tools, request encrypted reasoning, replay output items, omit sampling params (strict and include probed on gpt-5.4 to gpt-5.6, replay on gpt-5.6-sol; temperature is a 400 on gpt-5.5 and gpt-5.6, and its omission is conservative on gpt-5.4, which accepts it; earlier gpt-5 ids documented)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAI.StrictMode = true
				q.BehaviourFlags.OpenAIResponses.IncludeEncryptedReasoning = true
				q.BehaviourFlags.OpenAIResponses.ReplayOutputItems = true
				q.BehaviourFlags.OpenAIResponses.OmitSamplingParams = true
			},
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "*",
			Description:  "OpenAI Responses: prompt_cache_key from the loop's conversation cache key (probed on gpt-5.4 through gpt-6.3-astra)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAIResponses.PromptCacheKey = true
			},
		},
		// GPT-5.4 onward document effort none..xhigh (5.6: ..max) and no
		// model documents minimal.
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-5.4*",
			Description:  "OpenAI Responses gpt-5.4: reasoning.effort low..xhigh (probed on gpt-5.4, gpt-5.4-mini and gpt-5.4-nano; max is a 400)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAIResponses.ReasoningEffortLevels = []string{"low", "medium", "high", "xhigh"}
			},
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-5.5*",
			Description:  "OpenAI Responses gpt-5.5: reasoning.effort low..xhigh; omit sampling params (probed on gpt-5.5)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAIResponses.OmitSamplingParams = true
				q.BehaviourFlags.OpenAIResponses.ReasoningEffortLevels = []string{"low", "medium", "high", "xhigh"}
			},
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-5.6*",
			Description:  "OpenAI Responses gpt-5.6 family: reasoning.effort low..max; omit sampling params (probed on gpt-5.6-sol and gpt-5.6-luna)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAIResponses.OmitSamplingParams = true
				q.BehaviourFlags.OpenAIResponses.ReasoningEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}
			},
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-5-chat*",
			Description:  "OpenAI Responses gpt-5-chat carve-out: non-reasoning, accepts sampling params, no encrypted-reasoning include or output replay (inferred, not probed)",
			LastVerified: Date("2026-10-29"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAIResponses.IncludeEncryptedReasoning = false
				q.BehaviourFlags.OpenAIResponses.ReplayOutputItems = false
				q.BehaviourFlags.OpenAIResponses.OmitSamplingParams = false
			},
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-6*",
			Description:  "OpenAI Responses gpt-6 family: gpt-5 reasoning rules plus omit sampling params, reasoning.effort low..max (probed on gpt-6-astra, gpt-6-luna and the 6.1 to 6.3 models)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAI.StrictMode = true
				q.BehaviourFlags.OpenAIResponses.IncludeEncryptedReasoning = true
				q.BehaviourFlags.OpenAIResponses.ReplayOutputItems = true
				q.BehaviourFlags.OpenAIResponses.OmitSamplingParams = true
				q.BehaviourFlags.OpenAIResponses.ReasoningEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}
			},
		},

		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-6.[2-9]*",
			Description:  "OpenAI Responses gpt-6.2 and later 6.x: system prompt as a developer input message, because instructions follow the input and are never cached (probed on gpt-6.2-sol and gpt-6.3-astra)",
			LastVerified: Date("2026-12-28"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.OpenAIResponses.SystemAsDeveloperMessage = true
			},
		},

		// Effort allow-lists are per-model: output_config.effort is a 400 on
		// Haiku 4.5 and Sonnet 4.5, Opus 4.5 stops at high, and the 4.6
		// generation accepts max but not xhigh.
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-4-5*",
			Description:  "Anthropic Claude Opus 4.5: output_config.effort low/medium/high",
			LastVerified: Date("2026-09-29"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.Anthropic.EffortLevels = []string{"low", "medium", "high"}
			},
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-4-6*",
			Description:  "Anthropic Claude Opus 4.6: output_config.effort low/medium/high/max",
			LastVerified: Date("2026-09-29"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.Anthropic.EffortLevels = []string{"low", "medium", "high", "max"}
			},
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-sonnet-4-6*",
			Description:  "Anthropic Claude Sonnet 4.6: output_config.effort low/medium/high/max",
			LastVerified: Date("2026-09-29"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.Anthropic.EffortLevels = []string{"low", "medium", "high", "max"}
			},
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-4-7*",
			Description:  "Anthropic Claude Opus 4.7: omit sampling params (400 on non-default temperature/top_p); output_config.effort low..max",
			LastVerified: Date("2026-09-29"),
			Apply:        applyAnthropicAdaptiveClass,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-4-8*",
			Description:  "Anthropic Claude Opus 4.8: omit sampling params (400 on non-default temperature/top_p); output_config.effort low..max",
			LastVerified: Date("2026-09-29"),
			Apply:        applyAnthropicAdaptiveClass,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-sonnet-5*",
			Description:  "Anthropic Claude Sonnet 5.x: omit sampling params (400 on non-default temperature/top_p); output_config.effort low..max (probed on claude-sonnet-5, 5.5 and 5.6)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAdaptiveClass,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-5*",
			Description:  "Anthropic Claude Opus 5.x: omit sampling params (400 on non-default temperature/top_p); output_config.effort low..max (probed on claude-opus-5, 5.5 and 5.6)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAdaptiveClass,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-fable-5*",
			Description:  "Anthropic Claude Fable 5.x: omit sampling params (400 on non-default temperature/top_p); output_config.effort low..max (probed on claude-fable-5, 5.1 and 5.2)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAdaptiveClass,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-haiku-5*",
			Description:  "Anthropic Claude Haiku 5.5: omit sampling params (400 on non-default temperature/top_p); output_config.effort low..max",
			LastVerified: Date("2026-10-17"),
			Apply:        applyAnthropicAdaptiveClass,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-mythos-5*",
			Description:  "Anthropic Claude Mythos 5.x: omit sampling params (400 on non-default temperature/top_p/top_k); output_config.effort low..max (documented, not probed)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAdaptiveClass,
		},

		// Forced tool choice ("any" / "tool") is a 400 from Sonnet and Opus 5.5
		// and Fable and Mythos 5.1 on; auto and disable_parallel_tool_use still
		// work, and the loop's missed-tool escalation falls back to a prompt
		// nudge when Required is unadvertised. The Fable and Mythos globs end
		// the minor version at one digit, so a dated 5.0 id does not match.
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-sonnet-5-[5-9]*",
			Description:  "Anthropic Claude Sonnet 5.5 and later 5.x: tool_choice auto only (any/tool are a 400; probed on claude-sonnet-5-5 and claude-sonnet-5-6, inferred for later 5.x)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAutoToolChoiceOnly,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-5-[5-9]*",
			Description:  "Anthropic Claude Opus 5.5 and later 5.x: tool_choice auto only (any/tool are a 400; probed on claude-opus-5-5 and claude-opus-5-6, inferred for later 5.x)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAutoToolChoiceOnly,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-fable-5-[1-9]",
			Description:  "Anthropic Claude Fable 5.1 and later 5.x: tool_choice auto only (any/tool are a 400; probed on claude-fable-5-1 and claude-fable-5-2, inferred for later 5.x)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAutoToolChoiceOnly,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-fable-5-[1-9][^0-9]*",
			Description:  "Anthropic Claude Fable 5.1 and later 5.x: tool_choice auto only (any/tool are a 400; probed on claude-fable-5-1 and claude-fable-5-2, inferred for later 5.x)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAutoToolChoiceOnly,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-mythos-5-[1-9]",
			Description:  "Anthropic Claude Mythos 5.1 and later 5.x: tool_choice auto only (any/tool are a 400; documented for Mythos 5.1 and 5.2, inferred for later 5.x)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAutoToolChoiceOnly,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-mythos-5-[1-9][^0-9]*",
			Description:  "Anthropic Claude Mythos 5.1 and later 5.x: tool_choice auto only (any/tool are a 400; documented for Mythos 5.1 and 5.2, inferred for later 5.x)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyAnthropicAutoToolChoiceOnly,
		},

		// The tool-result role is the one flag here not driven by a
		// Vertex rejection: Vertex still accepts role:"function" for
		// 3.6 and 3.7, while the AI Studio surface that shares this
		// request schema stopped accepting it at 3.6. role:"user" is
		// accepted by both surfaces across 3.5/3.6/3.7, so it is the
		// shape that survives Vertex adopting the stricter validator.
		{
			ProviderType: "gemini",
			ModelMatch:   "gemini-3.6*",
			Description:  "Gemini 3.6: tool results on role:\"user\" (role:\"function\" is a 400 on the AI Studio surface); omit deprecated sampling params; thinkingLevel minimal/low/medium/high",
			LastVerified: Date("2026-08-13"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.Gemini.ToolResultRole = ToolResultRoleUser
				q.BehaviourFlags.Gemini.OmitSamplingParams = true
				q.BehaviourFlags.Gemini.ThinkingLevels = append(
					q.BehaviourFlags.Gemini.ThinkingLevels,
					"minimal", "low", "medium", "high",
				)
			},
		},
		{
			ProviderType: "gemini",
			ModelMatch:   "gemini-3.7*",
			Description:  "Gemini 3.7: tool results on role:\"user\" (role:\"function\" is a 400 on the AI Studio surface); omit deprecated sampling params; thinkingLevel low/medium/high (minimal is a 400 on Vertex and AI Studio alike)",
			LastVerified: Date("2026-08-13"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.Gemini.ToolResultRole = ToolResultRoleUser
				q.BehaviourFlags.Gemini.OmitSamplingParams = true
				q.BehaviourFlags.Gemini.ThinkingLevels = append(
					q.BehaviourFlags.Gemini.ThinkingLevels,
					"low", "medium", "high",
				)
			},
		},
		{
			ProviderType: "gemini",
			ModelMatch:   "gemini-3.8*",
			Description:  "Gemini 3.8: tool results on role:\"user\" (role:\"function\" is a 400 on the AI Studio surface); omit deprecated sampling params; thinkingLevel low/medium/high (minimal is a 400 on Vertex and AI Studio alike)",
			LastVerified: Date("2026-09-29"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.Gemini.ToolResultRole = ToolResultRoleUser
				q.BehaviourFlags.Gemini.OmitSamplingParams = true
				q.BehaviourFlags.Gemini.ThinkingLevels = append(
					q.BehaviourFlags.Gemini.ThinkingLevels,
					"low", "medium", "high",
				)
			},
		},

		{
			ProviderType: "gemini",
			ModelMatch:   "gemini-3.1-pro*",
			Description:  "Gemini 3.1 Pro: accepts thinkingConfig.includeThoughts, so thought summaries are requested by default (probed on Vertex AI and AI Studio)",
			LastVerified: Date("2026-10-17"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.Gemini.IncludeThoughts = true
			},
		},
		{
			ProviderType: "gemini",
			ModelMatch:   "gemini-2.5-flash",
			Description:  "Gemini 2.5 Flash: accepts thinkingConfig.includeThoughts, so thought summaries are requested by default (probed on Vertex AI, first turn only)",
			LastVerified: Date("2026-10-17"),
			Apply: func(q *ProviderQuirks) {
				q.BehaviourFlags.Gemini.IncludeThoughts = true
			},
		},

		// Context windows are registered only where the documented window
		// is smaller than the loop's 200k default, which would otherwise
		// pack requests the model rejects.
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-4o*",
			Description:  "OpenAI gpt-4o family: 128k-token context window (documented, not probed)",
			LastVerified: Date("2026-10-10"),
			Apply:        applyContextWindow(128_000),
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*/gpt-4o*",
			Description:  "OpenAI gpt-4o family via gateway prefix: 128k-token context window (documented, not probed)",
			LastVerified: Date("2026-10-10"),
			Apply:        applyContextWindow(128_000),
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-4o*",
			Description:  "OpenAI Responses gpt-4o family: 128k-token context window (documented, not probed)",
			LastVerified: Date("2026-10-10"),
			Apply:        applyContextWindow(128_000),
		},

		// JSON Schema structured outputs. Each entry is a positive
		// allow-list: an unlisted model keeps the prompt-only JSON contract
		// the judges fall back to. The Anthropic 4.5 and 4.6 generations
		// and Gemini 3 (responseFormat, unprobed on Vertex AI) carry no
		// rule.
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-4-[7-8]*",
			Description:  "Anthropic Claude Opus 4.7-4.8: structured outputs via output_config.format json_schema (documented, not probed)",
			LastVerified: Date("2026-10-29"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-5*",
			Description:  "Anthropic Claude Opus 5.x: structured outputs via output_config.format json_schema (probed on claude-opus-5-6 beside effort, inferred for the rest)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-sonnet-5*",
			Description:  "Anthropic Claude Sonnet 5.x: structured outputs via output_config.format json_schema (probed on claude-sonnet-5-6 beside effort, inferred for the rest)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-haiku-5*",
			Description:  "Anthropic Claude Haiku 5.5: structured outputs via output_config.format json_schema, alone and beside effort (probed 2026-10-29: schema-conformant verdict)",
			LastVerified: Date("2026-10-29"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-fable-5*",
			Description:  "Anthropic Claude Fable 5.x: structured outputs via output_config.format json_schema (probed on claude-fable-5-2 beside effort, inferred for the rest)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-mythos-5*",
			Description:  "Anthropic Claude Mythos 5.x: structured outputs via output_config.format json_schema (documented, not probed)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-5*",
			Description:  "OpenAI gpt-5 family: structured outputs via response_format json_schema strict (probed on gpt-5.4 to gpt-5.6; earlier gpt-5 ids documented)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "gpt-6*",
			Description:  "OpenAI gpt-6 family: structured outputs via response_format json_schema strict (probed on gpt-6-astra, gpt-6-luna and the 6.1 to 6.3 models)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*/gpt-5*",
			Description:  "OpenAI gpt-5 family via gateway prefix: structured outputs via response_format json_schema strict; enforcement depends on the gateway (probed on openai/gpt-5-nano via OpenRouter 2026-10-29: schema-conformant verdict)",
			LastVerified: Date("2026-10-29"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "*/gpt-6*",
			Description:  "OpenAI gpt-6 family via gateway prefix: structured outputs via response_format json_schema strict; enforcement depends on the gateway (documented, not probed)",
			LastVerified: Date("2026-10-29"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "openai-compatible",
			ModelMatch:   "~openai/gpt-[alst]*-latest",
			Description:  "OpenAI gpt-6 family via OpenRouter latest aliases: structured outputs via response_format json_schema strict; enforcement depends on the gateway (inferred from the served gpt-6 ids)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-5*",
			Description:  "OpenAI Responses gpt-5 family: structured outputs via text.format json_schema strict (probed on gpt-5.4 to gpt-5.6; earlier gpt-5 ids documented)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyOutputSchema,
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-6*",
			Description:  "OpenAI Responses gpt-6 family: structured outputs via text.format json_schema strict (probed on gpt-6-astra, gpt-6-luna and the 6.1 to 6.3 models)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyOutputSchema,
		},

		// Native tool search. Anthropic documents tool_search_tool_bm25_20251119
		// and the regex variant on every model from the 4.5 generation on
		// (Opus 4.1 and earlier have none); OpenAI documents hosted
		// tool_search on gpt-5.4 and later Responses models. Each entry is a
		// positive allow-list so an unlisted model keeps the harness search.
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-4-[5-8]*",
			Description:  "Anthropic Claude Opus 4.5-4.8: native BM25 tool search with defer_loading (probed on claude-opus-4-5, first turn only)",
			LastVerified: Date("2026-10-26"),
			Apply:        applyToolSearch("bm25"),
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-sonnet-4-[5-6]*",
			Description:  "Anthropic Claude Sonnet 4.5-4.6: native BM25 tool search with defer_loading (probed on claude-sonnet-4-6 including pause_turn resend; Sonnet 4.5 not probed)",
			LastVerified: Date("2026-10-26"),
			Apply:        applyToolSearch("bm25"),
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-haiku-4-5*",
			Description:  "Anthropic Claude Haiku 4.5: native BM25 tool search with defer_loading (probed: stream, replay, router switch, pause_turn, batch)",
			LastVerified: Date("2026-10-26"),
			Apply:        applyToolSearch("bm25"),
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-opus-5*",
			Description:  "Anthropic Claude Opus 5.x: native BM25 tool search with defer_loading (probed on claude-opus-5-5, first turn only, and claude-opus-5-6, first turn and replay)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyToolSearch("bm25"),
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-sonnet-5*",
			Description:  "Anthropic Claude Sonnet 5.x: native BM25 tool search with defer_loading (probed on claude-sonnet-5-5: first turn, unanswered-call resend (no paused turn produced), trimmed history; claude-sonnet-5-6: first turn and replay)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyToolSearch("bm25"),
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-haiku-5*",
			Description:  "Anthropic Claude Haiku 5.5: native BM25 tool search with defer_loading (probed, first turn only)",
			LastVerified: Date("2026-10-26"),
			Apply:        applyToolSearch("bm25"),
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-fable-5*",
			Description:  "Anthropic Claude Fable 5.x: native BM25 tool search with defer_loading (probed on claude-fable-5-1, first turn only, and claude-fable-5-2, first turn and replay)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyToolSearch("bm25"),
		},
		{
			ProviderType: "anthropic",
			ModelMatch:   "claude-mythos-5*",
			Description:  "Anthropic Claude Mythos 5.x: native BM25 tool search with defer_loading (documented, not probed)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyToolSearch("bm25"),
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-5.[4-9]*",
			Endpoint:     "openai",
			Description:  "OpenAI Responses gpt-5.4 and later 5.x: hosted tool_search with defer_loading (probed on gpt-5.4-mini: stream, verbatim replay, namespaces, batch; gpt-5.5 first turn only)",
			LastVerified: Date("2026-10-26"),
			Apply:        applyToolSearch("hosted"),
		},
		{
			ProviderType: "openai-responses",
			ModelMatch:   "gpt-6*",
			Endpoint:     "openai",
			Description:  "OpenAI Responses gpt-6 family: hosted tool_search with defer_loading (probed on gpt-6-luna, gpt-6.1-terra and gpt-6.2 and 6.3 models: first turn and verbatim replay; gpt-6-astra first turn only)",
			LastVerified: Date("2026-12-28"),
			Apply:        applyToolSearch("hosted"),
		},
	}
}
