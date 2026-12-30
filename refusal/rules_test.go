package refusal_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/refusal"
)

var (
	errNoOrder = errors.New("orders: no row 7 in table orders_private")
	errPaid    = errors.New("orders: paid")
)

type limitError struct{ limit string }

func (e *limitError) Error() string { return "orders: over the limit " + e.limit }

// anything claims to be every error but those of a context, nil too.
type anything struct{}

func (anything) Error() string { return "anything" }
func (anything) Is(target error) bool {
	return target != context.Canceled && target != context.DeadlineExceeded
}

func limitOf(err error) map[string]string {
	over, ok := errors.AsType[*limitError](err)
	if !ok {
		return nil
	}
	return map[string]string{"limit": over.limit}
}

var orders = api.Rules(
	refusal.Rule{Cause: errNoOrder, Code: codes.NotFound, Reason: "no_such_order", Metadata: refusal.FieldOf("orderId")},
	refusal.Rule{Cause: errPaid, Code: codes.FailedPrecondition, Reason: "order_paid"},
	refusal.Typed((*limitError)(nil), codes.ResourceExhausted, "over_limit", limitOf),
)

// The message has the reason only, so the cause stays private.
func TestTheRuleThatMatchesAnswers(t *testing.T) {
	refused(t, orders.Error(fmt.Errorf("load: %w", errNoOrder)),
		codes.NotFound, "no_such_order", "no such order", map[string]string{"field": "orderId"})
	refused(t, orders.Error(errPaid), codes.FailedPrecondition, "order_paid", "order paid", nil)
	refused(t, orders.Error(fmt.Errorf("add: %w", &limitError{"10"})),
		codes.ResourceExhausted, "over_limit", "over limit", map[string]string{"limit": "10"})
}

func TestTheFirstRuleWins(t *testing.T) {
	both := errors.Join(errPaid, errNoOrder)
	refused(t, orders.Error(both), codes.NotFound, "no_such_order", "no such order", map[string]string{"field": "orderId"})
}

func TestATypedRuleMatchesItsCauseToo(t *testing.T) {
	sentinel := &limitError{"1"}
	// Is makes an error of another type the cause
	rules := api.Rules(refusal.Typed(sentinel, codes.Aborted, "typed", nil))
	refused(t, rules.Error(anything{}), codes.Aborted, "typed", "typed", nil)
}

func TestNilStaysNil(t *testing.T) {
	everything := api.Rules(refusal.Typed(error(nil), codes.Aborted, "typed", nil))
	for _, err := range []error{everything.Error(nil), everything.ErrorOr(nil, errPaid)} {
		if err != nil {
			t.Errorf("got %v", err)
		}
	}
}

func TestACanceledContextWins(t *testing.T) {
	for _, err := range []error{
		context.Canceled,
		errors.Join(errNoOrder, fmt.Errorf("lock: %w", context.Canceled)),
		errors.Join(context.DeadlineExceeded, context.Canceled),
	} {
		got := status.Convert(orders.Error(err))
		if got.Code() != codes.Canceled || got.Message() != "context canceled" || len(got.Details()) != 0 {
			t.Errorf("Error(%v) = %v", err, got.Proto())
		}
	}
}

func TestADeadlineComesAfterTheRules(t *testing.T) {
	slow := fmt.Errorf("lock order: %w", context.DeadlineExceeded)
	refused(t, orders.ErrorOr(slow, errPaid), codes.Unavailable, "unavailable", "unavailable", nil)
	refused(t, orders.Error(errors.Join(slow, errPaid)), codes.FailedPrecondition, "order_paid", "order paid", nil)
}

func TestTheFallbackNamesNoCause(t *testing.T) {
	private := errors.New("password of the database is wrong")
	for name, err := range map[string]error{
		"error":        orders.Error(private),
		"nil fallback": orders.ErrorOr(private, nil),
		"status":       orders.Error(status.Error(codes.NotFound, "private")),
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, err, codes.Internal, "internal", "internal error", nil)
		})
	}
	if st := status.Convert((refusal.Rules{}).Error(private)); st.Code() != codes.Internal || st.Message() != "internal error" {
		t.Errorf("the zero Rules: %v", st.Proto())
	}
	fallback := api.Unavailable("later")
	if got := orders.ErrorOr(private, fallback); got != fallback { //nolint:errorlint // the very value
		t.Errorf("got %v", got)
	}
}

func TestARuleWithoutACauseMatchesNothing(t *testing.T) {
	rules := api.Rules(refusal.Rule{Code: codes.Aborted, Reason: "empty"})
	// errors.Is does not even ask an error that claims to be every other
	for _, err := range []error{errPaid, anything{}} {
		if errors.Is(err, nil) {
			t.Fatalf("errors.Is finds nil in %v", err)
		}
		refused(t, rules.Error(err), codes.Internal, "internal", "internal error", nil)
	}
}

// The zero code of a Rule is OK, whose error is nil: the failure would be lost.
func TestARuleWithoutACodeMatchesNothing(t *testing.T) {
	rules := api.Rules(refusal.Rule{Cause: errPaid, Reason: "order_paid"})
	refused(t, rules.Error(errPaid), codes.Internal, "internal", "internal error", nil)
}

func TestTheRulesKeepTheirOwnCopy(t *testing.T) {
	table := []refusal.Rule{{Cause: errPaid, Code: codes.Aborted, Reason: "first"}}
	rules := api.Rules(table...)
	table[0].Reason = "second"
	refused(t, rules.Error(errPaid), codes.Aborted, "first", "first", nil)
}

func TestTheMapOfMetadataIsNotKept(t *testing.T) {
	shared := map[string]string{"order": "1"}
	rules := api.Rules(refusal.Rule{
		Cause: errPaid, Code: codes.Aborted, Reason: "paid",
		Metadata: func(error) map[string]string { return shared },
	})
	got := rules.Error(errPaid)
	shared["order"] = "2"
	refused(t, got, codes.Aborted, "paid", "paid", map[string]string{"order": "1"})
}
