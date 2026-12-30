package refusal

import (
	"context"
	"errors"
	"slices"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Rule says how the API refuses a call that failed with one error of a module.
// The client learns the code, the reason and the metadata the rule selects.
type Rule struct {
	// Cause is the error the rule answers for, as errors.Is finds it. A rule with
	// a nil Cause that Typed did not make matches nothing.
	Cause error
	// Code is the code of the refusal. A rule with codes.OK matches nothing: it
	// would turn a failed call into one that succeeded.
	Code codes.Code
	// Reason is the reason of the refusal. Its message is the reason with spaces
	// instead of underscores.
	Reason string
	// Metadata returns the metadata of the refusal of err, the whole error that
	// the rule matched. It may be nil.
	Metadata func(err error) map[string]string

	matches func(error) bool
}

// Typed is a rule for the errors of the type T, wrapped ones too, for an error
// whose value carries details of the refusal. It also matches cause as errors.Is
// does.
func Typed[T error](cause T, code codes.Code, reason string, metadata func(error) map[string]string) Rule {
	return Rule{Cause: cause, Code: code, Reason: reason, Metadata: metadata, matches: func(err error) bool {
		_, ok := errors.AsType[T](err)
		return ok
	}}
}

// FieldOf is the Metadata of a rule that names one field of the request.
func FieldOf(name string) func(error) map[string]string {
	return func(error) map[string]string {
		return map[string]string{Field: name}
	}
}

// Rules associates the errors of a module with its public contract. It does not
// change. Domain.Rules makes it.
type Rules struct {
	domain Domain
	rules  []Rule
}

// Rules returns the rules of a module in the domain, in its own copy. The first
// rule that matches an error answers for it.
func (d Domain) Rules(rules ...Rule) Rules {
	return Rules{domain: d, rules: slices.Clone(rules)}
}

// Error is ErrorOr with the fallback Internal("internal error").
func (r Rules) Error(err error) error {
	return r.ErrorOr(err, nil)
}

// ErrorOr returns the refusal of err and keeps its cause private. It returns, in
// this order:
//
//  1. nil for a nil err;
//  2. the status Canceled for an error that wraps context.Canceled;
//  3. the refusal of the first rule that matches;
//  4. Unavailable("unavailable") for an error that wraps context.DeadlineExceeded,
//     such as that of a database that did not answer in time. It does not say
//     whether the call changed anything; a module that must say so has a rule of
//     its own for context.DeadlineExceeded;
//  5. fallback, or Internal("internal error") when it is nil.
//
// A status error is an error like any other here: without a rule for it, it does
// not reach the client.
func (r Rules) ErrorOr(err, fallback error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return status.FromContextError(context.Canceled).Err()
	}
	for _, rule := range r.rules {
		if !rule.match(err) {
			continue
		}
		var metadata map[string]string
		if rule.Metadata != nil {
			metadata = rule.Metadata(err)
		}
		return r.domain.Status(rule.Code, rule.Reason, strings.ReplaceAll(rule.Reason, "_", " "), metadata)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return r.domain.Unavailable("unavailable")
	}
	if fallback == nil {
		return r.domain.Internal("internal error")
	}
	return fallback
}

// match reports whether the rule answers for err, which is not nil.
func (r Rule) match(err error) bool {
	if r.Code == codes.OK {
		return false
	}
	// errors.Is finds no nil target in an error that is not nil
	return errors.Is(err, r.Cause) || r.matches != nil && r.matches(err)
}
