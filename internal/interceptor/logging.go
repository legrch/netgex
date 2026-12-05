package interceptor

import (
	"context"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

// logCall writes the line of a call and returns the error to answer it with:
// err, unless err cannot be read. The GRPCStatus or Error method of an error of
// the application is code of the application, and may panic, with a typed nil
// receiver for one. gRPC itself reads the error again when it answers, so such an
// error cannot be passed on: the call gets codes.Internal instead.
func logCall(ctx context.Context, logger *slog.Logger, method string, start time.Time, err error) error {
	code, readable := safeCodeOf(err)
	if !readable {
		code, err = codes.Internal, status.Error(codes.Internal, "internal error")
	}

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

// safeCodeOf is codeOf, and reports false when reading err panics.
func safeCodeOf(err error) (code codes.Code, readable bool) {
	defer func() {
		if recover() != nil {
			code, readable = codes.Internal, false
		}
	}()
	return codeOf(err), true
}

// codeOf is the code gRPC will send for err.
func codeOf(err error) codes.Code {
	if st, ok := status.FromError(err); ok {
		return st.Code()
	}
	return status.FromContextError(err).Code()
}
