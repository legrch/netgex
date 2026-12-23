package errmap

import (
	"context"
	"errors"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/late"
	"github.com/legrch/netgex/internal/rpcstatus"
)

type Mapper struct {
	log           func(context.Context, string, error, []string)
	logPanic      func(any)
	neutral       map[string]struct{}
	inspectJoined bool
}

func New(
	log func(context.Context, string, error, []string),
	logPanic func(any),
	neutralMethods []string,
	inspectJoined bool,
) *Mapper {
	neutral := make(map[string]struct{}, len(neutralMethods))
	for _, method := range neutralMethods {
		neutral[method] = struct{}{}
	}
	return &Mapper{log: log, logPanic: logPanic, neutral: neutral, inspectJoined: inspectJoined}
}

func (m *Mapper) Unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	reportCtx := rpcstatus.WithReports(ctx)
	finished := false
	defer func() {
		if !finished {
			_, _ = rpcstatus.Finish(reportCtx, status.Error(codes.Internal, "internal error"))
		}
	}()
	resp, err := next(reportCtx, req)
	err = m.mapError(reportCtx, info.FullMethod, err)
	_, _ = rpcstatus.Finish(reportCtx, err)
	finished = true
	return resp, err
}

func (m *Mapper) Stream(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
	reportCtx := rpcstatus.WithReports(stream.Context())
	finished := false
	defer func() {
		if !finished {
			_, _ = rpcstatus.Finish(reportCtx, status.Error(codes.Internal, "internal error"))
		}
	}()
	stream = &reportingStream{ServerStream: stream, ctx: reportCtx}
	err := m.mapError(reportCtx, info.FullMethod, next(srv, stream))
	_, _ = rpcstatus.Finish(reportCtx, err)
	finished = true
	return err
}

type statusError interface{ GRPCStatus() *status.Status }
type multiCause interface{ Unwrap() []error }

type statusWrapper struct {
	status   *status.Status
	original error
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
	return &statusWrapper{status: kept, original: err}, true
}

// Original returns the error the application gave for err, the error of a call: err
// itself when neither the mapper nor KeepStatus made it. For a call that a budget
// ended it says so, together with the error that came after it.
func Original(err error) error {
	if mapped, ok := err.(*statusWrapper); ok {
		err = mapped.original
	}
	return late.Report(err)
}

// reportingStream is a stream whose context carries the observers of the call.
type reportingStream struct {
	grpc.ServerStream
	ctx context.Context //nolint:containedctx // the stream's own context, as grpc's wrapper has
}

func (s *reportingStream) Context() context.Context { return s.ctx }

func (m *Mapper) mapError(ctx context.Context, method string, err error) error {
	if err == nil {
		return nil
	}
	if kept, ok := err.(*statusWrapper); ok {
		return kept
	}
	var mapped *status.Status
	var dropped []string
	if _, neutral := m.neutral[method]; neutral {
		if direct := outermostStatus(err); direct != nil {
			return &statusWrapper{status: direct, original: err}
		}
		mapped = neutralStatus()
	} else {
		var direct bool
		mapped, dropped, direct = Status(ctx, err, m.inspectJoined)
		if direct {
			return &statusWrapper{status: mapped, original: err}
		}
	}

	if m.log != nil {
		m.logSafely(ctx, method, late.Report(err), dropped)
	}
	return &statusWrapper{status: mapped, original: err}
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

func (m *Mapper) logSafely(ctx context.Context, method string, err error, dropped []string) {
	completed := false
	defer func() {
		if completed {
			return
		}
		failure := recover()
		if m.logPanic != nil {
			m.logPanic(failure)
		}
	}()
	m.log(ctx, method, err, dropped)
	completed = true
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
