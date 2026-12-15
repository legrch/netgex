package errx_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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

func TestNewHasNoDomainOrReason(t *testing.T) {
	def := errx.New(errx.Forbidden, "access denied", errx.Retry(time.Second))
	assert.Equal(t, errx.Forbidden, def.Kind())
	assert.Empty(t, def.Domain())
	assert.Empty(t, def.Reason())
	assert.Equal(t, "access denied", def.Message())
	require.EqualError(t, def, "access denied")
	delay, ok := def.RetryDelay()
	assert.True(t, ok)
	assert.Equal(t, time.Second, delay)

	cause := errors.New("private cause")
	occurrence := def.Cause(cause).With("record_id", "1")
	require.ErrorIs(t, occurrence, def)
	require.ErrorIs(t, occurrence, cause)
	assert.Empty(t, occurrence.Metadata())
	assert.Equal(t, []string{"record_id"}, occurrence.Dropped())
	require.NotErrorIs(t, def, errx.New(errx.Forbidden, "access denied"))
}

func TestTextIsPrivateAndMessageIsPublic(t *testing.T) {
	plain := errx.Define(errx.NotFound, "example.api", "missing", "record not found")
	assert.Equal(t, plain.Message(), plain.Error())
	assert.Equal(t, plain.Message(), plain.Cause(errors.New("private")).Error())

	for _, def := range []*errx.Def{
		errx.Define(errx.NotFound, "example.api", "missing", "record not found", errx.Text("device row missing")),
		errx.New(errx.NotFound, "record not found", errx.Text("device row missing")),
	} {
		assert.Equal(t, "record not found", def.Message())
		require.EqualError(t, def, "device row missing")
		occurrence := def.Cause(errors.New("private cause"))
		assert.Equal(t, "record not found", occurrence.Message())
		require.EqualError(t, occurrence, "device row missing")
		require.EqualError(t, fmt.Errorf("lookup: %w", occurrence), "lookup: device row missing")
	}
}

func TestOptionPanics(t *testing.T) {
	const (
		emptyText     = "errx: empty text"
		messageOnly   = "errx: Message is valid only in Derive"
		fieldsReason  = "errx: fields need a reason"
		negativeRetry = "errx: negative retry delay"
	)
	cases := []struct {
		name  string
		want  string
		build func()
	}{
		{"empty text in New", emptyText, func() { _ = errx.New(errx.Invalid, "bad", errx.Text("")) }},
		{"empty text in Define", emptyText, func() { _ = errx.Define(errx.Invalid, "example.api", "bad", "bad", errx.Text("")) }},
		{"empty text in Derive", emptyText, func() { _ = errx.New(errx.Invalid, "bad").Derive(errx.Text("")) }},
		{"message in New", messageOnly, func() { _ = errx.New(errx.Invalid, "bad", errx.Message("worse")) }},
		{"message in Define", messageOnly, func() { _ = errx.Define(errx.Invalid, "example.api", "bad", "bad", errx.Message("worse")) }},
		{"fields in New", fieldsReason, func() { _ = errx.New(errx.Invalid, "bad", errx.Fields("field")) }},
		{"fields in a bare child", fieldsReason, func() { _ = errx.New(errx.Invalid, "bad").Derive(errx.Fields("field")) }},
		{"negative retry in New", negativeRetry, func() { _ = errx.New(errx.Invalid, "bad", errx.Retry(-time.Nanosecond)) }},
		{"negative retry in Derive", negativeRetry, func() { _ = errx.New(errx.Invalid, "bad").Derive(errx.Retry(-time.Nanosecond)) }},
	}
	for _, tc := range cases {
		assert.PanicsWithValue(t, tc.want, tc.build, tc.name)
	}
	assert.NotPanics(t, func() { _ = errx.New(errx.Invalid, "bad", errx.Fields()) }, "no keys declare nothing")
	assert.NotPanics(t, func() { _ = errx.New(errx.Invalid, "bad", errx.Fields("Bad")) }, "an invalid key is not declared")
	assert.NotPanics(t, func() { _ = errx.New(errx.Invalid, "bad").Derive(errx.Message("")) }, "an empty message is allowed, as in Define")
}

func TestDeriveKeepsIdentityAndChangesPublicValues(t *testing.T) {
	parent := errx.Define(errx.Exhausted, "example.api", "rate_limited", "slow down",
		errx.Fields("scope"), errx.Retry(time.Second), errx.Text("rate limited"))
	same := parent.Derive()
	assert.Equal(t, "slow down", same.Message())
	require.EqualError(t, same, "rate limited")
	child := parent.Derive(errx.Message("slow down, account"), errx.Text("rate limited: account"),
		errx.Fields("account"), errx.Retry(2*time.Second))

	assert.Equal(t, errx.Exhausted, child.Kind())
	assert.Equal(t, "example.api", child.Domain())
	assert.Equal(t, "rate_limited", child.Reason())
	assert.Equal(t, "slow down, account", child.Message())
	require.EqualError(t, child, "rate limited: account")
	delay, ok := child.RetryDelay()
	assert.True(t, ok)
	assert.Equal(t, 2*time.Second, delay)
	assert.Equal(t, map[string]string{"scope": "s", "account": "a"}, child.With("scope", "s").With("account", "a").Metadata())

	assert.Equal(t, "slow down", parent.Message(), "the parent is unchanged")
	require.EqualError(t, parent, "rate limited")
	delay, _ = parent.RetryDelay()
	assert.Equal(t, time.Second, delay)
	assert.Equal(t, []string{"account"}, parent.With("account", "a").Dropped())
}

func TestDeriveTextDefaultsToTheParentText(t *testing.T) {
	withText := errx.New(errx.Invalid, "bad input", errx.Text("parser: bad input"))
	require.EqualError(t, withText.Derive(errx.Message("bad field")), "parser: bad input")
	withoutText := errx.New(errx.Invalid, "bad input")
	require.EqualError(t, withoutText.Derive(errx.Message("bad field")), "bad field")
}

func TestDeriveFieldsStayWithinTheLimit(t *testing.T) {
	parent := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input",
		errx.Fields("aa", "bb", "cc", "dd", "ee", "ff", "gg"))
	child := parent.Derive(errx.Fields("hh", "ii"))
	occurrence := child.With("hh", "h").With("ii", "i")
	assert.Equal(t, map[string]string{"hh": "h"}, occurrence.Metadata())
	assert.Equal(t, []string{"ii"}, occurrence.Dropped())
}

func TestDerivedIdentityAcrossDepths(t *testing.T) {
	root := errx.Define(errx.Exhausted, "example.api", "rate_limited", "slow down")
	child := root.Derive(errx.Text("rate limited: account"))
	grandchild := child.Derive(errx.Text("rate limited: account: email"))
	sibling := root.Derive(errx.Text("rate limited: address"))
	stranger := errx.Define(errx.Exhausted, "example.api", "rate_limited", "slow down")

	for _, err := range []error{grandchild, grandchild.Cause(nil), fmt.Errorf("w: %w", grandchild.Cause(errors.New("x")))} {
		require.ErrorIs(t, err, grandchild)
		require.ErrorIs(t, err, child)
		require.ErrorIs(t, err, root)
		require.NotErrorIs(t, err, sibling)
		require.NotErrorIs(t, err, stranger)
	}
	require.ErrorIs(t, sibling.Cause(nil), root)
	require.NotErrorIs(t, sibling, child, "sibling to sibling")
	require.NotErrorIs(t, child, sibling, "sibling to sibling")
	require.NotErrorIs(t, root, child, "parent to child")
	require.NotErrorIs(t, root.Cause(nil), child, "parent occurrence to child")
	require.NotErrorIs(t, child, grandchild, "parent to grandchild")
	require.NotErrorIs(t, stranger, root)
	assert.False(t, root.Is(root), "Is reports ancestors; errors.Is handles equality")
	assert.True(t, grandchild.Is(root))
	assert.False(t, grandchild.Is(errors.New("slow down")))

	var def *errx.Def
	require.ErrorAs(t, fmt.Errorf("w: %w", child), &def)
	assert.Same(t, child, def)
}

// errors.As into *Def finds a wrapped definition, but an occurrence unwraps
// to its cause: As into *Def then finds the cause's definition, or nothing,
// while As into *Error finds the occurrence.
func TestErrorsAsFindsDefinitionsAndOccurrencesSeparately(t *testing.T) {
	parent := errx.Define(errx.Unavailable, "example.api", "busy", "busy")
	child := parent.Derive(errx.Message("bulk queue busy"))
	other := errx.Define(errx.Internal, "example.api", "storage", "storage failed")

	var def *errx.Def
	require.ErrorAs(t, fmt.Errorf("load: %w", child), &def)
	assert.Same(t, child, def)

	occurrence := child.Cause(other)
	require.ErrorAs(t, fmt.Errorf("load: %w", occurrence), &def)
	assert.Same(t, other, def, "As into *Def reaches the cause, not the occurrence's definition")
	require.NotErrorAs(t, child.Cause(errors.New("x")), &def)

	var found *errx.Error
	require.ErrorAs(t, fmt.Errorf("load: %w", occurrence), &found)
	assert.Same(t, occurrence, found)
	assert.Equal(t, "bulk queue busy", found.Message())
	require.ErrorIs(t, found, parent)
}

type wrapper struct{ err error }

func (wrapper) Error() string   { return "wrapper" }
func (w wrapper) Unwrap() error { return w.err }

// errors.Is on a typed-nil definition or a zero occurrence returned false in
// 1.5.0 and must not panic now that Def has an Is method.
func TestNilDefinitionAndZeroOccurrenceMatchNothing(t *testing.T) {
	var nilDef *errx.Def
	zero := &errx.Error{}
	unrelated := errx.Define(errx.Invalid, "example.api", "invalid", "invalid input")
	for _, err := range []error{nilDef, zero, wrapper{err: nilDef}, wrapper{err: zero}} {
		assert.NotPanics(t, func() {
			assert.NotErrorIs(t, err, context.Canceled)
			assert.NotErrorIs(t, err, unrelated)
		})
	}
	assert.False(t, nilDef.Is(context.Canceled))
}
