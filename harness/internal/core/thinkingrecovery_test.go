package core

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/rxbynerd/stirrup/harness/internal/observability"
	"github.com/rxbynerd/stirrup/types"
)

const thinkingRetryWarning = "removing all earlier thinking from the history and retrying the turn once"

func thinkingBoundElsewhere() error {
	return types.MarkThinkingBindingMismatch(errors.New("anthropic API returned status 400: {\"type\":\"error\",\"error\":{\"type\":\"invalid_request_error\",\"message\":\"messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation.\"}}"))
}

func thinkingToolTurn(i int) overflowStep {
	step := overflowToolTurn(i)
	step.events = append([]types.StreamEvent{{Type: "thinking", Text: "reasoning", ThoughtSignature: "sig"}}, step.events...)
	return step
}

// TestLoop_RejectedThinkingIsDroppedAndTheTurnResent pins the recovery from
// a request rejected for the thinking it replays: the turn is resent with
// the same content but no thinking, the kept history loses it too, and
// thinking produced afterwards is replayed.
func TestLoop_RejectedThinkingIsDroppedAndTheTurnResent(t *testing.T) {
	must := require.New(t)
	loop, prov, strategy, events := buildOverflowLoop(t)
	prov.script = []overflowStep{thinkingToolTurn(0), {err: thinkingBoundElsewhere()}, thinkingToolTurn(1)}
	var logs bytes.Buffer
	loop.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	reader := sdkmetric.NewManualReader()
	metrics, err := observability.NewMetricsForTesting(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	must.NoError(err)
	loop.Metrics = metrics
	recorder := &recordingTraceEmitter{}
	loop.Trace = recorder

	_, err = loop.Run(context.Background(), buildTestConfig())
	must.NoError(err)
	must.Len(prov.requests, 4, "a tool turn, the rejected request, its retry and the final turn")
	rejected, retried, next := prov.requests[1], prov.requests[2], prov.requests[3]
	must.Equal([]string{"sig"}, thinkingSignatures(rejected.Messages))
	must.Equal(types.StripThinkingBlocks(rejected.Messages), retried.Messages)
	must.Equal(rejected.Tools, retried.Tools)
	must.Equal([]string{"sig"}, thinkingSignatures(next.Messages), "only the thinking produced after the recovery is replayed")
	must.Zero(forcedBudgets(strategy.budgets), "no forced compaction")

	must.Contains(logs.String(), "level=WARN msg=\"replayed thinking blocks rejected")
	must.NotContains(logs.String(), "level=ERROR")
	out := events.String()
	must.Equal(1, strings.Count(out, thinkingRetryWarning), "retry warnings:\n%s", out)
	must.NotContains(out, "provider anthropic (claude-sonnet-4-6): ", "the recovered rejection was emitted as a provider failure")
	must.Equal(3, strings.Count(out, `"type":"turn_started"`), "the retry starts no turn:\n%s", out)

	turns, _ := recorder.snapshot()
	must.Len(turns, 3)
	for i, turn := range turns {
		must.Equal(i, turn.Turn)
		must.NotEqual("error", turn.StopReason)
	}

	var rm metricdata.ResourceMetrics
	must.NoError(reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "stirrup.harness.provider_errors" && m.Name != "stirrup.harness.tool_failures" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				must.Zero(dp.Value, "%s counts the recovered rejection", m.Name)
			}
		}
	}
}

func TestLoop_RejectedThinkingIsRecoveredOncePerTurn(t *testing.T) {
	t.Run("a second rejection in the turn ends the run", func(t *testing.T) {
		must := require.New(t)
		loop, prov, _, events := buildOverflowLoop(t)
		prov.script = []overflowStep{thinkingToolTurn(0), {err: thinkingBoundElsewhere()}, {err: thinkingBoundElsewhere()}}

		runTrace, err := loop.Run(context.Background(), buildTestConfig())
		must.NoError(err)
		must.Equal("error", runTrace.Outcome)
		must.Contains(runTrace.Error, "bound to a different conversation")
		must.Len(prov.requests, 3)
		must.Equal(1, strings.Count(events.String(), thinkingRetryWarning))
	})

	t.Run("a later turn recovers again", func(t *testing.T) {
		must := require.New(t)
		loop, prov, _, events := buildOverflowLoop(t)
		prov.script = []overflowStep{thinkingToolTurn(0), {err: thinkingBoundElsewhere()}, thinkingToolTurn(1), {err: thinkingBoundElsewhere()}}

		runTrace, err := loop.Run(context.Background(), buildTestConfig())
		must.NoError(err)
		must.Equal("success", runTrace.Outcome)
		must.Len(prov.requests, 5)
		must.Equal(2, strings.Count(events.String(), thinkingRetryWarning))
	})
}

func TestLoop_RejectedThinkingWithNoneInTheRequestEndsTheRun(t *testing.T) {
	must := require.New(t)
	loop, prov, _, events := buildOverflowLoop(t)
	prov.script = []overflowStep{overflowToolTurn(0), {err: thinkingBoundElsewhere()}}
	recorder := &recordingTraceEmitter{}
	loop.Trace = recorder

	_, err := loop.Run(context.Background(), buildTestConfig())
	must.NoError(err)
	must.Len(prov.requests, 2, "no retry")
	must.NotContains(events.String(), thinkingRetryWarning)
	turns, _ := recorder.snapshot()
	must.Len(turns, 2)
	must.Equal("error", turns[1].StopReason, "the terminal rejection is recorded as an error turn")
}

// TestLoop_RejectedThinkingAndOverflowRecoverInOneTurn pins that the two
// recoveries of one turn do not consume each other.
func TestLoop_RejectedThinkingAndOverflowRecoverInOneTurn(t *testing.T) {
	bound, tooLong := overflowStep{err: thinkingBoundElsewhere()}, overflowStep{err: promptTooLong()}
	history := []overflowStep{thinkingToolTurn(0), overflowToolTurn(1), overflowToolTurn(2)}
	cases := []struct {
		name         string
		faults       []overflowStep
		wantOutcome  string
		wantRequests int
	}{
		{"thinking then overflow", []overflowStep{bound, tooLong}, "success", 6},
		{"thinking then two overflows", []overflowStep{bound, tooLong, tooLong}, "context_exhausted", 6},
		{"overflow then thinking has none left to drop", []overflowStep{tooLong, bound}, "error", 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			loop, prov, strategy, _ := buildOverflowLoop(t)
			prov.script = append(append([]overflowStep(nil), history...), tc.faults...)

			runTrace, err := loop.Run(context.Background(), buildTestConfig())
			must.NoError(err)
			must.Equal(tc.wantOutcome, runTrace.Outcome)
			must.Len(prov.requests, tc.wantRequests)
			must.Equal(1, forcedBudgets(strategy.budgets), "exactly one forced compaction")
			must.Empty(thinkingSignatures(prov.requests[len(prov.requests)-1].Messages))
		})
	}
}

// TestLoop_RejectedThinkingChargesDiscardedUsage pins that usage reported by
// an attempt the turn retried before the rejection counts against the run's
// token budget.
func TestLoop_RejectedThinkingChargesDiscardedUsage(t *testing.T) {
	must := require.New(t)
	loop, prov, _, _ := buildOverflowLoop(t)
	interrupted := overflowStep{events: []types.StreamEvent{
		{Type: "message_complete", InputTokens: 50_000, OutputTokens: 40},
		{Type: "error", Error: types.MarkRetryable(errors.New("stream reset"))},
	}}
	prov.script = []overflowStep{thinkingToolTurn(0), interrupted, {err: thinkingBoundElsewhere()}, overflowToolTurn(1)}
	config := retryConfig(3)
	budget := 40_000
	config.MaxTokenBudget = &budget

	runTrace, err := loop.Run(context.Background(), config)
	must.NoError(err)
	must.Equal("budget_exceeded", runTrace.Outcome)
	must.Len(prov.requests, 4)
}

func TestLoop_OTelRejectedThinkingRetryGetsItsOwnChatSpan(t *testing.T) {
	must := require.New(t)
	loop, prov, _, _ := buildOverflowLoop(t)
	prov.script = []overflowStep{thinkingToolTurn(0), {err: thinkingBoundElsewhere()}}
	emitter, exporter := newInMemoryOTelEmitter(t)
	loop.Trace = emitter
	loop.Tracer = emitter.Tracer()

	_, err := loop.Run(context.Background(), buildTestConfig())
	must.NoError(err)
	turn1 := chatSpansAtTurn(exporter.GetSpans(), "1")
	must.Len(turn1, 2, "the rejected request and its retry")
	errorType, _ := spanAttr(turn1[0], "error.type")
	must.Equal("thinking_binding", errorType)
	_, retryHasErr := spanAttr(turn1[1], "error.type")
	must.False(retryHasErr, "successful retry carries error.type")
}

// longThinkingToolTurn is a tool turn whose reasoning dominates the estimate
// of a request that replays it.
func longThinkingToolTurn(i int) overflowStep {
	step := thinkingToolTurn(i)
	step.events[0].Text = strings.Repeat("reasoning ", 2_000)
	return step
}

// exactUsageProvider reports the loop's own estimate of each request as its
// input tokens, so a correct calibration keeps a ratio of one.
type exactUsageProvider struct {
	overflowScriptProvider
}

func (p *exactUsageProvider) Stream(ctx context.Context, params types.StreamParams) (<-chan types.StreamEvent, error) {
	ch, err := p.overflowScriptProvider.Stream(ctx, params)
	if err != nil {
		return nil, err
	}
	out := make(chan types.StreamEvent, cap(ch))
	for ev := range ch {
		if ev.Type == "message_complete" {
			ev.InputTokens = requestTokens(params)
		}
		out <- ev
	}
	close(out)
	return out, nil
}

// TestLoop_RejectedThinkingLeavesTheTokenEstimate pins that a turn resent
// without its thinking is accounted at the size it is resent at: in the
// calibration later budgets use, and in the context gauge.
func TestLoop_RejectedThinkingLeavesTheTokenEstimate(t *testing.T) {
	t.Run("calibration", func(t *testing.T) {
		must := require.New(t)
		loop, _, strategy, _ := buildOverflowLoop(t)
		prov := &exactUsageProvider{overflowScriptProvider{script: []overflowStep{overflowToolTurn(0), longThinkingToolTurn(1), {err: thinkingBoundElsewhere()}, overflowToolTurn(2)}}}
		loop.Provider = prov

		runTrace, err := loop.Run(context.Background(), buildTestConfig())
		must.NoError(err)
		must.Equal("success", runTrace.Outcome)
		must.Len(prov.requests, 5)
		must.GreaterOrEqual(requestTokens(prov.requests[3]), calibrationMinEstimate, "the resent request is large enough to calibrate on")
		must.Len(strategy.budgets, 4)
		must.Equal(strategy.budgets[0].MaxTokens, strategy.budgets[3].MaxTokens, "a provider agreeing with the estimate leaves the budget alone")
	})

	t.Run("context gauge", func(t *testing.T) {
		must := require.New(t)
		loop, prov, _, _ := buildOverflowLoop(t)
		prov.script = []overflowStep{longThinkingToolTurn(0), {err: thinkingBoundElsewhere()}}

		_, err := loop.Run(context.Background(), buildTestConfig())
		must.NoError(err)
		must.Len(prov.requests, 3)
		must.Equal(int64(requestTokens(prov.requests[2])), loop.lastContextTokens.Load())
	})
}

// TestLoop_RejectedThinkingThenOverflowCompactsTheStrippedHistory pins that
// a forced compaction after the thinking was dropped is budgeted from the
// history without it.
func TestLoop_RejectedThinkingThenOverflowCompactsTheStrippedHistory(t *testing.T) {
	must := require.New(t)
	loop, prov, strategy, _ := buildOverflowLoop(t)
	prov.script = []overflowStep{longThinkingToolTurn(0), overflowToolTurn(1), overflowToolTurn(2), {err: thinkingBoundElsewhere()}, {err: promptTooLong()}}

	runTrace, err := loop.Run(context.Background(), buildTestConfig())
	must.NoError(err)
	must.Equal("success", runTrace.Outcome)
	must.Len(prov.requests, 6)
	must.Equal(1, forcedBudgets(strategy.budgets))
	forced := strategy.budgets[len(strategy.budgets)-1]
	must.Equal(requestTokens(prov.requests[4]), forced.CurrentTokens)
}

// TestLoop_RejectedThinkingRetryPresentsToolReferences pins that the resent
// request names searched tools as the toolset profile presents them.
func TestLoop_RejectedThinkingRetryPresentsToolReferences(t *testing.T) {
	must := require.New(t)
	loop := buildTestLoop(nil)
	useProfiledNativeSearch(t, loop)
	prov := &overflowScriptProvider{script: []overflowStep{
		{events: turnEvents("tool_use",
			[]types.StreamEvent{{Type: "thinking", Text: "reasoning", ThoughtSignature: "sig"}},
			nativeSearchEvents("srvtoolu_1", "shell", "bash", "grep"),
			[]types.StreamEvent{toolCall("c1", "test_tool", `{}`)})},
		{err: thinkingBoundElsewhere()},
	}}
	loop.Provider = prov

	runTrace, err := loop.Run(context.Background(), buildTestConfig())
	must.NoError(err)
	must.Equal("success", runTrace.Outcome)
	must.Len(prov.requests, 3)
	result := prov.requests[2].Messages[1].Content[1]
	must.Equal("tool_search_result", result.Type, "the thinking before the search is gone")
	must.Equal([]string{"bash", "grep"}, result.ToolReferences)
}

func TestLoop_OTelUnrecoveredThinkingRejectionKeepsItsErrorType(t *testing.T) {
	must := require.New(t)
	loop, prov, _, _ := buildOverflowLoop(t)
	prov.script = []overflowStep{overflowToolTurn(0), {err: thinkingBoundElsewhere()}}
	emitter, exporter := newInMemoryOTelEmitter(t)
	loop.Trace = emitter
	loop.Tracer = emitter.Tracer()

	runTrace, err := loop.Run(context.Background(), buildTestConfig())
	must.NoError(err)
	must.Equal("error", runTrace.Outcome)
	turn1 := chatSpansAtTurn(exporter.GetSpans(), "1")
	must.Len(turn1, 1)
	errorType, _ := spanAttr(turn1[0], "error.type")
	must.Equal("thinking_binding", errorType)
}

// cancelOnErrorProvider cancels the run as a scripted step fails.
type cancelOnErrorProvider struct {
	overflowScriptProvider
	cancel context.CancelFunc
}

func (p *cancelOnErrorProvider) Stream(ctx context.Context, params types.StreamParams) (<-chan types.StreamEvent, error) {
	ch, err := p.overflowScriptProvider.Stream(ctx, params)
	if err != nil {
		p.cancel()
	}
	return ch, err
}

func TestLoop_OTelThinkingRejectionOnACancelledRunReportsTheCancellation(t *testing.T) {
	must := require.New(t)
	loop, _, _, events := buildOverflowLoop(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prov := &cancelOnErrorProvider{overflowScriptProvider{script: []overflowStep{thinkingToolTurn(0), {err: thinkingBoundElsewhere()}}}, cancel}
	loop.Provider = prov
	emitter, exporter := newInMemoryOTelEmitter(t)
	loop.Trace = emitter
	loop.Tracer = emitter.Tracer()

	runTrace, err := loop.Run(ctx, buildTestConfig())
	must.NoError(err)
	must.Equal("cancelled", runTrace.Outcome)
	must.Len(prov.requests, 2, "no retry")
	must.NotContains(events.String(), thinkingRetryWarning)
	turn1 := chatSpansAtTurn(exporter.GetSpans(), "1")
	must.Len(turn1, 1)
	errorType, _ := spanAttr(turn1[0], "error.type")
	must.Equal("cancelled", errorType)
}
