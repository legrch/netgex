package errx_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/errx"
)

func TestScopeDefinesInItsDomain(t *testing.T) {
	api := errx.NewScope("example.api")
	def := api.Define(errx.Exhausted, "sandbox_cap", "limit reached", errx.Fields("limit"), errx.Retry(time.Second))
	plain := errx.Define(errx.Exhausted, "example.api", "sandbox_cap", "limit reached", errx.Fields("limit"), errx.Retry(time.Second))

	assert.Equal(t, plain.Kind(), def.Kind())
	assert.Equal(t, plain.Domain(), def.Domain())
	assert.Equal(t, plain.Reason(), def.Reason())
	assert.Equal(t, plain.Message(), def.Message())
	assert.Equal(t, plain.Error(), def.Error())
	assert.Equal(t, plain.With("limit", "3").Metadata(), def.With("limit", "3").Metadata())
	delay, ok := def.RetryDelay()
	assert.True(t, ok)
	assert.Equal(t, time.Second, delay)
	require.NotErrorIs(t, def, plain, "each definition is its own identity")
}

func TestScopePanics(t *testing.T) {
	assert.PanicsWithValue(t, "errx: empty domain", func() { _ = errx.NewScope("") })
	assert.PanicsWithValue(t, "errx: empty domain", func() { _ = errx.Scope{}.Define(errx.Invalid, "bad", "bad") })
	assert.PanicsWithValue(t, "errx: invalid reason 9bad", func() {
		_ = errx.NewScope("example.api").Define(errx.Invalid, "9bad", "bad")
	})
	assert.PanicsWithValue(t, "errx: Message is valid only in Derive", func() {
		_ = errx.NewScope("example.api").Define(errx.Invalid, "bad", "bad", errx.Message("worse"))
	})
}
