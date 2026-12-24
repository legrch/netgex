package errmap

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/legrch/netgex/errx"
)

type statusError interface{ GRPCStatus() *status.Status }
type multiCause interface{ Unwrap() []error }

type statusWrapper struct {
	status   *status.Status
	original error
	// itself says that original had the status itself
	itself bool
}

func (e *statusWrapper) Error() string {
	if err := e.status.Err(); err != nil {
		return err.Error()
	}
	return "rpc error: code = " + e.status.Code().String() + " desc = " + e.status.Message()
}

func (e *statusWrapper) GRPCStatus() *status.Status { return e.status }
func (e *statusWrapper) Unwrap() error              { return e.original }

// KeepStatus returns err with the status its GRPCStatus method returns, and false
// when it has none. The method is called once: a mapper outside, and whoever reads
// the error after it, use the status read here.
func KeepStatus(err error) (error, bool) {
	kept := outermostStatus(err)
	if kept == nil {
		return nil, false
	}
	return &statusWrapper{status: kept, original: err, itself: true}, true
}

// Private returns err for a log, with what its text leaves out because a caller could see
// it. An error says that there is such a part with a PrivateCause method, as those of
// transports/grpc do; found is false when err has none.
func Private(err error) (private error, found bool) {
	if from, ok := err.(interface{ PrivateCause() error }); ok {
		if cause := from.PrivateCause(); cause != nil {
			return withCause{err, cause}, true
		}
	}
	return err, false
}

// withCause is an error and its private cause in a log.
type withCause struct{ err, cause error }

func (e withCause) Error() string   { return e.err.Error() + ": " + e.cause.Error() }
func (e withCause) Unwrap() []error { return []error{e.err, e.cause} }

// Original returns the error the application gave for err, the error of a call: err
// itself when neither the mapper nor KeepStatus made it.
func Original(err error) error {
	if mapped, ok := err.(*statusWrapper); ok {
		return mapped.original
	}
	return err
}

// HadStatus reports whether the Original of err had its status itself, as it was found
// when that status was read. For an err that is its own Original it returns itself,
// which is what the caller found.
func HadStatus(err error, itself bool) bool {
	if mapped, ok := err.(*statusWrapper); ok {
		return mapped.itself
	}
	return itself
}

// Status maps err as the mapper does for a method that is not neutral. It
// logs nothing and reads ctx only through ctx.Err(). dropped holds the keys
// a classified occurrence discarded, and direct reports that the status is
// the one the outermost error's GRPCStatus returned. inspectJoined answers an
// error with several causes by its context and causes, like one with a single
// cause. A nil error maps to nil.
func Status(ctx context.Context, err error, inspectJoined bool) (st *status.Status, dropped []string, direct bool) {
	if err == nil {
		return nil, nil, false
	}
	if resolved := outermostStatus(err); resolved != nil {
		return resolved, nil, true
	}
	dropped, st = classify(ctx, err, inspectJoined)
	return st, dropped, false
}

// outermostStatus reads the outermost error's GRPCStatus once; it does not
// look through wrappers.
func outermostStatus(err error) *status.Status {
	if direct, ok := err.(statusError); ok {
		return direct.GRPCStatus()
	}
	return nil
}

func classify(ctx context.Context, err error, inspectJoined bool) (dropped []string, mapped *status.Status) {
	if failure, ok := errx.Find(err); ok {
		return failure.Dropped(), mapClassified(failure)
	}
	if inspectJoined {
		return nil, mapContextOrUnknown(ctx, err)
	}
	for node := err; node != nil; node = errors.Unwrap(node) {
		if _, multi := node.(multiCause); multi {
			return nil, neutralStatus()
		}
	}
	return nil, mapContextOrUnknown(ctx, err)
}

func neutralStatus() *status.Status { return status.New(codes.Unavailable, "unavailable") }

func mapContextOrUnknown(ctx context.Context, err error) *status.Status {
	switch ctxErr := ctx.Err(); {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		return status.New(codes.DeadlineExceeded, "deadline exceeded")
	case ctxErr != nil:
		return status.New(codes.Canceled, "request canceled")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.New(codes.Unavailable, "service temporarily unavailable")
	default:
		return status.New(codes.Internal, "internal error")
	}
}

func mapClassified(err *errx.Error) *status.Status {
	// Protobuf wire strings require UTF-8. Keep the classification and details
	// if an application supplied a string containing invalid bytes.
	meta := err.Metadata()
	for key, value := range meta {
		meta[key] = strings.ToValidUTF8(value, "?")
	}
	st := status.New(grpcCodeForKind(err.Kind()), strings.ToValidUTF8(err.Message(), "�"))
	wire := st.Proto()
	// A definition made by errx.New has no reason and sends no ErrorInfo.
	if err.Reason() != "" {
		info, detailErr := packDetail(&errdetails.ErrorInfo{
			Reason: err.Reason(), Domain: strings.ToValidUTF8(err.Domain(), "�"), Metadata: meta,
		})
		if detailErr != nil {
			return st
		}
		wire.Details = append(wire.Details, info)
	}
	if delay, ok := err.RetryDelay(); ok {
		retry, retryErr := packDetail(&errdetails.RetryInfo{RetryDelay: durationpb.New(delay)})
		if retryErr == nil {
			wire.Details = append(wire.Details, retry)
		}
	}
	return status.FromProto(wire)
}

// packDetail packs a status detail deterministically. Status.WithDetails
// packs map fields, such as ErrorInfo metadata, in map iteration order, so
// the same error would give different bytes from call to call.
func packDetail(detail proto.Message) (*anypb.Any, error) {
	packed := new(anypb.Any)
	if err := anypb.MarshalFrom(packed, detail, proto.MarshalOptions{Deterministic: true}); err != nil {
		return nil, err
	}
	return packed, nil
}

var kindToGRPC = map[errx.Kind]codes.Code{
	errx.Invalid:         codes.InvalidArgument,
	errx.NotFound:        codes.NotFound,
	errx.Conflict:        codes.AlreadyExists,
	errx.Precondition:    codes.FailedPrecondition,
	errx.Aborted:         codes.Aborted,
	errx.Forbidden:       codes.PermissionDenied,
	errx.Unauthenticated: codes.Unauthenticated,
	errx.Exhausted:       codes.ResourceExhausted,
	errx.Unavailable:     codes.Unavailable,
	errx.Unimplemented:   codes.Unimplemented,
	errx.Internal:        codes.Internal,
}

func grpcCodeForKind(k errx.Kind) codes.Code {
	if code, ok := kindToGRPC[k]; ok {
		return code
	}
	return codes.Internal
}
