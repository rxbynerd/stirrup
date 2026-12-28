package provider

import "strings"

// anthropicThinkingBindingMismatch reports whether an Anthropic error
// response says a replayed thinking block's signature does not match the
// request before it. The API sends no error code for this, only the message.
func anthropicThinkingBindingMismatch(status int, body []byte) bool {
	return strings.Contains(anthropicInvalidRequest(status, body), "bound to a different conversation")
}
