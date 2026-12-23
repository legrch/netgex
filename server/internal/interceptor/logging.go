package interceptor

import (
	"context"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/server/internal/errmap"
	"github.com/legrch/netgex/server/internal/rpc"
)

// LogErrors says which original errors of failed calls their lines have.
type LogErrors struct {
	// Enabled adds the errors.
	Enabled bool
	// NoRefusals leaves out an error that is a gRPC status itself, on a line below the
	// error level.
	NoRefusals bool
}

// UnaryLogging writes one line per unary call: method, code and duration, and the
// original error of a call that failed, as logErrors says. Messages and metadata are
// never logged.
func UnaryLogging(logger *slog.Logger, logErrors LogErrors) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		var resp any
		if logErrors.Enabled {
			ctx = context.WithValue(ctx, lateKey{}, new(late))
		}
		err := logged(ctx, logger, logErrors, info.FullMethod, func() (err error) {
			resp, err = next(ctx, req)
			return err
		})
		return resp, err
	}
}

// StreamLogging writes one line per streaming call, when the stream ends.
func StreamLogging(logger *slog.Logger, logErrors LogErrors) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
		return logged(ss.Context(), logger, logErrors, info.FullMethod, func() error { return next(srv, ss) })
	}
}

// late is the error a handler returned after a server budget had ended the call.
// The deadline replaces it, and everything outside sees context.DeadlineExceeded
// itself, which applications compare with ==. Only the line of the call has both.
type late struct{ err error }

type lateKey struct{}

// KeepLate keeps err, which may be nil, for the line of the call, if it is to have
// the error.
func KeepLate(ctx context.Context, err error) {
	if l, ok := ctx.Value(lateKey{}).(*late); ok {
		l.err = err
	}
}

// overrun is both errors in the log.
type overrun struct{ replacement, late error }

// Error is called by the handler of the logger, which may have to recover a panic of
// the application's error.
func (e overrun) Error() string { return "server budget exceeded: " + e.late.Error() }

func (e overrun) Unwrap() []error { return []error{e.replacement, e.late} }

// original is the error for the line of a call that failed with err, or nil when
// there is none to show. noRefusals leaves out what isRefusal reports.
func original(ctx context.Context, err error, noRefusals bool) error {
	err = errmap.Original(err)
	if l, ok := ctx.Value(lateKey{}).(*late); ok && l.err != nil && (!noRefusals || !isRefusal(l.err)) {
		return overrun{err, l.err}
	}
	if noRefusals && isRefusal(err) {
		return nil
	}
	return err
}

// isRefusal reports whether err is a gRPC status itself. Its GRPCStatus method is not
// called: the status of a call is read once. A wrapped status is not a refusal, for
// the text around it is not in the answer.
func isRefusal(err error) bool {
	_, ok := err.(interface{ GRPCStatus() *status.Status })
	return ok
}

// logged runs the call and writes its line. A panic that unwinds through here, from
// an interceptor or a handler further in, still gets its line: the call ends as an
// Internal error, which the recovery outside tells the observer once it has
// recovered the panic, and the panic goes on to it.
func logged(ctx context.Context, logger *slog.Logger, logErrors LogErrors, method string, call func() error) error {
	start := time.Now()
	returned := false
	defer func() {
		if !returned {
			_ = logCall(ctx, logger, logErrors, method, start, status.Error(codes.Internal, "internal error"))
		}
	}()
	err := call()
	returned = true
	return logCall(ctx, logger, logErrors, method, start, err)
}

// logCall writes the line of a call once the call has been answered, and returns
// err as it is. The error is not read here: the recovery that stands outside reads
// it, once, and tells what was made of it, so the code logged is the one on the
// wire. Without that recovery the error is read here, once.
func logCall(ctx context.Context, logger *slog.Logger, logErrors LogErrors, method string, start time.Time, err error) error {
	duration := time.Since(start)
	rpc.Observe(ctx, err, func(rep rpc.Report) {
		code := rep.Status.Code()

		// Codes that mean the server failed, as opposed to refusing a request
		level := slog.LevelInfo
		switch code {
		case codes.Internal, codes.Unknown, codes.DataLoss, codes.Unavailable:
			level = slog.LevelError
		}
		writeSafely(func() {
			attrs := []slog.Attr{slog.String("method", method), slog.String("code", code.String()), slog.Duration("duration", duration)}
			if logErrors.Enabled && err != nil {
				skip := logErrors.NoRefusals && level < slog.LevelError
				if shown := original(ctx, err, skip); shown != nil {
					attrs = append(attrs, slog.Any("error", shown))
				}
			}
			logger.LogAttrs(ctx, level, "rpc", attrs...)
		})
	})
	return err
}
