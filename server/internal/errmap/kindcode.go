// Package errmap maps application errors to gRPC statuses.
package errmap

import (
	"google.golang.org/grpc/codes"

	"github.com/legrch/netgex/errx"
)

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
