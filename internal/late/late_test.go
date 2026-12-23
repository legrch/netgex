package late_test

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/late"
)

func TestTheOriginalIsOnlyInTheReport(t *testing.T) {
	for name, original := range map[string]error{
		"plain":      errors.New("private"),
		"status":     status.Error(codes.NotFound, "private"),
		"classified": errx.New(errx.NotFound, "private"),
	} {
		err := late.Error(original)
		if err.Error() != "context deadline exceeded" || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, original) {
			t.Errorf("%s: %v shows the original", name, err)
		}
		if _, ok := errx.Find(err); ok || status.FromContextError(err).Code() != codes.DeadlineExceeded {
			t.Errorf("%s: %v would be answered by the original", name, err)
		}
		if _, ok := status.FromError(err); ok {
			t.Errorf("%s: %v has the status of the original", name, err)
		}
		report := late.Report(late.Error(err)) // two budgets
		want := "server budget exceeded: " + original.Error()
		if report.Error() != want || !errors.Is(report, original) || !errors.Is(report, context.DeadlineExceeded) {
			t.Errorf("%s: Report() = %v, want %q", name, report, want)
		}
		if late.Report(original) != original { //nolint:errorlint // the same one, not wrapped
			t.Errorf("%s: another error is reported as %v", name, late.Report(original))
		}
	}
	err := late.Error(nil)
	if err != context.DeadlineExceeded || late.Report(err) != err || late.Report(nil) != nil { //nolint:errorlint // as above
		t.Errorf("a late success is %v", err)
	}
}
