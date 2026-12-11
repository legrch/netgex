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
		maxKeyLength   = 64
		maxValueLength = 256
		maxFields      = 8
	)
	lastKey := "a" + strings.Repeat("Z", maxKeyLength-1)
	longKey := lastKey + "Z"
	def := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input",
		errx.Fields("Bad", longKey, "1not_first", "a", "aa", "aa", "bb", "cc", "dd", "ee"),
		errx.Fields("ff", "gg", lastKey, "overflow"))
	maxValue := strings.Repeat("é", maxValueLength/2)
	occurrence := def.With(lastKey, maxValue).
		With("aa", "a").With("bb", "b").With("cc", "c").With("dd", "d").
		With("ee", "e").With("ff", "f").With("gg", "g").
		With("overflow", "x").With("Bad", "x").With(longKey, "x").With("1not_first", "x").With("a", "x").
		With(lastKey, maxValue+"x").With("aa", "new value")

	assert.Len(t, occurrence.Metadata(), maxFields)
	assert.Equal(t, maxValue, occurrence.Metadata()[lastKey])
	assert.Equal(t, "new value", occurrence.Metadata()["aa"])
	assert.Equal(t, []string{"overflow", "Bad", longKey, "1not_first", "a", lastKey}, occurrence.Dropped())
}

func TestFieldKeyValidationBoundaries(t *testing.T) {
	maxKey := "a" + strings.Repeat("Z", 63)
	def := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input",
		errx.Fields("ab", "aB", "a0", "a_", maxKey))
	occurrence := def.With("ab", "lower").With("aB", "upper").With("a0", "digit").
		With("a_", "underscore").With(maxKey, "boundary")
	assert.Equal(t, map[string]string{
		"ab": "lower", "aB": "upper", "a0": "digit", "a_": "underscore", maxKey: "boundary",
	}, occurrence.Metadata())

	for _, key := range []string{"a", "A1", "1a", "a-b", maxKey + "Z"} {
		assert.Equal(t, []string{key}, def.With(key, "value").Dropped(), "%q", key)
	}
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

func TestRetryDelayValidation(t *testing.T) {
	assert.PanicsWithValue(t, "errx: negative retry delay", func() {
		_ = errx.Define(errx.Unavailable, "example.api", "busy", "try again", errx.Retry(-time.Nanosecond))
	})

	zero := errx.Define(errx.Unavailable, "example.api", "busy", "try again", errx.Retry(0))
	delay, ok := zero.RetryDelay()
	assert.True(t, ok)
	assert.Zero(t, delay)

	positive := errx.Define(errx.Unavailable, "example.api", "busy", "try again", errx.Retry(time.Second))
	delay, ok = positive.RetryDelay()
	assert.True(t, ok)
	assert.Equal(t, time.Second, delay)
}
