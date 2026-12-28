package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rxbynerd/stirrup/types"
)

func TestAnthropicAdapter_ClassifiesThinkingBindingMismatch(t *testing.T) {
	const bound = "messages.1.content.0: Invalid `signature` in `thinking` block. The block is bound to a different conversation. The `tools` list differs from the one this block was created with."
	body := func(kind, message string) string {
		b, err := json.Marshal(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}})
		require.NoError(t, err)
		return string(b)
	}
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"tools changed", http.StatusBadRequest, body("invalid_request_error", bound), true},
		{"invalid signature for another reason", http.StatusBadRequest, body("invalid_request_error", "messages.1.content.0: Invalid `signature` in `thinking` block"), false},
		{"prompt too long", http.StatusBadRequest, body("invalid_request_error", "prompt is too long: 208310 tokens > 200000 maximum"), false},
		{"message under another error type", http.StatusBadRequest, body("api_error", bound), false},
		{"message under another status", http.StatusInternalServerError, body("invalid_request_error", bound), false},
		{"non-JSON 400", http.StatusBadRequest, bound, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			adapter := NewAnthropicAdapter(staticBearer("key"), AuthModeAPIKey)
			adapter.RetryPolicy = RetryPolicy{MaxAttempts: 1}
			adapter.baseURL = errorServer(t, tc.status, tc.body).URL

			_, err := NewNormalizingAdapter(adapter, "anthropic").Stream(context.Background(), types.StreamParams{Model: "claude-opus-5-6", MaxTokens: 1024})
			must.Error(err)
			must.Equal(tc.want, types.IsThinkingBindingMismatch(err), "IsThinkingBindingMismatch(%q)", err)
		})
	}
}
