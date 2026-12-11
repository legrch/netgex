package errmap

import (
	"context"
	"errors"
	"strings"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/legrch/netgex/errx"
)

type Mapper struct {
	log     func(context.Context, string, error, []string)
	neutral map[string]struct{}
}

func New(log func(context.Context, string, error, []string), neutralMethods []string) *Mapper {
	neutral := make(map[string]struct{}, len(neutralMethods))
	for _, method := range neutralMethods {
		neutral[method] = struct{}{}
	}
	return &Mapper{log: log, neutral: neutral}
}

func (m *Mapper) Unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	resp, err := next(ctx, req)
	return resp, m.mapError(ctx, info.FullMethod, err)
}

func (m *Mapper) Stream(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
	return m.mapError(stream.Context(), info.FullMethod, next(srv, stream))
}

type statusError interface{ GRPCStatus() *status.Status }
type multiCause interface{ Unwrap() []error }

func isDirectStatus(err error) bool {
	direct, ok := err.(statusError)
	if !ok || errors.Unwrap(err) != nil {
		return false
	}
	_, multi := err.(multiCause)
	return !multi && direct.GRPCStatus() != nil
}

func (m *Mapper) mapError(ctx context.Context, method string, err error) error {
	if err == nil || isDirectStatus(err) {
		return err
	}

	dropped, mapped := m.classify(ctx, method, err)
	if m.log != nil {
		m.log(ctx, method, err, dropped)
	}
	return mapped
}

func (m *Mapper) classify(ctx context.Context, method string, err error) (dropped []string, mapped error) {
	if _, neutral := m.neutral[method]; neutral {
		return nil, neutralError()
	}
	for node := err; node != nil; node = errors.Unwrap(node) {
		switch failure := classifiedNode(node).(type) {
		case *errx.Error:
			return failure.Dropped(), mapClassified(failure)
		case *errx.Def:
			return nil, mapClassified(failure)
		}
		if _, multi := node.(multiCause); multi {
			return nil, neutralError()
		}
	}
	return nil, mapContextOrUnknown(ctx, err)
}

type classifiedError interface {
	Kind() errx.Kind
	Domain() string
	Reason() string
	Message() string
	Metadata() map[string]string
	RetryDelay() (time.Duration, bool)
}

// classifiedNode performs errors.As's checks for this node. The caller
// controls traversal so classification cannot cross a multi-cause boundary.
func classifiedNode(node error) classifiedError {
	switch failure := node.(type) {
	case *errx.Error:
		return failure
	case *errx.Def:
		return failure
	case interface{ As(any) bool }:
		var occurrence *errx.Error
		if failure.As(&occurrence) && occurrence != nil {
			return occurrence
		}
		var def *errx.Def
		if failure.As(&def) && def != nil {
			return def
		}
	}
	return nil
}

func neutralError() error { return status.Error(codes.Unavailable, "unavailable") }

func mapContextOrUnknown(ctx context.Context, err error) error {
	switch ctxErr := ctx.Err(); {
	case errors.Is(ctxErr, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, "deadline exceeded")
	case ctxErr != nil:
		return status.Error(codes.Canceled, "request canceled")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.Unavailable, "service temporarily unavailable")
	default:
		return status.Error(codes.Internal, "internal error")
	}
}

func mapClassified(err classifiedError) error {
	// Protobuf wire strings require UTF-8. Keep the classification and details
	// if an application supplied a string containing invalid bytes.
	meta := err.Metadata()
	for key, value := range meta {
		meta[key] = strings.ToValidUTF8(value, "?")
	}
	st := status.New(grpcCodeForKind(err.Kind()), strings.ToValidUTF8(err.Message(), "�"))
	info := &errdetails.ErrorInfo{
		Reason: err.Reason(), Domain: strings.ToValidUTF8(err.Domain(), "�"), Metadata: meta,
	}
	withInfo, detailErr := st.WithDetails(info)
	if detailErr != nil {
		return st.Err()
	}
	st = withInfo
	if delay, ok := err.RetryDelay(); ok {
		withRetry, retryErr := st.WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(delay)})
		if retryErr == nil {
			st = withRetry
		}
	}
	return st.Err()
}
