package server

import (
	"context"

	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/server/internal/errmap"
)

// ErrorStatus returns the status the error mapper installed by
// WithErrorMapper produces for err from a method that is not listed in
// NeutralMethods, unless ErrorMapperConfig.InspectJoined is set and the error has
// several causes. It is the function the mapper calls, so a test can pin the
// mapper's output without a server. It never calls Log and changes nothing;
// it reads ctx only through ctx.Err(). It returns nil for a nil error, as
// status.FromError does.
//
// The client receives this status with one exception: when the outermost
// error's GRPCStatus() has the code OK, rule 1 returns that OK status, but a
// call that returned an error has failed. The built-in recovery answers it
// Unknown with the mapped error's text, "rpc error: code = OK desc =
// <message>"; with WithRecovery(false) gRPC answers it with a code of its own.
//
// The rules, in order:
//  1. A non-nil status from the outermost error's GRPCStatus() is returned as
//     it is, even when that error has a cause. A status error wrapped with %w
//     is not outermost and is not preserved.
//  2. The error's single-cause chain (errors.Unwrap, and each node's As for
//     *errx.Error and *errx.Def) is walked from the outside in:
//     a. a node with Unwrap() []error (errors.Join, fmt.Errorf with two %w)
//     ends the walk with Unavailable "unavailable" and no details, even if a
//     branch holds a classified error;
//     b. the first *errx.Error or *errx.Def gives the kind's code and the
//     public message, an ErrorInfo with domain, reason and metadata when the
//     definition has a reason, and a RetryInfo when it declares one. Invalid
//     UTF-8 is replaced. Classification wins over the caller's context state.
//  3. Otherwise, by the caller's context: an ended deadline gives
//     DeadlineExceeded "deadline exceeded"; any other ended context gives
//     Canceled "request canceled".
//  4. Otherwise, an error that wraps context.Canceled or
//     context.DeadlineExceeded (an inner budget, the caller still live) gives
//     Unavailable "service temporarily unavailable".
//  5. Anything else gives Internal "internal error".
//
// With ErrorMapperConfig.InspectJoined, which ErrorStatus does not know, the
// mapper leaves rule 2a out: rules 3 to 5 answer such an error. Test those
// answers through a server with the mapper.
//
// For a method in NeutralMethods the mapper applies rule 1 and otherwise
// answers Unavailable "unavailable".
func ErrorStatus(ctx context.Context, err error) *status.Status {
	st, _, _ := errmap.Status(ctx, err, false)
	return st
}
