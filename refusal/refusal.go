// Package refusal makes the errors with which an API refuses a call: a gRPC status
// with one google.rpc.ErrorInfo. The reason is what a client acts on; the message
// is for a person who reads it.
//
// A program names the domain of its API once and makes every refusal with it:
//
//	const api refusal.Domain = "shop.example"
//
// Rules answers for the errors of a module, and keeps their causes private.
package refusal

import (
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Domain is the ErrorInfo domain of the refusals of one API.
type Domain string

// The keys of the metadata that more than one refusal has.
const (
	// Field names the wrong value of a request.
	Field = "field"
	// RetryAfterMs says in how many milliseconds the same call may come back.
	RetryAfterMs = "retry_after_ms"
)

// New is the status of a refusal, for an adapter that writes the answer itself.
// Metadata may be nil; the status does not keep the map. Bytes that are not
// UTF-8 are replaced, because the detail could not be sent with them. The code
// codes.OK refuses nothing: the error of such a status is nil.
func (d Domain) New(code codes.Code, reason, message string, metadata map[string]string) *status.Status {
	info := &errdetails.ErrorInfo{Reason: valid(reason), Domain: valid(string(d))}
	if len(metadata) > 0 {
		info.Metadata = make(map[string]string, len(metadata))
		for key, value := range metadata {
			info.Metadata[valid(key)] = valid(value)
		}
	}
	st := status.New(code, valid(message))
	if detailed, err := st.WithDetails(info); err == nil {
		st = detailed
	}
	return st
}

// Status is a refusal as an error. It is the error of New.
func (d Domain) Status(code codes.Code, reason, message string, metadata map[string]string) error {
	return d.New(code, reason, message, metadata).Err()
}

// InvalidArgument refuses a missing or wrong value of the request: InvalidArgument
// with the reason invalid_argument, and the name of the value as the metadata Field.
func (d Domain) InvalidArgument(field, message string) error {
	return d.Status(codes.InvalidArgument, "invalid_argument", message, map[string]string{Field: field})
}

// InProgress says that another call is in the way and that this one did nothing:
// Unavailable with the reason in_progress. A call that cannot promise it must not
// answer so. The metadata RetryAfterMs is retryAfter in whole milliseconds,
// rounded up, and 0 for a negative one.
func (d Domain) InProgress(message string, retryAfter time.Duration) error {
	retryAfter = max(retryAfter, 0)
	milliseconds := int64(retryAfter / time.Millisecond)
	if retryAfter%time.Millisecond != 0 {
		milliseconds++
	}
	return d.Status(codes.Unavailable, "in_progress", message,
		map[string]string{RetryAfterMs: strconv.FormatInt(milliseconds, 10)})
}

// Unavailable says that the call cannot be served now, and promises nothing about
// what it did: Unavailable with the reason unavailable.
func (d Domain) Unavailable(message string) error {
	return d.Status(codes.Unavailable, "unavailable", message, nil)
}

// Internal refuses a call for a fault of the server: Internal with the reason
// internal. The message should name no cause.
func (d Domain) Internal(message string) error {
	return d.Status(codes.Internal, "internal", message, nil)
}

func valid(text string) string {
	return strings.ToValidUTF8(text, string(utf8.RuneError))
}
