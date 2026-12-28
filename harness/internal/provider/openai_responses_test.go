package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/rxbynerd/stirrup/harness/internal/observability"
	"github.com/rxbynerd/stirrup/harness/internal/provider/quirks"
	"github.com/rxbynerd/stirrup/types"
)

// makeResponsesEvent builds a named SSE record terminated by a blank line —
// the wire shape the Responses API streams.
func makeResponsesEvent(name, data string) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", name, data)
}

func TestOpenAIResponsesAdapter_StreamEmitsTextDeltas(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.created", `{"response":{"id":"resp_1","status":"in_progress"}}`),
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`),
		makeResponsesEvent("response.output_text.delta", `{"item_id":"msg_1","output_index":0,"delta":"Hello"}`),
		makeResponsesEvent("response.output_text.delta", `{"item_id":"msg_1","output_index":0,"delta":" world"}`),
		makeResponsesEvent("response.completed", `{"response":{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1"}],"usage":{"input_tokens":10,"output_tokens":5}}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		check.Equal("Bearer test-key", r.Header.Get("Authorization"))
		check.True(strings.HasSuffix(r.URL.Path, "/responses"), "path %q", r.URL.Path)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{
		Model:     "gpt-4.1",
		MaxTokens: 1024,
	})
	must.NoError(err)

	events := collectEvents(t, ch)

	must.Len(events, 3)
	check.Equal("text_delta", events[0].Type)
	check.Equal("Hello", events[0].Text)
	check.Equal("text_delta", events[1].Type)
	check.Equal(" world", events[1].Text)
	check.Equal("message_complete", events[2].Type)
	check.Equal("end_turn", events[2].StopReason)
	check.Equal(5, events[2].OutputTokens)
}

// responsesWarnStubServer is a minimal Responses stub that returns a single
// response.completed event, used by the tool-choice downgrade warn tests.
func responsesWarnStubServer(t *testing.T) *httptest.Server {
	t.Helper()
	body := makeResponsesEvent("response.completed", `{"response":{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1"}],"usage":{"input_tokens":1,"output_tokens":1}}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestOpenAIResponsesAdapter_ToolChoiceNonAuto_WarnsDowngrade: a model with
// no advertised tool-choice support has a non-auto ToolChoice downgraded to
// auto. The warn must fire without leaking message content or any
// secret-derived value.
func TestOpenAIResponsesAdapter_ToolChoiceNonAuto_WarnsDowngrade(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	srv := responsesWarnStubServer(t)

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	adapter.Logger = logger
	adapter.Registry = quirks.NewRegistry(nil)

	ch, err := adapter.Stream(context.Background(), types.StreamParams{
		Model:      "gpt-4.1",
		MaxTokens:  1024,
		ToolChoice: types.ToolChoiceRequired,
		Messages: []types.Message{
			{Role: "user", Content: []types.ContentBlock{{Type: "text", Text: "secret-prompt-text"}}},
		},
	})
	must.NoError(err)
	collectEvents(t, ch)

	out := buf.String()
	check.Contains(out, "openai-responses tool-choice downgraded to auto")
	check.Contains(out, "gpt-4.1", "warn log missing model identifier")
	check.NotContains(out, "secret-prompt-text", "warn log leaked message content")
}

// TestOpenAIResponsesAdapter_ToolChoiceAuto_NoWarn pins the negative: the
// zero-value ToolChoiceAuto must not emit the downgrade warn.
func TestOpenAIResponsesAdapter_ToolChoiceAuto_NoWarn(t *testing.T) {
	must := require.New(t)
	srv := responsesWarnStubServer(t)

	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	adapter.Logger = logger

	ch, err := adapter.Stream(context.Background(), types.StreamParams{
		Model:      "gpt-4.1",
		MaxTokens:  1024,
		ToolChoice: types.ToolChoiceAuto,
	})
	must.NoError(err)
	collectEvents(t, ch)

	must.NotContains(buf.String(), "tool-choice downgraded", "auto tool-choice must not warn")
}

func TestOpenAIResponsesAdapter_StreamEmitsToolCall(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_abc","name":"read_file"}}`),
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_1","output_index":0,"delta":"{\"path\":"}`),
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_1","output_index":0,"delta":"\"main.go\"}"}`),
		makeResponsesEvent("response.function_call_arguments.done", `{"item_id":"fc_1","output_index":0,"arguments":"{\"path\":\"main.go\"}"}`),
		makeResponsesEvent("response.completed", `{"response":{"id":"resp_2","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_abc","name":"read_file","arguments":"{\"path\":\"main.go\"}"}]}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{
		Model:     "gpt-4.1",
		MaxTokens: 1024,
	})
	must.NoError(err)

	events := collectEvents(t, ch)

	must.Len(events, 2)
	must.Equal("tool_call", events[0].Type)
	check.Equal("call_abc", events[0].ID)
	check.Equal("read_file", events[0].Name)
	check.Equal("main.go", events[0].Input["path"])
	check.Equal("message_complete", events[1].Type)
	check.Equal("tool_use", events[1].StopReason)
}

func TestOpenAIResponsesAdapter_InterleavedToolCallArgumentsStaySeparate(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	// Argument-deltas for two concurrent calls arrive interleaved (bbb
	// then aaa); the adapter must emit each tool_call at .done and
	// preserve output_index ordering across the resulting events.
	body := strings.Join([]string{
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"function_call","id":"fc_aaa","call_id":"call_aaa","name":"read_file"}}`),
		makeResponsesEvent("response.output_item.added", `{"output_index":1,"item":{"type":"function_call","id":"fc_bbb","call_id":"call_bbb","name":"write_file"}}`),

		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_bbb","output_index":1,"delta":"{\"path\":\"b.go\","}`),
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_aaa","output_index":0,"delta":"{\"path\":"}`),
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_bbb","output_index":1,"delta":"\"content\":\"x\"}"}`),
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_aaa","output_index":0,"delta":"\"a.go\"}"}`),

		makeResponsesEvent("response.output_item.done", `{"output_index":0,"item":{"type":"function_call","id":"fc_aaa","call_id":"call_aaa","name":"read_file"}}`),
		makeResponsesEvent("response.output_item.done", `{"output_index":1,"item":{"type":"function_call","id":"fc_bbb","call_id":"call_bbb","name":"write_file"}}`),
		makeResponsesEvent("response.completed", `{"response":{"id":"resp_3","status":"completed","output":[{"type":"function_call","id":"fc_aaa","call_id":"call_aaa","name":"read_file"},{"type":"function_call","id":"fc_bbb","call_id":"call_bbb","name":"write_file"}]}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{
		Model:     "gpt-4.1",
		MaxTokens: 1024,
	})
	must.NoError(err)

	events := collectEvents(t, ch)

	var toolCalls []types.StreamEvent
	for _, ev := range events {
		must.NotEqual("error", ev.Type, "unexpected error event: %v", ev.Error)
		if ev.Type == "tool_call" {
			toolCalls = append(toolCalls, ev)
		}
	}
	must.Len(toolCalls, 2)

	check.Equal("call_aaa", toolCalls[0].ID)
	check.Equal("read_file", toolCalls[0].Name)
	check.Equal("a.go", toolCalls[0].Input["path"])
	check.Equal("call_bbb", toolCalls[1].ID)
	check.Equal("write_file", toolCalls[1].Name)
	check.Equal("b.go", toolCalls[1].Input["path"])
}

func TestOpenAIResponsesAdapter_DeferredFlushOrderedByOutputIndex(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	// If no .done events fire for two concurrent function calls, the
	// adapter must still flush them on response.completed in
	// deterministic output_index ascending order — state map iteration
	// in Go is randomised, so the explicit sort matters.
	body := strings.Join([]string{
		makeResponsesEvent("response.output_item.added", `{"output_index":1,"item":{"type":"function_call","id":"fc_b","call_id":"call_b","name":"write_file"}}`),
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"function_call","id":"fc_a","call_id":"call_a","name":"read_file"}}`),
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_b","output_index":1,"delta":"{\"path\":\"b\"}"}`),
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_a","output_index":0,"delta":"{\"path\":\"a\"}"}`),

		makeResponsesEvent("response.completed", `{"response":{"status":"completed","output":[{"type":"function_call","id":"fc_a","call_id":"call_a","name":"read_file"},{"type":"function_call","id":"fc_b","call_id":"call_b","name":"write_file"}]}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	for i := 0; i < 5; i++ { // run a few times because map iteration is randomised
		ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
		must.NoError(err, "iter %d", i)
		events := collectEvents(t, ch)

		var calls []types.StreamEvent
		for _, ev := range events {
			if ev.Type == "tool_call" {
				calls = append(calls, ev)
			}
		}
		must.Len(calls, 2, "iter %d", i)
		check.Equal("call_a", calls[0].ID, "iter %d", i)
		check.Equal("call_b", calls[1].ID, "iter %d", i)
	}
}

func TestOpenAIResponsesAdapter_TextThenToolCall(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`),
		makeResponsesEvent("response.output_text.delta", `{"item_id":"msg_1","output_index":0,"delta":"Let me read that file."}`),
		makeResponsesEvent("response.output_item.added", `{"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_xyz","name":"read_file"}}`),
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_1","output_index":1,"delta":"{\"path\":\"main.go\"}"}`),
		makeResponsesEvent("response.function_call_arguments.done", `{"item_id":"fc_1","output_index":1}`),
		makeResponsesEvent("response.completed", `{"response":{"status":"completed","output":[{"type":"message","id":"msg_1"},{"type":"function_call","id":"fc_1","call_id":"call_xyz","name":"read_file"}]}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{
		Model:     "gpt-4.1",
		MaxTokens: 1024,
	})
	must.NoError(err)

	events := collectEvents(t, ch)

	must.Len(events, 3)
	check.Equal("text_delta", events[0].Type)
	check.Equal("tool_call", events[1].Type)
	check.Equal("message_complete", events[2].Type)
	check.Equal("tool_use", events[2].StopReason)
}

func TestOpenAIResponsesAdapter_IncompleteMaxTokens(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`),
		makeResponsesEvent("response.output_text.delta", `{"item_id":"msg_1","output_index":0,"delta":"hi"}`),
		makeResponsesEvent("response.incomplete", `{"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":5,"output_tokens":1}}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)

	last := events[len(events)-1]
	check.Equal("message_complete", last.Type)
	check.Equal("max_tokens", last.StopReason)
	check.Equal(1, last.OutputTokens)
}

func TestOpenAIResponsesAdapter_FailedEventEmitsError(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`),
		makeResponsesEvent("response.failed", `{"response":{"status":"failed","error":{"message":"server overloaded","type":"server_error"}}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)

	last := events[len(events)-1]
	check.Equal("error", last.Type)
	must.ErrorContains(last.Error, "server overloaded")
	// No message_complete should be emitted on a failed response.
	for _, ev := range events {
		check.NotEqual("message_complete", ev.Type, "unexpected message_complete on failed response: %+v", ev)
	}
}

func TestOpenAIResponsesAdapter_ErrorEventEmitsError(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("error", `{"message":"upstream timeout","type":"timeout","code":"E_TIMEOUT"}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)

	must.Len(events, 1)
	check.Equal("error", events[0].Type)
	check.ErrorContains(events[0].Error, "upstream timeout")
}

func TestOpenAIResponsesAdapter_MalformedToolArgumentsMarksToolCall(t *testing.T) {
	must := require.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_bad","name":"read_file"}}`),
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_1","output_index":0,"delta":"{NOT VALID"}`),
		makeResponsesEvent("response.function_call_arguments.done", `{"item_id":"fc_1","output_index":0}`),
		makeResponsesEvent("response.completed", `{"response":{"status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_bad","name":"read_file"}]}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)
	requireMarkedToolCall(t, events, "call_bad", "read_file", `{NOT VALID`)
}

func TestOpenAIResponsesAdapter_ToolArgumentsExceedSizeLimit(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	// Build several reasonably-sized deltas whose cumulative size exceeds
	// the openaiMaxToolInputSize cap. The accumulated buffer check should
	// trip on the chunk that crosses the limit, emit an error event, and
	// tear down the stream before any tool_call is produced.
	const chunkSize = 512 * 1024 // 512KB
	chunkText := strings.Repeat("A", chunkSize)
	encoded, _ := json.Marshal(chunkText)
	chunkPayload := fmt.Sprintf(`{"item_id":"fc_1","output_index":0,"delta":%s}`, string(encoded))

	parts := []string{
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_big","name":"read_file"}}`),
	}
	// 22 chunks of 512KB = 11MB > 10MB cap.
	for i := 0; i < 22; i++ {
		parts = append(parts, makeResponsesEvent("response.function_call_arguments.delta", chunkPayload))
	}
	parts = append(parts,
		makeResponsesEvent("response.function_call_arguments.done", `{"item_id":"fc_1","output_index":0}`),
		makeResponsesEvent("response.completed", `{"response":{"status":"completed"}}`),
	)
	body := strings.Join(parts, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)

	foundOversize := false
	for _, ev := range events {
		if ev.Type == "error" && ev.Error != nil && strings.Contains(ev.Error.Error(), "byte limit") {
			foundOversize = true
		}
		check.NotEqual("tool_call", ev.Type, "tool_call should not be emitted when args exceed cap: %+v", ev)
	}
	check.True(foundOversize, "expected an error event citing the byte limit")
}

func TestOpenAIResponsesAdapter_HTTPErrorReturnsAPIMessage(t *testing.T) {
	must := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":{"message":"Invalid API key","type":"invalid_request_error","code":"invalid_api_key"}}`)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("bad-key"), srv.URL, OpenAIAuthConfig{})

	_, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.ErrorContains(err, "Invalid API key")
}

func TestOpenAIResponsesAdapter_HTTPErrorLargeBodyReturnsStatus(t *testing.T) {
	must := require.New(t)
	largeMsg := strings.Repeat("x", 8192)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"%s","type":"invalid_request_error"}}`, largeMsg)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("key"), srv.URL, OpenAIAuthConfig{})

	_, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	// The 4096-byte LimitReader truncates the JSON before it can decode, so
	// we fall back to the generic status-code error. The key assertion is
	// that the call returns cleanly without consuming unbounded memory.
	must.ErrorContains(err, "400")
}

func TestOpenAIResponsesAdapter_RequestBody(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	var received responsesRequest
	var rawBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 1<<20)
		n, _ := r.Body.Read(buf)
		rawBody = buf[:n]
		check.NoError(json.Unmarshal(rawBody, &received), "decode request body")
		check.True(strings.HasSuffix(r.URL.Path, "/responses"), "expected /responses path, got %q", r.URL.Path)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, makeResponsesEvent("response.completed", `{"response":{"status":"completed"}}`))
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	tools := []types.ToolDefinition{
		{
			Name:        "read_file",
			Description: "Read a file",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
		},
	}

	ch, err := adapter.Stream(context.Background(), types.StreamParams{
		Model:       "gpt-4.1",
		System:      "You are helpful.",
		MaxTokens:   4096,
		Temperature: types.Float64Ptr(0.5),
		Tools:       tools,
		Messages: []types.Message{
			{
				Role: "user",
				Content: []types.ContentBlock{
					{Type: "text", Text: "Hello"},
				},
			},
			{
				Role: "assistant",
				Content: []types.ContentBlock{
					{Type: "text", Text: "I will read it."},
					{Type: "tool_use", ID: "call_1", Name: "read_file", Input: json.RawMessage(`{"path":"main.go"}`)},
				},
			},
			{
				Role: "user",
				Content: []types.ContentBlock{
					{Type: "tool_result", ToolUseID: "call_1", Content: "package main"},
				},
			},
		},
	})
	must.NoError(err)
	for range ch {
	}

	check.True(received.Stream, "expected stream=true")
	check.Equal(quirks.StoreFalse, received.StoreMode, "request must set store:false")
	check.Equal("You are helpful.", received.Instructions)
	check.Equal("gpt-4.1", received.Model)
	check.Equal(4096, received.MaxTokens)
	must.NotNil(received.Temperature)
	check.InDelta(0.5, *received.Temperature, 1e-9)

	check.NotContains(string(rawBody), `"messages"`, "Responses API uses 'input'")
	check.NotContains(string(rawBody), `"max_tokens"`, "Responses API uses 'max_output_tokens'")
	check.Contains(string(rawBody), `"store":false`)

	// Input shape: user message, assistant message + function_call, function_call_output.
	must.GreaterOrEqual(len(received.Input), 4, "input items: %+v", received.Input)
	check.Equal("message", received.Input[0].Type)
	check.Equal("user", received.Input[0].Role)
	if check.NotEmpty(received.Input[0].Content) {
		check.Equal("input_text", received.Input[0].Content[0].Type)
	}
	check.Equal("message", received.Input[1].Type)
	check.Equal("assistant", received.Input[1].Role)
	if check.NotEmpty(received.Input[1].Content) {
		check.Equal("output_text", received.Input[1].Content[0].Type)
	}
	check.Equal("function_call", received.Input[2].Type)
	check.Equal("call_1", received.Input[2].CallID)
	check.Equal("read_file", received.Input[2].Name)
	check.Equal("function_call_output", received.Input[3].Type)
	check.Equal("call_1", received.Input[3].CallID)

	// Tools should use the flatter shape (no nested "function" object).
	must.Len(received.Tools, 1)
	check.Equal("function", received.Tools[0].Type)
	check.Equal("read_file", received.Tools[0].Name)
	check.Equal("Read a file", received.Tools[0].Description)
	check.NotContains(string(rawBody), `"function":{"name"`, "Responses API uses a flat tool shape")

}

// TestOpenAIResponsesAdapter_RequestBody_ToolChoice pins the tool_choice
// wire value per mode, and that auto and an unusable named choice send none.
func TestOpenAIResponsesAdapter_RequestBody_ToolChoice(t *testing.T) {
	cases := []struct {
		name     string
		choice   types.ToolChoiceMode
		toolName string
		want     string // "" means the body carries no tool_choice
	}{
		{"auto", types.ToolChoiceAuto, "", ""},
		{"required", types.ToolChoiceRequired, "", `"required"`},
		{"none", types.ToolChoiceNone, "", `"none"`},
		{"named", types.ToolChoiceTool, "read_file", `{"type":"function","name":"read_file"}`},
		{"named without a name", types.ToolChoiceTool, "", ""},
		{"named with an invalid name", types.ToolChoiceTool, "read file", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			var rawBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rawBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, makeResponsesEvent("response.completed", `{"response":{"status":"completed"}}`))
			}))
			defer srv.Close()

			adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
			ch, err := adapter.Stream(context.Background(), types.StreamParams{
				Model:          "gpt-6.3-astra",
				MaxTokens:      1024,
				ToolChoice:     tc.choice,
				ToolChoiceName: tc.toolName,
				Tools: []types.ToolDefinition{{
					Name:        "read_file",
					Description: "Read a file",
					InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`),
				}},
			})
			must.NoError(err)
			for range ch {
			}

			var wire map[string]json.RawMessage
			must.NoError(json.Unmarshal(rawBody, &wire))
			if tc.want == "" {
				must.NotContains(wire, "tool_choice")
			} else {
				must.JSONEq(tc.want, string(wire["tool_choice"]))
			}

			var back responsesRequest
			must.NoError(json.Unmarshal(rawBody, &back))
			again, err := json.Marshal(back)
			must.NoError(err)
			must.JSONEq(string(rawBody), string(again))
		})
	}
}

// TestResponsesToolChoiceFromParams_GatesOnCapability pins that a mode the
// model does not advertise, or a name outside the grammar, sends nothing,
// and that only the invalid name is warned about, without its value.
func TestResponsesToolChoiceFromParams_GatesOnCapability(t *testing.T) {
	without := func(clear func(*quirks.ToolChoiceCapability)) quirks.ToolChoiceCapability {
		c := quirks.ToolChoiceCapability{Supported: true, Auto: true, Required: true, None: true, NamedTool: true}
		clear(&c)
		return c
	}
	every := without(func(*quirks.ToolChoiceCapability) {})
	cases := []struct {
		name       string
		choice     types.ToolChoiceMode
		toolName   string
		capability quirks.ToolChoiceCapability
		want       any
		wantWarn   bool
	}{
		{"required advertised", types.ToolChoiceRequired, "", every, "required", false},
		{"none advertised", types.ToolChoiceNone, "", every, "none", false},
		{"named advertised", types.ToolChoiceTool, "read_file", every, responsesNamedToolChoice{Type: "function", Name: "read_file"}, false},
		{"tool choice unsupported", types.ToolChoiceRequired, "", without(func(c *quirks.ToolChoiceCapability) { c.Supported = false }), nil, false},
		{"required unadvertised", types.ToolChoiceRequired, "", without(func(c *quirks.ToolChoiceCapability) { c.Required = false }), nil, false},
		{"none unadvertised", types.ToolChoiceNone, "", without(func(c *quirks.ToolChoiceCapability) { c.None = false }), nil, false},
		{"named unadvertised", types.ToolChoiceTool, "read_file", without(func(c *quirks.ToolChoiceCapability) { c.NamedTool = false }), nil, false},
		{"named with an invalid name", types.ToolChoiceTool, "bad name!", every, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			previous := slog.Default()
			t.Cleanup(func() { slog.SetDefault(previous) })
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))

			got := responsesToolChoiceFromParams(types.StreamParams{Model: "gpt-6.3-astra", ToolChoice: tc.choice, ToolChoiceName: tc.toolName}, tc.capability)
			must.Equal(tc.want, got)
			if !tc.wantWarn {
				must.Empty(logs.String())
				return
			}
			must.Contains(logs.String(), "tool choice name failed validation")
			must.Contains(logs.String(), "provider.type=openai-responses")
			must.NotContains(logs.String(), "bad name!")
		})
	}
}

func TestOpenAIResponsesAdapter_RequestBody_EmptyToolResult(t *testing.T) {
	must := require.New(t)
	// Drives Stream() with an empty tool_result block and asserts on the
	// raw HTTP body: catches any regression where intermediate processing
	// between translateMessagesResponses and json.Marshal silently elides
	// the "output" key.
	var rawBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 1<<20)
		n, _ := r.Body.Read(buf)
		rawBody = buf[:n]
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, makeResponsesEvent("response.completed", `{"response":{"status":"completed"}}`))
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

	ch, err := adapter.Stream(context.Background(), types.StreamParams{
		Model: "gpt-4.1",
		Messages: []types.Message{
			{
				Role: "assistant",
				Content: []types.ContentBlock{
					{Type: "tool_use", ID: "call_1", Name: "noop", Input: json.RawMessage(`{}`)},
				},
			},
			{
				Role: "user",
				Content: []types.ContentBlock{
					{Type: "tool_result", ToolUseID: "call_1", Content: ""},
				},
			},
		},
	})
	must.NoError(err)
	for range ch {
	}

	must.Contains(string(rawBody), `"output":""`, "request body must keep the empty output key: %s", rawBody)
}

// TestOpenAIResponsesAdapter_TemperatureWireShape pins the unset-vs-
// explicit-zero semantics for StreamParams.Temperature: a nil pointer must
// omit the key; an explicit Float64Ptr(0.0) must transmit "temperature":0
// (preserving caller-requested greedy decoding).
func TestOpenAIResponsesAdapter_TemperatureWireShape(t *testing.T) {
	cases := []struct {
		name              string
		temperature       *float64
		wantTemperature   bool
		wantTempSubstring string
	}{
		{name: "nil omitted", temperature: nil, wantTemperature: false},
		{name: "explicit zero serialised", temperature: types.Float64Ptr(0.0), wantTemperature: true, wantTempSubstring: `"temperature":0`},
		{name: "non-zero serialised", temperature: types.Float64Ptr(0.5), wantTemperature: true, wantTempSubstring: `"temperature":0.5`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			check := assert.New(t)
			var rawBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rawBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, makeResponsesEvent("response.completed", `{"response":{"status":"completed"}}`))
			}))
			defer srv.Close()

			adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})

			ch, err := adapter.Stream(context.Background(), types.StreamParams{
				Model:       "gpt-4.1",
				MaxTokens:   1024,
				Temperature: tc.temperature,
			})
			must.NoError(err)
			for range ch {
			}

			body := string(rawBody)
			check.Equal(tc.wantTemperature, strings.Contains(body, `"temperature"`), "temperature key present in body: %s", body)
			if tc.wantTempSubstring != "" {
				check.Contains(body, tc.wantTempSubstring, "body: %s", body)
			}
		})
	}
}

func TestOpenAIResponsesAdapter_ContextCancellation(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	ctx, cancel := context.WithCancel(context.Background())

	ch, err := adapter.Stream(ctx, types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	cancel()

	// An error event after cancellation is optional, so only a completed
	// message is rejected. collectEvents returning shows the channel closed.
	events := collectEvents(t, ch)
	for _, ev := range events {
		check.NotEqual("message_complete", ev.Type, "unexpected message_complete after cancel: %+v", ev)
	}
}

func TestOpenAIResponsesAdapter_DefaultBaseURL(t *testing.T) {
	must := require.New(t)
	adapter := NewOpenAIResponsesAdapter(staticBearer("key"), "", OpenAIAuthConfig{})
	must.Equal(openaiDefaultBaseURL, adapter.baseURL)
}

func TestOpenAIResponsesAdapter_TrailingSlashBaseURL(t *testing.T) {
	must := require.New(t)
	adapter := NewOpenAIResponsesAdapter(staticBearer("key"), "https://example.com/v1/", OpenAIAuthConfig{})
	must.Equal("https://example.com/v1", adapter.baseURL)
}

func TestOpenAIResponsesAdapter_StreamingClientTimeouts(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), "", OpenAIAuthConfig{})
	check.Zero(adapter.httpClient.Timeout, "a total deadline cuts long streams, which idleTimeoutBody bounds instead")
	tr, ok := adapter.httpClient.Transport.(*http.Transport)
	must.True(ok, "expected *http.Transport")
	check.NotZero(tr.TLSHandshakeTimeout, "TLSHandshakeTimeout should be non-zero")
	check.NotZero(tr.ResponseHeaderTimeout, "ResponseHeaderTimeout should be non-zero")
}

func TestOpenAIResponsesAdapter_RecordsLatencyAndTTFB(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`),
		makeResponsesEvent("response.output_text.delta", `{"item_id":"msg_1","output_index":0,"delta":"Hi"}`),
		makeResponsesEvent("response.completed", `{"response":{"status":"completed","output":[{"type":"message","id":"msg_1"}]}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	reader := sdkmetric.NewManualReader()
	prov := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = prov.Shutdown(context.Background()) })
	metrics, err := observability.NewMetricsForTesting(prov)
	must.NoError(err)

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	adapter.Metrics = metrics

	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	for range ch {
	}

	check.EqualValues(1, providerHistogramTotalCount(t, reader, "stirrup.harness.provider_latency"), "provider_latency count")
	check.EqualValues(1, providerHistogramTotalCount(t, reader, "stirrup.harness.provider_ttfb"), "provider_ttfb count")
	assertFirstChunkSeries(t, reader, adapter, "openai", "gpt-4.1")

	h, ok := providerHistogramFinder(t, reader, "stirrup.harness.provider_latency")
	must.True(ok, "provider_latency histogram is missing")
	must.NotEmpty(h.DataPoints, "provider_latency has no data points")
	attrs := h.DataPoints[0].Attributes

	providerType, ok := attrs.Value("provider.type")
	check.True(ok, "provider.type attribute is missing")
	check.Equal("openai-responses", providerType.AsString())
	model, ok := attrs.Value("provider.model")
	check.True(ok, "provider.model attribute is missing")
	check.Equal("gpt-4.1", model.AsString())
}

func TestOpenAIResponsesAdapter_RecordsLatencyOnHTTPError(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"error":{"message":"bad"}}`)
	}))
	defer srv.Close()

	reader := sdkmetric.NewManualReader()
	prov := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = prov.Shutdown(context.Background()) })
	metrics, err := observability.NewMetricsForTesting(prov)
	must.NoError(err)

	adapter := NewOpenAIResponsesAdapter(staticBearer("bad-key"), srv.URL, OpenAIAuthConfig{})
	adapter.Metrics = metrics

	_, err = adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.Error(err)

	check.EqualValues(1, providerHistogramTotalCount(t, reader, "stirrup.harness.provider_latency"), "provider_latency count")
	check.EqualValues(0, providerHistogramTotalCount(t, reader, "stirrup.harness.provider_ttfb"), "provider_ttfb count")
}

// --- Translation unit tests ---

func TestTranslateMessagesResponses_MapsTextToolUseAndToolResult(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	messages := []types.Message{
		{
			Role: "user",
			Content: []types.ContentBlock{
				{Type: "text", Text: "Hello"},
			},
		},
		{
			Role: "assistant",
			Content: []types.ContentBlock{
				{Type: "text", Text: "Let me check."},
				{Type: "tool_use", ID: "call_1", Name: "read_file", Input: json.RawMessage(`{"path":"main.go"}`)},
			},
		},
		{
			Role: "user",
			Content: []types.ContentBlock{
				{Type: "tool_result", ToolUseID: "call_1", Content: "package main"},
			},
		},
	}

	result := translateMessagesResponses(messages, "", nil, nil)

	// user message -> 1 item (input_text)
	// assistant text + tool_use -> 1 message item + 1 function_call item
	// tool_result -> 1 function_call_output item
	must.Len(result, 4, "input items: %+v", result)
	check.Equal("message", result[0].Type)
	check.Equal("user", result[0].Role)
	must.NotEmpty(result[0].Content)
	check.Equal("input_text", result[0].Content[0].Type)
	check.Equal("message", result[1].Type)
	check.Equal("assistant", result[1].Role)
	must.NotEmpty(result[1].Content)
	check.Equal("output_text", result[1].Content[0].Type)
	check.Equal("function_call", result[2].Type)
	check.Equal("call_1", result[2].CallID)
	check.Equal("read_file", result[2].Name)
	check.Equal("function_call_output", result[3].Type)
	check.Equal("call_1", result[3].CallID)
	check.Equal("package main", result[3].Output)

	// Marshal-roundtrip check: a future omitempty regression on the Output
	// field would be invisible to the struct comparison above.
	raw, err := json.Marshal(result[3])
	must.NoError(err, "marshal result[3]")
	check.Contains(string(raw), `"output":"package main"`, "marshalled result[3]: %s", raw)
}

func TestTranslateMessagesResponses_ErrorToolResult(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	messages := []types.Message{
		{
			Role: "user",
			Content: []types.ContentBlock{
				{Type: "tool_result", ToolUseID: "call_1", Content: "file not found", IsError: true},
			},
		},
	}

	result := translateMessagesResponses(messages, "", nil, nil)
	must.Len(result, 1)
	check.Equal("function_call_output", result[0].Type)
	check.True(strings.HasPrefix(result[0].Output, "Error: "), "expected error-prefixed output, got %q", result[0].Output)

	// Marshal-roundtrip check: an omitempty regression on Output would not
	// trip the struct assertions above for non-empty payloads, but the wire
	// shape is what the API actually validates.
	raw, err := json.Marshal(result[0])
	must.NoError(err, "marshal result[0]")
	check.Contains(string(raw), `"output":"Error: file not found"`, "marshalled result[0]: %s", raw)
}

func TestTranslateMessagesResponses_EmptyToolResultContent(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	// An empty tool_result must marshal with an explicit empty output key,
	// because the Responses API rejects a function_call_output without one.
	messages := []types.Message{
		{Role: "user", Content: []types.ContentBlock{
			{Type: "tool_result", ToolUseID: "call_1", Content: ""},
		}},
	}
	result := translateMessagesResponses(messages, "", nil, nil)
	must.Len(result, 1)
	check.Equal("function_call_output", result[0].Type)
	check.Equal("call_1", result[0].CallID)
	check.Empty(result[0].Output)

	raw, err := json.Marshal(result[0])
	must.NoError(err, "marshal result[0]")
	check.Contains(string(raw), `"output":""`, "marshalled JSON: %s", raw)
}

func TestTranslateMessagesResponses_EmptyErrorToolResultContent(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	// An error tool_result with empty content still has a non-empty output
	// ("Error: "), so its wire shape is checked separately from the empty case.
	messages := []types.Message{
		{Role: "user", Content: []types.ContentBlock{
			{Type: "tool_result", ToolUseID: "call_1", Content: "", IsError: true},
		}},
	}
	result := translateMessagesResponses(messages, "", nil, nil)
	must.Len(result, 1)
	check.Equal("function_call_output", result[0].Type)
	check.Equal("Error: ", result[0].Output)

	raw, err := json.Marshal(result[0])
	must.NoError(err, "marshal result[0]")
	check.Contains(string(raw), `"output":"Error: "`, "marshalled JSON: %s", raw)
}

func TestTranslateMessagesResponses_MultipleEmptyToolResultContents(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	// Every empty tool_result in a multi-block user message must marshal with
	// an explicit empty output key, not only the first.
	messages := []types.Message{
		{Role: "user", Content: []types.ContentBlock{
			{Type: "tool_result", ToolUseID: "call_1", Content: ""},
			{Type: "tool_result", ToolUseID: "call_2", Content: ""},
		}},
	}
	result := translateMessagesResponses(messages, "", nil, nil)
	must.Len(result, 2)

	wantIDs := []string{"call_1", "call_2"}
	for i, item := range result {
		check.Equal("function_call_output", item.Type, "result[%d].Type", i)
		check.Equal(wantIDs[i], item.CallID, "result[%d].CallID", i)
		check.Empty(item.Output, "result[%d].Output", i)

		raw, err := json.Marshal(item)
		must.NoError(err, "marshal result[%d]", i)
		check.Contains(string(raw), `"output":""`, "marshalled result[%d]: %s", i, raw)
	}
}

func TestTranslateMessagesResponses_AssistantToolUseEmptyInput(t *testing.T) {
	must := require.New(t)
	// An assistant tool_use block with empty Input should serialise as
	// "{}", not "" — a missing Arguments field would be ambiguous.
	messages := []types.Message{
		{
			Role: "assistant",
			Content: []types.ContentBlock{
				{Type: "tool_use", ID: "c1", Name: "noop", Input: nil},
			},
		},
	}
	result := translateMessagesResponses(messages, "", nil, nil)
	must.Len(result, 1, "result: %+v", result)
	must.Equal("function_call", result[0].Type)
	must.Equal("{}", result[0].Arguments)
}

// A message item must emit only the keys valid for the message variant,
// because stricter validators reject unknown parameters such as
// input[N].output with HTTP 400.
func TestResponsesInputMarshal_MessageOmitsOutput(t *testing.T) {
	must := require.New(t)
	check := assert.New(t)
	item := responsesInput{
		Type: "message",
		Role: "user",
		Content: []responsesContentBlock{
			{Type: "input_text", Text: "hello"},
		},
	}
	raw, err := json.Marshal(item)
	must.NoError(err)
	wire := string(raw)
	check.NotContains(wire, `"output"`, "message item must not emit an output key")
	check.NotContains(wire, `"call_id"`, "message item must not emit a call_id key")
	check.NotContains(wire, `"name"`, "message item must not emit a name key")
	check.NotContains(wire, `"arguments"`, "message item must not emit an arguments key")
	check.Contains(wire, `"type":"message"`, "message item must emit type=message")
	check.Contains(wire, `"role":"user"`, "message item must emit role")
}

// TestResponsesInputMarshal_FunctionCallOmitsOutput: on the function_call
// variant only type/call_id/name/arguments are valid, so the spurious
// "output" key (and "role"/"content") must not leak across the
// discriminant.
func TestResponsesInputMarshal_FunctionCallOmitsOutput(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	item := responsesInput{
		Type:      "function_call",
		CallID:    "call_abc",
		Name:      "read_file",
		Arguments: `{"path":"main.go"}`,
	}
	raw, err := json.Marshal(item)
	must.NoError(err)
	wire := string(raw)
	check.NotContains(wire, `"output"`, "function_call item must not emit an output key")
	check.NotContains(wire, `"role"`, "function_call item must not emit a role key")
	check.NotContains(wire, `"content"`, "function_call item must not emit a content key")
	check.Contains(wire, `"type":"function_call"`, "function_call item must emit type=function_call")
	check.Contains(wire, `"call_id":"call_abc"`, "function_call item must emit call_id")
}

// A function_call_output item must emit "output":"" for an empty result,
// because the Responses API rejects a missing output with HTTP 400.
func TestResponsesInputMarshal_FunctionCallOutputKeepsEmptyOutput(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	item := responsesInput{
		Type:   "function_call_output",
		CallID: "call_1",
		Output: "",
	}
	raw, err := json.Marshal(item)
	must.NoError(err)
	wire := string(raw)
	check.Contains(wire, `"output":""`, "function_call_output must emit an empty output")
	check.NotContains(wire, `"role"`, "function_call_output must not emit a role key")
	check.NotContains(wire, `"content"`, "function_call_output must not emit a content key")
	check.NotContains(wire, `"name"`, "function_call_output must not emit a name key")
	check.NotContains(wire, `"arguments"`, "function_call_output must not emit an arguments key")
	check.Contains(wire, `"type":"function_call_output"`, "function_call_output must emit type=function_call_output")
	check.Contains(wire, `"call_id":"call_1"`, "function_call_output must emit call_id")
}

// A function_call_output item carrying a result must send that result
// verbatim under the output key.
func TestResponsesInputMarshal_FunctionCallOutputNonEmpty(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	item := responsesInput{
		Type:   "function_call_output",
		CallID: "call_1",
		Output: "some result",
	}
	raw, err := json.Marshal(item)
	must.NoError(err)
	wire := string(raw)
	check.Contains(wire, `"output":"some result"`, "function_call_output must carry a non-empty output verbatim")
	check.Contains(wire, `"type":"function_call_output"`, "function_call_output must emit type=function_call_output")
	check.Contains(wire, `"call_id":"call_1"`, "function_call_output must emit call_id")
}

// Marshalling an unrecognised type must fail, so a type added without a
// wire variant cannot be serialised silently.
func TestResponsesInputMarshal_UnknownTypeErrors(t *testing.T) {
	must := require.New(t)
	_, err := json.Marshal(responsesInput{Type: "reasoning"})
	must.Error(err)
}

// TestResponsesInput_RoundTripPreservesVariantFields checks that marshalling
// and then unmarshalling returns the original value for every field valid on
// each variant.
func TestResponsesInput_RoundTripPreservesVariantFields(t *testing.T) {
	cases := []struct {
		name string
		in   responsesInput
	}{
		{
			name: "message",
			in: responsesInput{
				Type: "message",
				Role: "user",
				Content: []responsesContentBlock{
					{Type: "input_text", Text: "hello"},
				},
			},
		},
		{
			name: "function_call",
			in: responsesInput{
				Type:      "function_call",
				CallID:    "call_abc",
				Name:      "read_file",
				Arguments: `{"path":"main.go"}`,
			},
		},
		{
			name: "function_call_output",
			in: responsesInput{
				Type:   "function_call_output",
				CallID: "call_abc",
				Output: "file contents",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			raw, err := json.Marshal(tc.in)
			must.NoError(err)
			var got responsesInput
			must.NoError(json.Unmarshal(raw, &got))

			must.Equal(tc.in.Type, got.Type)
			switch tc.in.Type {
			case "message":
				must.Equal(tc.in.Role, got.Role)
				must.Len(got.Content, len(tc.in.Content))
				for i := range tc.in.Content {
					must.Equal(tc.in.Content[i], got.Content[i], "Content[%d]", i)
				}
			case "function_call":
				must.Equal(tc.in.CallID, got.CallID)
				must.Equal(tc.in.Name, got.Name)
				must.Equal(tc.in.Arguments, got.Arguments)
			case "function_call_output":
				must.Equal(tc.in.CallID, got.CallID)
				must.Equal(tc.in.Output, got.Output)
			}
		})
	}
}

// Unmarshalling an unrecognised type must fail rather than silently
// zeroing the item. This is the inverse of the marshal-side guard in
// TestResponsesInputMarshal_UnknownTypeErrors.
func TestResponsesInputUnmarshal_UnknownTypeErrors(t *testing.T) {
	must := require.New(t)
	var item responsesInput
	err := json.Unmarshal([]byte(`{"type":"reasoning"}`), &item)
	must.Error(err)
}

func TestTranslateToolsResponses_MapsFunctionTools(t *testing.T) {
	must := require.New(t)
	tools := []types.ToolDefinition{
		{
			Name:        "read_file",
			Description: "Read a file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		{
			Name:        "write_file",
			Description: "Write a file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
	}
	result, _, _, err := translateToolsResponses(tools, false, false, false, "gpt-4o", nil)
	must.NoError(err)
	must.Len(result, 2)
	for i, tool := range result {
		must.Equal("function", tool.Type, "tools[%d].Type", i)
		must.NotEmpty(tool.Name, "tools[%d].Name", i)
	}
	must.Equal("read_file", result[0].Name)
	must.Equal("write_file", result[1].Name)
}

func TestTranslateToolsResponses_NilOrEmptyReturnsNil(t *testing.T) {
	tests := []struct {
		name  string
		tools []types.ToolDefinition
	}{
		{name: "nil", tools: nil},
		{name: "empty", tools: []types.ToolDefinition{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must := require.New(t)
			got, _, _, err := translateToolsResponses(tt.tools, false, false, false, "gpt-4o", nil)
			must.NoError(err)
			must.Nil(got)
		})
	}
}

func TestDeriveStopReason_MapsStatusToStopReason(t *testing.T) {
	tests := []struct {
		name string
		in   responsesResponse
		want string
	}{
		{
			name: "completed text only",
			in:   responsesResponse{Status: "completed", Output: []responsesOutputItem{{Type: "message"}}},
			want: "end_turn",
		},
		{
			name: "completed with function call",
			in:   responsesResponse{Status: "completed", Output: []responsesOutputItem{{Type: "function_call"}}},
			want: "tool_use",
		},
		{
			name: "incomplete due to max_output_tokens",
			in: responsesResponse{Status: "incomplete", IncompleteDetails: &struct {
				Reason string `json:"reason"`
			}{Reason: "max_output_tokens"}},
			want: "max_tokens",
		},
		{
			name: "incomplete with other reason",
			in: responsesResponse{Status: "incomplete", IncompleteDetails: &struct {
				Reason string `json:"reason"`
			}{Reason: "content_filter"}},
			want: "content_filter",
		},
		{
			name: "incomplete with no reason",
			in:   responsesResponse{Status: "incomplete"},
			want: "incomplete",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must := require.New(t)
			must.Equal(tt.want, deriveStopReason(tt.in))
		})
	}
}

// An empty API key must result in no Authorization header on the request.
func TestOpenAIResponsesAdapter_EmptyKeyOmitsAuthorization(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		check.Empty(r.Header.Get("Authorization"), "expected no Authorization header")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, makeResponsesEvent("response.completed", `{"response":{"status":"completed"}}`))
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer(""), srv.URL, OpenAIAuthConfig{})
	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "local", MaxTokens: 1024})
	must.NoError(err)
	for range ch {
	}
}

// The stream goroutine must exit and close the channel when the consumer
// cancels its context while the producer is blocked on a full channel.
func TestOpenAIResponsesAdapter_BackpressureCancellation(t *testing.T) {
	must := require.New(t)
	// Continuously stream small SSE records as fast as possible so the
	// channel buffer fills before the consumer gets a chance to drain.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			_, err := fmt.Fprint(w, makeResponsesEvent("response.output_text.delta",
				`{"item_id":"msg_1","output_index":0,"delta":"x"}`))
			if err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	ctx, cancel := context.WithCancel(context.Background())

	ch, err := adapter.Stream(ctx, types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)

	// Drain a handful of events so the goroutine starts producing, then
	// stop reading and cancel. The goroutine must observe ctx.Done()
	// instead of blocking on the channel.
	for i := 0; i < 4; i++ {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			must.Fail("timed out reading initial events")
		}
	}
	cancel()

	// A send that ignores ctx would block the goroutine before its
	// close(ch) defer, so the channel would never close.
	closed := make(chan struct{})
	go func() {
		for range ch {
		}
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		must.Fail("channel did not close within 3s after cancel; the stream goroutine may have leaked")
	}
}

// A single SSE record whose accumulated data lines exceed the input cap
// must produce one bounded error event and end the stream.
func TestOpenAIResponsesAdapter_SSERecordSizeCapEnforced(t *testing.T) {
	must := require.New(t)
	// Two data: lines, each just under 6MB, totalling > 10MB.
	const half = 6 * 1024 * 1024
	bigChunk := strings.Repeat("z", half)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\n")
		_, _ = fmt.Fprintf(w, "data: %s\n", bigChunk)
		if flusher != nil {
			flusher.Flush()
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", bigChunk)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)

	must.Len(events, 1, "events: %+v", events)
	must.Equal("error", events[0].Type)
	must.ErrorContains(events[0].Error, "byte limit")
}

// provider_latency must be recorded even when the caller cancels its
// context before draining the stream.
func TestOpenAIResponsesAdapter_LatencyRecordedAfterContextCancel(t *testing.T) {
	must := require.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.output_item.added", `{"output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`),
		makeResponsesEvent("response.output_text.delta", `{"item_id":"msg_1","output_index":0,"delta":"hi"}`),
		makeResponsesEvent("response.completed", `{"response":{"status":"completed","output":[{"type":"message","id":"msg_1"}]}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	reader := sdkmetric.NewManualReader()
	prov := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = prov.Shutdown(context.Background()) })
	metrics, err := observability.NewMetricsForTesting(prov)
	must.NoError(err)

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	adapter.Metrics = metrics

	ctx, cancel := context.WithCancel(context.Background())
	ch, err := adapter.Stream(ctx, types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	// Cancel before draining so the latency recording happens after the
	// caller's context is already done.
	cancel()
	for range ch {
	}

	must.Equal(uint64(1), providerHistogramTotalCount(t, reader, "stirrup.harness.provider_latency"),
		"latency must be recorded against a background context")
}

// A malformed response.completed payload must surface as an error event and
// must not emit message_complete.
func TestOpenAIResponsesAdapter_MalformedCompletedEvent(t *testing.T) {
	must := require.New(t)
	body := makeResponsesEvent("response.completed", `NOT_VALID_JSON`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)

	must.Len(events, 1, "events: %+v", events)
	must.Equal("error", events[0].Type)
	must.ErrorContains(events[0].Error, "parse response.completed")
	for _, ev := range events {
		must.NotEqual("message_complete", ev.Type, "message_complete must not be emitted on malformed completed: %+v", ev)
	}
}

// Each event type that decodes its payload must emit one error event for a
// malformed payload and end the stream.
func TestOpenAIResponsesAdapter_MalformedDispatchEvents(t *testing.T) {
	cases := []struct {
		name      string
		eventName string
		errSubstr string
	}{
		{"output_item.added", "response.output_item.added", "parse output_item.added"},
		{"output_text.delta", "response.output_text.delta", "parse output_text.delta"},
		{"function_call_arguments.delta", "response.function_call_arguments.delta", "parse function_call_arguments.delta"},
		{"function_call_arguments.done", "response.function_call_arguments.done", "parse function_call_arguments.done"},
		{"output_item.done", "response.output_item.done", "parse output_item.done"},
		{"response.incomplete", "response.incomplete", "parse response.incomplete"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			body := makeResponsesEvent(tc.eventName, "{NOT JSON")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, body)
			}))
			defer srv.Close()

			adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
			ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
			must.NoError(err)
			events := collectEvents(t, ch)

			must.Len(events, 1, "events: %+v", events)
			must.Equal("error", events[0].Type)
			must.ErrorContains(events[0].Error, tc.errSubstr)
		})
	}
}

// An empty item_id falls back to keying the call by its output index.
func TestCallKey_FallbackToIndex(t *testing.T) {
	must := require.New(t)
	must.Equal("idx:3", callKey("", 3))
	must.Equal("real_id", callKey("real_id", 3))
}

// An arguments delta that arrives before its output_item.added must create
// the call state lazily, and the tool_call must still be emitted at .done.
func TestOpenAIResponsesAdapter_DeltaBeforeAdded(t *testing.T) {
	must := require.New(t)
	body := strings.Join([]string{
		// No output_item.added: the state is created on the first delta.
		makeResponsesEvent("response.function_call_arguments.delta", `{"item_id":"fc_lazy","output_index":0,"delta":"{\"k\":1}"}`),
		// The done event echoes the call metadata, giving the call its ID and name.
		makeResponsesEvent("response.output_item.done", `{"output_index":0,"item":{"type":"function_call","id":"fc_lazy","call_id":"call_lazy","name":"noop"}}`),
		makeResponsesEvent("response.completed", `{"response":{"status":"completed","output":[{"type":"function_call","id":"fc_lazy","call_id":"call_lazy","name":"noop"}]}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)

	var toolCall *types.StreamEvent
	for i := range events {
		if events[i].Type == "tool_call" {
			toolCall = &events[i]
			break
		}
	}
	must.NotNil(toolCall, "expected a tool_call event, got: %+v", events)
	must.Equal("call_lazy", toolCall.ID)
	must.Equal("noop", toolCall.Name)
	must.InDelta(1, toolCall.Input["k"], 0)
}

// When a delta and its done event carry no item_id, the call is keyed by
// output index and must still produce a tool_call with the parsed arguments.
func TestOpenAIResponsesAdapter_DeltaBeforeAddedNoItemIDFallback(t *testing.T) {
	must := require.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.function_call_arguments.delta", `{"output_index":2,"delta":"{\"a\":\"b\"}"}`),
		makeResponsesEvent("response.function_call_arguments.done", `{"output_index":2,"arguments":"{\"a\":\"b\"}"}`),
		makeResponsesEvent("response.completed", `{"response":{"status":"completed"}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)

	var toolCalls []types.StreamEvent
	for _, ev := range events {
		must.NotEqual("error", ev.Type, "unexpected error event: %v", ev.Error)
		if ev.Type == "tool_call" {
			toolCalls = append(toolCalls, ev)
		}
	}
	must.NotEmpty(toolCalls, "expected tool_call event, got: %+v", events)
	for _, call := range toolCalls {
		must.Equal("b", call.Input["a"])
	}
}

// TestDeriveStopReason_DefaultUnknownStatus exercises the default branch
// of deriveStopReason — an unknown Responses status (e.g. cancelled)
// passes through verbatim so the agentic loop can surface it as the
// run outcome.
func TestDeriveStopReason_DefaultUnknownStatus(t *testing.T) {
	tests := []struct {
		name string
		resp responsesResponse
		want string
	}{
		{
			name: "unknown status passes through verbatim",
			resp: responsesResponse{Status: "cancelled"},
			want: "cancelled",
		},
		{
			name: "empty status with a function call is tool_use",
			resp: responsesResponse{Output: []responsesOutputItem{{Type: "function_call"}}},
			want: "tool_use",
		},
		{
			name: "empty status with only a message is end_turn",
			resp: responsesResponse{},
			want: "end_turn",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			must := require.New(t)
			must.Equal(tt.want, deriveStopReason(tt.resp))
		})
	}
}

// TestDeriveStopReason_MaxTokensSpelling exercises the second OR arm
// of the max_tokens detection (`max_tokens` literal, not
// `max_output_tokens`).
func TestDeriveStopReason_MaxTokensSpelling(t *testing.T) {
	must := require.New(t)
	in := responsesResponse{
		Status: "incomplete",
		IncompleteDetails: &struct {
			Reason string `json:"reason"`
		}{Reason: "max_tokens"},
	}
	must.Equal("max_tokens", deriveStopReason(in))
}

// TestOpenAIResponsesAdapter_IncompleteMaxTokensAlternateSpelling
// covers the same alternate spelling path inside the SSE dispatch for
// response.incomplete.
func TestOpenAIResponsesAdapter_IncompleteMaxTokensAlternateSpelling(t *testing.T) {
	must := require.New(t)
	body := makeResponsesEvent("response.incomplete",
		`{"response":{"status":"incomplete","incomplete_details":{"reason":"max_tokens"}}}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)
	must.NotEmpty(events)
	last := events[len(events)-1]
	must.Equal("message_complete", last.Type)
	must.Equal("max_tokens", last.StopReason)
}

// TestOpenAIResponsesAdapter_SSEParser_ToleratesCommentsAndTrailingRecord
// checks that the SSE parser skips comment lines (`:` prefix), accepts
// header lines without a trailing space (`event:`/`data:`), and flushes
// a trailing record at EOF without a terminating blank line.
func TestOpenAIResponsesAdapter_SSEParser_ToleratesCommentsAndTrailingRecord(t *testing.T) {
	must := require.New(t)
	// Note: no terminating blank line on the last record — relies on
	// the EOF-flush path.
	body := ":heartbeat\n" +
		":another comment\n" +
		"event:response.output_item.added\n" +
		"data:{\"output_index\":0,\"item\":{\"type\":\"message\",\"id\":\"msg_1\",\"role\":\"assistant\"}}\n" +
		"\n" +
		"event:response.output_text.delta\n" +
		"data:{\"item_id\":\"msg_1\",\"output_index\":0,\"delta\":\"hi\"}\n" +
		"\n" +
		// Trailing record without final blank line — must still flush.
		"event:response.completed\n" +
		"data:{\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_1\"}]}}\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	events := collectEvents(t, ch)

	must.Len(events, 2, "expected text_delta then message_complete, got %+v", events)
	must.Equal("text_delta", events[0].Type)
	must.Equal("hi", events[0].Text)
	must.Equal("message_complete", events[1].Type)
	must.Equal("end_turn", events[1].StopReason)
}

// TestOpenAIResponsesAdapter_ConnectionRefused_ReturnsRequestError covers
// the connection-level failure path: the server is closed before the
// request is sent.
func TestOpenAIResponsesAdapter_ConnectionRefused_ReturnsRequestError(t *testing.T) {
	must := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	addr := srv.URL
	srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), addr, OpenAIAuthConfig{})
	_, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.ErrorContains(err, "execute request")
}

// TestOpenAIResponsesAdapter_5xxWithoutBody_ReturnsStatusCode covers the
// 5xx fallback path where the body is absent or unparseable: the adapter
// returns the generic status-code error rather than crashing.
func TestOpenAIResponsesAdapter_5xxWithoutBody_ReturnsStatusCode(t *testing.T) {
	must := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	_, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.ErrorContains(err, "503")
}

// TestOpenAIResponsesAdapter_RateLimit_RecordsRetryAfterSpanEvent checks
// that the 429 branch attaches a rate_limited span event carrying the
// Retry-After header.
func TestOpenAIResponsesAdapter_RateLimit_RecordsRetryAfterSpanEvent(t *testing.T) {
	must := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error":{"message":"slow down"}}`)
	}))
	defer srv.Close()

	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	tracer := tp.Tracer("test")

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	adapter.Tracer = tracer

	// We need the span to be in ctx so SpanFromContext finds it.
	ctx, span := tracer.Start(context.Background(), "test")

	_, err := adapter.Stream(ctx, types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.Error(err)
	span.End()

	stubs := exporter.GetSpans()
	must.NotEmpty(stubs, "expected at least one finished span")
	var retryAfters []string
	for _, s := range stubs {
		for _, ev := range s.Events {
			if ev.Name != "rate_limited" {
				continue
			}
			retryAfters = append(retryAfters, spanEventAttribute(ev, "retry_after"))
		}
	}
	must.NotEmpty(retryAfters, "expected a rate_limited span event")
	for _, got := range retryAfters {
		must.Equal("42", got)
	}
}

// spanEventAttribute returns the string value of the named attribute on a
// span event, or "" when the attribute is absent.
func spanEventAttribute(ev sdktrace.Event, key string) string {
	for _, attr := range ev.Attributes {
		if string(attr.Key) == key {
			return attr.Value.AsString()
		}
	}
	return ""
}

// Note: the dispatch-level arg cap on `.function_call_arguments.done` and
// `.output_item.done` is defensive only — the same byte limit is enforced
// earlier by the SSE scanner's per-line cap and the dataParts aggregate
// cap. Kept for defense-in-depth against a future relaxation of the
// scanner cap; not exercised by a dedicated test since it is unreachable
// with the current configuration.

// TestOpenAIResponsesAdapter_UnknownEvent_RecordsSpanEvent checks that an
// unknown SSE event type is ignored and recorded as a span event for
// production observability.
func TestOpenAIResponsesAdapter_UnknownEvent_RecordsSpanEvent(t *testing.T) {
	must := require.New(t)
	body := strings.Join([]string{
		// Unknown event type — must be ignored but tagged on the span.
		makeResponsesEvent("response.reasoning_summary.delta", `{"text":"thinking..."}`),
		makeResponsesEvent("response.completed", `{"response":{"status":"completed"}}`),
	}, "")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	tracer := tp.Tracer("test")

	adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
	adapter.Tracer = tracer

	ctx, span := tracer.Start(context.Background(), "test")
	ch, err := adapter.Stream(ctx, types.StreamParams{Model: "gpt-4.1", MaxTokens: 1024})
	must.NoError(err)
	for range ch {
	}
	span.End()

	var eventTypes []string
	for _, s := range exporter.GetSpans() {
		for _, ev := range s.Events {
			if ev.Name != "openai_responses.unknown_sse_event" {
				continue
			}
			eventTypes = append(eventTypes, spanEventAttribute(ev, "event.type"))
		}
	}
	must.NotEmpty(eventTypes, "expected an openai_responses.unknown_sse_event span event")
	for _, typ := range eventTypes {
		must.Equal("response.reasoning_summary.delta", typ)
	}
}

// TestTranslateMessagesResponses_UserTextAndToolResultOrder pins the
// emission ordering for a user message containing
// [text, tool_result, text]. The current contract is: function_call_output
// items emit first (in their document order); user text is batched into
// a single trailing input_text item. See the comment in
// translateMessagesResponses for rationale.
func TestTranslateMessagesResponses_UserTextAndToolResultOrder(t *testing.T) {
	must := require.New(t)
	messages := []types.Message{
		{
			Role: "user",
			Content: []types.ContentBlock{
				{Type: "text", Text: "Before. "},
				{Type: "tool_result", ToolUseID: "call_1", Content: "first result"},
				{Type: "text", Text: "After."},
			},
		},
	}
	result := translateMessagesResponses(messages, "", nil, nil)
	must.Len(result, 2, "got %+v", result)
	must.Equal("function_call_output", result[0].Type)
	must.Equal("message", result[1].Type)
	must.Equal("user", result[1].Role)
	must.NotEmpty(result[1].Content)
	must.Equal("Before. After.", result[1].Content[0].Text)
}

// TestOpenAIResponsesAdapter_AzureKeyHeaderAndQueryParam is the Azure OpenAI
// regression guard for the Responses adapter: provider.type
// "openai-responses" with apiKeyHeader: "api-key" and queryParams:
// {"api-version": "preview"} produces a request hitting
// /openai/v1/responses?api-version=preview, carrying header api-key: <KEY>,
// and NO Authorization header (Bearer fallback must not engage).
func TestOpenAIResponsesAdapter_AzureKeyHeaderAndQueryParam(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.created", `{"response":{"id":"resp_1","status":"in_progress"}}`),
		makeResponsesEvent("response.completed", `{"response":{"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`),
	}, "")

	// The handler runs on the server goroutine, so it reports with assert.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		check.Equal("/openai/v1/responses", r.URL.Path)
		check.Equal("preview", r.URL.Query().Get("api-version"))
		check.Equal("AZURE-KEY", r.Header.Get("api-key"))
		check.Empty(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("AZURE-KEY"), srv.URL+"/openai/v1", OpenAIAuthConfig{
		APIKeyHeader: "api-key",
		QueryParams:  map[string]string{"api-version": "preview"},
	})
	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4o", MaxTokens: 1024})
	must.NoError(err)
	for range ch { //nolint:revive // drain stream
	}
}

// TestOpenAIResponsesAdapter_QueryParamsOverrideBaseURL pins the precedence
// rule for the Responses adapter: when BaseURL already encodes a query key,
// QueryParams entries with the same key win, while unrelated BaseURL keys
// survive untouched. Mirror of the Chat Completions equivalent.
func TestOpenAIResponsesAdapter_QueryParamsOverrideBaseURL(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	body := strings.Join([]string{
		makeResponsesEvent("response.completed", `{"response":{"status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`),
	}, "")

	// The handler runs on the server goroutine, so it reports with assert.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		check.Equal("preview", q.Get("api-version"), "QueryParams should override BaseURL")
		check.Equal("azure", q.Get("flavour"), "BaseURL key should survive")
		check.Len(q["api-version"], 1, "api-version should appear exactly once")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(staticBearer("KEY"), srv.URL+"/openai/v1?api-version=2024-10-01-preview&flavour=azure", OpenAIAuthConfig{
		QueryParams: map[string]string{"api-version": "preview"},
	})
	ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-4o", MaxTokens: 1024})
	must.NoError(err)
	for range ch { //nolint:revive // drain stream
	}
}

// TestOpenAIResponsesAdapter_BearerClosureError exercises the
// resolveBearer error branch on the Responses adapter — same shape
// as the openai-compatible test, distinct adapter implementation.
func TestOpenAIResponsesAdapter_BearerClosureError(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	// The handler runs on the server goroutine, so it reports with assert.
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		check.Fail("openai-responses adapter should not have hit the network when the bearer closure errors")
	}))
	defer srv.Close()

	adapter := NewOpenAIResponsesAdapter(erroringBearer("federation: STS returned 401"), srv.URL, OpenAIAuthConfig{})

	_, err := adapter.Stream(context.Background(), types.StreamParams{
		Model:     "gpt-4o",
		MaxTokens: 16,
	})
	must.ErrorContains(err, "STS returned 401", "error should preserve closure cause")
}

// TestOpenAIResponsesAdapter_LogsInputRemovals pins the one Info record per
// response that counts removed input items by reason, without item ids or any
// reason outside the closed set.
func TestOpenAIResponsesAdapter_LogsInputRemovals(t *testing.T) {
	const removals = `[{"type":"reasoning","id":"rs_secret_1","action":"removed","reason":"prefix_mismatch"},` +
		`{"type":"reasoning","id":"rs_secret_2","action":"removed","reason":"prefix_mismatch"},` +
		`{"type":"reasoning","id":"rs_secret_3","action":"removed","reason":"model_mismatch"},` +
		`{"type":"reasoning","id":"rs_secret_4","action":"removed","reason":"server-chosen-text"},` +
		`{"type":"reasoning","id":"rs_secret_5","action":"removed","reason":7},` +
		`{"type":"reasoning","id":"rs_secret_6","action":"kept","reason":"turn_boundary"}]`
	cases := []struct {
		name, event, transformations string
		want                         map[string]any // nil means no record
	}{
		{
			name: "completed", event: "response.completed", transformations: removals,
			want: map[string]any{"prefix_mismatch": float64(2), "model_mismatch": float64(1), "other": float64(2)},
		},
		{
			name: "incomplete", event: "response.incomplete",
			transformations: `[{"action":"removed","reason":"end_user_mismatch"},{"action":"removed","reason":"organization_mismatch"},{"action":"removed","reason":"turn_boundary"}]`,
			want:            map[string]any{"end_user_mismatch": float64(1), "organization_mismatch": float64(1), "turn_boundary": float64(1)},
		},
		{name: "empty list", event: "response.completed", transformations: `[]`},
		{name: "not a list", event: "response.completed", transformations: `{"action":"removed"}`},
		{
			name: "over the size bound", event: "response.completed",
			transformations: `[{"action":"removed","reason":"prefix_mismatch","id":"` + strings.Repeat("a", maxResponsesTransformationsBytes) + `"}]`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			body := makeResponsesEvent(tc.event, `{"response":{"status":"completed","input_transformations":`+tc.transformations+`}}`)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, body)
			}))
			defer srv.Close()

			var buf bytes.Buffer
			adapter := NewOpenAIResponsesAdapter(staticBearer("test-key"), srv.URL, OpenAIAuthConfig{})
			adapter.Logger = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))
			ch, err := adapter.Stream(context.Background(), types.StreamParams{Model: "gpt-6.3-astra", MaxTokens: 1024})
			must.NoError(err)
			events := collectEvents(t, ch)
			must.Equal("message_complete", events[len(events)-1].Type)

			must.NotContains(buf.String(), "rs_secret")
			must.NotContains(buf.String(), "server-chosen-text")
			if tc.want == nil {
				must.NotContains(buf.String(), "removed input items")
				return
			}
			must.Equal(1, strings.Count(buf.String(), "removed input items"))
			var record struct {
				Removed map[string]any `json:"removed"`
			}
			for _, line := range strings.Split(buf.String(), "\n") {
				if strings.Contains(line, "removed input items") {
					must.NoError(json.Unmarshal([]byte(line), &record))
				}
			}
			must.Equal(tc.want, record.Removed)
		})
	}
}
