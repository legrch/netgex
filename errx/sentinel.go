package errx

import (
	"maps"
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
	parent  *Def
}

type definitionOptions struct {
	fields   map[string]struct{}
	delay    time.Duration
	hasRetry bool
	text     string

	// deriving and message exist only while Derive applies its options.
	deriving   bool
	message    string
	hasMessage bool
}

// Option configures an error definition.
type Option func(*definitionOptions)

// Define declares an error with a public message. It panics if the domain is
// empty, the reason fails to match ^[A-Za-z][A-Za-z0-9_]{0,62}$, or an option
// is invalid.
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

// New declares an error with a kind and a public message but no domain or
// reason. The error mapper sends its code and message, and a RetryInfo when
// Retry is declared, but no ErrorInfo. Domain and Reason return "". Fields
// with a valid key panics on such a definition: public metadata travels only
// in ErrorInfo. It is matched by identity with errors.Is and takes
// occurrences with Cause and With like a definition made by Define.
func New(kind Kind, message string, opts ...Option) *Def {
	def := &Def{kind: kind, message: message}
	for _, opt := range opts {
		opt(&def.options)
	}
	def.checkFields()
	return def
}

// Derive declares a new definition that keeps the kind, domain and reason of
// d and applies opts on top of a copy of d's options: Message replaces the
// public message, Text the private text, Retry the retry delay, and Fields
// adds keys to those d declares, up to eight in all. The new definition is its
// own identity, and errors.Is also reports it, and its occurrences, as d and
// as every definition d was derived from: check membership of a family with
// errors.Is. errors.As into *Def finds a wrapped definition itself, the
// derived one rather than d. An occurrence made with Cause or With unwraps
// to its cause, not to its definition, so find it with errors.As into
// *Error. Define it once, like d.
func (d *Def) Derive(opts ...Option) *Def {
	child := &Def{kind: d.kind, domain: d.domain, reason: d.reason, message: d.message, options: d.options, parent: d}
	child.options.fields = maps.Clone(d.options.fields)
	child.options.deriving = true
	for _, opt := range opts {
		opt(&child.options)
	}
	if child.options.hasMessage {
		child.message = child.options.message
	}
	child.options.deriving, child.options.message, child.options.hasMessage = false, "", false
	child.checkFields()
	return child
}

func (d *Def) checkFields() {
	if d.reason == "" && len(d.options.fields) > 0 {
		panic("errx: fields need a reason")
	}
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

// Text sets the text Error returns, for logs and wrapping, apart from the
// public message. Without it Error returns the public message. The text stays
// private only where a boundary sends Message instead of Error: the error
// mapper installed by server.WithErrorMapper does, but without it gRPC sends
// Error, and so the text, to the client. It panics if text is empty.
func Text(text string) Option {
	return func(opts *definitionOptions) {
		if text == "" {
			panic("errx: empty text")
		}
		opts.text = text
	}
}

// Message replaces the public message of a derived definition. It is valid
// only in Derive and panics in Define, New and Scope.Define, where the
// message is an argument.
func Message(message string) Option {
	return func(opts *definitionOptions) {
		if !opts.deriving {
			panic("errx: Message is valid only in Derive")
		}
		opts.message = message
		opts.hasMessage = true
	}
}

// Error returns the definition's text: the one set with Text, otherwise the
// public message.
func (d *Def) Error() string {
	if d.options.text != "" {
		return d.options.text
	}
	return d.message
}

// Is reports whether target is a definition this one was derived from, at any
// depth. A definition made by Define or New matches only itself, through the
// equality check of errors.Is. A nil definition matches nothing.
func (d *Def) Is(target error) bool {
	if d == nil {
		return false
	}
	for ancestor := d.parent; ancestor != nil; ancestor = ancestor.parent {
		if target == ancestor {
			return true
		}
	}
	return false
}

// Kind returns the classification.
func (d *Def) Kind() Kind { return d.kind }

// Domain returns the domain, or "" for a definition made by New.
func (d *Def) Domain() string { return d.domain }

// Reason returns the reason, or "" for a definition made by New.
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
