package types

import "errors"

// ThinkingBindingError is implemented by provider errors reporting that a
// replayed signed thinking block is bound to a different conversation: the
// system prompt, the tool list or the content before the block differs from
// when it was produced. The loop recognises it through
// IsThinkingBindingMismatch without importing a provider adapter.
type ThinkingBindingError interface {
	error
	ThinkingBindingMismatch() bool
}

type thinkingBindingError struct {
	err error
}

func (e *thinkingBindingError) Error() string                 { return e.err.Error() }
func (e *thinkingBindingError) Unwrap() error                 { return e.err }
func (e *thinkingBindingError) ThinkingBindingMismatch() bool { return true }

// MarkThinkingBindingMismatch wraps err so IsThinkingBindingMismatch reports
// true for it, keeping its message and its wrapped chain. A nil err stays
// nil.
func MarkThinkingBindingMismatch(err error) error {
	if err == nil {
		return nil
	}
	return &thinkingBindingError{err: err}
}

// IsThinkingBindingMismatch reports whether err, or an error it wraps, is a
// ThinkingBindingError.
func IsThinkingBindingMismatch(err error) bool {
	var mismatch ThinkingBindingError
	return errors.As(err, &mismatch) && mismatch.ThinkingBindingMismatch()
}
