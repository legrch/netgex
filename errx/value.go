package errx

import (
	"maps"
	"slices"
	"time"
)

const maxValueBytes = 256

// Error is an occurrence of a definition. With and Cause return new occurrences.
type Error struct {
	def     *Def
	cause   error
	meta    map[string]string
	dropped []string
}

// Error returns the definition's text: the one set with Text, otherwise the
// public message. It never includes the cause; Unwrap exposes the cause for
// logging and error inspection.
func (e *Error) Error() string { return e.def.Error() }

// Kind returns the definition's classification.
func (e *Error) Kind() Kind { return e.def.Kind() }

// Domain returns the definition's domain.
func (e *Error) Domain() string { return e.def.Domain() }

// Reason returns the definition's reason.
func (e *Error) Reason() string { return e.def.Reason() }

// Message returns the definition's public message.
func (e *Error) Message() string { return e.def.Message() }

// Metadata returns a copy of the public metadata.
func (e *Error) Metadata() map[string]string { return maps.Clone(e.meta) }

// RetryDelay returns the definition's delay and whether it was declared.
func (e *Error) RetryDelay() (time.Duration, bool) { return e.def.RetryDelay() }

// Dropped returns a copy of the keys rejected by With, in the order attempted.
func (e *Error) Dropped() []string { return slices.Clone(e.dropped) }

// Unwrap returns the private cause for error inspection.
func (e *Error) Unwrap() error { return e.cause }

// Is matches the occurrence's definition by identity, and every definition it
// was derived from.
func (e *Error) Is(target error) bool { return target == e.def || e.def.Is(target) }

// With sets a declared key on a new occurrence. It records the key when it is
// undeclared or its value exceeds 256 bytes.
func (e *Error) With(key, value string) *Error {
	next := *e
	_, declared := e.def.options.fields[key]
	if !declared && Strict {
		panic("errx: undeclared metadata key " + key)
	}
	if !declared || len(value) > maxValueBytes {
		next.dropped = append(slices.Clone(e.dropped), key)
		return &next
	}

	next.meta = maps.Clone(e.meta)
	if next.meta == nil {
		next.meta = make(map[string]string)
	}
	next.meta[key] = value
	return &next
}

// Cause returns a new occurrence with the given private cause.
func (e *Error) Cause(err error) *Error {
	next := *e
	next.cause = err
	return &next
}
