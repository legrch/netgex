// Package errmap maps application errors to gRPC statuses.
package errmap

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/server/internal/rpc"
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
	reportCtx := rpc.WithReports(ctx)
	finished := false
	defer func() {
		if !finished {
			_, _ = rpc.Finish(reportCtx, status.Error(codes.Internal, "internal error"))
		}
	}()
	resp, err := next(reportCtx, req)
	err = m.mapError(reportCtx, info.FullMethod, err)
	_, _ = rpc.Finish(reportCtx, err)
	finished = true
	return resp, err
}

func (m *Mapper) Stream(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
	reportCtx := rpc.WithReports(stream.Context())
	finished := false
	defer func() {
		if !finished {
			_, _ = rpc.Finish(reportCtx, status.Error(codes.Internal, "internal error"))
		}
	}()
	stream = &reportingStream{ServerStream: stream, ctx: reportCtx}
	err := m.mapError(reportCtx, info.FullMethod, next(srv, stream))
	_, _ = rpc.Finish(reportCtx, err)
	finished = true
	return err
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
			m.logPrivate(ctx, method, err)
			return &statusWrapper{status: direct, original: err, itself: true}
		}
		mapped = neutralStatus()
	} else {
		var direct bool
		mapped, dropped, direct = Status(ctx, err, m.inspectJoined)
		if direct {
			m.logPrivate(ctx, method, err)
			return &statusWrapper{status: mapped, original: err, itself: true}
		}
	}

	if m.log != nil {
		private, _ := Private(err)
		m.logSafely(ctx, method, private, dropped)
	}
	return &statusWrapper{status: mapped, original: err}
}

// logPrivate tells about an error with a status itself only when it has a private cause:
// nothing else would say what happened.
func (m *Mapper) logPrivate(ctx context.Context, method string, err error) {
	if private, found := Private(err); found && m.log != nil {
		m.logSafely(ctx, method, private, nil)
	}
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
