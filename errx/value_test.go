package errx_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/errx"
)

func TestOccurrenceMetadata(t *testing.T) {
	def := errx.Define(errx.Conflict, "example.api", "conflict", "try again",
		errx.Fields("record_id", "state"))
	original := def.With("record_id", "123")
	updated := original.With("state", "pending").With("secret", "private")
	assert.Equal(t, map[string]string{"record_id": "123"}, original.Metadata())
	assert.Equal(t, map[string]string{"record_id": "123", "state": "pending"}, updated.Metadata())
	assert.Equal(t, []string{"secret"}, updated.Dropped())
	assert.Empty(t, original.Dropped())

	updated.Metadata()["state"] = "changed"
	updated.Dropped()[0] = "changed"
	assert.Equal(t, "pending", updated.Metadata()["state"])
	assert.Equal(t, []string{"secret"}, updated.Dropped())
	assert.Empty(t, def.Metadata())

	plain := errx.Define(errx.Internal, "example.api", "failure", "failed")
	occurrence := plain.With("record_id", "123")
	assert.Empty(t, occurrence.Metadata())
	assert.Equal(t, []string{"record_id"}, occurrence.Dropped())
	_, retry := occurrence.RetryDelay()
	assert.False(t, retry)
}

func TestOccurrenceLimits(t *testing.T) {
	const (
		maxKeyLength   = 63
		maxValueLength = 256
		maxFields      = 8
	)
	lastKey := strings.Repeat("a", maxKeyLength)
	longKey := lastKey + "a"
	def := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input",
		errx.Fields("Bad", longKey, "1not_first", "a", "a", "b", "c", "d", "e"),
		errx.Fields("f", "g", lastKey, "overflow"))
	maxValue := strings.Repeat("é", maxValueLength/2)
	occurrence := def.With(lastKey, maxValue).
		With("a", "a").With("b", "b").With("c", "c").With("d", "d").
		With("e", "e").With("f", "f").With("g", "g").
		With("overflow", "x").With("Bad", "x").With(longKey, "x").With("1not_first", "x").
		With(lastKey, maxValue+"x").With("a", "new value")

	assert.Len(t, occurrence.Metadata(), maxFields)
	assert.Equal(t, maxValue, occurrence.Metadata()[lastKey])
	assert.Equal(t, "new value", occurrence.Metadata()["a"])
	assert.Equal(t, []string{"overflow", "Bad", longKey, "1not_first", lastKey}, occurrence.Dropped())
}

func TestStrictUndeclaredField(t *testing.T) {
	previous := errx.Strict
	t.Cleanup(func() { errx.Strict = previous })
	errx.Strict = true
	def := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input", errx.Fields("field"))
	assert.Panics(t, func() { _ = def.With("secret", "private") })
	assert.NotPanics(t, func() { _ = def.With("field", "public") })
}

func TestOccurrenceCauseAndAccessors(t *testing.T) {
	cause := errors.New("private cause")
	def := errx.Define(errx.Unavailable, "example.api", "busy", "try again",
		errx.Fields("queue"), errx.Retry(2*time.Second))
	occurrence := def.Cause(cause).With("queue", "low")
	assert.Equal(t, errx.Unavailable, occurrence.Kind())
	assert.Equal(t, "example.api", occurrence.Domain())
	assert.Equal(t, "busy", occurrence.Reason())
	assert.Equal(t, "try again", occurrence.Message())
	require.EqualError(t, occurrence, "try again")
	assert.Same(t, cause, errors.Unwrap(occurrence))
	require.ErrorIs(t, occurrence, cause)
	assert.Equal(t, map[string]string{"queue": "low"}, occurrence.Metadata())
	delay, retry := occurrence.RetryDelay()
	assert.True(t, retry)
	assert.Equal(t, 2*time.Second, delay)
}
