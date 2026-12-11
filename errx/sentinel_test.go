package errx_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/errx"
)

func TestDefineValidation(t *testing.T) {
	const maxReasonLength = 63
	for _, reason := range []string{"", "9bad", "_bad", "a-b", "a b", "a\n", "é", strings.Repeat("a", maxReasonLength+1)} {
		assert.Panics(t, func() { _ = errx.Define(errx.Invalid, "example.api", reason, "message") }, "%q", reason)
	}
	assert.Panics(t, func() { _ = errx.Define(errx.Invalid, "", "invalid", "message") })

	for _, reason := range []string{
		"A", "Invalid_1", "lower_case", "a" + strings.Repeat("9", maxReasonLength-1),
		"Z" + strings.Repeat("a", maxReasonLength-1),
	} {
		def := errx.Define(errx.Invalid, "example.api", reason, "message")
		assert.Equal(t, reason, def.Reason())
		assert.Equal(t, "example.api", def.Domain())
		assert.Equal(t, "message", def.Error())
	}
}

func TestDefinitionIdentity(t *testing.T) {
	def := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	other := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	require.ErrorIs(t, fmt.Errorf("lookup: %w", def), def)
	require.ErrorIs(t, def.Cause(nil), def)
	require.ErrorIs(t, fmt.Errorf("lookup: %w", def.Cause(nil)), def)
	require.NotErrorIs(t, def.Cause(nil), other)
}
