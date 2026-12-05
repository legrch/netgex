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

// logCall writes the line of a call and returns err as it is. The GRPCStatus or
// Error method of an error of the application is code of the application, and may
// panic, with a typed nil receiver for one: the code of such a call is logged as
// Internal, which is what the recovery that stands outside answers it with. The
// error is not replaced here: the recovery must see it to count the panic and
// call the application's handler, whether logging is on or off.
func logCall(ctx context.Context, logger *slog.Logger, method string, start time.Time, err error) error {
	st, _ := rpcstatus.Read(ctx, err)
	code := st.Code()

	// Codes that mean the server failed, as opposed to refusing a request
	level := slog.LevelInfo
	switch code {
	case codes.Internal, codes.Unknown, codes.DataLoss, codes.Unavailable:
		level = slog.LevelError
	}

	duration := time.Since(start)
	writeSafely(func() {
		logger.Log(ctx, level, "rpc", "method", method, "code", code.String(), "duration", duration)
	})
	return err
}
