package types

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMarkThinkingBindingMismatch_KeepsMessageAndDetection(t *testing.T) {
	must := require.New(t)
	base := errors.New("the block is bound to a different conversation")
	marked := MarkThinkingBindingMismatch(base)

	must.True(IsThinkingBindingMismatch(marked), "marked error must be detected")
	must.Equal(base.Error(), marked.Error())
	must.ErrorIs(marked, base)
	must.True(IsThinkingBindingMismatch(fmt.Errorf("execute request: %w", marked)), "mark must be found under a wrapping error")
	must.False(IsContextOverflow(marked), "a binding mismatch is not a context overflow")
	must.False(IsThinkingBindingMismatch(base), "unmarked error must not be detected")
	must.False(IsThinkingBindingMismatch(nil))
	must.NoError(MarkThinkingBindingMismatch(nil))
}
