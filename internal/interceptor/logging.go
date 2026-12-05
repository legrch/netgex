package interceptor

import (
	"context"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"

	"github.com/legrch/netgex/internal/rpcstatus"
)

// UnaryLogging writes one line per unary call: method, code and duration.
// Messages and metadata are never logged.
func UnaryLogging(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := next(ctx, req)
		return resp, logCall(ctx, logger, info.FullMethod, start, err)
	}
}

// StreamLogging writes one line per streaming call, when the stream ends.
func StreamLogging(logger *slog.Logger) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		start := time.Now()
		err := next(srv, ss)
		return logCall(ss.Context(), logger, info.FullMethod, start, err)
	}
}

// logCall writes the line of a call once the call has been answered, and returns
// err as it is. The error is not read here: the recovery that stands outside reads
// it, once, and tells what was made of it, so the code logged is the one on the
// wire. Without that recovery the error is read here, once.
func logCall(ctx context.Context, logger *slog.Logger, method string, start time.Time, err error) error {
	duration := time.Since(start)
	rpcstatus.Observe(ctx, err, func(rep rpcstatus.Report) {
		code := rep.Status.Code()

		// Codes that mean the server failed, as opposed to refusing a request
		level := slog.LevelInfo
		switch code {
		case codes.Internal, codes.Unknown, codes.DataLoss, codes.Unavailable:
			level = slog.LevelError
		}
		writeSafely(func() {
			logger.Log(ctx, level, "rpc", "method", method, "code", code.String(), "duration", duration)
		})
	})
	return err
}
