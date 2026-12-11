package errx

import (
	"regexp"
	"time"
)

const maxFields = 8

var (
	reasonPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,62}$`)
	fieldPattern  = regexp.MustCompile(`^[a-z][a-zA-Z0-9_]{1,63}$`)
)

// Strict makes attempts to set undeclared metadata keys panic. It defaults
// to false. Set it only before concurrent use, typically in tests.
var Strict bool

// Def is an immutable error identity. Define it once and reuse it across calls.
type Def struct {
	kind    Kind
	domain  string
	reason  string
	message string
	options definitionOptions
}

type definitionOptions struct {
	fields   map[string]struct{}
	delay    time.Duration
	hasRetry bool
}

// Option configures an error definition.
type Option func(*definitionOptions)

// Define declares an error with a public message. It panics if the domain is
// empty, the reason fails to match ^[A-Za-z][A-Za-z0-9_]{0,62}$, or a retry
// delay is negative.
func Define(kind Kind, domain, reason, message string, opts ...Option) *Def {
	if domain == "" {
		panic("errx: empty domain")
	}
	if !reasonPattern.MatchString(reason) {
		panic("errx: invalid reason " + reason)
	}

	def := &Def{kind: kind, domain: domain, reason: reason, message: message}
	for _, opt := range opts {
		opt(&def.options)
	}
	return def
}

// Fields declares public metadata keys. The first eight distinct keys that
// match ^[a-z][a-zA-Z0-9_]{1,63}$ are allowed. Attempts to use other keys are
// handled by With. By default a definition allows no keys.
func Fields(keys ...string) Option {
	return func(opts *definitionOptions) {
		if opts.fields == nil {
			opts.fields = make(map[string]struct{})
		}
		for _, key := range keys {
			if len(opts.fields) == maxFields {
				break
			}
			if fieldPattern.MatchString(key) {
				opts.fields[key] = struct{}{}
			}
		}
	}
}

// Retry declares a retry delay, including an explicit zero delay.
func Retry(d time.Duration) Option {
	return func(opts *definitionOptions) {
		if d < 0 {
			panic("errx: negative retry delay")
		}
		opts.delay = d
		opts.hasRetry = true
	}
}

// Error returns the public message.
func (d *Def) Error() string { return d.message }

// Kind returns the classification.
func (d *Def) Kind() Kind { return d.kind }

// Domain returns the domain.
func (d *Def) Domain() string { return d.domain }

// Reason returns the reason.
func (d *Def) Reason() string { return d.reason }

// Message returns the public message.
func (d *Def) Message() string { return d.message }

// Metadata returns nil because a definition has no occurrence metadata.
func (*Def) Metadata() map[string]string { return nil }

// RetryDelay returns the delay and whether it was declared.
func (d *Def) RetryDelay() (time.Duration, bool) { return d.options.delay, d.options.hasRetry }

// With creates an occurrence and sets a public metadata field.
func (d *Def) With(key, value string) *Error {
	return (&Error{def: d}).With(key, value)
}

// Cause creates an occurrence with a private cause.
func (d *Def) Cause(err error) *Error { return &Error{def: d, cause: err} }
